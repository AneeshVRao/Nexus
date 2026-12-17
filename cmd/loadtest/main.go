// Command loadtest sends HTTP requests to a target and reports outcomes,
// latency percentiles and measured throughput. Only 2xx responses count as
// successes.
//
// For serious benchmarks prefer an established tool (hey, vegeta, k6);
// this one is for quick checks of Nexus behaviour.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"
)

// Config describes one load test run.
type Config struct {
	URL      string
	Requests int
	Workers  int
	// Rate is requests per second across all workers; 0 means unlimited.
	Rate    int
	Timeout time.Duration
	Verbose bool
}

// Result is the outcome of one request.
type Result struct {
	Status  int
	Backend string
	Latency time.Duration
	Err     error
}

// Summary aggregates results. Its zero value is ready to use.
type Summary struct {
	Total, Success, Failed, Errors int
	ByStatus                       map[int]int
	ByBackend                      map[string]int
	latencies                      []time.Duration
}

// Add records one result.
func (s *Summary) Add(r Result) {
	if s.ByStatus == nil {
		s.ByStatus = map[int]int{}
		s.ByBackend = map[string]int{}
	}
	s.Total++
	if r.Err != nil {
		s.Failed++
		s.Errors++
		return
	}
	s.ByStatus[r.Status]++
	s.latencies = append(s.latencies, r.Latency)
	if r.Status >= 200 && r.Status < 300 {
		s.Success++
		if r.Backend != "" {
			s.ByBackend[r.Backend]++
		}
	} else {
		s.Failed++
	}
}

// Percentile returns the p-th percentile (nearest-rank) latency of
// requests that got a response.
func (s *Summary) Percentile(p float64) time.Duration {
	if len(s.latencies) == 0 {
		return 0
	}
	l := append([]time.Duration(nil), s.latencies...)
	sort.Slice(l, func(i, j int) bool { return l[i] < l[j] })
	rank := int(p/100*float64(len(l))+0.999999) - 1
	return l[min(max(rank, 0), len(l)-1)]
}

func pct(n, d int) float64 {
	if d == 0 {
		return 0
	}
	return float64(n) / float64(d) * 100
}

