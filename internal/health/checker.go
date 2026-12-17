// Package health runs active HTTP health checks against every backend.
package health

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
	"github.com/AneeshVRao/Nexus/internal/pool"
)

// Options configure a Checker. Zero values use the defaults.
type Options struct {
	// Interval between check rounds. Default 10s.
	Interval time.Duration
	// Timeout for one probe, connection to response headers. Default 2s.
	Timeout time.Duration
	// Path is requested on each backend. A 2xx or 3xx answer passes.
	// Default "/".
	Path string
	// Fall is how many consecutive failed probes take an alive backend
	// down. Default 2.
	Fall int
	// Rise is how many consecutive good probes bring a down backend back,
	// including one ejected by passive failures. Default 2.
	Rise int
	// Logger receives state changes. Default slog.Default().
	Logger *slog.Logger
	// OnChange, if set, is called after a backend changes state.
	OnChange func(b *backend.Backend, alive bool)
}

// Checker probes the pool's backends on a timer.
type Checker struct {
	pool   *pool.ServerPool
	opts   Options
	client *http.Client

	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	stopOnce sync.Once
}

// New returns a Checker for p. Call Start to begin probing.
func New(p *pool.ServerPool, opts Options) *Checker {
	if opts.Interval <= 0 {
		opts.Interval = 10 * time.Second
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 2 * time.Second
	}
	if opts.Path == "" {
		opts.Path = "/"
	}
	if opts.Fall <= 0 {
		opts.Fall = 2
	}
	if opts.Rise <= 0 {
		opts.Rise = 2
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Checker{
		pool: p,
		opts: opts,
		client: &http.Client{
			Transport: probeTransport(opts.Timeout),
			// Redirects are not followed: a 3xx means the server is answering.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		ctx:    ctx,
		cancel: cancel,
	}
}

// Start runs a first round before returning, so a backend that is already
// down never receives traffic. In that round one failed probe is enough
// (the state is unknown, not "alive"). Further rounds run every Interval
// until Stop.
func (c *Checker) Start() {
	c.opts.Logger.Info("health checker starting", "interval", c.opts.Interval, "timeout", c.opts.Timeout, "path", c.opts.Path, "fall", c.opts.Fall, "rise", c.opts.Rise)
	c.check(c.ctx, 1)
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		t := time.NewTicker(c.opts.Interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				c.CheckOnce(c.ctx)
			case <-c.ctx.Done():
				return
			}
		}
	}()
}

// Stop cancels in-flight probes and waits for the loop to exit. It is safe
// to call more than once.
func (c *Checker) Stop() {
	c.stopOnce.Do(func() {
		c.cancel()
		c.wg.Wait()
		if t, ok := c.client.Transport.(*http.Transport); ok {
			t.CloseIdleConnections()
		}
		c.opts.Logger.Info("health checker stopped")
	})
}

// CheckOnce probes every backend in parallel and applies the results.
func (c *Checker) CheckOnce(ctx context.Context) { c.check(ctx, c.opts.Fall) }

func (c *Checker) check(ctx context.Context, fall int) {
	var wg sync.WaitGroup
	for _, b := range c.pool.Backends() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok := c.probe(ctx, b)
			if ctx.Err() != nil {
				return // shutting down; a cancelled probe says nothing
			}
			alive, changed := b.RecordProbe(ok, fall, c.opts.Rise)
			if !changed {
				return
			}
			if alive {
				c.opts.Logger.Info("backend recovered", "backend", b.URL.String())
			} else {
				c.opts.Logger.Warn("backend failed health checks", "backend", b.URL.String())
			}
			if c.opts.OnChange != nil {
				c.opts.OnChange(b, alive)
			}
		}()
	}
	wg.Wait()
}

func (c *Checker) probe(ctx context.Context, b *backend.Backend) bool {
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	u := *b.URL
	u.Path = singleJoin(u.Path, c.opts.Path)
	u.RawQuery = ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", "nexus-health-check")
	resp, err := c.client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 400
}

// singleJoin joins a backend base path and the health path with one slash.
func singleJoin(base, p string) string {
	switch {
	case base == "" || base == "/":
		return p
	case base[len(base)-1] == '/' && p != "" && p[0] == '/':
		return base + p[1:]
	case base[len(base)-1] != '/' && (p == "" || p[0] != '/'):
		return base + "/" + p
	}
	return base + p
}

// probeTransport opens a fresh connection for every probe, so a probe tests
// that the backend still accepts connections, not just that an old
// keep-alive connection is open.
func probeTransport(timeout time.Duration) *http.Transport {
	tr := backend.NewTransport(backend.TransportOptions{
		DialTimeout:           timeout,
		ResponseHeaderTimeout: timeout,
	})
	tr.DisableKeepAlives = true
	return tr
}
