package proxy

import (
	"sync"
	"time"
)

// budgetBuckets is how many slices the budget window is cut into.
const budgetBuckets = 10

// RetryBudget caps retries to a share of recent traffic, as Finagle and
// Envoy do, so a struggling pool is not hit with up to max-attempts times
// its normal load. Over a sliding window it allows
//
//	minPerSecond × window seconds + percent% of requests
//
// retries. The floor keeps failover working when traffic is light.
type RetryBudget struct {
	mu           sync.Mutex
	percent      int
	minPerSecond int
	window       time.Duration
	width        time.Duration
	now          func() time.Time
	buckets      [budgetBuckets]budgetBucket
}

type budgetBucket struct {
	epoch    int64 // which slice of time this bucket holds
	requests int
	retries  int
}

// NewRetryBudget returns a budget over a 10-second window allowing
// minPerSecond retries per second plus percent% of requests.
func NewRetryBudget(percent, minPerSecond int) *RetryBudget {
	return newRetryBudget(percent, minPerSecond, 10*time.Second, time.Now)
}

func newRetryBudget(percent, minPerSecond int, window time.Duration, now func() time.Time) *RetryBudget {
	return &RetryBudget{
		percent:      max(percent, 0),
		minPerSecond: max(minPerSecond, 0),
		window:       window,
		width:        window / budgetBuckets,
		now:          now,
	}
}

// current returns the bucket for now, clearing it if it holds an old slice,
// and the epoch of now.
func (b *RetryBudget) current() (*budgetBucket, int64) {
	epoch := b.now().UnixNano() / int64(b.width)
	bk := &b.buckets[epoch%budgetBuckets]
	if bk.epoch != epoch {
		*bk = budgetBucket{epoch: epoch}
	}
	return bk, epoch
}

// request records one client request.
func (b *RetryBudget) request() {
	b.mu.Lock()
	defer b.mu.Unlock()
	bk, _ := b.current()
	bk.requests++
}

// tryRetry reports whether one more retry fits the budget, and spends it
// if so.
func (b *RetryBudget) tryRetry() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	bk, epoch := b.current()
	requests, retries := 0, 0
	for i := range b.buckets {
		if o := &b.buckets[i]; o.epoch > epoch-budgetBuckets {
			requests += o.requests
			retries += o.retries
		}
	}
	allowed := b.minPerSecond*int(b.window/time.Second) + b.percent*requests/100
	if retries >= allowed {
		return false
	}
	bk.retries++
	return true
}
