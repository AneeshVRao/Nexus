// Package chaos is a deliberately unreliable HTTP backend for experiments:
// it can add latency and jitter, fail a share of requests with 500, and
// hang a share of requests until the client gives up. Its settings can be
// read and changed while it runs at /_chaos.
package chaos

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"
)

// Settings describe how a backend misbehaves. The zero value is a healthy,
// instant backend.
type Settings struct {
	// Latency is added to every request that is not hung.
	Latency time.Duration
	// Jitter adds a uniformly random extra delay in [0, Jitter).
	Jitter time.Duration
	// ErrorRate is the share of requests (0-1) answered with 500.
	ErrorRate float64
	// HangRate is the share of requests (0-1) that never get an answer;
	// they end only when the client goes away.
	HangRate float64
}

// Validate checks that durations are not negative and rates are in [0, 1].
func (s Settings) Validate() error {
	var errs []error
	if s.Latency < 0 || s.Jitter < 0 {
		errs = append(errs, errors.New("latency and jitter must not be negative"))
	}
	if s.ErrorRate < 0 || s.ErrorRate > 1 || s.HangRate < 0 || s.HangRate > 1 {
		errs = append(errs, errors.New("error_rate and hang_rate must be between 0 and 1"))
	}
	return errors.Join(errs...)
}

// wire is the JSON form, with durations as strings such as "100ms".
type wire struct {
	Latency   string  `json:"latency"`
	Jitter    string  `json:"jitter"`
	ErrorRate float64 `json:"error_rate"`
	HangRate  float64 `json:"hang_rate"`
}

// MarshalJSON writes durations as Go duration strings.
func (s Settings) MarshalJSON() ([]byte, error) {
	return json.Marshal(wire{s.Latency.String(), s.Jitter.String(), s.ErrorRate, s.HangRate})
}

// UnmarshalJSON reads durations as Go duration strings; missing fields are
// zero.
func (s *Settings) UnmarshalJSON(b []byte) error {
	var w wire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	var out Settings
	for _, f := range []struct {
		in  string
		out *time.Duration
	}{{w.Latency, &out.Latency}, {w.Jitter, &out.Jitter}} {
		if f.in == "" {
			continue
		}
		d, err := time.ParseDuration(f.in)
		if err != nil {
			return err
		}
		*f.out = d
	}
	out.ErrorRate, out.HangRate = w.ErrorRate, w.HangRate
	*s = out
	return nil
}

// Handler is a chaos backend. It is safe for concurrent use.
type Handler struct {
	name string

	mu       sync.Mutex
	settings Settings
	rng      *rand.Rand
}

// New returns a backend that answers with name. seed makes the random
// choices repeatable.
func New(name string, s Settings, seed uint64) *Handler {
	return &Handler{name: name, settings: s, rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
}

// Settings returns the current settings.
func (h *Handler) Settings() Settings {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.settings
}

// Set replaces the settings. It returns an error, and changes nothing, if
// s is invalid.
func (h *Handler) Set(s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	h.mu.Lock()
	h.settings = s
	h.mu.Unlock()
	return nil
}

// roll decides one request's fate under the lock.
func (h *Handler) roll() (hang bool, delay time.Duration, fail bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.settings
	hang = h.rng.Float64() < s.HangRate
	delay = s.Latency
	if s.Jitter > 0 {
		delay += time.Duration(h.rng.Int64N(int64(s.Jitter)))
	}
	fail = h.rng.Float64() < s.ErrorRate
	return hang, delay, fail
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/_chaos" {
		h.serveSettings(w, r)
		return
	}
	_, _ = io.Copy(io.Discard, r.Body)
	hang, delay, fail := h.roll()
	if hang {
		<-r.Context().Done()
		return
	}
	if delay > 0 {
		t := time.NewTimer(delay)
		select {
		case <-t.C:
		case <-r.Context().Done():
			t.Stop()
			return
		}
	}
	if fail {
		http.Error(w, h.name+": injected error", http.StatusInternalServerError)
		return
	}
	_, _ = io.WriteString(w, h.name)
}

func (h *Handler) serveSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		var s Settings
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&s); err != nil {
			http.Error(w, fmt.Sprintf("bad settings: %v", err), http.StatusBadRequest)
			return
		}
		if err := h.Set(s); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "use GET or PUT", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h.Settings())
}
