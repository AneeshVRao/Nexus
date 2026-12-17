package lab

import (
	"context"
	"testing"
	"time"

	"github.com/AneeshVRao/Nexus/internal/balance"
)

func TestScenariosAreTheFourFromTheDesign(t *testing.T) {
	var names []string
	for _, s := range Scenarios() {
		names = append(names, s.Name)
		if len(s.Backends) != 3 {
			t.Errorf("%s has %d backends, want 3", s.Name, len(s.Backends))
		}
	}
	want := "healthy one-slow one-flaky one-hung"
	if got := join(names); got != want {
		t.Fatalf("scenarios = %q, want %q", got, want)
	}
}

func join(s []string) string {
	out := ""
	for i, x := range s {
		if i > 0 {
			out += " "
		}
		out += x
	}
	return out
}

func TestLabRunsEveryAlgorithmOnHealthyScenario(t *testing.T) {
	sc, ok := ScenarioByName("healthy")
	if !ok {
		t.Fatal("no healthy scenario")
	}
	for _, alg := range balance.Names() {
		t.Run(alg, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			r, err := Run(ctx, sc, alg, RunOptions{Requests: 200, Workers: 8, Seed: 1})
			if err != nil {
				t.Fatal(err)
			}
			if r.Algorithm != alg || r.Scenario != "healthy" || r.Requests != 200 {
				t.Fatalf("result labels wrong: %+v", r)
			}
			if r.ErrorRate != 0 || r.RPS <= 0 || r.P50 <= 0 || r.P99 < r.P50 {
				t.Fatalf("healthy run looks wrong: %+v", r)
			}
		})
	}
}

func TestOneFlakyScenarioShowsErrorsWithRoundRobin(t *testing.T) {
	sc, _ := ScenarioByName("one-flaky")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, err := Run(ctx, sc, "round-robin", RunOptions{Requests: 600, Workers: 8, Seed: 1})
	if err != nil {
		t.Fatal(err)
	}
	// One backend in three fails 30% of its requests with 500, which Nexus
	// passes through (500 is the application's answer): about 10% overall.
	if r.ErrorRate < 0.05 || r.ErrorRate > 0.15 {
		t.Fatalf("error rate %.3f, want about 0.10", r.ErrorRate)
	}
}

func TestMarkdownTable(t *testing.T) {
	results := []Result{
		{Scenario: "healthy", Algorithm: "round-robin", Requests: 1000, RPS: 9876.4, ErrorRate: 0, P50: 5200 * time.Microsecond, P99: 12340 * time.Microsecond},
		{Scenario: "one-slow", Algorithm: "p2c-ewma", Requests: 1000, RPS: 512.04, ErrorRate: 0.0125, P50: 5 * time.Millisecond, P99: 101500 * time.Microsecond},
	}
	want := "| Scenario | Algorithm | Requests/s | Errors | p50 | p99 |\n" +
		"|---|---|---:|---:|---:|---:|\n" +
		"| healthy | round-robin | 9876 | 0.00% | 5.2 ms | 12.3 ms |\n" +
		"| one-slow | p2c-ewma | 512 | 1.25% | 5.0 ms | 101.5 ms |\n"
	if got := Markdown(results); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestMedianTakesEachFigureSeparately(t *testing.T) {
	runs := []Result{
		{Scenario: "s", Algorithm: "a", Requests: 10, RPS: 100, ErrorRate: 0.3, P50: 3 * time.Millisecond, P99: 30 * time.Millisecond},
		{Scenario: "s", Algorithm: "a", Requests: 10, RPS: 300, ErrorRate: 0.1, P50: 1 * time.Millisecond, P99: 10 * time.Millisecond},
		{Scenario: "s", Algorithm: "a", Requests: 10, RPS: 200, ErrorRate: 0.2, P50: 2 * time.Millisecond, P99: 50 * time.Millisecond},
	}
	m := Median(runs)
	if m.RPS != 200 || m.ErrorRate != 0.2 || m.P50 != 2*time.Millisecond || m.P99 != 30*time.Millisecond || m.Scenario != "s" {
		t.Fatalf("median = %+v", m)
	}
}
