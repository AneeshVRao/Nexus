# Latency-aware balancing and chaos lab: implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Pluggable balancing algorithms (round-robin, smooth weighted round-robin, least-requests, P2C with peak-EWMA), a retry budget, and a chaos lab that measures each algorithm against failure scenarios.

**Architecture:** A new `internal/balance` package defines `Picker`; `pool.ServerPool` keeps eligibility (alive, not excluded) and delegates the choice to its picker; the proxy reports each attempt's outcome back with `Done`. `internal/chaos` is a misbehaving backend, `internal/loadgen` is the load tester's engine (moved out of `cmd/loadtest`), and `internal/lab` wires chaos backends, an in-process Nexus and loadgen into scenario runs.

**Tech Stack:** Go 1.25+, standard library only.

**Spec:** `docs/superpowers/specs/2026-12-17-latency-aware-design.md`

## Global Constraints

- Standard library only; `go.mod` keeps no `require` lines.
- `go 1.25.0` stays the minimum; CI tests it.
- Default algorithm stays `round-robin` unless Task 11's numbers justify a change, written down with the numbers.
- Every commit authored and committed as `AneeshVRao <aneeshvrao2017@gmail.com>`; no Co-Authored-By or Claude trailer.
- Before each commit: `gofmt -l .` empty, `go vet ./...`, `staticcheck ./...`, `golangci-lint run ./...` clean, `go test -race -count=1 ./...` passing.

## Review Focus

1. A pool where every backend has the same EWMA (cold start): P2C must still spread load, not pin one backend. Test in Task 5.
2. A slow backend that recovers must get traffic again (decay on read), not be starved forever. Test in Task 5.
3. Weight 0, negative or non-numeric weights are rejected at startup with the setting named. Test in Task 1.
4. A retry budget under low traffic must still allow some retries (the per-second floor), so a quiet service still fails over. Test in Task 7.
5. Excluded or ejected backends are never picked by any algorithm, including on retries. Shared test table in Task 2, run against every picker.

---

### Task 1: Backend weights

**Files:** Modify `internal/backend/backend.go`, `internal/config/config.go`, `internal/app/app.go`; tests in `internal/backend/backend_test.go`, `internal/config/config_test.go`.

**Interfaces:** Produces `Backend.Weight int` (≥1, default 1); `config.BackendSpec{URL string; Weight int}`; `Config.Backends []BackendSpec`; `backend.New(rawURL string, weight int, transport http.RoundTripper)`.

- [ ] Test `TestParseBackendsWithWeights`: `-backends "http://a:1;weight=3,http://b:2"` gives `[{http://a:1 3} {http://b:2 1}]`.
- [ ] Test `TestRejectsBadWeights`: `;weight=0`, `;weight=-1`, `;weight=x`, `;bogus=1` each fail `Load` with an error containing `weight` or the bad parameter.
- [ ] Run, see them fail; implement; run full suite; commit "Let backends carry a weight".

### Task 2: Picker interface and round-robin

**Files:** Create `internal/balance/balance.go`, `internal/balance/roundrobin.go`, `internal/balance/balance_test.go`. Modify `internal/pool/pool.go`, `internal/proxy/proxy.go`.

**Interfaces:**
- `type Picker interface { Pick(all []*backend.Backend, eligible func(*backend.Backend) bool) *backend.Backend; Done(b *backend.Backend, d time.Duration, failed bool) }`
- `func New(name string, backends []*backend.Backend, opts Options) (Picker, error)`; names `round-robin`, `weighted-round-robin`, `least-requests`, `p2c-ewma`; unknown name is an error.
- `type Options struct { Now func() time.Time; Rand func(n int) int; Decay time.Duration }` (defaults `time.Now`, `math/rand/v2.IntN`, 10 s).
- `pool.Options.Picker balance.Picker` (nil means round-robin). `NextPeer` keeps its signature. New `(*ServerPool).Done(b, d, failed)` forwards to the picker.
- Proxy calls `pool.Done(peer, attemptDuration, failed)` after every attempt; `failed` is true for transport errors and 502/503/504.

- [ ] Test `TestEveryPickerSkipsIneligible` (table over all four names, added to as pickers land): with backends A, B, C and B ineligible, 300 picks never return B; with all ineligible, `Pick` returns nil.
- [ ] Existing pool and proxy tests pass unchanged with round-robin moved into `balance`.
- [ ] Commit "Move backend selection behind a Picker interface".

