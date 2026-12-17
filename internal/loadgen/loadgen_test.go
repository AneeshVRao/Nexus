package loadgen

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var errTest = errors.New("test error")

func TestOnly2xxCountsAsSuccess(t *testing.T) {
	var s Summary
	s.Add(Result{Status: 200})
	s.Add(Result{Status: 204})
	s.Add(Result{Status: 503})
	s.Add(Result{Status: 502})
	s.Add(Result{Err: errTest})
	if s.Total != 5 || s.Success != 2 || s.Failed != 3 {
		t.Fatalf("total=%d success=%d failed=%d, want 5/2/3", s.Total, s.Success, s.Failed)
	}
	if s.ByStatus[503] != 1 || s.ByStatus[502] != 1 || s.Errors != 1 {
		t.Fatalf("breakdown wrong: %+v errors=%d", s.ByStatus, s.Errors)
	}
}

func TestReportWithNoSuccessesHasNoNaN(t *testing.T) {
	var s Summary
	s.Add(Result{Err: errTest})
	var buf bytes.Buffer
	if err := s.Report(&buf, time.Second); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "NaN") || strings.Contains(buf.String(), "Inf") {
		t.Fatalf("report contains NaN/Inf:\n%s", buf.String())
	}
	var empty Summary
	buf.Reset()
	if err := empty.Report(&buf, 0); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "NaN") || strings.Contains(buf.String(), "Inf") {
		t.Fatalf("empty report contains NaN/Inf:\n%s", buf.String())
	}
}

func TestPercentiles(t *testing.T) {
	var s Summary
	for i := 1; i <= 100; i++ {
		s.Add(Result{Status: 200, Latency: time.Duration(i) * time.Millisecond})
	}
	if p := s.Percentile(50); p != 50*time.Millisecond {
		t.Errorf("p50 = %v, want 50ms", p)
	}
	if p := s.Percentile(99); p != 99*time.Millisecond {
		t.Errorf("p99 = %v, want 99ms", p)
	}
	if p := s.Percentile(100); p != 100*time.Millisecond {
		t.Errorf("max = %v, want 100ms", p)
	}
}

func TestRateZeroMeansUnlimitedAndCountsRealOutcomes(t *testing.T) {
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1)%4 == 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	var out bytes.Buffer
	s, err := Run(Config{URL: srv.URL, Requests: 40, Workers: 4, Rate: 0, Timeout: time.Second}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if s.Total != 40 || s.Success != 30 || s.ByStatus[503] != 10 {
		t.Fatalf("total=%d success=%d 503s=%d, want 40/30/10", s.Total, s.Success, s.ByStatus[503])
	}
}

func TestRateLimitIsHonoured(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	start := time.Now()
	if _, err := Run(Config{URL: srv.URL, Requests: 10, Workers: 4, Rate: 50, Timeout: time.Second}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 150*time.Millisecond {
		t.Fatalf("10 requests at 50/s finished in %v, want about 200ms", d)
	}
}

func TestRunRejectsBadConfig(t *testing.T) {
	for _, c := range []Config{{URL: "x", Requests: 0, Workers: 1}, {URL: "x", Requests: 1, Workers: 0}, {URL: "x", Requests: 1, Workers: 1, Rate: -1}, {URL: "x", Requests: 1, Workers: 1, Rate: 2_000_000_000}} {
		if _, err := Run(c, &bytes.Buffer{}); err == nil {
			t.Errorf("Run(%+v) returned no error", c)
		}
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errTest }

func TestReportReturnsWriterError(t *testing.T) {
	var s Summary
	if err := s.Report(failingWriter{}, time.Second); !errors.Is(err, errTest) {
		t.Fatalf("Report error = %v, want %v", err, errTest)
	}
}

func TestRunRecordsElapsed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond)
	}))
	defer srv.Close()
	s, err := Run(Config{URL: srv.URL, Requests: 2, Workers: 1, Timeout: time.Second}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if s.Elapsed < 40*time.Millisecond || s.Elapsed > 2*time.Second {
		t.Fatalf("Elapsed = %v, want about 40ms", s.Elapsed)
	}
}
