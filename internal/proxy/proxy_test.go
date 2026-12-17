package proxy

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
	"github.com/AneeshVRao/Nexus/internal/pool"
)

// --- test helpers -----------------------------------------------------------

func okServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

func statusServer(t *testing.T, code int) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
	}))
	t.Cleanup(s.Close)
	return s
}

// refusedURL returns an address on which nothing listens.
func refusedURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return "http://" + addr
}

// blackHoleURL accepts TCP connections and never answers.
func blackHoleURL(t *testing.T) string {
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

type fixture struct {
	pool     *pool.ServerPool
	backends []*backend.Backend
	lb       *httptest.Server
	logs     *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newFixture(t *testing.T, urls []string, popts pool.Options, opts Options) *fixture {
	t.Helper()
	tr := backend.NewTransport(backend.TransportOptions{
		DialTimeout:           time.Second,
		ResponseHeaderTimeout: 300 * time.Millisecond,
		MaxIdleConnsPerHost:   16,
	})
	t.Cleanup(tr.CloseIdleConnections)
	var bs []*backend.Backend
	for _, u := range urls {
		b, err := backend.New(u, tr)
		if err != nil {
			t.Fatal(err)
		}
		bs = append(bs, b)
	}
	p := pool.New(bs, popts)
	logs := &syncBuffer{}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(logs, nil))
	}
	lb := httptest.NewServer(New(p, opts))
	t.Cleanup(lb.Close)
	return &fixture{pool: p, backends: bs, lb: lb, logs: logs}
}

func do(t *testing.T, client *http.Client, method, url string, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp
}

func aliveCount(p *pool.ServerPool) int {
	a, _ := p.Status()
	return a
}

// --- NX-01: single outcomes and client cancellations do not eject -----------

func TestNonIdempotent501DoesNotTakeBackendsDown(t *testing.T) {
	f := newFixture(t, []string{
		statusServer(t, http.StatusNotImplemented).URL,
		statusServer(t, http.StatusNotImplemented).URL,
		statusServer(t, http.StatusNotImplemented).URL,
	}, pool.Options{}, Options{})
	for i := 0; i < 3; i++ {
		if resp := do(t, f.lb.Client(), http.MethodPost, f.lb.URL, strings.NewReader("x")); resp.StatusCode != 501 {
			t.Fatalf("POST status %d, want the backend's 501 passed through", resp.StatusCode)
		}
	}
	if got := aliveCount(f.pool); got != 3 {
		t.Fatalf("alive backends after three 501s = %d, want 3", got)
	}
}

func TestApplication500DoesNotEject(t *testing.T) {
	f := newFixture(t, []string{statusServer(t, 500).URL, okServer(t, "ok").URL}, pool.Options{FailureThreshold: 1}, Options{})
	for i := 0; i < 4; i++ {
		do(t, f.lb.Client(), http.MethodGet, f.lb.URL, nil)
	}
	if !f.backends[0].IsAlive() {
		t.Fatal("an application 500 is not a liveness signal")
	}
}

func TestClientCancellationDoesNotCountAsBackendFailure(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	t.Cleanup(slow.Close)
	f := newFixture(t, []string{slow.URL}, pool.Options{FailureThreshold: 1, MaxEjectionPercent: 100}, Options{})
	// Raise the upstream header timeout above the client's patience.
	for _, b := range f.backends {
		b.SetTransport(backend.NewTransport(backend.TransportOptions{DialTimeout: time.Second, ResponseHeaderTimeout: 5 * time.Second}))
	}
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.lb.URL, nil)
		if resp, err := f.lb.Client().Do(req); err == nil {
			_ = resp.Body.Close()
		}
		cancel()
	}
	time.Sleep(100 * time.Millisecond)
	if got := f.backends[0].RecordFailure(); got != 1 {
		t.Fatalf("client cancellations left a failure streak of %d, want 0 before this call", got-1)
	}
}

func TestGatewayStatusesCountTowardEjection(t *testing.T) {
	f := newFixture(t, []string{statusServer(t, 503).URL, okServer(t, "ok").URL}, pool.Options{FailureThreshold: 2, MaxEjectionPercent: 50}, Options{})
	for i := 0; i < 8 && f.backends[0].IsAlive(); i++ {
		do(t, f.lb.Client(), http.MethodGet, f.lb.URL, nil)
	}
	if f.backends[0].IsAlive() {
		t.Fatal("a backend answering 503 repeatedly should be ejected")
	}
}

// --- NX-02: real retries ----------------------------------------------------

