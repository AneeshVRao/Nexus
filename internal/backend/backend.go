// Package backend models one upstream server: its address, the reverse proxy
// that forwards to it, and its health state.
//
// Health state is private. It changes only through RecordFailure,
// RecordSuccess, Eject and RecordProbe, so passive (traffic) and active
// (probe) signals follow one set of rules instead of overwriting a shared flag.
package backend

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"time"
)

// Backend is a single upstream server.
type Backend struct {
	// URL is the validated upstream address.
	URL *url.URL
	// Proxy forwards requests to URL. When the request context carries an
	// *Attempt (see WithAttempt), transport errors are recorded there and
	// no response is written, so the caller can retry on another backend.
	Proxy *httputil.ReverseProxy
	// Weight is the backend's share for weighted algorithms (at least 1).
	// Set it before the backend serves traffic; it is not changed after.
	Weight int

	mu              sync.RWMutex
	alive           bool
	failureStreak   int // consecutive passive failures (real traffic)
	probeFailStreak int // consecutive failed active probes while alive
	probeRiseStreak int // consecutive good active probes while down
}

// New validates rawURL and returns a live backend that forwards through
// transport. rawURL must be an absolute http or https URL with a host.
func New(rawURL string, transport http.RoundTripper) (*Backend, error) {
	u, err := ParseURL(rawURL)
	if err != nil {
		return nil, err
	}
	b := &Backend{URL: u, Weight: 1, alive: true}
	b.Proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(u)
			// Keep the client's Host header, as NewSingleHostReverseProxy did.
			pr.Out.Host = pr.In.Host
			// Inbound Forwarded/X-Forwarded-* headers were already removed by
			// ReverseProxy; set fresh ones from the real connection.
			pr.SetXForwarded()
		},
		Transport:      upstreamTransport{transport},
		ErrorHandler:   errorHandler,
		ModifyResponse: modifyResponse,
	}
	return b, nil
}

// ParseURL checks that rawURL is an absolute http(s) URL with a host.
// url.Parse alone accepts strings such as "localhost:8081" that would proxy
// nowhere sensible.
func ParseURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("backend %q: %w", rawURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("backend %q: scheme must be http or https", rawURL)
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("backend %q: missing host", rawURL)
	}
	return u, nil
}

// IsAlive reports whether the backend is in rotation.
func (b *Backend) IsAlive() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.alive
}

// RecordFailure adds one passive failure and returns the current streak of
// consecutive failures. It never changes liveness by itself; the pool decides
// whether to Eject, so it can enforce ejection limits.
func (b *Backend) RecordFailure() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failureStreak++
	return b.failureStreak
}

// RecordSuccess clears the passive failure streak.
func (b *Backend) RecordSuccess() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failureStreak = 0
}

// Eject takes the backend out of rotation. It reports whether the backend
// was alive. An ejected backend returns only through RecordProbe.
func (b *Backend) Eject() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	was := b.alive
	b.alive = false
	b.failureStreak = 0
	b.probeFailStreak = 0
	b.probeRiseStreak = 0
	return was
}

// RecordProbe applies one active health-check result with hysteresis: an
// alive backend goes down after fall consecutive failed probes, and a down
// backend comes back after rise consecutive good probes. It returns the new
// liveness and whether it changed.
func (b *Backend) RecordProbe(ok bool, fall, rise int) (alive, changed bool) {
	fall, rise = max(fall, 1), max(rise, 1)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.alive {
		if ok {
			b.probeFailStreak = 0
			return true, false
		}
		b.probeFailStreak++
		if b.probeFailStreak >= fall {
			b.alive = false
			b.probeFailStreak, b.probeRiseStreak, b.failureStreak = 0, 0, 0
			return false, true
		}
		return true, false
	}
	if !ok {
		b.probeRiseStreak = 0
		return false, false
	}
	b.probeRiseStreak++
	if b.probeRiseStreak >= rise {
		b.alive = true
		b.probeFailStreak, b.probeRiseStreak, b.failureStreak = 0, 0, 0
		return true, true
	}
	return false, false
}

// Attempt holds the outcome of one proxied attempt.
type Attempt struct {
	// Err is the error from reaching the backend, if any. When set, the
	// proxy wrote nothing to the client.
	Err error
	// Upstream is true when Err came from the round trip to the backend
	// (dial, TLS, write, or waiting for headers). Errors ReverseProxy raises
	// before contacting the backend, such as a malformed Upgrade header, leave
	// it false: they say nothing about the backend's health.
	Upstream bool
	// Status is the upstream response status, if a response arrived.
	Status int
	// Headers is when the response headers arrived. Time to headers is the
	// backend's latency; the body's time depends on its size and the client.
	Headers time.Time
	// OnResponse, if set, is called as soon as the response headers arrive,
	// before any body is copied or a connection is upgraded.
	OnResponse func(status int)
}

// SetTransport replaces the transport used to reach the backend, keeping
// the bookkeeping that tells backend errors apart from request errors.
func (b *Backend) SetTransport(rt http.RoundTripper) {
	b.Proxy.Transport = upstreamTransport{rt}
}

// upstreamTransport marks the attempt when the round trip itself fails.
type upstreamTransport struct{ rt http.RoundTripper }

func (t upstreamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.rt.RoundTrip(req)
	if err != nil {
		if a := attemptFrom(req.Context()); a != nil {
			a.Upstream = true
		}
	}
	return resp, err
}

type attemptKey struct{}

// WithAttempt returns a context that makes Backend.Proxy record its outcome
// in a instead of writing an error response itself.
func WithAttempt(ctx context.Context, a *Attempt) context.Context {
	return context.WithValue(ctx, attemptKey{}, a)
}

func attemptFrom(ctx context.Context) *Attempt {
	a, _ := ctx.Value(attemptKey{}).(*Attempt)
	return a
}

func errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	if a := attemptFrom(r.Context()); a != nil {
		a.Err = err
		return
	}
	w.WriteHeader(http.StatusBadGateway)
}

func modifyResponse(resp *http.Response) error {
	if a := attemptFrom(resp.Request.Context()); a != nil {
		a.Status = resp.StatusCode
		a.Headers = time.Now()
		if a.OnResponse != nil {
			a.OnResponse(resp.StatusCode)
		}
	}
	return nil
}
