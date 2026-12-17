package balance

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time          { return c.t }
func (c *fakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

func newP2C(t *testing.T, n int) ([]*backend.Backend, Picker, *fakeClock) {
	t.Helper()
	bs := backends(t, n)
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	r := rand.New(rand.NewPCG(1, 2))
	p, err := New("p2c-ewma", bs, Options{Now: clock.Now, Rand: r.IntN})
	if err != nil {
		t.Fatal(err)
	}
	return bs, p, clock
}

// sim keeps a fixed number of requests in flight, as real traffic does:
// each new pick completes the oldest outstanding request first. With
// nothing in flight P2C is a strict "fastest wins" and any latency gap,
// however small, decides every pick.
type sim struct {
	p       Picker
	bs      []*backend.Backend
	clock   *fakeClock
	window  int
	pending []*backend.Backend
}

func newSim(p Picker, bs []*backend.Backend, clock *fakeClock) *sim {
	return &sim{p: p, bs: bs, clock: clock, window: 8}
}

// serve picks once; latency gives each completed request's duration.
func (s *sim) serve(latency func(*backend.Backend) time.Duration) *backend.Backend {
	if len(s.pending) == s.window {
		done := s.pending[0]
		s.pending = s.pending[1:]
		s.p.Done(done, latency(done), false)
	}
	b := s.p.Pick(s.bs, all)
	s.pending = append(s.pending, b)
	s.clock.Advance(time.Millisecond)
	return b
}

func TestP2CAvoidsSlowBackend(t *testing.T) {
	bs, p, clock := newP2C(t, 3)
	lat := func(b *backend.Backend) time.Duration {
		if b == bs[2] {
			return 200 * time.Millisecond
		}
		return 10 * time.Millisecond
	}
	s := newSim(p, bs, clock)
	for i := 0; i < 200; i++ {
		s.serve(lat)
	}
	slow := 0
	for i := 0; i < 1000; i++ {
		if s.serve(lat) == bs[2] {
			slow++
		}
	}
	if slow >= 100 {
		t.Fatalf("slow backend got %d of 1000 picks, want under 10%%", slow)
	}
}

func TestP2CColdStartSpreads(t *testing.T) {
	bs, p, _ := newP2C(t, 3)
	counts := map[*backend.Backend]int{}
	for i := 0; i < 3000; i++ {
		counts[p.Pick(bs, all)]++
	}
	for _, b := range bs {
		if share := float64(counts[b]) / 3000; share < 0.25 || share > 0.42 {
			t.Fatalf("cold-start share of %s = %.2f, want 0.25-0.42 (counts %v)", b.URL, share, counts)
		}
	}
}

func TestP2CSlowBackendRecovers(t *testing.T) {
	bs, p, clock := newP2C(t, 3)
	slowPhase := func(b *backend.Backend) time.Duration {
		if b == bs[2] {
			return 200 * time.Millisecond
		}
		return 10 * time.Millisecond
	}
	s := newSim(p, bs, clock)
	for i := 0; i < 300; i++ {
		s.serve(slowPhase)
	}
	clock.Advance(60 * time.Second)
	fast := func(*backend.Backend) time.Duration { return 10 * time.Millisecond }
	c := 0
	for i := 0; i < 1000; i++ {
		if s.serve(fast) == bs[2] {
			c++
		}
	}
	if c <= 200 {
		t.Fatalf("recovered backend got %d of 1000 picks, want over 20%%", c)
	}
}

func TestP2CFailureCostsMoreThanFastSuccess(t *testing.T) {
	bs, p, _ := newP2C(t, 2)
	p.Done(bs[0], 5*time.Millisecond, false)
	p.Done(bs[1], 5*time.Millisecond, true)
	st := p.(Stats)
	ok, _ := st.LatencyEstimate(bs[0])
	failed, _ := st.LatencyEstimate(bs[1])
	if failed < ok+time.Second-time.Microsecond { // float rounding
		t.Fatalf("estimates ok=%v failed=%v, want the failure at least 1s worse", ok, failed)
	}
}

func TestP2CWithOneEligibleBackendPicksIt(t *testing.T) {
	bs, p, _ := newP2C(t, 3)
	only := func(b *backend.Backend) bool { return b == bs[1] }
	for i := 0; i < 10; i++ {
		if got := p.Pick(bs, only); got != bs[1] {
			t.Fatalf("got %v, want the only eligible backend", got)
		}
	}
}

func TestP2CReportsNoEstimateBeforeSamples(t *testing.T) {
	bs, p, _ := newP2C(t, 1)
	if _, ok := p.(Stats).LatencyEstimate(bs[0]); ok {
		t.Fatal("want no estimate before any sample")
	}
	p.Done(bs[0], -1, false) // no sample
	if _, ok := p.(Stats).LatencyEstimate(bs[0]); ok {
		t.Fatal("a release without a sample must not create an estimate")
	}
}
