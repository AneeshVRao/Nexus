// Package config loads Nexus settings from command-line flags and
// NEXUS_* environment variables. Flags win over the environment, which wins
// over the defaults.
package config

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AneeshVRao/Nexus/internal/backend"
	"github.com/AneeshVRao/Nexus/internal/balance"
)

// BackendSpec is one entry of -backends: a URL and its balancing weight.
type BackendSpec struct {
	URL    string
	Weight int
}

// Config holds every runtime setting.
type Config struct {
	Listen      string
	AdminListen string
	Backends    []BackendSpec

	HealthPath     string
	HealthInterval time.Duration
	HealthTimeout  time.Duration
	HealthFall     int
	HealthRise     int

	LBAlgorithm string

	FailureThreshold   int
	MaxEjectionPercent int
	MaxAttempts        int

	RetryBudgetPercent      int
	RetryBudgetMinPerSecond int

	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	MaxHeaderBytes    int
	RequestTimeout    time.Duration
	ShutdownTimeout   time.Duration

	UpstreamDialTimeout           time.Duration
	UpstreamResponseHeaderTimeout time.Duration
	MaxIdleConnsPerHost           int

	AccessLog           bool
	LogFormat           string
	LogLevel            string
	ExposeBackendHeader bool
}

// Load parses args (without the program name) and the environment, read
// through lookupEnv (os.LookupEnv in production).
func Load(args []string, lookupEnv func(string) (string, bool)) (*Config, error) {
	c := &Config{}
	var backends string
	fs := newFlagSet(c, &backends)
	fs.SetOutput(io.Discard)

	var envErr error
	fs.VisitAll(func(f *flag.Flag) {
		name := EnvName(f.Name)
		if v, ok := lookupEnv(name); ok {
			if err := fs.Set(f.Name, v); err != nil {
				envErr = errors.Join(envErr, fmt.Errorf("%s=%q: %w", name, v, err))
			}
		}
	})
	if envErr != nil {
		return nil, envErr
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	var parseErrs []error
	for _, b := range strings.Split(backends, ",") {
		if b = strings.TrimSpace(b); b != "" {
			spec, err := parseBackendSpec(b)
			if err != nil {
				parseErrs = append(parseErrs, err)
				continue
			}
			c.Backends = append(c.Backends, spec)
		}
	}
	if len(parseErrs) > 0 {
		return nil, errors.Join(parseErrs...)
	}
	return c, c.Validate()
}

// parseBackendSpec reads "url" or "url;weight=N" (N >= 1).
func parseBackendSpec(s string) (BackendSpec, error) {
	parts := strings.Split(s, ";")
	spec := BackendSpec{URL: strings.TrimSpace(parts[0]), Weight: 1}
	for _, p := range parts[1:] {
		key, val, ok := strings.Cut(strings.TrimSpace(p), "=")
		if key != "weight" {
			return spec, fmt.Errorf("backend %q: unknown parameter %q (only weight is supported)", s, key)
		}
		w, err := strconv.Atoi(val)
		if !ok || err != nil || w < 1 {
			return spec, fmt.Errorf("backend %q: weight must be a whole number of at least 1, got %q", s, val)
		}
		spec.Weight = w
	}
	return spec, nil
}

// EnvName maps a flag name to its environment variable, e.g.
// "health-path" to "NEXUS_HEALTH_PATH".
func EnvName(flagName string) string {
	return "NEXUS_" + strings.ToUpper(strings.ReplaceAll(flagName, "-", "_"))
}

// Validate checks ranges and backend URLs.
func (c *Config) Validate() error {
	var errs []error
	if len(c.Backends) == 0 {
		errs = append(errs, errors.New("at least one backend is required"))
	}
	seen := map[string]bool{}
	for _, b := range c.Backends {
		u, err := backend.ParseURL(b.URL)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if b.Weight < 1 {
			errs = append(errs, fmt.Errorf("backend %q: weight must be at least 1, got %d", b.URL, b.Weight))
		}
		if seen[u.String()] {
			errs = append(errs, fmt.Errorf("backend %q listed twice", b.URL))
		}
		seen[u.String()] = true
	}
	if !strings.HasPrefix(c.HealthPath, "/") {
		errs = append(errs, fmt.Errorf("health-path %q must start with /", c.HealthPath))
	}
	for name, v := range map[string]int{"health-fall": c.HealthFall, "health-rise": c.HealthRise, "failure-threshold": c.FailureThreshold, "max-attempts": c.MaxAttempts} {
		if v < 1 {
			errs = append(errs, fmt.Errorf("%s must be at least 1, got %d", name, v))
		}
	}
	if c.RetryBudgetPercent < 0 || c.RetryBudgetMinPerSecond < 0 {
		errs = append(errs, fmt.Errorf("retry-budget-percent and retry-budget-min-per-second must not be negative, got %d and %d", c.RetryBudgetPercent, c.RetryBudgetMinPerSecond))
	}
	if c.MaxEjectionPercent < 1 || c.MaxEjectionPercent > 100 {
		errs = append(errs, fmt.Errorf("max-ejection-percent must be 1-100, got %d", c.MaxEjectionPercent))
	}
	if c.MaxHeaderBytes < 1 || c.MaxIdleConnsPerHost < 1 {
		errs = append(errs, errors.New("max-header-bytes and max-idle-conns-per-host must be positive"))
	}
	for name, d := range map[string]time.Duration{
		"health-interval": c.HealthInterval, "health-timeout": c.HealthTimeout,
		"read-header-timeout": c.ReadHeaderTimeout, "idle-timeout": c.IdleTimeout,
		"upstream-dial-timeout": c.UpstreamDialTimeout, "upstream-header-timeout": c.UpstreamResponseHeaderTimeout,
		"shutdown-timeout": c.ShutdownTimeout,
	} {
		if d <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive, got %v", name, d))
		}
	}
	for name, d := range map[string]time.Duration{"read-timeout": c.ReadTimeout, "write-timeout": c.WriteTimeout, "request-timeout": c.RequestTimeout} {
		if d < 0 {
			errs = append(errs, fmt.Errorf("%s must not be negative, got %v", name, d))
		}
	}
	if !slices.Contains(balance.Names(), c.LBAlgorithm) {
		errs = append(errs, fmt.Errorf("lb-algorithm must be one of %s, got %q", strings.Join(balance.Names(), ", "), c.LBAlgorithm))
	}
	switch c.LogFormat {
	case "text", "json":
	default:
		errs = append(errs, fmt.Errorf("log-format must be text or json, got %q", c.LogFormat))
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Errorf("log-level must be debug, info, warn or error, got %q", c.LogLevel))
	}
	return errors.Join(errs...)
}