func TestIdempotentRequestsFailOverToAnotherBackend(t *testing.T) {
	f := newFixture(t, []string{refusedURL(t), okServer(t, "a").URL, okServer(t, "b").URL}, pool.Options{}, Options{})
	for i := 0; i < 100; i++ {
		if resp := do(t, f.lb.Client(), http.MethodGet, f.lb.URL, nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200 after failover", i, resp.StatusCode)
		}
	}
	if f.backends[0].IsAlive() {
		t.Fatal("the refusing backend should have been ejected by repeated failures")
	}
}

func TestRequestsWithBodiesAreNotRetried(t *testing.T) {
	f := newFixture(t, []string{refusedURL(t), okServer(t, "ok").URL}, pool.Options{FailureThreshold: 10}, Options{})
	var codes []int
	for i := 0; i < 4; i++ {
		codes = append(codes, do(t, f.lb.Client(), http.MethodPost, f.lb.URL, strings.NewReader("payload")).StatusCode)
	}
	saw502 := false
	for _, c := range codes {
		if c == http.StatusBadGateway {
			saw502 = true
		} else if c != http.StatusOK {
			t.Fatalf("unexpected status %d", c)
		}
	}
	if !saw502 {
		t.Fatalf("codes %v: a POST that reached the dead backend should get 502, not be replayed", codes)
	}
}

func TestAllBackendsFailingReturns502(t *testing.T) {
	f := newFixture(t, []string{refusedURL(t), refusedURL(t)}, pool.Options{FailureThreshold: 100}, Options{})
	if resp := do(t, f.lb.Client(), http.MethodGet, f.lb.URL, nil); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", resp.StatusCode)
	}
}

func TestNoAliveBackendReturns503(t *testing.T) {
	f := newFixture(t, []string{okServer(t, "ok").URL}, pool.Options{}, Options{})
	f.backends[0].Eject()
	if resp := do(t, f.lb.Client(), http.MethodGet, f.lb.URL, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", resp.StatusCode)
	}
}

// --- NX-04: hung backends ----------------------------------------------------

func TestHungBackendTimesOutAndGETFailsOver(t *testing.T) {
	f := newFixture(t, []string{blackHoleURL(t), okServer(t, "ok").URL}, pool.Options{}, Options{})
	start := time.Now()
	for i := 0; i < 4; i++ {
		if resp := do(t, f.lb.Client(), http.MethodGet, f.lb.URL, nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d, want 200 via the healthy backend", resp.StatusCode)
		}
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("four requests took %v; the hung backend was not cut off", d)
	}
}

func TestHungBackendGives504ForNonRetryableRequest(t *testing.T) {
	f := newFixture(t, []string{blackHoleURL(t)}, pool.Options{}, Options{})
	start := time.Now()
	resp := do(t, f.lb.Client(), http.MethodPost, f.lb.URL, strings.NewReader("x"))
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status %d, want 504", resp.StatusCode)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v, want about the 300ms header timeout", d)
	}
}

func TestRequestTimeoutBoundsSlowBodies(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	t.Cleanup(slow.Close)
	f := newFixture(t, []string{slow.URL}, pool.Options{}, Options{RequestTimeout: 150 * time.Millisecond})
	for _, b := range f.backends {
		b.SetTransport(backend.NewTransport(backend.TransportOptions{DialTimeout: time.Second}))
	}
	start := time.Now()
	if resp := do(t, f.lb.Client(), http.MethodGet, f.lb.URL, nil); resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status %d, want 504", resp.StatusCode)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v, want about the 150ms request timeout", d)
	}
}

// --- NX-07: backend address header is opt-in ----------------------------------

func TestBackendHeaderIsOptIn(t *testing.T) {
	up := okServer(t, "ok")
	f := newFixture(t, []string{up.URL}, pool.Options{}, Options{})
	if h := do(t, f.lb.Client(), http.MethodGet, f.lb.URL, nil).Header.Get("X-Backend-Server"); h != "" {
		t.Fatalf("X-Backend-Server = %q, want unset by default", h)
	}
	f2 := newFixture(t, []string{up.URL}, pool.Options{}, Options{ExposeBackendHeader: true})
	if h := do(t, f2.lb.Client(), http.MethodGet, f2.lb.URL, nil).Header.Get("X-Backend-Server"); h != up.URL {
		t.Fatalf("X-Backend-Server = %q, want %q when enabled", h, up.URL)
	}
}

// --- NX-12: structured access logs cannot be forged -------------------------

func TestAccessLogEscapesNewlinesInPath(t *testing.T) {
	f := newFixture(t, []string{okServer(t, "ok").URL}, pool.Options{}, Options{AccessLog: true})
	do(t, f.lb.Client(), http.MethodGet, f.lb.URL+"/a%0Aforged=line", nil)
	out := f.logs.String()
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.HasPrefix(line, "forged") {
			t.Fatalf("log injection produced a forged line: %q", out)
		}
	}
	if !strings.Contains(out, `status=200`) || !strings.Contains(out, `attempts=1`) {
		t.Fatalf("access log missing fields: %q", out)
	}
}

