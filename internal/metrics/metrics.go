// Package metrics exposes Prometheus-format metrics and a JSON health
// endpoint for Nexus, using only the standard library.
package metrics

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
	"github.com/AneeshVRao/Nexus/internal/balance"
	"github.com/AneeshVRao/Nexus/internal/pool"
)

// Request duration buckets, in seconds.
var buckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// Metrics collects counters. It implements proxy.Observer.
type Metrics struct {
	pool     *pool.ServerPool
	draining atomic.Bool

	mu         sync.Mutex
	byCode     map[int]uint64
	retries    uint64
	refused    uint64
	ejections  map[string]uint64
	bucketHits []uint64 // cumulative counts per bucket are computed at scrape
	durSum     float64
	durCount   uint64
}

// StartDraining makes /healthz answer 503 "draining", so load balancers and
// orchestrators stop sending new traffic while in-flight requests finish.
func (m *Metrics) StartDraining() { m.draining.Store(true) }

// New returns Metrics that also report backend state from p.
func New(p *pool.ServerPool) *Metrics {
	return &Metrics{
		pool:       p,
		byCode:     map[int]uint64{},
		ejections:  map[string]uint64{},
		bucketHits: make([]uint64, len(buckets)),
	}
}

// ObserveRequest records one finished request.
func (m *Metrics) ObserveRequest(status int, d time.Duration) {
	s := d.Seconds()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byCode[status]++
	m.durSum += s
	m.durCount++
	for i, b := range buckets {
		if s <= b {
			m.bucketHits[i]++
			break
		}
	}
}

// ObserveRetry records one retry on another backend.
func (m *Metrics) ObserveRetry() {
	m.mu.Lock()
	m.retries++
	m.mu.Unlock()
}

// ObserveRetryRefused records a retry the retry budget did not allow.
func (m *Metrics) ObserveRetryRefused() {
	m.mu.Lock()
	m.refused++
	m.mu.Unlock()
}

// ObserveEjection records a passive ejection of b.
func (m *Metrics) ObserveEjection(b *backend.Backend) {
	m.mu.Lock()
	m.ejections[b.URL.String()]++
	m.mu.Unlock()
}

