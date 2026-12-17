package proxy

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
	"github.com/AneeshVRao/Nexus/internal/pool"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTestBudget(percent, minPerSecond int) (*RetryBudget, *clock) {
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	return newRetryBudget(percent, minPerSecond, time.Second, c.now), c
}

func allowed(b *RetryBudget, tries int) int {
	n := 0
	for i := 0; i < tries; i++ {
		if b.tryRetry() {
			n++
		}
	}
	return n
}

func TestBudgetAllowsFloorWhenQuiet(t *testing.T) {
	b, _ := newTestBudget(20, 10)
	if n := allowed(b, 11); n != 10 {
		t.Fatalf("allowed %d of 11 retries with no traffic, want the floor of 10", n)
	}
}

func TestBudgetScalesWithTraffic(t *testing.T) {
	b, _ := newTestBudget(20, 10)
	for i := 0; i < 1000; i++ {
		b.request()
	}
	if n := allowed(b, 500); n != 210 {
		t.Fatalf("allowed %d retries after 1000 requests, want 10 + 20%% = 210", n)
	}
}

func TestBudgetWindowSlides(t *testing.T) {
	b, c := newTestBudget(0, 10)
	if n := allowed(b, 10); n != 10 {
		t.Fatalf("allowed %d, want 10", n)
	}
	if b.tryRetry() {
		t.Fatal("budget should be spent")
	}
	c.t = c.t.Add(1100 * time.Millisecond)
	if n := allowed(b, 10); n != 10 {
		t.Fatalf("after the window passed, allowed %d, want 10 again", n)
	}
}

func TestBudgetSpentPartlyFreesAsTheWindowMoves(t *testing.T) {
	b, c := newTestBudget(0, 10)
	allowed(b, 5)                         // 5 retries at t=0
	c.t = c.t.Add(500 * time.Millisecond) // half a window on
	allowed(b, 5)                         // 5 more at t=0.5s; budget spent
	c.t = c.t.Add(600 * time.Millisecond) // t=1.1s: the first five have aged out
	if n := allowed(b, 10); n != 5 {
		t.Fatalf("allowed %d, want the 5 that aged out", n)
	}
}

type refusalObserver struct {
	mu               sync.Mutex
	nRetry, nRefused int
}

func (o *refusalObserver) ObserveRequest(int, time.Duration) {}
func (o *refusalObserver) ObserveEjection(*backend.Backend)  {}
func (o *refusalObserver) ObserveRetry()                     { o.mu.Lock(); o.nRetry++; o.mu.Unlock() }
func (o *refusalObserver) ObserveRetryRefused()              { o.mu.Lock(); o.nRefused++; o.mu.Unlock() }
func (o *refusalObserver) retries() int                      { o.mu.Lock(); defer o.mu.Unlock(); return o.nRetry }
func (o *refusalObserver) refused() int                      { o.mu.Lock(); defer o.mu.Unlock(); return o.nRefused }

func TestEmptyBudgetStopsRetries(t *testing.T) {
	obs := &refusalObserver{}
	f := newFixture(t, []string{refusedURL(t), okServer(t, "ok").URL},
		pool.Options{FailureThreshold: 100}, Options{MaxAttempts: 3, RetryBudget: NewRetryBudget(0, 0), Observer: obs, AccessLog: true})
	resp := do(t, http.DefaultClient, "GET", f.lb.URL, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 with no retry allowed", resp.StatusCode)
	}
	if obs.refused() != 1 || obs.retries() != 0 {
		t.Fatalf("refused=%d retries=%d, want 1 and 0", obs.refused(), obs.retries())
	}
}

func TestBudgetLetsRetriesThrough(t *testing.T) {
	f := newFixture(t, []string{refusedURL(t), okServer(t, "ok").URL},
		pool.Options{FailureThreshold: 100}, Options{MaxAttempts: 3, RetryBudget: NewRetryBudget(20, 10)})
	if resp := do(t, http.DefaultClient, "GET", f.lb.URL, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after one budgeted retry", resp.StatusCode)
	}
}