// --- Review follow-ups: requests that never reach a backend -----------------

// countingServer counts requests that reach it.
func countingServer(t *testing.T, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(s.Close)
	return s
}

// rawStatus sends a raw HTTP/1.1 request and returns the status code.
func rawStatus(t *testing.T, addr, request string) int {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestMalformedUpgradeIsRejectedWithoutEjecting(t *testing.T) {
	var hits atomic.Int64
	var urls []string
	for i := 0; i < 4; i++ {
		urls = append(urls, countingServer(t, &hits).URL)
	}
	f := newFixture(t, urls, pool.Options{}, Options{})
	addr := f.lb.Listener.Addr().String()
	for i := 0; i < 6; i++ {
		code := rawStatus(t, addr, "GET / HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: \xff\r\n\r\n")
		if code != http.StatusBadRequest {
			t.Fatalf("malformed upgrade got %d, want 400", code)
		}
	}
	if n := aliveCount(f.pool); n != 4 {
		t.Fatalf("%d backends alive after malformed upgrades, want 4", n)
	}
}

func TestConnectIsRejectedWithoutEjecting(t *testing.T) {
	var hits atomic.Int64
	var urls []string
	for i := 0; i < 4; i++ {
		urls = append(urls, countingServer(t, &hits).URL)
	}
	f := newFixture(t, urls, pool.Options{}, Options{})
	addr := f.lb.Listener.Addr().String()
	for i := 0; i < 8; i++ {
		code := rawStatus(t, addr, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
		if code != http.StatusMethodNotAllowed {
			t.Fatalf("CONNECT got %d, want 405", code)
		}
	}
	if n := aliveCount(f.pool); n != 4 {
		t.Fatalf("%d backends alive after CONNECTs, want 4", n)
	}
	if hits.Load() != 0 {
		t.Fatalf("CONNECT reached backends %d times", hits.Load())
	}
}

// --- Review follow-ups: upgraded connections --------------------------------

// echoUpgradeServer answers an Upgrade request with 101 and then echoes.
func echoUpgradeServer(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "echo" {
			_, _ = io.WriteString(w, "plain")
			return
		}
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		_, _ = io.Copy(conn, brw)
	}))
	t.Cleanup(s.Close)
	return s
}

func TestUpgradedConnectionOutlivesRequestTimeout(t *testing.T) {
	f := newFixture(t, []string{echoUpgradeServer(t).URL}, pool.Options{}, Options{RequestTimeout: 150 * time.Millisecond, AccessLog: true})
	conn, err := net.Dial("tcp", f.lb.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status %d, want 101", resp.StatusCode)
	}
	time.Sleep(400 * time.Millisecond) // well past RequestTimeout
	if _, err := io.WriteString(conn, "ping\n"); err != nil {
		t.Fatal(err)
	}
	line, err := br.ReadString('\n')
	if err != nil || line != "ping\n" {
		t.Fatalf("echo after request timeout = %q, %v; want ping", line, err)
	}
	_ = conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(f.logs.String(), "status=101") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(f.logs.String(), "status=101") {
		t.Fatalf("access log should record 101: %q", f.logs.String())
	}
}

// --- Review follow-ups: a backend that dies mid-response --------------------

// abortingServer sends headers and part of a body, then drops the connection.
func abortingServer(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\npartial")
		_ = conn.Close()
	}))
	t.Cleanup(s.Close)
	return s
}

func TestBackendDyingMidResponseIsLoggedAndCounted(t *testing.T) {
	f := newFixture(t, []string{abortingServer(t).URL, okServer(t, "ok").URL},
		pool.Options{FailureThreshold: 1, MaxEjectionPercent: 50}, Options{AccessLog: true})
	req, _ := http.NewRequest(http.MethodGet, f.lb.URL, nil)
	if resp, err := f.lb.Client().Do(req); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(f.logs.String(), "msg=request") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	logs := f.logs.String()
	if !strings.Contains(logs, "msg=request") || !strings.Contains(logs, "attempts=1") {
		t.Fatalf("aborted response not access-logged (once, without retry): %q", logs)
	}
	if n := aliveCount(f.pool); n != 1 {
		t.Fatalf("%d backends alive, want the aborting one ejected", n)
	}
	// ReverseProxy's own report of the broken copy goes through our logger.
	if !strings.Contains(logs, `level=WARN msg="httputil: ReverseProxy read error`) {
		t.Fatalf("ReverseProxy's error log is not routed to the structured logger: %q", logs)
	}
}

// --- picker feedback ---------------------------------------------------------

type outcome struct {
	b      *backend.Backend
	d      time.Duration
	failed bool
}

