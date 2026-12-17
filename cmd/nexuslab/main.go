// Command nexuslab compares Nexus's balancing algorithms against
// misbehaving backends and prints a Markdown table. Everything runs on
// loopback in one process: three chaos backends and Nexus per run.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"

	"github.com/AneeshVRao/Nexus/internal/balance"
	"github.com/AneeshVRao/Nexus/internal/lab"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "nexuslab:", err)
		os.Exit(2)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("nexuslab", flag.ContinueOnError)
	fs.SetOutput(stderr)
	requests := fs.Int("requests", 20000, "requests per run")
	workers := fs.Int("workers", 64, "concurrent clients")
	runs := fs.Int("runs", 3, "runs per scenario and algorithm; the table shows the median of each figure")
	algorithms := fs.String("algorithms", strings.Join(balance.Names(), ","), "comma-separated algorithms")
	scenarios := fs.String("scenarios", "healthy,one-slow,one-flaky,one-hung", "comma-separated scenarios")
	seed := fs.Uint64("seed", 1, "random seed for the chaos backends")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *requests < 1 || *workers < 1 || *runs < 1 {
		return errors.New("requests, workers and runs must be at least 1")
	}
	var scs []lab.Scenario
	for _, name := range strings.Split(*scenarios, ",") {
		sc, ok := lab.ScenarioByName(strings.TrimSpace(name))
		if !ok {
			return fmt.Errorf("unknown scenario %q", name)
		}
		scs = append(scs, sc)
	}
	algs := strings.Split(*algorithms, ",")
	for i, a := range algs {
		algs[i] = strings.TrimSpace(a)
		if !contains(balance.Names(), algs[i]) {
			return fmt.Errorf("unknown algorithm %q (want one of %s)", algs[i], strings.Join(balance.Names(), ", "))
		}
	}

	var results []lab.Result
	for _, sc := range scs {
		for _, alg := range algs {
			var rs []lab.Result
			for i := 0; i < *runs; i++ {
				r, err := lab.Run(ctx, sc, alg, lab.RunOptions{Requests: *requests, Workers: *workers, Seed: *seed + uint64(i)})
				if err != nil {
					return fmt.Errorf("%s/%s: %w", sc.Name, alg, err)
				}
				_, _ = fmt.Fprintf(stderr, "%s %s run %d: %.0f req/s, %.2f%% errors, p99 %v\n", sc.Name, alg, i+1, r.RPS, r.ErrorRate*100, r.P99)
				rs = append(rs, r)
			}
			results = append(results, lab.Median(rs))
		}
	}
	_, err := fmt.Fprintf(stdout, "%d requests per run, %d workers, median of %d runs, %s/%s, %d CPUs\n\n%s",
		*requests, *workers, *runs, runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), lab.Markdown(results))
	return err
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
