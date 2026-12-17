// Package balance holds the algorithms that choose which backend serves a
// request. The pool decides which backends are eligible (alive and not
// already tried); a Picker chooses among them and learns from each outcome.
package balance

import (
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
)

// Picker chooses a backend for each attempt. Implementations must be safe
// for concurrent use.
type Picker interface {
	// Pick returns one backend from all for which eligible is true, or nil
	// when none is.
	Pick(all []*backend.Backend, eligible func(*backend.Backend) bool) *backend.Backend
	// Done reports that an attempt sent to b by Pick has ended. d is how
	// long it took; a negative d means "no latency sample" (the client left,
	// or the connection was upgraded). failed is true for transport errors
	// and 502, 503 and 504 responses.
	Done(b *backend.Backend, d time.Duration, failed bool)
}

// Stats is implemented by pickers that track per-backend load, so metrics
// can expose what the algorithm sees.
type Stats interface {
	// InFlight returns the attempts currently outstanding on b.
	InFlight(b *backend.Backend) int64
	// LatencyEstimate returns the current latency estimate for b, and false
	// before b has any samples.
	LatencyEstimate(b *backend.Backend) (time.Duration, bool)
}

// Options tune the pickers. Zero values use the defaults.
type Options struct {
	// Now is the clock. Default time.Now.
	Now func() time.Time
	// Rand returns a number in [0, n). Default math/rand/v2.IntN.
	Rand func(n int) int
	// Decay is the time constant of the latency average in p2c-ewma.
	// Default 10s.
	Decay time.Duration
}

// DefaultDecay is the default time constant of the p2c-ewma latency average.
const DefaultDecay = 10 * time.Second

var constructors = map[string]func([]*backend.Backend, Options) Picker{
	"round-robin":          func([]*backend.Backend, Options) Picker { return &roundRobin{} },
	"least-requests":       newLeastRequests,
	"p2c-ewma":             newP2CEWMA,
	"weighted-round-robin": newWeightedRoundRobin,
}

// Names lists the algorithm names New accepts, sorted.
func Names() []string {
	var out []string
	for n := range constructors {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// New returns the named picker for backends.
func New(name string, backends []*backend.Backend, opts Options) (Picker, error) {
	c, ok := constructors[name]
	if !ok {
		return nil, fmt.Errorf("unknown balancing algorithm %q (want one of %s)", name, strings.Join(Names(), ", "))
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Rand == nil {
		opts.Rand = rand.IntN
	}
	if opts.Decay <= 0 {
		opts.Decay = DefaultDecay
	}
	return c(backends, opts), nil
}