// Usage writes the flag list to w.
func Usage(w io.Writer) error {
	var buf bytes.Buffer
	buf.WriteString("Usage: nexus [flags]\n")
	buf.WriteString("Every flag can also be set as an environment variable, e.g. -health-path as NEXUS_HEALTH_PATH.\n")
	buf.WriteString("Flags win over the environment.\n")
	var c Config
	var b string
	fs := newFlagSet(&c, &b)
	fs.SetOutput(&buf)
	fs.PrintDefaults()
	_, err := w.Write(buf.Bytes())
	return err
}

// newFlagSet defines every flag on c; backends receives the raw list.
func newFlagSet(c *Config, backends *string) *flag.FlagSet {
	fs := flag.NewFlagSet("nexus", flag.ContinueOnError)
	fs.StringVar(&c.Listen, "listen", ":8000", "address for client traffic")
	fs.StringVar(&c.AdminListen, "admin-listen", "", "address for /healthz and /metrics (empty disables)")
	fs.StringVar(backends, "backends", "http://localhost:8081,http://localhost:8082,http://localhost:8083", "comma-separated backend URLs; add ;weight=N to weight one (weighted algorithms only)")

	fs.StringVar(&c.HealthPath, "health-path", "/", "path probed on each backend; 2xx/3xx passes")
	fs.DurationVar(&c.HealthInterval, "health-interval", 10*time.Second, "time between health-check rounds")
	fs.DurationVar(&c.HealthTimeout, "health-timeout", 2*time.Second, "timeout for one probe")
	fs.IntVar(&c.HealthFall, "health-fall", 2, "consecutive failed probes before a backend goes down")
	fs.IntVar(&c.HealthRise, "health-rise", 2, "consecutive good probes before a backend comes back")

	fs.StringVar(&c.LBAlgorithm, "lb-algorithm", "round-robin", "balancing algorithm: "+strings.Join(balance.Names(), ", "))

	fs.IntVar(&c.FailureThreshold, "failure-threshold", 3, "consecutive failed requests before passive ejection")
	fs.IntVar(&c.MaxEjectionPercent, "max-ejection-percent", 50, "most of the pool passive failures may eject (1-100)")
	fs.IntVar(&c.MaxAttempts, "max-attempts", 3, "backends one idempotent request may try")
	fs.IntVar(&c.RetryBudgetPercent, "retry-budget-percent", 20, "retries allowed as a percentage of requests over the last 10s")
	fs.IntVar(&c.RetryBudgetMinPerSecond, "retry-budget-min-per-second", 10, "retries per second always allowed, so failover works under light traffic")

	fs.DurationVar(&c.ReadHeaderTimeout, "read-header-timeout", 5*time.Second, "time allowed to read request headers")
	fs.DurationVar(&c.ReadTimeout, "read-timeout", 30*time.Second, "time allowed to read a whole request (0 disables)")
	fs.DurationVar(&c.WriteTimeout, "write-timeout", 60*time.Second, "time allowed to write a response (0 disables)")
	fs.DurationVar(&c.IdleTimeout, "idle-timeout", 120*time.Second, "keep-alive idle time per client connection")
	fs.IntVar(&c.MaxHeaderBytes, "max-header-bytes", 1<<20, "largest accepted request header block")
	fs.DurationVar(&c.RequestTimeout, "request-timeout", 60*time.Second, "deadline for one proxied request, retries included (0 disables)")
	fs.DurationVar(&c.ShutdownTimeout, "shutdown-timeout", 30*time.Second, "time allowed to drain connections on shutdown")

	fs.DurationVar(&c.UpstreamDialTimeout, "upstream-dial-timeout", 5*time.Second, "backend connect timeout")
	fs.DurationVar(&c.UpstreamResponseHeaderTimeout, "upstream-header-timeout", 10*time.Second, "time a backend has to send response headers")
	fs.IntVar(&c.MaxIdleConnsPerHost, "max-idle-conns-per-host", 64, "keep-alive connections kept per backend")

	fs.BoolVar(&c.AccessLog, "access-log", true, "log one line per request")
	fs.StringVar(&c.LogFormat, "log-format", "text", "log format: text or json")
	fs.StringVar(&c.LogLevel, "log-level", "info", "log level: debug, info, warn or error")
	fs.BoolVar(&c.ExposeBackendHeader, "expose-backend-header", false, "add X-Backend-Server to responses (debugging only)")

	return fs
}
