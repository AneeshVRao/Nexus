package balance

import (
	"math"
	"sync"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
)

// failurePenalty is added to the latency of a failed attempt, so a backend
// that fails fast does not look like the fastest backend in the pool.
const failurePenalty = time.Second

// p2cEWMA is "power of two choices" over a peak-sensitive moving average of
// latency, as in Finagle and Linkerd. Each pick samples two eligible
// backends at random and takes the one with the lower cost, where
//
//	cost = latency estimate × (requests in flight + 1)
//
// The estimate jumps straight up to a slower sample (peak) and decays toward
// faster ones. It also decays toward zero while a backend gets no traffic,
// so a backend that was slow is tried again once it has had time to recover.
type p2cEWMA struct {
	mu       sync.Mutex
	now      func() time.Time
	rand     func(int) int
	decay    float64 // seconds
	state    map[*backend.Backend]*ewmaState
	eligible []*backend.Backend
}

type ewmaState struct {
	ewma     float64 // seconds; meaningful only when sampled
	stamp    time.Time
	sampled  bool
	inflight int64
}

func newP2CEWMA(backends []*backend.Backend, opts Options) Picker {
	p := &p2cEWMA{
		now:   opts.Now,
		rand:  opts.Rand,
		decay: opts.Decay.Seconds(),
		state: make(map[*backend.Backend]*ewmaState, len(backends)),
	}
	for _, b := range backends {
		p.state[b] = &ewmaState{}
	}
	return p
}

func (p *p2cEWMA) get(b *backend.Backend) *ewmaState {
	s := p.state[b]
	if s == nil {
		s = &ewmaState{}
		p.state[b] = s
	}
	return s
}

// estimate is the decayed latency in seconds, read without storing.
func (p *p2cEWMA) estimate(s *ewmaState, now time.Time) float64 {
	elapsed := now.Sub(s.stamp).Seconds()
	if elapsed <= 0 {
		return s.ewma
	}
	return s.ewma * math.Exp(-elapsed/p.decay)
}

func (p *p2cEWMA) Pick(all []*backend.Backend, eligible func(*backend.Backend) bool) *backend.Backend {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.eligible = p.eligible[:0]
	for _, b := range all {
		if eligible(b) {
			p.eligible = append(p.eligible, b)
		}
	}
	var chosen *backend.Backend
	switch n := len(p.eligible); n {
	case 0:
		return nil
	case 1:
		chosen = p.eligible[0]
	default:
		i := p.rand(n)
		j := p.rand(n - 1)
		if j >= i {
			j++
		}
		a, b := p.eligible[i], p.eligible[j]
		chosen = a
		if p.cost(b) < p.cost(a) {
			chosen = b
		}
	}
	p.get(chosen).inflight++
	return chosen
}

// cost scores b among the current eligible set. A backend with no samples
// is priced at the mean estimate of those that have one, so it is neither
// flooded nor starved; with no samples anywhere, cost is load alone.
func (p *p2cEWMA) cost(b *backend.Backend) float64 {
	now := p.now()
	s := p.get(b)
	lat := 0.0
	if s.sampled {
		lat = p.estimate(s, now)
	} else {
		sum, n := 0.0, 0
		for _, e := range p.eligible {
			if es := p.get(e); es.sampled {
				sum += p.estimate(es, now)
				n++
			}
		}
		if n > 0 {
			lat = sum / float64(n)
		}
	}
	if lat == 0 {
		lat = 1e-9 // keep load in play when latency is unknown or tiny
	}
	return lat * float64(s.inflight+1)
}

func (p *p2cEWMA) Done(b *backend.Backend, d time.Duration, failed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.get(b)
	if s.inflight > 0 {
		s.inflight--
	}
	if d < 0 && !failed {
		return // no sample
	}
	sample := max(d, 0)
	if failed {
		sample += failurePenalty
	}
	now := p.now()
	x := sample.Seconds()
	switch {
	case !s.sampled, x > s.ewma:
		s.ewma = x // peak: react to slowness at once
	default:
		w := math.Exp(-max(now.Sub(s.stamp).Seconds(), 0) / p.decay)
		s.ewma = s.ewma*w + x*(1-w)
	}
	s.stamp = now
	s.sampled = true
}

func (p *p2cEWMA) InFlight(b *backend.Backend) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.get(b).inflight
}

func (p *p2cEWMA) LatencyEstimate(b *backend.Backend) (time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.get(b)
	if !s.sampled {
		return 0, false
	}
	return time.Duration(p.estimate(s, p.now()) * float64(time.Second)), true
}
