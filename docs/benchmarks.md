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
| healthy | least-requests | 9348 | 0.00% | 6.3 ms | 10.7 ms |
| healthy | p2c-ewma | 9235 | 0.00% | 6.3 ms | 10.4 ms |
| healthy | round-robin | 9216 | 0.00% | 6.3 ms | 10.6 ms |
| healthy | weighted-round-robin | 9433 | 0.00% | 6.2 ms | 10.4 ms |
| one-slow | least-requests | 6089 | 0.00% | 6.3 ms | 101.5 ms |
| one-slow | p2c-ewma | 8422 | 0.00% | 6.1 ms | 10.1 ms |
| one-slow | round-robin | 1688 | 0.00% | 6.0 ms | 101.8 ms |
| one-slow | weighted-round-robin | 1687 | 0.00% | 6.0 ms | 101.9 ms |
| one-flaky | least-requests | 9253 | 10.04% | 6.3 ms | 10.9 ms |
| one-flaky | p2c-ewma | 8662 | 10.02% | 6.6 ms | 12.3 ms |
| one-flaky | round-robin | 8874 | 10.04% | 6.4 ms | 11.7 ms |
| one-flaky | weighted-round-robin | 9020 | 10.04% | 6.4 ms | 11.4 ms |
| one-hung | least-requests | 8566 | 0.00% | 6.3 ms | 10.6 ms |
| one-hung | p2c-ewma | 8506 | 0.00% | 6.3 ms | 10.5 ms |
| one-hung | round-robin | 7584 | 0.00% | 6.2 ms | 10.5 ms |
| one-hung | weighted-round-robin | 7577 | 0.00% | 6.3 ms | 11.2 ms |

## What the numbers say

**One slow backend is where the choice matters.** Round-robin keeps sending a third of the traffic to the 100 ms backend, so throughput falls to 1,688 requests/s and p99 is 102 ms. `p2c-ewma` learns that the backend is slow and sends it under 1% of requests: 8,422 requests/s, five times round-robin. `least-requests` helps throughput (6,089 requests/s) because the slow backend builds up requests in flight, but it still sends that backend a steady share, so its p99 stays at 101 ms.

`p2c-ewma`'s p99 in this scenario needs care. In the run above all three runs gave about 10 ms. In nine more single runs, five gave 100 ms and four gave 10 to 20 ms. The reason is that the slow backend's share sits right at the 1% line that p99 measures: counted directly, it got 0.8 to 1.0% of requests in each run. So p99 flips between "fast" and "slow" from run to run, while the share it reports on barely moves. The stable measures are the share (under 1%, against 33% for round-robin) and throughput (about five times round-robin's).

Two things keep that share from being lower. First, the start-up effect described below. Second, the cost model: `p2c-ewma` multiplies a backend's latency by (requests in flight + 1), on the assumption that a busy backend gets slower. With 64 workers and two fast backends, each fast backend has about 30 requests in flight, so a fast backend's cost is about 6 ms × 31, which is more than the slow backend's 100 ms × 1. The chaos backends answer every request in the same time however many are in flight, so here that assumption sends the slow backend a little traffic it doesn't deserve. Real servers do slow down as requests queue up, so the model fits them better than it fits this lab.

**When all backends are healthy, the algorithm makes no real difference.** The four rows are within about 5% of each other, which is within run-to-run noise on this machine.

**No algorithm helps with a flaky backend.** All four show about 10% errors, which is 30% of the third backend's share. The chaos backend answers with HTTP 500, and Nexus passes an application's 500 through to the client as an answer, not as a failed attempt. That is on purpose: a 500 can come from a request that would fail anywhere, and a single 500 must not take a backend out of rotation. The cost is that `p2c-ewma` does not see these errors either. Counting a backend's 500s in its latency estimate (without retrying them or marking the backend down) is a possible improvement.

**A hung backend gets taken out of rotation, whatever the algorithm.** After three requests in a row time out, passive ejection removes it (about 0.6 seconds into a round-robin run), and every algorithm then serves from the other two for the rest of the run. `least-requests` and `p2c-ewma` finish with 12 to 13% more throughput than round-robin, most likely because they send it fewer requests before it is ejected. In shorter runs the gap in p99 is larger: with 3,000 requests, round-robin's p99 was 505 ms and `p2c-ewma`'s was 14 ms, because the startup period is a bigger share of the run.

**Weighted round-robin matches round-robin here** because every scenario uses equal weights. It is for pools where backends differ in size and you know it in advance.

## A caveat on short runs

`p2c-ewma`'s latency estimate jumps straight to a slow sample and then fades with a 10-second time constant, as in Finagle and Linkerd. The first requests of a run are slower while connections open and load ramps up (up to about 30 ms here, against 6 ms later), so for the first several seconds the fast backends look slower than they are. In a short run that makes the slow backend look competitive, and it gets about 1% of requests: with 5,000 requests, `p2c-ewma`'s one-slow p99 was 101 ms, the same as round-robin, although its throughput was still 4.3 times higher. At 20,000 requests the effect is smaller but still there (see the one-slow paragraph above).

A shorter time constant removed most of the effect: at 20,000 requests with a 1-second constant, the slow backend got 0.45 to 0.5% of requests (half as much) and p99 stayed between 10 and 13 ms in every run. The default stays at 10 seconds, the value Finagle and Linkerd use, because a longer memory keeps a backend that was slow out of rotation for longer, and a run of a few seconds measures start-up rather than a server that has been up for hours. Whether to make the constant shorter, or a setting, is an open question.

## A caveat on light traffic

`p2c-ewma` multiplies the latency estimate by (requests in flight + 1). Under heavy traffic the in-flight term spreads load. When requests arrive one at a time, nothing is in flight and the faster-looking backend nearly always wins: in a test with serial traffic and one backend 1% slower than the others, that backend got 8% of requests instead of a third. That is how P2C works (Linkerd behaves the same), and it is harmless for latency, but don't expect an even spread at low traffic.

## Default algorithm

Round-robin stays the default. The numbers would justify `p2c-ewma`: it is no worse when everything is healthy, and when one backend is slow it sends that backend under 1% of requests and serves five times as many. But changing the default changes how an existing deployment behaves, and `p2c-ewma` ignores backend weights. That is a decision for the project's owner, so this page records the evidence and the default is unchanged. To use the latency-aware algorithm:

```sh
nexus -lb-algorithm p2c-ewma -backends http://a:8081,http://b:8082
```