// Write writes the Prometheus text exposition format.
func (m *Metrics) Write(w io.Writer) error {
	var buf bytes.Buffer
	m.mu.Lock()
	codes := make([]int, 0, len(m.byCode))
	for c := range m.byCode {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	byCode := make([]uint64, len(codes))
	for i, c := range codes {
		byCode[i] = m.byCode[c]
	}
	ejected := make([]string, 0, len(m.ejections))
	for b := range m.ejections {
		ejected = append(ejected, b)
	}
	sort.Strings(ejected)
	ejCounts := make([]uint64, len(ejected))
	for i, b := range ejected {
		ejCounts[i] = m.ejections[b]
	}
	hits := append([]uint64(nil), m.bucketHits...)
	sum, count, retries, refused := m.durSum, m.durCount, m.retries, m.refused
	m.mu.Unlock()

	fmt.Fprintln(&buf, "# HELP nexus_requests_total Client requests by response status (499 = client closed).")
	fmt.Fprintln(&buf, "# TYPE nexus_requests_total counter")
	for i, c := range codes {
		fmt.Fprintf(&buf, "nexus_requests_total{code=\"%d\"} %d\n", c, byCode[i])
	}
	fmt.Fprintln(&buf, "# HELP nexus_request_duration_seconds Time to serve a client request, retries included.")
	fmt.Fprintln(&buf, "# TYPE nexus_request_duration_seconds histogram")
	var cum uint64
	for i, b := range buckets {
		cum += hits[i]
		fmt.Fprintf(&buf, "nexus_request_duration_seconds_bucket{le=\"%g\"} %d\n", b, cum)
	}
	fmt.Fprintf(&buf, "nexus_request_duration_seconds_bucket{le=\"+Inf\"} %d\n", count)
	fmt.Fprintf(&buf, "nexus_request_duration_seconds_sum %g\n", sum)
	fmt.Fprintf(&buf, "nexus_request_duration_seconds_count %d\n", count)
	fmt.Fprintln(&buf, "# HELP nexus_upstream_retries_total Requests re-sent to another backend after a failed attempt.")
	fmt.Fprintln(&buf, "# TYPE nexus_upstream_retries_total counter")
	fmt.Fprintf(&buf, "nexus_upstream_retries_total %d\n", retries)
	fmt.Fprintln(&buf, "# HELP nexus_retries_refused_total Retries the retry budget did not allow.")
	fmt.Fprintln(&buf, "# TYPE nexus_retries_refused_total counter")
	fmt.Fprintf(&buf, "nexus_retries_refused_total %d\n", refused)
	fmt.Fprintln(&buf, "# HELP nexus_backend_ejections_total Passive ejections after consecutive failed requests.")
	fmt.Fprintln(&buf, "# TYPE nexus_backend_ejections_total counter")
	for i, b := range ejected {
		fmt.Fprintf(&buf, "nexus_backend_ejections_total{backend=\"%s\"} %d\n", escapeLabel(b), ejCounts[i])
	}
	fmt.Fprintln(&buf, "# HELP nexus_backend_up Whether the backend is in rotation (1) or not (0).")
	fmt.Fprintln(&buf, "# TYPE nexus_backend_up gauge")
	for _, b := range m.pool.Backends() {
		up := 0
		if b.IsAlive() {
			up = 1
		}
		fmt.Fprintf(&buf, "nexus_backend_up{backend=\"%s\"} %d\n", escapeLabel(b.URL.String()), up)
	}
	if st, ok := m.pool.Picker().(balance.Stats); ok {
		writePickerStats(&buf, st, m.pool.Backends())
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func writePickerStats(buf *bytes.Buffer, st balance.Stats, bs []*backend.Backend) {
	fmt.Fprintln(buf, "# HELP nexus_backend_inflight Attempts in flight per backend, as the balancing algorithm counts them.")
	fmt.Fprintln(buf, "# TYPE nexus_backend_inflight gauge")
	for _, b := range bs {
		fmt.Fprintf(buf, "nexus_backend_inflight{backend=\"%s\"} %d\n", escapeLabel(b.URL.String()), st.InFlight(b))
	}
	var lines []string
	for _, b := range bs {
		if d, ok := st.LatencyEstimate(b); ok {
			lines = append(lines, fmt.Sprintf("nexus_backend_latency_ewma_seconds{backend=\"%s\"} %g\n", escapeLabel(b.URL.String()), d.Seconds()))
		}
	}
	if len(lines) > 0 {
		fmt.Fprintln(buf, "# HELP nexus_backend_latency_ewma_seconds The balancing algorithm's latency estimate per backend (p2c-ewma).")
		fmt.Fprintln(buf, "# TYPE nexus_backend_latency_ewma_seconds gauge")
		for _, l := range lines {
			buf.WriteString(l)
		}
	}
}

func escapeLabel(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

// AdminHandler serves /metrics and /healthz. /healthz returns 200 while at
// least one backend is alive, and 503 when none is or Nexus is shutting
// down, with a JSON body.
func AdminHandler(p *pool.ServerPool, m *Metrics) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_ = m.Write(w) // a failed write means the scraper went away; nothing to do
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		type be struct {
			URL   string `json:"url"`
			Alive bool   `json:"alive"`
		}
		body := struct {
			Status   string `json:"status"`
			Alive    int    `json:"alive"`
			Total    int    `json:"total"`
			Backends []be   `json:"backends"`
		}{Status: "ok"}
		for _, b := range p.Backends() {
			body.Backends = append(body.Backends, be{URL: b.URL.String(), Alive: b.IsAlive()})
		}
		body.Alive, body.Total = p.Status()
		code := http.StatusOK
		switch {
		case m.draining.Load():
			body.Status, code = "draining", http.StatusServiceUnavailable
		case body.Alive == 0:
			body.Status, code = "unavailable", http.StatusServiceUnavailable
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	})
	return mux
}
