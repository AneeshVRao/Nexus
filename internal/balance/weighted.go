package balance

import (
	"sync"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
)

// weightedRoundRobin is NGINX's smooth weighted round-robin: a backend with
// weight 5 among weights 5,1,1 is picked 5 times in 7, spread out
// (a a b a c a a) rather than in a burst.
type weightedRoundRobin struct {
	mu      sync.Mutex
	current map[*backend.Backend]int
}

func newWeightedRoundRobin(backends []*backend.Backend, _ Options) Picker {
	w := &weightedRoundRobin{current: make(map[*backend.Backend]int, len(backends))}
	for _, b := range backends {
		w.current[b] = 0
	}
	return w
}

func (w *weightedRoundRobin) Pick(all []*backend.Backend, eligible func(*backend.Backend) bool) *backend.Backend {
	w.mu.Lock()
	defer w.mu.Unlock()
	var best *backend.Backend
	total := 0
	for _, b := range all {
		if !eligible(b) {
			continue
		}
		weight := max(b.Weight, 1)
		total += weight
		w.current[b] += weight
		if best == nil || w.current[b] > w.current[best] {
			best = b
		}
	}
	if best != nil {
		w.current[best] -= total
	}
	return best
}

func (w *weightedRoundRobin) Done(*backend.Backend, time.Duration, bool) {}
