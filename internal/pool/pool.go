// Package pool selects backends round-robin and decides when passive
// failures may take a backend out of rotation.
package pool

import (
	"sync"
	"sync/atomic"

	"github.com/AneeshVRao/Nexus/internal/backend"
)

// Options tune passive ejection. Zero values use the defaults.
type Options struct {
	// FailureThreshold is how many consecutive failed requests eject a
	// backend. Default 3.
	FailureThreshold int
	// MaxEjectionPercent caps how much of the pool passive failures may
	// eject (1-100). Default 50. The last alive backend is never ejected
	// passively, whatever this value is.
	MaxEjectionPercent int
}

const (
	defaultFailureThreshold   = 3
	defaultMaxEjectionPercent = 50
)

// ServerPool is a fixed set of backends.
type ServerPool struct {
	backends []*backend.Backend
	opts     Options
	next     atomic.Uint64
	ejectMu  sync.Mutex // serialises ejection decisions so the cap holds
}

// New returns a pool over backends. The slice is copied.
func New(backends []*backend.Backend, opts Options) *ServerPool {
	if opts.FailureThreshold <= 0 {
		opts.FailureThreshold = defaultFailureThreshold
	}
	if opts.MaxEjectionPercent <= 0 || opts.MaxEjectionPercent > 100 {
		opts.MaxEjectionPercent = defaultMaxEjectionPercent
	}
	return &ServerPool{backends: append([]*backend.Backend(nil), backends...), opts: opts}
}

// Backends returns a copy of the backend list.
func (s *ServerPool) Backends() []*backend.Backend {
	return append([]*backend.Backend(nil), s.backends...)
}

// Size returns the number of backends.
func (s *ServerPool) Size() int { return len(s.backends) }

// NextPeer returns the next alive backend in round-robin order, skipping
// any backend in exclude. It returns nil if none is eligible.
func (s *ServerPool) NextPeer(exclude map[*backend.Backend]bool) *backend.Backend {
	n := uint64(len(s.backends))
	if n == 0 {
		return nil
	}
	start := (s.next.Add(1) - 1) % n
	for i := uint64(0); i < n; i++ {
		b := s.backends[(start+i)%n]
		if b.IsAlive() && !exclude[b] {
			return b
		}
	}
	return nil
}

// ReportSuccess records a successful request to b.
func (s *ServerPool) ReportSuccess(b *backend.Backend) { b.RecordSuccess() }

// ReportFailure records a failed request to b and ejects it once its
// consecutive failures reach the threshold, unless that would exceed the
// ejection cap or remove the last alive backend. It reports whether b was
// ejected by this call.
func (s *ServerPool) ReportFailure(b *backend.Backend) bool {
	if b.RecordFailure() < s.opts.FailureThreshold {
		return false
	}
	s.ejectMu.Lock()
	defer s.ejectMu.Unlock()
	if !b.IsAlive() {
		return false
	}
	alive, total := s.Status()
	maxEjected := min(total*s.opts.MaxEjectionPercent/100, total-1)
	if total-(alive-1) > maxEjected {
		return false
	}
	return b.Eject()
}

// Status returns how many backends are alive and the pool size.
func (s *ServerPool) Status() (alive, total int) {
	for _, b := range s.backends {
		if b.IsAlive() {
			alive++
		}
	}
	return alive, len(s.backends)
}
