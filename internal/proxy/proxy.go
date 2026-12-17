// Package proxy is the load-balancing HTTP handler: it picks a backend,
// forwards the request, retries safe requests on another backend when the
// first one cannot be reached, and feeds outcomes back into passive health.
package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
	"github.com/AneeshVRao/Nexus/internal/pool"
)

// Options configure a Balancer. Zero values use the defaults.
type Options struct {
	// MaxAttempts is how many different backends one request may try.
	// Only idempotent requests without a body are retried. Default 3.
	MaxAttempts int
	// RequestTimeout bounds the whole proxied request, retries included.
	// Zero disables it.
	RequestTimeout time.Duration
	// ExposeBackendHeader adds X-Backend-Server with the chosen backend's
	// URL to responses. Off by default because it leaks internal addresses.
	ExposeBackendHeader bool
	// AccessLog logs one structured line per request.
	AccessLog bool
	// Logger receives access and health logs. Default slog.Default().
	Logger *slog.Logger
	// Observer, if set, is told about requests, retries and ejections.
	Observer Observer
	// RetryBudget, if set, caps retries to a share of recent traffic.
	// Nil allows every retry max-attempts permits.
	RetryBudget *RetryBudget
}

// Observer receives events for metrics. Implementations must be safe for
// concurrent use.
type Observer interface {
	ObserveRequest(status int, d time.Duration)
	ObserveRetry()
	ObserveRetryRefused()
	ObserveEjection(b *backend.Backend)
}

// Balancer is an http.Handler that load-balances across a pool.
type Balancer struct {
	pool *pool.ServerPool
	opts Options
	log  *slog.Logger
}

// New returns a Balancer over p.
func New(p *pool.ServerPool, opts Options) *Balancer {
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = 3
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	// ReverseProxy logs some failures itself (for example a body copy that
	// breaks mid-response). Send those through the same structured logger.
	errLog := slog.NewLogLogger(opts.Logger.Handler(), slog.LevelWarn)
	for _, b := range p.Backends() {
		if b.Proxy.ErrorLog == nil {
			b.Proxy.ErrorLog = errLog
		}
	}
	return &Balancer{pool: p, opts: opts, log: opts.Logger}
}

func (lb *Balancer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &responseRecorder{ResponseWriter: w}
	w.Header().Set("X-Forwarded-By", "Nexus")

	// Requests that can never be proxied are answered here, so they cannot
	// be mistaken for backend failures.
	if r.Method == http.MethodConnect {
		w.Header().Set("Allow", "GET, HEAD, OPTIONS, POST, PUT, PATCH, DELETE")
		http.Error(rec, "CONNECT is not supported", http.StatusMethodNotAllowed)
		lb.finish(r, rec.status, nil, 0, start)
		return
	}
	upgrade := isUpgrade(r) && r.Header.Get("Upgrade") != ""
	if upgrade && !validUpgrade(r.Header.Get("Upgrade")) {
		http.Error(rec, "invalid Upgrade header", http.StatusBadRequest)
		lb.finish(r, rec.status, nil, 0, start)
		return
	}

	ctx := r.Context()
	// An upgraded connection (such as a WebSocket) lives as long as both
	// ends keep it open, so the per-request deadline does not apply to it.
	// The handshake is still bounded by the upstream header timeout.
	if lb.opts.RequestTimeout > 0 && !upgrade {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, lb.opts.RequestTimeout)
		defer cancel()
	}
	retryable := isRetryable(r)
	if lb.opts.RetryBudget != nil {
		lb.opts.RetryBudget.request()
	}
	tried := make(map[*backend.Backend]bool, lb.opts.MaxAttempts)

	var (
		lastErr  error
		lastPeer *backend.Backend
		attempts int
		inFlight *backend.Backend // picked, Done not yet reported
	)
	// ReverseProxy panics with http.ErrAbortHandler when a response breaks
	// after it has started. Log and count it, then let net/http handle it.
	defer func() {
		if v := recover(); v != nil {
			if inFlight != nil {
				lb.pool.Done(inFlight, noSample, v == http.ErrAbortHandler && r.Context().Err() == nil)
			}
			if v == http.ErrAbortHandler && lastPeer != nil {
				if r.Context().Err() == nil {
					lb.reportFailure(lastPeer, errors.New("response aborted mid-body"))
				}
				lb.log.Warn("response aborted mid-body", "method", r.Method, "path", r.URL.Path, "backend", lastPeer.URL.String())
				lb.finish(r, rec.status, lastPeer, attempts, start)
			}
			panic(v)
		}
	}()

	for attempts < lb.opts.MaxAttempts {
		peer := lb.pool.NextPeer(tried)
		if peer == nil {
			break
		}
		tried[peer] = true
		attempts++
		lastPeer = peer
		if lb.opts.ExposeBackendHeader {
			w.Header().Set("X-Backend-Server", peer.URL.String())
		}

		var a backend.Attempt
		attemptStart := time.Now()
		inFlight = peer
		// An upgraded connection can stay open for hours. It is not load in
		// the sense the picker means, so release it when the 101 arrives.
		a.OnResponse = func(status int) {
			if status == http.StatusSwitchingProtocols {
				lb.pool.Done(peer, noSample, false)
				inFlight = nil
			}
		}
		peer.Proxy.ServeHTTP(rec, r.WithContext(backend.WithAttempt(ctx, &a)))
		released := inFlight == nil
		inFlight = nil
		elapsed := time.Since(attemptStart)
		if !a.Headers.IsZero() {
			elapsed = a.Headers.Sub(attemptStart) // time to headers, not body
		}

		if a.Err == nil {
			failed := isGatewayStatus(a.Status)
			if failed {
				lb.reportFailure(peer, errors.New(http.StatusText(a.Status)))
			} else {
				lb.pool.ReportSuccess(peer)
			}
			if !released {
				lb.pool.Done(peer, elapsed, failed)
			}
			status := rec.status
			if status == 0 && a.Status == http.StatusSwitchingProtocols {
				status = a.Status
			}
			lb.finish(r, status, peer, attempts, start)
			return
		}
		if r.Context().Err() != nil {
			// The client went away. That says nothing about the backend.
			if !released {
				lb.pool.Done(peer, noSample, false)
			}
			lb.finish(r, statusClientClosed, peer, attempts, start)
			return
		}
		lastErr = a.Err
		if !a.Upstream {
			if !released {
				lb.pool.Done(peer, noSample, false)
			}
			// The request failed before reaching the backend, so the
			// backend is not to blame and another one would fail the same way.
			lb.log.Warn("request failed before reaching a backend", "method", r.Method, "path", r.URL.Path, "err", a.Err)
			break
		}
		lb.reportFailure(peer, a.Err)
		if !released {
			lb.pool.Done(peer, elapsed, true)
		}
		retry := !rec.started && retryable && ctx.Err() == nil && attempts < lb.opts.MaxAttempts
		refused := retry && lb.opts.RetryBudget != nil && !lb.opts.RetryBudget.tryRetry()
		if refused {
			retry = false
			if lb.opts.Observer != nil {
				lb.opts.Observer.ObserveRetryRefused()
			}
		}
		lb.log.Warn("upstream attempt failed", "method", r.Method, "path", r.URL.Path, "backend", peer.URL.String(), "attempt", attempts, "retrying", retry, "retry_budget_spent", refused, "err", a.Err)
		if !retry {
			break
		}
		if lb.opts.Observer != nil {
			lb.opts.Observer.ObserveRetry()
		}
	}

	if !rec.started {
		code := http.StatusServiceUnavailable
		switch {
		case lastErr == nil:
		case isTimeout(lastErr):
			code = http.StatusGatewayTimeout
		default:
			code = http.StatusBadGateway
		}
		w.Header().Del("X-Backend-Server")
		http.Error(rec, http.StatusText(code), code)
	}
	lb.finish(r, rec.status, lastPeer, attempts, start)
}

