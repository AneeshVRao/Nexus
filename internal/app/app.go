// Package app wires configuration, the backend pool, health checking and
// the HTTP servers together, and owns startup and graceful shutdown.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
	"github.com/AneeshVRao/Nexus/internal/balance"
	"github.com/AneeshVRao/Nexus/internal/config"
	"github.com/AneeshVRao/Nexus/internal/health"
	"github.com/AneeshVRao/Nexus/internal/metrics"
	"github.com/AneeshVRao/Nexus/internal/pool"
	"github.com/AneeshVRao/Nexus/internal/proxy"
)

// App is one configured Nexus instance.
type App struct {
	cfg       *config.Config
	log       *slog.Logger
	pool      *pool.ServerPool
	checker   *health.Checker
	metrics   *metrics.Metrics
	server    *http.Server
	admin     *http.Server
	transport *http.Transport
}

// New builds an App from cfg. Nothing listens until Run.
func New(cfg *config.Config, log *slog.Logger) (*App, error) {
	tr := backend.NewTransport(backend.TransportOptions{
		DialTimeout:           cfg.UpstreamDialTimeout,
		ResponseHeaderTimeout: cfg.UpstreamResponseHeaderTimeout,
		MaxIdleConnsPerHost:   cfg.MaxIdleConnsPerHost,
	})
	var bs []*backend.Backend
	for _, spec := range cfg.Backends {
		b, err := backend.New(spec.URL, tr)
		if err != nil {
			return nil, err
		}
		b.Weight = spec.Weight
		bs = append(bs, b)
	}
	picker, err := balance.New(cfg.LBAlgorithm, bs, balance.Options{})
	if err != nil {
		return nil, err
	}
	p := pool.New(bs, pool.Options{FailureThreshold: cfg.FailureThreshold, MaxEjectionPercent: cfg.MaxEjectionPercent, Picker: picker})
	a := &App{cfg: cfg, log: log, pool: p, transport: tr, metrics: metrics.New(p)}
	a.checker = health.New(p, health.Options{
		Interval: cfg.HealthInterval,
		Timeout:  cfg.HealthTimeout,
		Path:     cfg.HealthPath,
		Fall:     cfg.HealthFall,
		Rise:     cfg.HealthRise,
		Logger:   log,
	})
	lb := proxy.New(p, proxy.Options{
		MaxAttempts:         cfg.MaxAttempts,
		RequestTimeout:      cfg.RequestTimeout,
		ExposeBackendHeader: cfg.ExposeBackendHeader,
		AccessLog:           cfg.AccessLog,
		Logger:              log,
		Observer:            a.metrics,
		RetryBudget:         proxy.NewRetryBudget(cfg.RetryBudgetPercent, cfg.RetryBudgetMinPerSecond),
	})
	errLog := slog.NewLogLogger(log.Handler(), slog.LevelWarn)
	a.admin = &http.Server{
		Handler:           metrics.AdminHandler(p, a.metrics),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          errLog,
	}
	a.server = &http.Server{
		Handler:           lb,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
		ErrorLog:          errLog,
	}
	return a, nil
}

// Run serves client traffic on ln until ctx is cancelled, then drains
// connections for up to ShutdownTimeout. Health checks keep running during
// the drain and stop afterwards. adminLn is optional.
func (a *App) Run(ctx context.Context, ln net.Listener, adminLn net.Listener) error {
	for _, b := range a.pool.Backends() {
		a.log.Info("backend added", "backend", b.URL.String())
	}
	a.checker.Start()

	errc := make(chan error, 2)
	go func() { errc <- serve(a.server, ln) }()
	if adminLn != nil {
		go func() { errc <- serve(a.admin, adminLn) }()
		a.log.Info("admin endpoints ready", "addr", adminLn.Addr().String(), "paths", "/healthz /metrics")
	}
	a.log.Info("nexus ready", "addr", ln.Addr().String(), "backends", a.pool.Size())

	var serveErr error
	select {
	case <-ctx.Done():
		a.log.Info("shutdown signal received, draining connections", "timeout", a.cfg.ShutdownTimeout)
	case serveErr = <-errc:
	}

	a.metrics.StartDraining()
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.cfg.ShutdownTimeout)
	defer cancel()
	shutdownErr := a.server.Shutdown(shutdownCtx)
	a.checker.Stop()
	if adminLn != nil {
		// Admin goes last so /healthz (now "draining") and /metrics stay up
		// while client connections drain. It gets its own short timeout in
		// case the main drain used all of the shutdown budget.
		adminCtx, adminCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		shutdownErr = errors.Join(shutdownErr, a.admin.Shutdown(adminCtx))
		adminCancel()
	}
	a.transport.CloseIdleConnections()
	if shutdownErr != nil {
		shutdownErr = fmt.Errorf("shutdown: %w", shutdownErr)
	}
	a.log.Info("nexus stopped")
	return errors.Join(serveErr, shutdownErr)
}

func serve(s *http.Server, ln net.Listener) error {
	if err := s.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// NewLogger builds the process logger from cfg.
func NewLogger(cfg *config.Config, w io.Writer) *slog.Logger {
	var level slog.Level
	_ = level.UnmarshalText([]byte(cfg.LogLevel))
	opts := &slog.HandlerOptions{Level: level}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}
