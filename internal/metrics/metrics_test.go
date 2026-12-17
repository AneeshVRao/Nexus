package metrics

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
	"github.com/AneeshVRao/Nexus/internal/balance"
	"github.com/AneeshVRao/Nexus/internal/pool"
)

func testPool(t *testing.T) (*pool.ServerPool, []*backend.Backend) {
	t.Helper()
	var bs []*backend.Backend
	for _, u := range []string{"http://a:1", "http://b:2"} {
		b, err := backend.New(u, http.DefaultTransport)
		if err != nil {
			t.Fatal(err)
		}
		bs = append(bs, b)
	}
	return pool.New(bs, pool.Options{}), bs
}

func scrape(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

func TestMetricsExposition(t *testing.T) {
	p, bs := testPool(t)
	m := New(p)
	m.ObserveRequest(200, 30*time.Millisecond)
	m.ObserveRequest(200, 2*time.Second)
	m.ObserveRequest(502, time.Millisecond)
	m.ObserveRetry()
	m.ObserveEjection(bs[1])
	bs[1].Eject()

	code, body := scrape(t, AdminHandler(p, m), "/metrics")
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	for _, want := range []string{
		`nexus_requests_total{code="200"} 2`,
		`nexus_requests_total{code="502"} 1`,
		`nexus_upstream_retries_total 1`,
		`nexus_backend_ejections_total{backend="http://b:2"} 1`,
		`nexus_backend_up{backend="http://a:1"} 1`,
		`nexus_backend_up{backend="http://b:2"} 0`,
		`nexus_request_duration_seconds_bucket{le="0.05"} 2`,
		`nexus_request_duration_seconds_bucket{le="+Inf"} 3`,
		`nexus_request_duration_seconds_count 3`,
		"# TYPE nexus_requests_total counter",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q\n%s", want, body)
		}
	}
}

func TestLabelEscaping(t *testing.T) {
	if got := escapeLabel("a\"b\\c\nd"); got != `a\"b\\c\nd` {
		t.Fatalf("escapeLabel = %q", got)
	}
}

func TestHealthzReflectsPool(t *testing.T) {
	p, bs := testPool(t)
	h := AdminHandler(p, New(p))
	code, body := scrape(t, h, "/healthz")
	var st struct {
		Status       string
		Alive, Total int
		Backends     []struct {
			URL   string
			Alive bool
		}
	}
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatalf("bad JSON %q: %v", body, err)
	}
	if code != 200 || st.Status != "ok" || st.Alive != 2 || st.Total != 2 || len(st.Backends) != 2 {
		t.Fatalf("healthz = %d %+v", code, st)
	}
	bs[0].Eject()
	bs[1].Eject()
	if code, _ := scrape(t, h, "/healthz"); code != http.StatusServiceUnavailable {
		t.Fatalf("with no alive backends healthz = %d, want 503", code)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errWrite }

var errWrite = errors.New("write failed")

func TestWriteReturnsWriterError(t *testing.T) {
	p, _ := testPool(t)
	m := New(p)
	if err := m.Write(failingWriter{}); !errors.Is(err, errWrite) {
		t.Fatalf("Write error = %v, want %v", err, errWrite)
	}
}

func TestHealthzReportsDrainingDuringShutdown(t *testing.T) {
	p, _ := testPool(t)
	m := New(p)
	h := AdminHandler(p, m)
	m.StartDraining()
	code, body := scrape(t, h, "/healthz")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, `"draining"`) {
		t.Fatalf("healthz while draining = %d %s, want 503 draining", code, body)
	}
}

func TestMetricsExposePickerState(t *testing.T) {
	var bs []*backend.Backend
	for _, u := range []string{"http://a:1", "http://b:2"} {
		b, _ := backend.New(u, http.DefaultTransport)
		bs = append(bs, b)
	}
	picker, err := balance.New("p2c-ewma", bs, balance.Options{Now: func() time.Time { return time.Unix(1, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	p := pool.New(bs, pool.Options{Picker: picker})
	picker.Pick(bs, func(b *backend.Backend) bool { return b == bs[0] })
	picker.Pick(bs, func(b *backend.Backend) bool { return b == bs[0] })
	picker.Done(bs[1], 250*time.Millisecond, false)

	_, body := scrape(t, AdminHandler(p, New(p)), "/metrics")
	for _, want := range []string{
		`nexus_backend_inflight{backend="http://a:1"} 2`,
		`nexus_backend_inflight{backend="http://b:2"} 0`,
		`nexus_backend_latency_ewma_seconds{backend="http://b:2"} 0.25`,
		"# TYPE nexus_backend_inflight gauge",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q\n%s", want, body)
		}
	}
	if strings.Contains(body, `nexus_backend_latency_ewma_seconds{backend="http://a:1"}`) {
		t.Error("a backend with no samples must have no latency series")
	}
}

func TestRoundRobinPoolHasNoPickerGauges(t *testing.T) {
	p, _ := testPool(t)
	_, body := scrape(t, AdminHandler(p, New(p)), "/metrics")
	if strings.Contains(body, "nexus_backend_inflight") {
		t.Error("round-robin tracks no in-flight counts; the gauge must be absent")
	}
}

func TestRetriesRefusedAreCounted(t *testing.T) {
	p, _ := testPool(t)
	m := New(p)
	m.ObserveRetryRefused()
	m.ObserveRetryRefused()
	_, body := scrape(t, AdminHandler(p, m), "/metrics")
	if !strings.Contains(body, "nexus_retries_refused_total 2") {
		t.Fatalf("metrics missing refused retries:\n%s", body)
	}
}
