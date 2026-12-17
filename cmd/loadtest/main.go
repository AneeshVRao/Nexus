// Command loadtest sends HTTP requests to a target and reports outcomes,
// latency percentiles and measured throughput. Only 2xx responses count as
// successes.
//
// For serious benchmarks prefer an established tool (hey, vegeta, k6);
// this one is for quick checks of Nexus behaviour.
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/AneeshVRao/Nexus/internal/loadgen"
)

func main() {
	var cfg loadgen.Config
	flag.StringVar(&cfg.URL, "url", "http://localhost:8000", "target URL")
	flag.IntVar(&cfg.Requests, "n", 100, "number of requests")
	flag.IntVar(&cfg.Workers, "workers", 10, "concurrent workers (1 = sequential)")
	flag.IntVar(&cfg.Rate, "rate", 0, "requests per second across all workers (0 = unlimited)")
	flag.DurationVar(&cfg.Timeout, "timeout", 5*time.Second, "per-request timeout")
	flag.BoolVar(&cfg.Verbose, "v", false, "print every request")
	flag.Parse()

	fmt.Printf("Target %s: %d requests, %d workers, rate %s\n", cfg.URL, cfg.Requests, cfg.Workers, rateText(cfg.Rate))
	s, err := loadgen.Run(cfg, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "loadtest:", err)
		os.Exit(2)
	}
	if err := s.Report(os.Stdout, s.Elapsed); err != nil {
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
