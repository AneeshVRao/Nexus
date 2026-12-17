# Nexus load tester

A small load generator for checking Nexus behaviour. It counts only **2xx**
responses as successes, reports every status code it saw, prints latency
percentiles, and measures real throughput (requests completed divided by
wall time).

For serious benchmarks use an established tool such as
[hey](https://github.com/rakyll/hey), [vegeta](https://github.com/tsenart/vegeta)
or [k6](https://k6.io). This tool is for quick checks.

## Build and run

From the repository root:

```bash
go build -o loadtest ./cmd/loadtest

# 100 requests, 10 workers, as fast as possible
./loadtest -n 100 -workers 10

# Sequential: one worker, 10 requests per second
./loadtest -n 50 -workers 1 -rate 10

# Print every request
./loadtest -n 20 -workers 1 -v
```

The exit code is 0 when every request returned 2xx, 1 when any failed, and 2
for invalid flags.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `-url` | `http://localhost:8000` | Target URL |
| `-n` | `100` | Number of requests |
| `-workers` | `10` | Concurrent workers (`1` is sequential) |
| `-rate` | `0` | Requests per second across all workers; `0` is unlimited |
| `-timeout` | `5s` | Per-request timeout |
| `-v` | off | Print each request |

## Backend distribution

The per-backend breakdown needs Nexus to send `X-Backend-Server`, which is
off by default because it exposes internal addresses. Start Nexus with
`-expose-backend-header` on a test machine to see it.

## Sample output

```
==============================================
LOAD TEST SUMMARY
==============================================
Requests:        100
Successful 2xx:  100 (100.0%)
Failed:          0 (0.0%)
  network errors 0
  status 200:     100
Duration:        41ms
Throughput:      2439.02 req/s (measured)
Latency p50/p90/p99/max: 3.1ms / 5.9ms / 8.2ms / 8.4ms
==============================================
```
