package health

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
	"github.com/AneeshVRao/Nexus/internal/pool"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func newChecker(t *testing.T, urls []string, opts Options) (*Checker, []*backend.Backend) {
	t.Helper()
	var bs []*backend.Backend
	for _, u := range urls {
		b, err := backend.New(u, http.DefaultTransport)
		if err != nil {
			t.Fatal(err)
		}
		bs = append(bs, b)
	}
	if opts.Logger == nil {
		opts.Logger = quiet
	}
	if opts.Timeout == 0 {
		opts.Timeout = 200 * time.Millisecond
	}
	if opts.Interval == 0 {
		opts.Interval = time.Hour
	}
	return New(pool.New(bs, pool.Options{}), opts), bs
}

func blackHole(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return "http://" + ln.Addr().String()
}

func TestAlways500BackendStaysDown(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
	defer s.Close()
	c, bs := newChecker(t, []string{s.URL}, Options{Fall: 2, Rise: 2})
	for i := 0; i < 6; i++ {
		c.CheckOnce(context.Background())
		if i >= 1 && bs[0].IsAlive() {
			t.Fatalf("after %d probes a backend answering 500 is alive", i+1)
		}
	}
}

func TestHungBackendFailsTheProbe(t *testing.T) {
	c, bs := newChecker(t, []string{blackHole(t)}, Options{Fall: 1, Rise: 1})
	c.CheckOnce(context.Background())
	if bs[0].IsAlive() {
		t.Fatal("a backend that accepts TCP but never answers must fail an HTTP probe")
	}
}

func TestProbeUsesHealthPathAndRecoversAfterRise(t *testing.T) {
	var healthy atomic.Bool
	var lastPath atomic.Value
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath.Store(r.URL.Path)
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer s.Close()
	c, bs := newChecker(t, []string{s.URL}, Options{Path: "/healthz", Fall: 1, Rise: 2})
	c.CheckOnce(context.Background())
	if bs[0].IsAlive() {
		t.Fatal("503 on the health path should mark the backend down")
	}
	if p := lastPath.Load(); p != "/healthz" {
		t.Fatalf("probe path = %v, want /healthz", p)
	}
	healthy.Store(true)
	c.CheckOnce(context.Background())
	if bs[0].IsAlive() {
		t.Fatal("one good probe should not be enough with Rise 2")
	}
	c.CheckOnce(context.Background())
	if !bs[0].IsAlive() {
		t.Fatal("two good probes should restore the backend")
	}
}

func TestProbesRunConcurrently(t *testing.T) {
	var urls []string
	for i := 0; i < 6; i++ {
		urls = append(urls, blackHole(t))
	}
	c, _ := newChecker(t, urls, Options{Fall: 1, Rise: 1, Timeout: 200 * time.Millisecond})
	start := time.Now()
	c.CheckOnce(context.Background())
	if d := time.Since(start); d > 800*time.Millisecond {
		t.Fatalf("six hung probes took %v; they should run in parallel (~200ms)", d)
	}
}

func TestStopIsIdempotentAndPromptDuringProbe(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			return // the startup probe passes
		}
		<-r.Context().Done() // later probes hang until cancelled
	}))
	defer s.Close()
	c, _ := newChecker(t, []string{s.URL}, Options{Fall: 1, Rise: 1, Timeout: 5 * time.Second, Interval: 10 * time.Millisecond})
	c.Start()
	time.Sleep(100 * time.Millisecond) // let a probe get stuck
	start := time.Now()
	c.Stop()
	c.Stop()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Stop took %v; it should cancel in-flight probes", d)
	}
}

func TestStartDecidesInitialStateBeforeReturning(t *testing.T) {
	c, bs := newChecker(t, []string{blackHole(t)}, Options{Fall: 3, Rise: 2, Timeout: 100 * time.Millisecond})
	c.Start()
	defer c.Stop()
	if bs[0].IsAlive() {
		t.Fatal("a backend failing its first probe should be out of rotation before traffic starts, whatever Fall is")
	}
}

func TestEachProbeOpensAFreshConnection(t *testing.T) {
	var conns atomic.Int64
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	s.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			conns.Add(1)
		}
	}
	s.Start()
	t.Cleanup(s.Close)
	c, _ := newChecker(t, []string{s.URL}, Options{})
	for i := 0; i < 3; i++ {
		c.CheckOnce(context.Background())
	}
	if n := conns.Load(); n != 3 {
		t.Fatalf("3 probes used %d connections, want 3 (a reused keep-alive connection hides a backend that stopped accepting)", n)
	}
}