// noSample tells the picker an attempt ended without a usable latency.
const noSample = time.Duration(-1)

// statusClientClosed is logged (never sent) when the client disconnects,
// following the nginx convention.
const statusClientClosed = 499

func (lb *Balancer) reportFailure(b *backend.Backend, cause error) {
	if lb.pool.ReportFailure(b) {
		lb.log.Warn("backend ejected", "backend", b.URL.String(), "cause", cause)
		if lb.opts.Observer != nil {
			lb.opts.Observer.ObserveEjection(b)
		}
	}
}

func (lb *Balancer) finish(r *http.Request, status int, b *backend.Backend, attempts int, start time.Time) {
	d := time.Since(start)
	if lb.opts.Observer != nil {
		lb.opts.Observer.ObserveRequest(status, d)
	}
	if lb.opts.AccessLog {
		lb.log.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"backend", urlOf(b),
			"attempts", attempts,
			"duration", d,
			"remote", r.RemoteAddr,
		)
	}
}

func urlOf(b *backend.Backend) string {
	if b == nil {
		return ""
	}
	return b.URL.String()
}

// isRetryable reports whether r can safely be sent again to another
// backend: an idempotent method with no request body to replay.
func isRetryable(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		return false
	}
	return r.Body == nil || r.Body == http.NoBody
}

// isUpgrade reports whether r asks to switch protocols, such as to a
// WebSocket. The Connection header is a comma-separated token list.
func isUpgrade(r *http.Request) bool {
	for _, v := range r.Header.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
				return true
			}
		}
	}
	return false
}

// validUpgrade mirrors ReverseProxy's own check: a printable ASCII
// protocol name.
func validUpgrade(proto string) bool {
	for i := 0; i < len(proto); i++ {
		if proto[i] < 0x20 || proto[i] > 0x7e {
			return false
		}
	}
	return true
}

// isGatewayStatus reports upstream statuses that suggest the backend (or
// something in front of it) is unhealthy rather than the request being bad.
func isGatewayStatus(code int) bool {
	return code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// responseRecorder notes whether anything reached the client, so a failed
// attempt is retried only when nothing was sent. Unwrap keeps flushing and
// hijacking (used by ReverseProxy via http.ResponseController) working.
type responseRecorder struct {
	http.ResponseWriter
	status  int
	started bool
}

func (r *responseRecorder) WriteHeader(code int) {
	if code >= 200 && r.status == 0 {
		r.status = code
	}
	r.started = true
	r.ResponseWriter.WriteHeader(code)
}

func (r *responseRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	r.started = true
	return r.ResponseWriter.Write(p)
}

func (r *responseRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