### Task 3: Smooth weighted round-robin

**Files:** `internal/balance/weighted.go`, tests in `balance_test.go`.

- [ ] Test `TestWeightedRoundRobinIsSmooth`: weights 5,1,1 give exactly the sequence `a a b a c a a` per 7 picks (NGINX's smooth WRR), and 7,000 picks split exactly 5,000/1,000/1,000.
- [ ] Test: an ineligible heavy backend's share goes to the others.
- [ ] Algorithm (NGINX): each pick, every eligible backend's `current += weight`; choose the largest `current`; subtract the total eligible weight from the chosen one. Mutex-guarded.
- [ ] Commit "Add smooth weighted round-robin".

### Task 4: Least-requests

**Files:** `internal/balance/leastrequests.go`, tests.

- [ ] Test `TestLeastRequestsPrefersIdleBackend`: after 3 un-`Done` picks of A... the picker returns the backend with fewest in-flight; ties broken by `Rand`.
- [ ] Test: `Done` decrements; in-flight never goes negative.
- [ ] `Pick` increments the chosen backend's in-flight counter (atomic). Expose `InFlight(b) int64` through optional interface `Stats` (Task 6).
- [ ] Commit "Add least-requests balancing".

### Task 5: Power of two choices with peak-EWMA

**Files:** `internal/balance/p2c.go`, tests.

- [ ] Test `TestP2CAvoidsSlowBackend`: fake clock; A and B report 10 ms, C reports 200 ms for 200 rounds; then over 1,000 picks C gets under 10%.
- [ ] Test `TestP2CColdStartSpreads`: no samples yet, 3,000 picks give each of 3 backends between 25% and 42%.
- [ ] Test `TestP2CSlowBackendRecovers`: after C is slow, advance the fake clock by 60 s with no samples for C; C's share over the next 1,000 picks rises above 20%.
- [ ] Test: a failed attempt raises cost more than a fast success (failed sample = `d + 1s`).
- [ ] Cost = `decayed(ewma) * (inflight + 1)`; `decayed` applies `exp(-elapsed/Decay)` on read without storing. Observe: if sample > ewma then ewma = sample (peak), else ewma = ewma*w + sample*(1-w) with `w = exp(-elapsed/Decay)`. Two distinct eligible backends picked with `Rand`; one eligible backend is returned directly.
- [ ] Commit "Add P2C with peak-EWMA latency".

### Task 6: Wire the algorithm flag and its metrics

**Files:** `internal/config`, `internal/app`, `internal/metrics`, README.

**Interfaces:** flag `-lb-algorithm` (env `NEXUS_LB_ALGORITHM`), default `round-robin`, validated against `balance.Names()`. Optional `balance.Stats` interface: `InFlight(b) int64` and `LatencyEstimate(b) (time.Duration, bool)`.

- [ ] Test (config): unknown algorithm fails `Load` naming `lb-algorithm`.
- [ ] Test (metrics): with a `Stats` picker, `/metrics` shows `nexus_backend_inflight{backend}` and `nexus_backend_latency_ewma_seconds{backend}`.
- [ ] Test (app): end-to-end request succeeds with each algorithm name.
- [ ] Commit "Choose the balancing algorithm with -lb-algorithm".

### Task 7: Retry budget

**Files:** Create `internal/proxy/budget.go`, `budget_test.go`; modify `proxy.go`, config, metrics.

**Interfaces:** `newRetryBudget(percent int, minPerSecond int, window time.Duration, now func() time.Time) *retryBudget`; `(*retryBudget).request()`, `(*retryBudget).tryRetry() bool`. `proxy.Options.RetryBudgetPercent` (default 20), `RetryBudgetMinPerSecond` (default 10). Flags `-retry-budget-percent`, `-retry-budget-min-per-second`. `Observer.ObserveRetryRefused()`; metric `nexus_retries_refused_total`.

- [ ] Test `TestBudgetAllowsFloorWhenQuiet`: no requests, 10 retries in one second allowed, the 11th refused (window 1 s for the test).
- [ ] Test `TestBudgetScalesWithTraffic`: 1,000 requests in the window allow 10 + 200 retries.
- [ ] Test `TestBudgetWindowSlides`: after the window passes, the count resets.
- [ ] Test (proxy): with budget percent 0 and floor 0, a GET to a dead backend is not retried and the result is 502 with `attempts=1`.
- [ ] Ten 1-second buckets in a ring; allowed retries = `minPerSecond*windowSeconds + percent*requests/100`.
- [ ] Commit "Cap retries with a retry budget".

### Task 8: Load generator package

**Files:** Move `cmd/loadtest/main.go` logic to `internal/loadgen/loadgen.go` (+ tests); `cmd/loadtest/main.go` keeps flags only.

**Interfaces:** `loadgen.Config`, `loadgen.Run(Config, io.Writer) (*Summary, error)`, `Summary.Percentile(p float64) time.Duration`, `Summary.Report(io.Writer, time.Duration) error`, plus `Summary.Elapsed time.Duration` set by `Run`.

- [ ] Existing load tester tests move and pass; `go run ./cmd/loadtest -h` unchanged.
- [ ] Commit "Move the load generator into a package".

### Task 9: Chaos backend

**Files:** Create `internal/chaos/chaos.go`, `chaos_test.go`, `cmd/chaosbackend/main.go`.

**Interfaces:** `chaos.Settings{Latency, Jitter time.Duration; ErrorRate, HangRate float64}`; `chaos.New(name string, s Settings, seed uint64) *Handler`; `(*Handler).Set(Settings)`; `Handler` serves `GET /_chaos` (JSON settings), `PUT /_chaos` (JSON replace), everything else answers 200 `name` after the latency, 500 at `ErrorRate`, or hangs until the client goes away at `HangRate`. Flags `-listen -name -latency -jitter -error-rate -hang-rate -seed`.

- [ ] Tests: latency respected (±20 ms), error rate 0.5 over 1,000 requests gives 400 to 600 errors with a fixed seed, hang ends when the request context is cancelled, `PUT /_chaos` changes behaviour, invalid rates (<0 or >1) rejected with 400.
- [ ] Commit "Add a chaos backend for failure experiments".

### Task 10: The lab

**Files:** Create `internal/lab/lab.go`, `lab_test.go`, `cmd/nexuslab/main.go`.

**Interfaces:** `lab.Scenario{Name string; Settings []chaos.Settings}`; `lab.Scenarios()` returns `healthy` (3 × 5 ms), `one-slow` (two at 5 ms, one at 100 ms), `one-flaky` (one with 30% errors), `one-hung` (one with 20% hangs); `lab.Run(ctx, sc Scenario, algorithm string, opts RunOptions) (Result, error)`; `RunOptions{Requests, Workers int; Seed uint64}`; `Result{Algorithm, Scenario string; RPS, ErrorRate float64; P50, P99 time.Duration}`; `lab.Markdown([]Result) string`. Flags `-requests -workers -runs -algorithms -scenarios -seed`; `-runs` repeats and reports the median of each figure.

- [ ] Test `TestLabRunsEveryAlgorithmOnHealthyScenario`: tiny run (200 requests) per algorithm, zero errors.
- [ ] Test `TestMarkdownTable`: fixed results render the exact expected table.
- [ ] Nexus runs in-process via `app.New` on `127.0.0.1:0`, access log off.
- [ ] CI runs `go run ./cmd/nexuslab -requests 500 -runs 1` as a smoke test.
- [ ] Commit "Add nexuslab to compare algorithms under failure".

### Task 11: Measure, document, decide

**Files:** `docs/benchmarks.md`, README (Algorithms section, Performance section, flag table), `.github/workflows/ci.yml` (add golangci-lint and the lab smoke test).

- [ ] Run `go run ./cmd/nexuslab -requests 20000 -workers 64 -runs 3`; paste the table and the machine description into `docs/benchmarks.md`, including any scenario where `p2c-ewma` is not best.
- [ ] Acceptance: in `one-slow`, `p2c-ewma` p99 is below half of `round-robin` p99. If not, investigate before writing docs.
- [ ] Decide the default from the numbers; record it in `docs/benchmarks.md`.
- [ ] Commit "Document algorithms and lab results".

### Task 12: Whole-branch review

- [ ] `superpowers:requesting-code-review` over `fix/audit-remediation..feat/latency-aware`; fix Critical and Important findings with tests; push.
