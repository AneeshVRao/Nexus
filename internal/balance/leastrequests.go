package balance

import (
	"sync"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
)

// leastRequests sends each request to the eligible backend with the fewest
// attempts in flight, breaking ties at random.
type leastRequests struct {
	mu       sync.Mutex
	rand     func(int) int
	inflight map[*backend.Backend]int64
	ties     []*backend.Backend
}

func newLeastRequests(backends []*backend.Backend, opts Options) Picker {
	l := &leastRequests{rand: opts.Rand, inflight: make(map[*backend.Backend]int64, len(backends))}
	for _, b := range backends {
		l.inflight[b] = 0
	}
	return l
}

func (l *leastRequests) Pick(all []*backend.Backend, eligible func(*backend.Backend) bool) *backend.Backend {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ties = l.ties[:0]
	var least int64
	for _, b := range all {
		if !eligible(b) {
			continue
		}
		n := l.inflight[b]
		switch {
		case len(l.ties) == 0 || n < least:
			least = n
			l.ties = append(l.ties[:0], b)
		case n == least:
			l.ties = append(l.ties, b)
		}
	}
	if len(l.ties) == 0 {
		return nil
	}
	b := l.ties[l.rand(len(l.ties))]
	l.inflight[b]++
	return b
}

func (l *leastRequests) Done(b *backend.Backend, _ time.Duration, _ bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inflight[b] > 0 {
		l.inflight[b]--
	}
}

func (l *leastRequests) InFlight(b *backend.Backend) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inflight[b]
}

func (l *leastRequests) LatencyEstimate(*backend.Backend) (time.Duration, bool) { return 0, false }
