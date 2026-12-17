// Command chaosbackend runs an HTTP backend that misbehaves on purpose, for
// trying Nexus against slow, failing and hanging servers. Change its
// behaviour while it runs:
//
//	curl -X PUT localhost:8081/_chaos -d '{"latency":"200ms","error_rate":0.1}'
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/AneeshVRao/Nexus/internal/chaos"
)

func main() {
	if err := run(os.Args[1:], os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "chaosbackend:", err)
		os.Exit(2)
	}
}

func run(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("chaosbackend", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", ":8081", "address to listen on")
	name := fs.String("name", "", "name returned in each response (default: the listen address)")
	var s chaos.Settings
	fs.DurationVar(&s.Latency, "latency", 0, "delay added to every answered request")
	fs.DurationVar(&s.Jitter, "jitter", 0, "random extra delay, up to this much")
	fs.Float64Var(&s.ErrorRate, "error-rate", 0, "share of requests answered with 500 (0-1)")
	fs.Float64Var(&s.HangRate, "hang-rate", 0, "share of requests never answered (0-1)")
	seed := fs.Uint64("seed", uint64(time.Now().UnixNano()), "random seed, for repeatable runs")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := s.Validate(); err != nil {
		return err
	}
	if *name == "" {
		*name = *listen
	}
	srv := &http.Server{
		Addr:              *listen,
		Handler:           chaos.New(*name, s, *seed),
		ReadHeaderTimeout: 5 * time.Second,
	}
	_, _ = fmt.Fprintf(stderr, "chaosbackend %s on %s: latency=%v jitter=%v error-rate=%g hang-rate=%g\n", *name, *listen, s.Latency, s.Jitter, s.ErrorRate, s.HangRate)
	return srv.ListenAndServe()
}
