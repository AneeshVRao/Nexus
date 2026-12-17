package backend

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func mustNew(t *testing.T, raw string) *Backend {
	t.Helper()
	b, err := New(raw, http.DefaultTransport)
	if err != nil {
		t.Fatalf("New(%q): %v", raw, err)
	}
	return b
}

func TestNewRejectsURLsWithoutSchemeOrHost(t *testing.T) {
	for _, raw := range []string{"localhost:8081", "8081", "ftp://host:21", "http://", "", "://bad"} {
		if _, err := New(raw, http.DefaultTransport); err == nil {
			t.Errorf("New(%q) returned no error, want a validation error", raw)
		}
	}
	for _, raw := range []string{"http://localhost:8081", "https://api.internal", "http://10.0.0.1:9000/base"} {
		if _, err := New(raw, http.DefaultTransport); err != nil {
			t.Errorf("New(%q) = %v, want no error", raw, err)
		}
	}
}

func TestNewBackendStartsAlive(t *testing.T) {
	if !mustNew(t, "http://localhost:8081").IsAlive() {
		t.Fatal("new backend should start alive")
	}
}

func TestRecordFailureCountsConsecutiveFailuresAndSuccessResets(t *testing.T) {
	b := mustNew(t, "http://localhost:8081")
	if got := b.RecordFailure(); got != 1 {
		t.Fatalf("first failure streak = %d, want 1", got)
	}
	if got := b.RecordFailure(); got != 2 {
		t.Fatalf("second failure streak = %d, want 2", got)
	}
	b.RecordSuccess()
	if got := b.RecordFailure(); got != 1 {
		t.Fatalf("streak after a success = %d, want 1", got)
	}
	if !b.IsAlive() {
		t.Fatal("recording failures alone must not change liveness; only Eject does")
	}
}

func TestEjectMarksDownOnceAndResetsStreak(t *testing.T) {
	b := mustNew(t, "http://localhost:8081")
	b.RecordFailure()
	if !b.Eject() {
		t.Fatal("Eject on an alive backend should report a change")
	}
	if b.IsAlive() {
		t.Fatal("ejected backend should be down")
	}
	if b.Eject() {
		t.Fatal("Eject on a down backend should report no change")
	}
	if got := b.RecordFailure(); got != 1 {
		t.Fatalf("streak after eject = %d, want reset to 1", got)
	}
}

func TestRecordProbeHysteresis(t *testing.T) {
	const fall, rise = 2, 2
	b := mustNew(t, "http://localhost:8081")

	if alive, changed := b.RecordProbe(false, fall, rise); !alive || changed {
		t.Fatalf("one failed probe: alive=%v changed=%v, want still alive", alive, changed)
	}
	if alive, changed := b.RecordProbe(true, fall, rise); !alive || changed {
		t.Fatalf("success between failures: alive=%v changed=%v", alive, changed)
	}
	b.RecordProbe(false, fall, rise)
	if alive, changed := b.RecordProbe(false, fall, rise); alive || !changed {
		t.Fatalf("two consecutive failed probes: alive=%v changed=%v, want down+changed", alive, changed)
	}
	if alive, changed := b.RecordProbe(true, fall, rise); alive || changed {
		t.Fatalf("one good probe after down: alive=%v changed=%v, want still down", alive, changed)
	}
	b.RecordProbe(false, fall, rise) // breaks the success streak
	b.RecordProbe(true, fall, rise)
	if alive, changed := b.RecordProbe(true, fall, rise); !alive || !changed {
		t.Fatalf("two consecutive good probes: alive=%v changed=%v, want up+changed", alive, changed)
	}
}

func TestPassivelyEjectedBackendNeedsRiseProbesToRecover(t *testing.T) {
	b := mustNew(t, "http://localhost:8081")
	b.Eject()
	if alive, _ := b.RecordProbe(true, 2, 2); alive {
		t.Fatal("a single good probe must not reinstate an ejected backend")
	}
	if alive, _ := b.RecordProbe(true, 2, 2); !alive {
		t.Fatal("rise good probes should reinstate the backend")
	}
}