// Report prints the summary for a run that took elapsed.
func (s *Summary) Report(w io.Writer, elapsed time.Duration) error {
	var buf bytes.Buffer
	rps := 0.0
	if elapsed > 0 {
		rps = float64(s.Total) / elapsed.Seconds()
	}
	fmt.Fprintln(&buf, "==============================================")
	fmt.Fprintln(&buf, "LOAD TEST SUMMARY")
	fmt.Fprintln(&buf, "==============================================")
	fmt.Fprintf(&buf, "Requests:        %d\n", s.Total)
	fmt.Fprintf(&buf, "Successful 2xx:  %d (%.1f%%)\n", s.Success, pct(s.Success, s.Total))
	fmt.Fprintf(&buf, "Failed:          %d (%.1f%%)\n", s.Failed, pct(s.Failed, s.Total))
	fmt.Fprintf(&buf, "  network errors %d\n", s.Errors)
	codes := make([]int, 0, len(s.ByStatus))
	for c := range s.ByStatus {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	for _, c := range codes {
		fmt.Fprintf(&buf, "  status %d:     %d\n", c, s.ByStatus[c])
	}
	fmt.Fprintf(&buf, "Duration:        %v\n", elapsed.Round(time.Millisecond))
	fmt.Fprintf(&buf, "Throughput:      %.2f req/s (measured)\n", rps)
	fmt.Fprintf(&buf, "Latency p50/p90/p99/max: %v / %v / %v / %v\n",
		s.Percentile(50), s.Percentile(90), s.Percentile(99), s.Percentile(100))
	if len(s.ByBackend) > 0 {
		fmt.Fprintln(&buf, "Backend distribution (2xx, needs nexus -expose-backend-header):")
		names := make([]string, 0, len(s.ByBackend))
		for b := range s.ByBackend {
			names = append(names, b)
		}
		sort.Strings(names)
		for _, b := range names {
			fmt.Fprintf(&buf, "  %-30s %d (%.1f%%)\n", b, s.ByBackend[b], pct(s.ByBackend[b], s.Success))
		}
	}
	fmt.Fprintln(&buf, "==============================================")
	_, err := w.Write(buf.Bytes())
	return err
}

// maxRate keeps the ticker interval (one second divided by the rate) above
// zero; anything faster is effectively unlimited anyway.
const maxRate = 1_000_000

// Run executes the test and prints per-request lines if cfg.Verbose.
func Run(cfg Config, out io.Writer) (*Summary, error) {
	if cfg.Requests < 1 || cfg.Workers < 1 || cfg.Rate < 0 || cfg.Rate > maxRate {
		return nil, fmt.Errorf("requests and workers must be at least 1 and rate between 0 and %d (got %d, %d, %d)", maxRate, cfg.Requests, cfg.Workers, cfg.Rate)
	}
	tr := &http.Transport{MaxIdleConnsPerHost: cfg.Workers}
	defer tr.CloseIdleConnections()
	client := &http.Client{Timeout: cfg.Timeout, Transport: tr}

	jobs := make(chan int)
	results := make(chan Result)
	var wg sync.WaitGroup
	for i := 0; i < cfg.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range jobs {
				r := send(client, cfg.URL)
				if cfg.Verbose {
					if r.Err != nil {
						_, _ = fmt.Fprintf(out, "[%d] error: %v\n", n, r.Err)
					} else {
						_, _ = fmt.Fprintf(out, "[%d] status=%d backend=%s latency=%v\n", n, r.Status, r.Backend, r.Latency)
					}
				}
				results <- r
			}
		}()
	}
	go func() {
		var tick <-chan time.Time
		if cfg.Rate > 0 {
			t := time.NewTicker(time.Second / time.Duration(cfg.Rate))
			defer t.Stop()
			tick = t.C
		}
		for i := 1; i <= cfg.Requests; i++ {
			if tick != nil && i > 1 {
				<-tick
			}
			jobs <- i
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()

	s := &Summary{}
	for r := range results {
		s.Add(r)
	}
	return s, nil
}

func send(c *http.Client, url string) Result {
	start := time.Now()
	resp, err := c.Get(url)
	if err != nil {
		return Result{Err: err, Latency: time.Since(start)}
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return Result{Status: resp.StatusCode, Backend: resp.Header.Get("X-Backend-Server"), Latency: time.Since(start)}
}

func main() {
	var cfg Config
	flag.StringVar(&cfg.URL, "url", "http://localhost:8000", "target URL")
	flag.IntVar(&cfg.Requests, "n", 100, "number of requests")
	flag.IntVar(&cfg.Workers, "workers", 10, "concurrent workers (1 = sequential)")
	flag.IntVar(&cfg.Rate, "rate", 0, "requests per second across all workers (0 = unlimited)")
	flag.DurationVar(&cfg.Timeout, "timeout", 5*time.Second, "per-request timeout")
	flag.BoolVar(&cfg.Verbose, "v", false, "print every request")
	flag.Parse()

	fmt.Printf("Target %s: %d requests, %d workers, rate %s\n", cfg.URL, cfg.Requests, cfg.Workers, rateText(cfg.Rate))
	start := time.Now()
	s, err := Run(cfg, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "loadtest:", err)
		os.Exit(2)
	}
	if err := s.Report(os.Stdout, time.Since(start)); err != nil {
		fmt.Fprintln(os.Stderr, "loadtest:", err)
		os.Exit(2)
	}
	if s.Failed > 0 {
		os.Exit(1)
	}
}

func rateText(r int) string {
	if r == 0 {
		return "unlimited"
	}
	return fmt.Sprintf("%d/s", r)
}
