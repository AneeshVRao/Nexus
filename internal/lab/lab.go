// Package lab measures Nexus's balancing algorithms against misbehaving
// backends. Each run starts three chaos backends and an in-process Nexus on
// loopback, drives load through it with loadgen, and reports throughput,
// error rate and latency percentiles.
package lab

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/AneeshVRao/Nexus/internal/app"
	"github.com/AneeshVRao/Nexus/internal/chaos"
	"github.com/AneeshVRao/Nexus/internal/config"
	"github.com/AneeshVRao/Nexus/internal/loadgen"
)

// Scenario is a named pool of backends, each with its own misbehaviour.
type Scenario struct {
	Name     string
	Backends []chaos.Settings
}

const fast = 5 * time.Millisecond

// Scenarios returns the four scenarios from the design: a healthy pool,
// and pools where one backend in three is slow, flaky or hangs.
func Scenarios() []Scenario {
	healthy := chaos.Settings{Latency: fast}
	return []Scenario{
		{"healthy", []chaos.Settings{healthy, healthy, healthy}},
		{"one-slow", []chaos.Settings{healthy, healthy, {Latency: 100 * time.Millisecond}}},
		{"one-flaky", []chaos.Settings{healthy, healthy, {Latency: fast, ErrorRate: 0.3}}},
		{"one-hung", []chaos.Settings{healthy, healthy, {Latency: fast, HangRate: 0.2}}},
	}
}

// ScenarioByName finds a scenario from Scenarios.
func ScenarioByName(name string) (Scenario, bool) {
	for _, s := range Scenarios() {
		if s.Name == name {
			return s, true
		}
	}
	return Scenario{}, false
}

// RunOptions size one run.
type RunOptions struct {
	Requests int
	Workers  int
	// Seed makes the chaos backends' random choices repeatable.
	Seed uint64
	// UpstreamTimeout is how long Nexus waits for a backend's response
	// headers before trying another. Default 500ms, so hung requests are
	// retried within the run instead of waiting out Nexus's 10s default.
	UpstreamTimeout time.Duration
}

// Result is the outcome of one run, or the median of several.
type Result struct {
	Scenario  string
	Algorithm string
	Requests  int
	RPS       float64
	ErrorRate float64 // share of requests that were not 2xx
	P50, P99  time.Duration
}

// Run measures one algorithm on one scenario.
func Run(ctx context.Context, sc Scenario, algorithm string, opts RunOptions) (Result, error) {
	if opts.UpstreamTimeout <= 0 {
		opts.UpstreamTimeout = 500 * time.Millisecond
	}
	var urls []string
	for i, s := range sc.Backends {
		u, stop, err := serve(chaos.New(fmt.Sprintf("b%d", i+1), s, opts.Seed+uint64(i)))
		if err != nil {
			return Result{}, err
		}
		defer stop()
		urls = append(urls, u)
	}

	cfg, err := config.Load([]string{
		"-backends", strings.Join(urls, ","),
		"-lb-algorithm", algorithm,
		"-access-log=false",
		"-upstream-header-timeout", opts.UpstreamTimeout.String(),
		"-max-idle-conns-per-host", fmt.Sprint(max(opts.Workers, 64)),
	}, func(string) (string, bool) { return "", false })
	if err != nil {
		return Result{}, err
	}
	a, err := app.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return Result{}, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return Result{}, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- a.Run(runCtx, ln, nil) }()
	defer func() {
		cancel()
		<-done
	}()

	s, err := loadgen.Run(loadgen.Config{
		URL:      "http://" + ln.Addr().String() + "/",
		Requests: opts.Requests,
		Workers:  opts.Workers,
		Timeout:  10 * time.Second,
	}, io.Discard)
	if err != nil {
		return Result{}, err
	}
	r := Result{
		Scenario:  sc.Name,
		Algorithm: algorithm,
		Requests:  s.Total,
		P50:       s.Percentile(50),
		P99:       s.Percentile(99),
	}
	if s.Total > 0 {
		r.ErrorRate = float64(s.Failed) / float64(s.Total)
	}
	if s.Elapsed > 0 {
		r.RPS = float64(s.Total) / s.Elapsed.Seconds()
	}
	return r, nil
}

// serve runs h on a loopback port until stop is called.
func serve(h http.Handler) (url string, stop func(), err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }() // returns ErrServerClosed on stop
	return "http://" + ln.Addr().String(), func() { _ = srv.Close() }, nil
}

// Median combines repeated runs of one scenario and algorithm, taking the
// median of each figure on its own.
func Median(runs []Result) Result {
	if len(runs) == 0 {
		return Result{}
	}
	out := runs[0]
	mid := len(runs) / 2
	floats := func(get func(Result) float64) float64 {
		v := make([]float64, len(runs))
		for i, r := range runs {
			v[i] = get(r)
		}
		sort.Float64s(v)
		return v[mid]
	}
	out.RPS = floats(func(r Result) float64 { return r.RPS })
	out.ErrorRate = floats(func(r Result) float64 { return r.ErrorRate })
	out.P50 = time.Duration(floats(func(r Result) float64 { return float64(r.P50) }))
	out.P99 = time.Duration(floats(func(r Result) float64 { return float64(r.P99) }))
	return out
}

// Markdown renders results as a GitHub table.
func Markdown(results []Result) string {
	var b strings.Builder
	b.WriteString("| Scenario | Algorithm | Requests/s | Errors | p50 | p99 |\n")
	b.WriteString("|---|---|---:|---:|---:|---:|\n")
	for _, r := range results {
		fmt.Fprintf(&b, "| %s | %s | %.0f | %.2f%% | %s | %s |\n", r.Scenario, r.Algorithm, r.RPS, r.ErrorRate*100, ms(r.P50), ms(r.P99))
	}
	return b.String()
}

func ms(d time.Duration) string {
	return fmt.Sprintf("%.1f ms", float64(d)/float64(time.Millisecond))
}
