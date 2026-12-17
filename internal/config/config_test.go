package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestDefaults(t *testing.T) {
	c, err := Load(nil, env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":8000" || len(c.Backends) != 3 || c.Backends[0] != (BackendSpec{URL: "http://localhost:8081", Weight: 1}) {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if c.ReadHeaderTimeout <= 0 || c.IdleTimeout <= 0 || c.UpstreamResponseHeaderTimeout <= 0 || c.MaxIdleConnsPerHost < 16 {
		t.Fatalf("timeouts and pool sizes must be on by default: %+v", c)
	}
	if c.ExposeBackendHeader {
		t.Fatal("backend header must be off by default")
	}
}

func TestFlagsOverrideEnvOverrideDefaults(t *testing.T) {
	e := env(map[string]string{
		"NEXUS_LISTEN":          ":9000",
		"NEXUS_BACKENDS":        "http://a:1, http://b:2",
		"NEXUS_HEALTH_INTERVAL": "3s",
	})
	c, err := Load([]string{"-listen", ":9100"}, e)
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":9100" {
		t.Errorf("Listen = %q, want the flag value", c.Listen)
	}
	if strings.Join(urls(c.Backends), ",") != "http://a:1,http://b:2" {
		t.Errorf("Backends = %v, want env value trimmed", c.Backends)
	}
	if c.HealthInterval != 3*time.Second {
		t.Errorf("HealthInterval = %v, want 3s from env", c.HealthInterval)
	}
}

func TestRejectsInvalidValues(t *testing.T) {
	cases := map[string][]string{
		"bare host:port backend": {"-backends", "localhost:8081"},
		"empty backend list":     {"-backends", " , "},
		"duplicate backend":      {"-backends", "http://a:1,http://a:1"},
		"bad health path":        {"-health-path", "healthz"},
		"zero fall":              {"-health-fall", "0"},
		"ejection over 100":      {"-max-ejection-percent", "150"},
		"negative timeout":       {"-read-header-timeout", "-1s"},
		"unknown log format":     {"-log-format", "xml"},
		"zero attempts":          {"-max-attempts", "0"},
		"unknown flag":           {"-nope"},
	}
	for name, args := range cases {
		if _, err := Load(args, env(nil)); err == nil {
			t.Errorf("%s: Load(%v) returned no error", name, args)
		}
	}
	if _, err := Load(nil, env(map[string]string{"NEXUS_HEALTH_INTERVAL": "soon"})); err == nil {
		t.Error("an unparsable env duration should be an error")
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errWrite }

var errWrite = errors.New("write failed")

func TestUsageReturnsWriterError(t *testing.T) {
	if err := Usage(failingWriter{}); !errors.Is(err, errWrite) {
		t.Fatalf("Usage error = %v, want %v", err, errWrite)
	}
}

func urls(specs []BackendSpec) []string {
	out := make([]string, len(specs))
	for i, s := range specs {
		out[i] = s.URL
	}
	return out
}

func TestParseBackendsWithWeights(t *testing.T) {
	c, err := Load([]string{"-backends", "http://a:1;weight=3, http://b:2"}, env(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := []BackendSpec{{URL: "http://a:1", Weight: 3}, {URL: "http://b:2", Weight: 1}}
	if len(c.Backends) != len(want) || c.Backends[0] != want[0] || c.Backends[1] != want[1] {
		t.Fatalf("Backends = %+v, want %+v", c.Backends, want)
	}
}

func TestRejectsBadWeights(t *testing.T) {
	cases := map[string]string{
		";weight=0":  "weight",
		";weight=-1": "weight",
		";weight=x":  "weight",
		";bogus=1":   "bogus",
		";weight":    "weight",
	}
	for suffix, want := range cases {
		_, err := Load([]string{"-backends", "http://a:1" + suffix}, env(nil))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want one naming %q", suffix, err, want)
		}
	}
}

func TestLBAlgorithm(t *testing.T) {
	c, err := Load(nil, env(nil))
	if err != nil || c.LBAlgorithm != "round-robin" {
		t.Fatalf("default = %q (err %v), want round-robin", c.LBAlgorithm, err)
	}
	c, err = Load(nil, env(map[string]string{"NEXUS_LB_ALGORITHM": "p2c-ewma"}))
	if err != nil || c.LBAlgorithm != "p2c-ewma" {
		t.Fatalf("env value = %q (err %v), want p2c-ewma", c.LBAlgorithm, err)
	}
	if _, err := Load([]string{"-lb-algorithm", "fastest"}, env(nil)); err == nil || !strings.Contains(err.Error(), "lb-algorithm") {
		t.Fatalf("err = %v, want one naming lb-algorithm", err)
	}
}

func TestRetryBudgetSettings(t *testing.T) {
	c, err := Load(nil, env(nil))
	if err != nil || c.RetryBudgetPercent != 20 || c.RetryBudgetMinPerSecond != 10 {
		t.Fatalf("defaults = %d%%, %d/s (err %v), want 20%%, 10/s", c.RetryBudgetPercent, c.RetryBudgetMinPerSecond, err)
	}
	for _, args := range [][]string{{"-retry-budget-percent", "-1"}, {"-retry-budget-min-per-second", "-5"}} {
		if _, err := Load(args, env(nil)); err == nil || !strings.Contains(err.Error(), "retry-budget") {
			t.Errorf("%v: err = %v, want one naming the retry-budget setting", args, err)
		}
	}
}
