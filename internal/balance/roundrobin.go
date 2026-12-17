package balance

import (
	"sync/atomic"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
)

// roundRobin takes backends in turn, skipping ineligible ones.
type roundRobin struct{ next atomic.Uint64 }

func (r *roundRobin) Pick(all []*backend.Backend, eligible func(*backend.Backend) bool) *backend.Backend {
	n := uint64(len(all))
	if n == 0 {
		return nil
	}
	start := (r.next.Add(1) - 1) % n
	for i := uint64(0); i < n; i++ {
		if b := all[(start+i)%n]; eligible(b) {
			return b
		}
	}
	return nil
}

func (r *roundRobin) Done(*backend.Backend, time.Duration, bool) {}