type feedbackPicker struct {
	mu   sync.Mutex
	next uint64
	got  []outcome
}

func (f *feedbackPicker) Pick(all []*backend.Backend, eligible func(*backend.Backend) bool) *backend.Backend {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < len(all); i++ {
		b := all[(int(f.next)+i)%len(all)]
		if eligible(b) {
			f.next++
			return b
		}
	}
	return nil
}

func (f *feedbackPicker) Done(b *backend.Backend, d time.Duration, failed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, outcome{b, d, failed})
}

func (f *feedbackPicker) outcomes() []outcome {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]outcome(nil), f.got...)
}

func TestEveryAttemptIsReportedToThePicker(t *testing.T) {
	fp := &feedbackPicker{}
	f := newFixture(t, []string{refusedURL(t), statusServer(t, http.StatusBadGateway).URL, okServer(t, "ok").URL},
		pool.Options{Picker: fp, FailureThreshold: 100}, Options{MaxAttempts: 3})
	resp := do(t, http.DefaultClient, "GET", f.lb.URL, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want the second backend's 502 (no retry after a response)", resp.StatusCode)
	}
	resp = do(t, http.DefaultClient, "GET", f.lb.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 from the third backend", resp.StatusCode)
	}
	got := fp.outcomes()
	want := []struct {
		b      *backend.Backend
		failed bool
	}{{f.backends[0], true}, {f.backends[1], true}, {f.backends[2], false}}
	if len(got) != len(want) {
		t.Fatalf("outcomes = %+v, want %d", got, len(want))
	}
	for i, w := range want {
		if got[i].b != w.b || got[i].failed != w.failed || got[i].d < 0 {
			t.Errorf("outcome %d = %+v, want backend %s failed=%v with a latency sample", i, got[i], w.b.URL, w.failed)
		}
	}
}

func TestClientLeavingReportsNoLatencySample(t *testing.T) {
	fp := &feedbackPicker{}
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(slow.Close)
	f := newFixture(t, []string{slow.URL}, pool.Options{Picker: fp}, Options{MaxAttempts: 1})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", f.lb.URL, nil)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(fp.outcomes()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	got := fp.outcomes()
	if len(got) != 1 || got[0].d >= 0 || got[0].failed {
		t.Fatalf("outcomes = %+v, want one release with no sample and not failed", got)
	}
}

func TestAbortedResponseIsReportedToThePickerAsFailed(t *testing.T) {
	fp := &feedbackPicker{}
	f := newFixture(t, []string{abortingServer(t).URL}, pool.Options{Picker: fp}, Options{})
	if resp, err := f.lb.Client().Get(f.lb.URL); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(fp.outcomes()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	got := fp.outcomes()
	if len(got) != 1 || !got[0].failed || got[0].d >= 0 {
		t.Fatalf("outcomes = %+v, want one failed release with no latency sample", got)
	}
}

// --- Review follow-ups: what counts as latency and as load -------------------

// waitOutcomes polls until the picker has heard n outcomes or 2s pass.
func waitOutcomes(fp *feedbackPicker, n int) []outcome {
	deadline := time.Now().Add(2 * time.Second)
	for len(fp.outcomes()) < n && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	return fp.outcomes()
}

func TestLatencySampleStopsAtResponseHeaders(t *testing.T) {
	streaming := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for range 3 {
			time.Sleep(100 * time.Millisecond)
			_, _ = io.WriteString(w, "chunk\n")
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(streaming.Close)
	fp := &feedbackPicker{}
	f := newFixture(t, []string{streaming.URL}, pool.Options{Picker: fp}, Options{})
	resp := do(t, http.DefaultClient, "GET", f.lb.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	got := waitOutcomes(fp, 1)
	if len(got) != 1 || got[0].failed || got[0].d < 0 || got[0].d > 150*time.Millisecond {
		t.Fatalf("outcomes = %+v, want one sample under 150ms (time to headers, not the 300ms body)", got)
	}
}

func TestUpgradedConnectionIsNotCountedAsLoad(t *testing.T) {
	fp := &feedbackPicker{}
	f := newFixture(t, []string{echoUpgradeServer(t).URL}, pool.Options{Picker: fp}, Options{})
	conn, err := net.Dial("tcp", f.lb.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade = %v, %v; want 101", resp, err)
	}
	// The connection is still open: the picker must already have been told.
	got := waitOutcomes(fp, 1)
	if len(got) != 1 || got[0].d >= 0 || got[0].failed {
		t.Fatalf("outcomes while upgraded = %+v, want one release with no sample", got)
	}
	_ = conn.Close()
	time.Sleep(100 * time.Millisecond)
	if got := fp.outcomes(); len(got) != 1 {
		t.Fatalf("outcomes after close = %+v, want still exactly one (no double release)", got)
	}
}
