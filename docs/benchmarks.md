# Benchmarks: balancing algorithms under failure

`cmd/nexuslab` runs Nexus in front of three chaos backends for each scenario, sends a fixed number of requests through it, and prints one table. These are the numbers for the four algorithms, measured on 17 December 2026.

## How to reproduce

```sh
go run ./cmd/nexuslab -requests 20000 -workers 64 -runs 3
```

Machine: Linux 6.18, 4 vCPUs (Intel Xeon @ 2.30 GHz), Go 1.27.5. Nexus, the backends and the load generator all ran on the same machine, so absolute throughput is limited by sharing four CPUs. Compare rows with each other, not with other load balancers.

## Scenarios

Each scenario has three chaos backends. Each one answers in 5 ms unless the scenario says otherwise.

| Scenario | What is wrong |
|---|---|
| `healthy` | Nothing. |
| `one-slow` | The third backend answers in 100 ms. |
| `one-flaky` | The third backend answers 30% of requests with HTTP 500. |
| `one-hung` | The third backend never answers 20% of requests. The lab sets `-upstream-header-timeout 500ms`. |

## Results

20,000 requests per run, 64 workers, median of 3 runs. Each figure is the median of that figure on its own.

| Scenario | Algorithm | Requests/s | Errors | p50 | p99 |
|---|---|---:|---:|---:|---:|
| healthy | least-requests | 9451 | 0.00% | 6.2 ms | 10.7 ms |
| healthy | p2c-ewma | 9584 | 0.00% | 6.1 ms | 10.0 ms |
| healthy | round-robin | 9647 | 0.00% | 6.1 ms | 9.9 ms |
| healthy | weighted-round-robin | 9191 | 0.00% | 6.3 ms | 10.6 ms |
| one-slow | least-requests | 6140 | 0.00% | 6.3 ms | 101.6 ms |
| one-slow | p2c-ewma | 8313 | 0.00% | 6.2 ms | 10.2 ms |
| one-slow | round-robin | 1686 | 0.00% | 6.0 ms | 102.0 ms |
| one-slow | weighted-round-robin | 1687 | 0.00% | 6.0 ms | 101.8 ms |
| one-flaky | least-requests | 9269 | 10.04% | 6.3 ms | 10.5 ms |
| one-flaky | p2c-ewma | 9316 | 9.98% | 6.2 ms | 10.6 ms |
| one-flaky | round-robin | 9546 | 10.04% | 6.2 ms | 10.2 ms |
| one-flaky | weighted-round-robin | 9563 | 10.04% | 6.2 ms | 9.8 ms |
| one-hung | least-requests | 8957 | 0.00% | 6.1 ms | 9.7 ms |
| one-hung | p2c-ewma | 8757 | 0.00% | 6.2 ms | 10.2 ms |
| one-hung | round-robin | 7707 | 0.00% | 6.2 ms | 10.1 ms |
| one-hung | weighted-round-robin | 7721 | 0.00% | 6.1 ms | 10.2 ms |

## What the numbers say

**One slow backend is where the choice matters.** Round-robin keeps sending a third of the traffic to the 100 ms backend, so throughput falls to 1,686 requests/s and p99 is 102 ms. `p2c-ewma` learns that the backend is slow and sends it very little: 8,313 requests/s (4.9 times round-robin) and a p99 of 10.2 ms (a tenth of round-robin's). `least-requests` helps throughput (6,140 requests/s) because the slow backend builds up requests in flight, but its p99 stays at 101.6 ms, since it still sends the slow backend a steady share.

**When all backends are healthy, the algorithm makes no real difference.** The four rows are within about 5% of each other, which is within run-to-run noise on this machine.

**No algorithm helps with a flaky backend.** All four show about 10% errors, which is 30% of the third backend's share. The chaos backend answers with HTTP 500, and Nexus passes an application's 500 through to the client as an answer, not as a failed attempt. That is on purpose: a 500 can come from a request that would fail anywhere, and a single 500 must not take a backend out of rotation. The cost is that `p2c-ewma` does not see these errors either. Counting a backend's 500s in its latency estimate (without retrying them or marking the backend down) is a possible improvement.

**A hung backend gets taken out of rotation, whatever the algorithm.** After three requests in a row time out, passive ejection removes it (about 0.6 seconds into a round-robin run), and every algorithm then serves from the other two for the rest of the run. `least-requests` and `p2c-ewma` finish with 14 to 16% more throughput than round-robin, most likely because they send it fewer requests before it is ejected. In shorter runs the gap in p99 is larger: with 3,000 requests, round-robin's p99 was 505 ms and `p2c-ewma`'s was 14 ms, because the startup period is a bigger share of the run.

**Weighted round-robin matches round-robin here** because every scenario uses equal weights. It is for pools where backends differ in size and you know it in advance.

## A caveat on short runs

`p2c-ewma`'s latency estimate jumps straight to a slow sample and then fades with a 10-second time constant, as in Finagle and Linkerd. The first requests of a run are slower while connections open and load ramps up (up to about 30 ms here, against 6 ms later), so for the first several seconds the fast backends look slower than they are. In a short run that makes the slow backend look competitive, and it gets about 1% of requests: with 5,000 requests, `p2c-ewma`'s one-slow p99 was 101 ms, the same as round-robin, although its throughput was still 4.3 times higher. At 20,000 requests that start-up period is less than 1% of the run and p99 falls to 10 ms.

A shorter time constant (1 or 2 seconds) removed the effect in short runs, and at 20,000 requests it made no difference within noise. The default stays at 10 seconds, the value Finagle and Linkerd use, because a longer memory keeps a backend that was slow out of rotation for longer, and these runs are too short to show that trade-off.

## Default algorithm

Round-robin stays the default. The numbers would justify `p2c-ewma`: it is no worse when everything is healthy and much better when one backend is slow. But changing the default changes how an existing deployment behaves, and `p2c-ewma` ignores backend weights. That is a decision for the project's owner, so this page records the evidence and the default is unchanged. To use the latency-aware algorithm:

```sh
nexus -lb-algorithm p2c-ewma -backends http://a:8081,http://b:8082
```
