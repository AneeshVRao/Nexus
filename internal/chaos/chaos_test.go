package chaos

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func get(h http.Handler, ctx context.Context) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	h.ServeHTTP(rec, req)
	return rec
}

func TestHealthyBackendAnswersWithItsName(t *testing.T) {
	h := New("b1", Settings{}, 1)
	rec := get(h, context.Background())
	if rec.Code != 200 || rec.Body.String() != "b1" {
		t.Fatalf("got %d %q, want 200 b1", rec.Code, rec.Body.String())
	}
}

func TestLatencyIsRespected(t *testing.T) {
	h := New("b1", Settings{Latency: 50 * time.Millisecond}, 1)
	start := time.Now()
	get(h, context.Background())
	if d := time.Since(start); d < 50*time.Millisecond || d > 70*time.Millisecond {
		t.Fatalf("took %v, want 50ms ±20ms", d)
	}
}

func TestJitterStaysInRange(t *testing.T) {
	h := New("b1", Settings{Latency: 10 * time.Millisecond, Jitter: 20 * time.Millisecond}, 1)
	for i := 0; i < 5; i++ {
		start := time.Now()
		get(h, context.Background())
		if d := time.Since(start); d < 10*time.Millisecond || d > 50*time.Millisecond {
			t.Fatalf("took %v, want 10-30ms plus scheduling slack", d)
		}
	}
}

func TestErrorRateIsHonoured(t *testing.T) {
	h := New("b1", Settings{ErrorRate: 0.5}, 42)
	errs := 0
	for i := 0; i < 1000; i++ {
		if get(h, context.Background()).Code == http.StatusInternalServerError {
			errs++
		}
	}
	if errs < 400 || errs > 600 {
		t.Fatalf("%d errors in 1000, want 400-600 at rate 0.5", errs)
	}
}

func TestHangEndsWhenTheClientGoesAway(t *testing.T) {
	h := New("b1", Settings{HangRate: 1}, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() { get(h, ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("hanging request did not end after the client left")
	}
}

func TestSettingsCanBeReadAndChanged(t *testing.T) {
	h := New("b1", Settings{Latency: time.Millisecond}, 1)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/_chaos", strings.NewReader(`{"error_rate":1,"latency":"2ms"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status %d: %s", rec.Code, rec.Body)
	}
	if code := get(h, context.Background()).Code; code != http.StatusInternalServerError {
		t.Fatalf("status after PUT = %d, want 500", code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_chaos", nil))
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["error_rate"] != 1.0 || got["latency"] != "2ms" || got["hang_rate"] != 0.0 {
		t.Fatalf("GET /_chaos = %v", got)
	}
}

func TestInvalidSettingsAreRejected(t *testing.T) {
	h := New("b1", Settings{}, 1)
	for _, body := range []string{`{"error_rate":1.5}`, `{"hang_rate":-0.1}`, `{"latency":"-1s"}`, `{"latency":"soon"}`, `not json`} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/_chaos", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", body, rec.Code)
		}
	}
	if code := get(h, context.Background()).Code; code != 200 {
		t.Fatalf("a rejected PUT changed behaviour: status %d", code)
	}
}

func TestValidate(t *testing.T) {
	if err := (Settings{ErrorRate: 2}).Validate(); err == nil {
		t.Fatal("want an error for a rate above 1")
	}
}
