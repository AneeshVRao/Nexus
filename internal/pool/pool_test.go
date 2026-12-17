package pool

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
)

func newPool(t *testing.T, n int, opts Options) (*ServerPool, []*backend.Backend) {
	t.Helper()
	bs := make([]*backend.Backend, n)
	for i := range bs {
		b, err := backend.New(fmt.Sprintf("http://127.0.0.1:%d", 8081+i), http.DefaultTransport)
		if err != nil {
			t.Fatal(err)
		}
		bs[i] = b
	}
	return New(bs, opts), bs
}

func TestNextPeerRoundRobinStartsAtFirstBackend(t *testing.T) {
	p, bs := newPool(t, 3, Options{})
	for i := 0; i < 6; i++ {
		if got, want := p.NextPeer(nil), bs[i%3]; got != want {
			t.Fatalf("pick %d = %s, want %s", i, got.URL, want.URL)
		}
	}
}

func TestNextPeerSkipsDownAndExcludedBackends(t *testing.T) {
	p, bs := newPool(t, 3, Options{})
	bs[1].Eject()
	for i := 0; i < 10; i++ {
		if got := p.NextPeer(nil); got == bs[1] {
			t.Fatal("down backend was selected")
		}
	}
	tried := map[*backend.Backend]bool{bs[0]: true}
	for i := 0; i < 10; i++ {
		if got := p.NextPeer(tried); got != bs[2] {
			t.Fatalf("with 0 excluded and 1 down, got %v, want backend 2", got)
		}
	}
	tried[bs[2]] = true
	if got := p.NextPeer(tried); got != nil {
		t.Fatalf("no eligible backend, got %s", got.URL)
	}
}

func TestNextPeerEmptyPool(t *testing.T) {
	if got := New(nil, Options{}).NextPeer(nil); got != nil {
		t.Fatal("empty pool should return nil")
	}
}

func TestRoundRobinIsEvenUnderConcurrency(t *testing.T) {
	p, bs := newPool(t, 3, Options{})
	counts := make(map[*backend.Backend]int)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < 64; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				b := p.NextPeer(nil)
				mu.Lock()
				counts[b]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	for _, b := range bs {
		if counts[b] != 64*300/3 {
			t.Errorf("%s got %d picks, want exactly %d", b.URL, counts[b], 64*300/3)
		}
	}
}

func TestReportFailureEjectsOnlyAfterThreshold(t *testing.T) {
	p, bs := newPool(t, 3, Options{FailureThreshold: 3, MaxEjectionPercent: 100})
	for i := 1; i <= 2; i++ {
		if p.ReportFailure(bs[0]) {
			t.Fatalf("ejected after %d failures, threshold is 3", i)
		}
	}
	p.ReportSuccess(bs[0])
	p.ReportFailure(bs[0])
	p.ReportFailure(bs[0])
	if !bs[0].IsAlive() {
		t.Fatal("a success should reset the streak")
	}
	if !p.ReportFailure(bs[0]) || bs[0].IsAlive() {
		t.Fatal("third consecutive failure should eject")
	}
}

func TestReportFailureNeverEjectsLastHealthyBackend(t *testing.T) {
	p, bs := newPool(t, 2, Options{FailureThreshold: 1, MaxEjectionPercent: 100})
	if !p.ReportFailure(bs[0]) {
		t.Fatal("first backend should be ejected")
	}
	if p.ReportFailure(bs[1]) || !bs[1].IsAlive() {
		t.Fatal("the last healthy backend must not be ejected by passive failures")
	}
}

func TestReportFailureRespectsMaxEjectionPercent(t *testing.T) {
	p, bs := newPool(t, 4, Options{FailureThreshold: 1, MaxEjectionPercent: 50})
	p.ReportFailure(bs[0])
	p.ReportFailure(bs[1])
	if p.ReportFailure(bs[2]) || !bs[2].IsAlive() {
		t.Fatal("ejecting a third of four backends exceeds the 50% cap")
	}
	if alive, total := p.Status(); alive != 2 || total != 4 {
		t.Fatalf("Status = %d/%d, want 2/4", alive, total)
	}
}

func TestDefaultOptions(t *testing.T) {
	p, bs := newPool(t, 3, Options{})
	p.ReportFailure(bs[0])
	p.ReportFailure(bs[0])
	if !bs[0].IsAlive() {
		t.Fatal("default threshold should be 3")
	}
	if !p.ReportFailure(bs[0]) {
		t.Fatal("default threshold 3 should eject on third failure")
	}
}

type recordingPicker struct {
	mu    sync.Mutex
	picks int
	done  []time.Duration
	fails []bool
}

func (r *recordingPicker) Pick(all []*backend.Backend, eligible func(*backend.Backend) bool) *backend.Backend {
	r.mu.Lock()
	r.picks++
	r.mu.Unlock()
	for i := len(all) - 1; i >= 0; i-- {
		if eligible(all[i]) {
			return all[i]
		}
	}
	return nil
}

func (r *recordingPicker) Done(_ *backend.Backend, d time.Duration, failed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done = append(r.done, d)
	r.fails = append(r.fails, failed)
}

func TestPoolDelegatesToPickerAndFiltersEligibility(t *testing.T) {
	rp := &recordingPicker{}
	p, bs := newPool(t, 3, Options{Picker: rp})
	bs[2].Eject()
	if got := p.NextPeer(map[*backend.Backend]bool{bs[1]: true}); got != bs[0] {
		t.Fatalf("got %v, want the only eligible backend", got)
	}
	p.Done(bs[0], 5*time.Millisecond, true)
	if rp.picks != 1 || len(rp.done) != 1 || rp.done[0] != 5*time.Millisecond || !rp.fails[0] {
		t.Fatalf("picker saw picks=%d done=%v fails=%v", rp.picks, rp.done, rp.fails)
	}
}
