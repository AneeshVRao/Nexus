# Nexus: where it could go, and the direction I picked

*17 December 2026. Written with `superpowers:brainstorming`. You asked me to make the calls myself instead of asking you, so every decision below is mine, with the reason next to it. Each one is easy to overturn.*

## Where Nexus stands now

After the remediation branch, Nexus is a correct, tested, stdlib-only HTTP load balancer:

- round-robin, retries for safe requests, and passive ejection that clients can't abuse;
- HTTP health checks with hysteresis, and timeouts on both sides;
- structured logs, Prometheus metrics, `/healthz`, Docker and CI.

That makes it a solid student project, but not yet a remarkable one. Plenty of GitHub repos are "a load balancer in Go with round-robin and health checks". What would make someone stop scrolling is depth they can see and numbers they can check.

## What "peak" means for this project

I judged every direction by four questions:

1. **Does it teach something real about distributed systems?** That's what interviews probe.
2. **Can it be proven with a number?** A claim with a reproducible benchmark beats a feature list.
3. **Does it keep Nexus's identity?** That means small, readable, standard library only, so a reviewer can read the whole thing in an evening.
4. **Can it be finished?** About 30 build iterations, done properly with tests, beats a half-built platform.

## Directions considered

### A. Mini HAProxy: feature breadth
- **What it adds:** TLS termination, rate limiting, sticky sessions, config files, hot reload, HTTP/2 to backends.
- **Upside:** every feature is useful.
- **Downside:** each one is a known solved problem. Breadth without measurement reads as a checklist, and it never catches up with real proxies.
- **Verdict:** pieces of it, not the direction.

### B. Latency-aware balancer with proof (recommended)
Make Nexus good at the problem real load balancers are judged on: **tail latency when one backend goes bad.**

- **What it adds:**
  - Pluggable balancing algorithms: round-robin, weighted round-robin, least-requests, and power-of-two-choices with a peak-EWMA latency estimate. P2C with peak-EWMA is the technique Finagle and Linkerd use.
  - A retry budget, so retries can't turn a slow-down into an outage. This is another production idea.
  - A **chaos lab**: a backend you can make slow, flaky or hung on command, plus a benchmark harness that runs every algorithm against every failure scenario and writes a results table.
- **Upside:**
  - It's a real distributed-systems lesson: round-robin keeps sending a third of the traffic to a slow server, while P2C-EWMA routes around it within seconds.
  - The proof is one table in the README, and anyone can reproduce it with one command.
  - It stays stdlib-only, and it gives you a strong story for interviews and a write-up.
- **Downside:** the benchmark needs care to be honest: fixed seeds, several runs, and stated machine limits.

### C. Service mesh or Kubernetes ingress
- **What it adds:** sidecar mode, service discovery, an xDS-like control plane.
- **Downside:** too big, it competes with Envoy and Linkerd head on, and most of the work is plumbing, not insight.
- **Verdict:** no.

### D. Distributed Nexus
- **What it adds:** several Nexus instances sharing health state over gossip, with consistent hashing.
- **Upside:** interesting.
- **Downside:** it doubles the system's complexity before the single-node story is strong.
- **Verdict:** a later chapter, if ever.

### E. Teaching tool with a live dashboard
- **What it adds:** a web page that animates request routing.
- **Upside:** eye-catching.
- **Downside:** front-end work that doesn't deepen the core.
- **Verdict:** possible later, once B gives it something worth showing. The chaos lab's numbers would be its content.

## Decision: direction B, "Nexus: a load balancer that proves it routes around trouble"

**The peak, in one sentence:** you can run `go run ./cmd/nexuslab` and get a table showing that, with one backend made 20× slower, Nexus's latency-aware mode keeps p99 close to the healthy baseline while round-robin's p99 balloons. Every number is reproducible, and every algorithm is under 150 readable lines.

### Goals
1. A `Picker` interface with four implementations, chosen by `-lb-algorithm`:
   - `round-robin`;
   - `weighted-round-robin` (the smooth variant, as in NGINX);
   - `least-requests`;
   - `p2c-ewma`.
2. Backend weights in the config (`http://host:port;weight=3`).
3. A retry budget: retries may add at most a set share of traffic (default 20%), with a small floor of retries per second, so a struggling pool isn't hammered with retries.
4. `cmd/chaosbackend`: an HTTP backend whose latency, error rate and hang rate are set by flags and can be changed at runtime through `/_chaos`.
5. `cmd/nexuslab`: starts chaos backends and Nexus in-process on loopback, runs each scenario × algorithm, and prints a Markdown table of throughput, error rate and p50/p99. The scenarios are healthy, one slow, one flaky and one hung.
6. Metrics for the new behaviour: in-flight requests per backend, latency estimate per backend, and retries refused by the budget.
7. Documentation: an "Algorithms" section in the README, `docs/benchmarks.md` with real results and how to reproduce them, and short design notes on why P2C-EWMA works.

### Non-goals (for this round)
- TLS termination, rate limiting, sticky sessions, HTTP/3. They stay listed under Limits.
- Hot reload of the backend list. It goes in the backlog as stretch work.
- A web dashboard.

### Anti-goals (these would make it a failure even if it "works")
- Adding any third-party dependency. Standard library only is part of the point.
- Publishing a number nobody can reproduce, or picking the scenario that flatters the new algorithm while hiding where it loses.
- Changing the default behaviour silently. Round-robin stays the default until the benchmark shows a reason to change it, and then the change is a decision written down with the numbers.
- Algorithms without tests, or tests that only check mocks.

### Approaches to building it, and my pick

1. **Picker interface in `internal/pool`, with per-request feedback (picked).**
   - **How it works:** the balancer calls `Pick(exclude)` and later `Done(backend, latency, err)`. Algorithms that need in-flight counts or latency keep their own state.
   - **Why:** the existing ejection, retry and health code stays untouched, and each algorithm is testable on its own with a fake clock.
2. **Rewrite the pool around a shared per-backend stats struct that every algorithm reads.**
   - **Upside:** less duplication.
   - **Downside:** it couples algorithms to one data layout, and the remediation code was just reviewed. Rejected.
3. **Run the algorithms as separate binaries or plugins.**
   - **Downside:** a lot of ceremony for no gain. Rejected.

For the benchmark, I picked **in-process on loopback** (the lab starts real HTTP servers on 127.0.0.1) over Docker Compose, because it runs anywhere with one command and CI can run a short version of it. Its weakness, that everything shares one machine, gets stated next to the numbers.

## How progress is measured

The backlog at `/mnt/project-files/nexus-fixes/BACKLOG.md` gives every item an acceptance check you can run, for example "the `p2c-ewma` unit test shows the slow backend gets under 10% of picks after warm-up", or "the lab's slow-backend scenario shows `p2c-ewma` p99 below half of round-robin's p99 over 3 runs". Work happens on a follow-on branch, `feat/latency-aware`, off `fix/audit-remediation`, with commits authored only as you and nothing pushed to `main`.

## Open questions for you (none block the work)

- Do you want `p2c-ewma` to become the default if the numbers justify it? I'll keep round-robin as the default and show the evidence, so you can decide.
- Is a blog-style write-up of the benchmark useful for your portfolio? If so, the lab output is built to drop straight into one.
