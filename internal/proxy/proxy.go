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
}

// Observer receives events for metrics. Implementations must be safe for
// concurrent use.
type Observer interface {
	ObserveRequest(status int, d time.Duration)
	ObserveRetry()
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
	return &Balancer{pool: p, opts: opts, log: opts.Logger}
}

func (lb *Balancer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &responseRecorder{ResponseWriter: w}
	ctx := r.Context()
	if lb.opts.RequestTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, lb.opts.RequestTimeout)
		defer cancel()
	}
	retryable := isRetryable(r)
	tried := make(map[*backend.Backend]bool, lb.opts.MaxAttempts)
	w.Header().Set("X-Forwarded-By", "Nexus")

	var (
		lastErr  error
		lastPeer *backend.Backend
		attempts int
	)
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
		peer.Proxy.ServeHTTP(rec, r.WithContext(backend.WithAttempt(ctx, &a)))

		if a.Err == nil {
			if isGatewayStatus(a.Status) {
				lb.reportFailure(peer, errors.New(http.StatusText(a.Status)))
			} else {
				lb.pool.ReportSuccess(peer)
			}
			lb.finish(r, rec.status, peer, attempts, start)
			return
		}
		if r.Context().Err() != nil {
			// The client went away. That says nothing about the backend.
			lb.finish(r, statusClientClosed, peer, attempts, start)
			return
		}
		lastErr = a.Err
		lb.reportFailure(peer, a.Err)
		retry := !rec.started && retryable && ctx.Err() == nil && attempts < lb.opts.MaxAttempts
		lb.log.Warn("upstream attempt failed", "method", r.Method, "path", r.URL.Path, "backend", peer.URL.String(), "attempt", attempts, "retrying", retry, "err", a.Err)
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
