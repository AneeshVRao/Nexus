package balance

import (
	"testing"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
)

func TestLeastRequestsPrefersIdleBackends(t *testing.T) {
	bs := backends(t, 3)
	p, _ := New("least-requests", bs, Options{})
	onlyA := func(b *backend.Backend) bool { return b == bs[0] }
	for i := 0; i < 3; i++ {
		p.Pick(bs, onlyA)
	}
	for i := 0; i < 4; i++ {
		if got := p.Pick(bs, all); got == bs[0] {
			t.Fatalf("pick %d went to the backend with 3 requests in flight", i)
		}
	}
	st := p.(Stats)
	if st.InFlight(bs[0]) != 3 || st.InFlight(bs[1]) != 2 || st.InFlight(bs[2]) != 2 {
		t.Fatalf("in flight = %d/%d/%d, want 3/2/2", st.InFlight(bs[0]), st.InFlight(bs[1]), st.InFlight(bs[2]))
	}
}

func TestLeastRequestsBreaksTiesWithRand(t *testing.T) {
	bs := backends(t, 3)
	p, _ := New("least-requests", bs, Options{Rand: func(n int) int { return n - 1 }})
	if got := p.Pick(bs, all); got != bs[2] {
		t.Fatalf("got %s, want the last of the tied backends as Rand chose", got.URL)
	}
}

func TestLeastRequestsDoneNeverGoesNegative(t *testing.T) {
	bs := backends(t, 2)
	p, _ := New("least-requests", bs, Options{})
	b := p.Pick(bs, all)
	p.Done(b, time.Millisecond, false)
	p.Done(b, time.Millisecond, false)
	if n := p.(Stats).InFlight(b); n != 0 {
		t.Fatalf("in flight = %d after extra Done, want 0", n)
	}
}
