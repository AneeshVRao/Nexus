package app

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AneeshVRao/Nexus/internal/balance"
	"github.com/AneeshVRao/Nexus/internal/config"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func testConfig(t *testing.T, backends ...string) *config.Config {
	t.Helper()
	c, err := config.Load(nil, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	c.Backends = nil
	for _, b := range backends {
		c.Backends = append(c.Backends, config.BackendSpec{URL: b, Weight: 1})
	}
	c.HealthInterval = time.Hour
	return c
}

// start runs the app on a random port and returns its base URL.
func start(t *testing.T, c *config.Config) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	a, err := New(c, quiet)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, ln, nil); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
	return "http://" + ln.Addr().String(), cancel, done
}

func TestEndToEndProxyAndGracefulShutdown(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") }))
	defer up.Close()
	base, cancel, done := start(t, testConfig(t, up.URL))

	resp, err := http.Get(base + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hello" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v after a clean shutdown", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown hung")
	}
}

func TestSlowlorisConnectionIsClosed(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	defer up.Close()
	c := testConfig(t, up.URL)
	c.ReadHeaderTimeout = 200 * time.Millisecond
	base, _, _ := start(t, c)

	conn, err := net.Dial("tcp", base[len("http://"):])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\n"); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	start := time.Now()
	_, err = bufio.NewReader(conn).ReadString('\n')
	for err == nil {
		_, err = bufio.NewReader(conn).ReadString('\n')
	}
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("connection with unfinished headers still open after %v", time.Since(start))
	}
}

func TestServerTimeoutsComeFromConfig(t *testing.T) {
	c := testConfig(t, "http://127.0.0.1:1")
	a, err := New(c, quiet)
	if err != nil {
		t.Fatal(err)
	}
	s := a.server
	if s.ReadHeaderTimeout != c.ReadHeaderTimeout || s.ReadTimeout != c.ReadTimeout ||
		s.WriteTimeout != c.WriteTimeout || s.IdleTimeout != c.IdleTimeout || s.MaxHeaderBytes != c.MaxHeaderBytes {
		t.Fatalf("server limits not applied: %+v", s)
	}
}

func TestAdminEndpointsServeHealthAndMetrics(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	a, err := New(testConfig(t, up.URL), quiet)
	if err != nil {
		t.Fatal(err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	adm, _ := net.Listen("tcp", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, ln, adm) }()
	defer func() { cancel(); <-done }()
	client := &http.Client{Timeout: 5 * time.Second}

	resp, err := client.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	for path, want := range map[string]string{"/healthz": `"status":"ok"`, "/metrics": `nexus_requests_total{code="200"} 1`} {
		resp, err := client.Get("http://" + adm.Addr().String() + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(body), want) {
			t.Errorf("%s = %d %q, want it to contain %q", path, resp.StatusCode, body, want)
		}
	}
}

func TestBackendWeightsReachThePool(t *testing.T) {
	c := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	c.Backends[0].Weight = 4
	a, err := New(c, quiet)
	if err != nil {
		t.Fatal(err)
	}
	bs := a.pool.Backends()
	if bs[0].Weight != 4 || bs[1].Weight != 1 {
		t.Fatalf("weights = %d,%d, want 4,1", bs[0].Weight, bs[1].Weight)
	}
}

func TestEveryAlgorithmServesTraffic(t *testing.T) {
	up1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "one") }))
	defer up1.Close()
	up2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "two") }))
	defer up2.Close()
	for _, name := range balance.Names() {
		t.Run(name, func(t *testing.T) {
			c := testConfig(t, up1.URL, up2.URL)
			c.LBAlgorithm = name
			base, _, _ := start(t, c)
			for i := 0; i < 10; i++ {
				resp, err := http.Get(base + "/")
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Fatalf("status %d", resp.StatusCode)
				}
			}
		})
	}
}

func TestRetryBudgetComesFromConfig(t *testing.T) {
	// Passes health probes but drops every real request, so the first
	// attempt fails at the transport level and would normally be retried.
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			return
		}
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer flaky.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer up.Close()
	c := testConfig(t, flaky.URL, up.URL)
	c.HealthPath = "/healthz"
	c.RetryBudgetPercent, c.RetryBudgetMinPerSecond = 0, 0
	base, _, _ := start(t, c)
	resp, err := http.Get(base + "/") // round-robin starts at the flaky backend
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: a zero budget allows no retry", resp.StatusCode)
	}
}