func TestProxyRecordsTransportErrorInAttemptWithoutWriting(t *testing.T) {
	boom := errors.New("dial tcp: connection refused")
	b, err := New("http://127.0.0.1:1", roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, boom }))
	if err != nil {
		t.Fatal(err)
	}
	var a Attempt
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req = req.WithContext(WithAttempt(req.Context(), &a))
	rec := httptest.NewRecorder()
	b.Proxy.ServeHTTP(rec, req)

	if !errors.Is(a.Err, boom) {
		t.Fatalf("attempt error = %v, want %v", a.Err, boom)
	}
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Flushed {
		t.Fatalf("proxy wrote a response (%d, %q); the caller must decide what to send", rec.Code, rec.Body.String())
	}
}

func TestProxyWithoutAttemptFallsBackTo502(t *testing.T) {
	b, err := New("http://127.0.0.1:1", roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("refused")
	}))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	b.Proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
}

func TestProxyRecordsUpstreamStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	defer upstream.Close()

	b := mustNew(t, upstream.URL)
	var a Attempt
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(WithAttempt(context.Background(), &a))
	rec := httptest.NewRecorder()
	b.Proxy.ServeHTTP(rec, req)

	if a.Err != nil || a.Status != http.StatusTeapot || rec.Code != http.StatusTeapot {
		t.Fatalf("attempt=%+v recorder=%d, want status 418 recorded and forwarded", a, rec.Code)
	}
}

func TestProxyStripsClientForwardedHeadersAndPreservesHost(t *testing.T) {
	got := make(chan http.Header, 1)
	gotHost := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		gotHost <- r.Host
	}))
	defer upstream.Close()

	b := mustNew(t, upstream.URL)
	req := httptest.NewRequest(http.MethodGet, "http://public.example/path", nil)
	req.RemoteAddr = "203.0.113.7:5555"
	req.Header.Set("X-Forwarded-For", "6.6.6.6")
	req.Header.Set("X-Forwarded-Host", "evil.example")
	req.Header.Set("X-Forwarded-Proto", "gopher")
	req.Header.Set("Forwarded", "for=6.6.6.6")
	b.Proxy.ServeHTTP(httptest.NewRecorder(), req)

	h := <-got
	if xff := h.Get("X-Forwarded-For"); xff != "203.0.113.7" {
		t.Errorf("X-Forwarded-For = %q, want only the real client IP", xff)
	}
	if xfh := h.Get("X-Forwarded-Host"); xfh != "public.example" {
		t.Errorf("X-Forwarded-Host = %q, want the inbound Host", xfh)
	}
	if xfp := h.Get("X-Forwarded-Proto"); xfp != "http" {
		t.Errorf("X-Forwarded-Proto = %q, want http", xfp)
	}
	if fwd := h.Get("Forwarded"); fwd != "" {
		t.Errorf("Forwarded = %q, want the client value stripped", fwd)
	}
	if host := <-gotHost; host != "public.example" {
		t.Errorf("upstream Host = %q, want the inbound Host preserved", host)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAttemptMarksOnlyTransportErrorsAsUpstream(t *testing.T) {
	boom := errors.New("dial tcp: connection refused")
	var calls int
	b, err := New("http://127.0.0.1:1", roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, boom
	}))
	if err != nil {
		t.Fatal(err)
	}

	var a Attempt
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	b.Proxy.ServeHTTP(httptest.NewRecorder(), req.WithContext(WithAttempt(req.Context(), &a)))
	if a.Err == nil || !a.Upstream {
		t.Fatalf("transport error: Err=%v Upstream=%v, want an upstream error", a.Err, a.Upstream)
	}

	// ReverseProxy rejects a non-printable Upgrade value before any I/O.
	var bad Attempt
	req = httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "\xff")
	calls = 0
	b.Proxy.ServeHTTP(httptest.NewRecorder(), req.WithContext(WithAttempt(req.Context(), &bad)))
	if bad.Err == nil || bad.Upstream || calls != 0 {
		t.Fatalf("request error: Err=%v Upstream=%v calls=%d, want a non-upstream error and no backend call", bad.Err, bad.Upstream, calls)
	}
}
