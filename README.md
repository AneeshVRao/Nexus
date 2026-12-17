# Nexus

Nexus is a small HTTP load balancer written in Go, using only the standard library. It spreads requests across a pool of backends with a choice of balancing algorithms (round-robin by default, or weighted, least-requests or latency-aware), takes failing backends out of rotation, retries safe requests on another backend, and puts backends back once they recover.

It is a learning project with real tests, not a replacement for NGINX, HAProxy or Envoy. The [Limits](#limits) section says what it does not do yet.

## What it does

- **Balancing algorithms** chosen with `-lb-algorithm`: `round-robin` (default), `weighted-round-robin` (smooth, NGINX-style; give a backend `;weight=N`), `least-requests`, and `p2c-ewma` (power of two choices over a peak-sensitive latency average, as in Finagle and Linkerd).
- **Active health checks:** an HTTP `GET` to a configurable path on every backend. A 2xx or 3xx passes. A backend goes down after `health-fall` failed probes in a row and comes back after `health-rise` good ones, so one slow probe doesn't flap it. Probes run concurrently, and the first round finishes before Nexus starts serving.
- **Passive ejection:** a backend that fails `failure-threshold` requests in a row (connection error, timeout, or a 502/503/504 from it) is taken out of rotation until health checks bring it back. Ordinary application errors such as 500 or 501 do not count, and neither do clients that disconnect. Passive ejection never removes more than `max-ejection-percent` of the pool, and never the last healthy backend.
- **Retries:** when a backend can't be reached or doesn't start its response within `upstream-header-timeout`, a `GET`, `HEAD` or `OPTIONS` request without a body is retried on a different backend, up to `max-attempts` backends in total. A retry budget caps retries at `retry-budget-percent` of the last 10 seconds of requests plus `retry-budget-min-per-second`, so a failing pool is not hit with several times its normal load. Other methods are never retried, because the backend may already have acted on them. A response the backend did send, even a 502 or 503, is passed to the client as is. An endpoint that is always slower than `upstream-header-timeout` is tried on several backends and counts against each, so set that timeout above your slowest legitimate response.
- **Timeouts everywhere:** client header, body, write and idle timeouts; a per-request deadline; backend connect and response-header timeouts. A backend that accepts connections but never answers is ejected after `failure-threshold` timed-out requests (or `health-fall` failed probes), and each of those GETs is retried elsewhere.
- **Forwarding headers you can trust:** client-supplied `X-Forwarded-For`, `X-Forwarded-Host`, `X-Forwarded-Proto` and `Forwarded` are removed. Nexus sets fresh `X-Forwarded-*` headers from the real connection (it does not add `Forwarded`). The original `Host` header is passed to the backend.
- **WebSockets and other upgrades** are proxied, and the upgraded connection is not cut off by `request-timeout`. `CONNECT` is refused with 405, and a malformed `Upgrade` header with 400, before any backend is involved.
- **Graceful shutdown** on `SIGINT` or `SIGTERM`: `/healthz` switches to 503 `draining`, Nexus stops accepting, drains in-flight requests up to `shutdown-timeout`, then stops health checks.
- **Structured logs** with `log/slog`, as text or JSON, one line per request and one per failed backend attempt.
- **Admin endpoints** on a separate listener: `/healthz` and Prometheus `/metrics`.

## Quick start

You need Go 1.25 or newer.

```bash
git clone https://github.com/AneeshVRao/Nexus.git
cd Nexus
go build -o nexus ./cmd/nexus
```

Start three test backends, each in its own terminal:

```bash
python3 -m http.server 8081
python3 -m http.server 8082
python3 -m http.server 8083
```

Then start Nexus and send it a request:

```bash
./nexus -admin-listen :9000
curl -i http://localhost:8000/
curl http://localhost:9000/healthz
```

With Docker:

```bash
docker build -t nexus .
docker run --rm -p 8000:8000 -p 127.0.0.1:9000:9000 \
  -e NEXUS_BACKENDS=http://host.docker.internal:8081,http://host.docker.internal:8082 \
  nexus
```

The image is about 16 MB, runs as a non-root user and serves the admin endpoints on port 9000. The example publishes that port on localhost only, because `/healthz` and `/metrics` list your backend addresses.

## Configuration

Every setting is a command-line flag and also an environment variable: `-health-path` becomes `NEXUS_HEALTH_PATH`. Flags win over the environment. Run `./nexus -h` for the full list.

| Flag | Default | What it does |
|---|---|---|
| `-listen` | `:8000` | Address for client traffic |
| `-admin-listen` | empty (off) | Address for `/healthz` and `/metrics` |
| `-backends` | `http://localhost:8081,…8083` | Comma-separated backend URLs (`http` or `https`); add `;weight=N` (N ≥ 1) for `weighted-round-robin`, e.g. `http://a:8081;weight=3` |
| `-health-path` | `/` | Path probed on each backend |
| `-health-interval` | `10s` | Time between probe rounds |
| `-health-timeout` | `2s` | Timeout for one probe |
| `-health-fall` | `2` | Failed probes in a row before a backend goes down |
| `-health-rise` | `2` | Good probes in a row before it comes back |
| `-lb-algorithm` | `round-robin` | `round-robin`, `weighted-round-robin`, `least-requests` or `p2c-ewma` |
| `-failure-threshold` | `3` | Failed requests in a row before passive ejection |
| `-max-ejection-percent` | `50` | Most of the pool passive ejection may remove |
| `-max-attempts` | `3` | Backends one idempotent request may try |
| `-retry-budget-percent` | `20` | Retries allowed as a share of requests over the last 10 seconds |
| `-retry-budget-min-per-second` | `10` | Retries per second always allowed, so failover still works under light traffic |
| `-request-timeout` | `60s` | Deadline for one proxied request, retries included |
| `-read-header-timeout` | `5s` | Time a client has to send its headers |
| `-read-timeout` | `30s` | Time a client has to send the whole request |
| `-write-timeout` | `60s` | Time allowed to write a response |
| `-idle-timeout` | `2m` | Keep-alive idle time per client connection |
| `-max-header-bytes` | `1048576` | Largest accepted request header block |
| `-upstream-dial-timeout` | `5s` | Backend connect timeout |
| `-upstream-header-timeout` | `10s` | Time a backend has to start its response |
| `-max-idle-conns-per-host` | `64` | Keep-alive connections kept per backend |
| `-shutdown-timeout` | `30s` | Time allowed to drain on shutdown |
| `-access-log` | `true` | One log line per request |
| `-log-format` | `text` | `text` or `json` |
| `-log-level` | `info` | `debug`, `info`, `warn` or `error` |
| `-expose-backend-header` | `false` | Add `X-Backend-Server` to responses (debugging only, it reveals internal addresses) |

Nexus refuses to start on an invalid setting and says which one is wrong.

## Balancing algorithms

Pick one with `-lb-algorithm`. All four skip backends that are down or ejected.

| Algorithm | How it picks | Good for |
|---|---|---|
| `round-robin` (default) | Each backend in turn. | Identical backends that stay healthy. |
| `weighted-round-robin` | In turn, in proportion to each backend's `;weight=N`, spread out evenly (the smooth variant NGINX uses). | Backends of different sizes, known in advance. |
| `least-requests` | The backend with the fewest requests in flight; ties broken at random. | Requests that vary a lot in how long they take. |
| `p2c-ewma` | Two backends at random, then the one with the lower latency estimate × (requests in flight + 1). The estimate jumps to a slow sample and fades over about 10 s, as in Finagle and Linkerd. | Pools where a backend can turn slow. Ignores weights. |

`docs/benchmarks.md` compares them with `cmd/nexuslab`. In short: with one backend answering in 100 ms, `p2c-ewma` sent it under 1% of requests (round-robin sends it a third) and served five times as many requests per second; with healthy backends all four were within noise of each other. Round-robin stays the default so existing setups behave the same; switch with `-lb-algorithm p2c-ewma`.

## Admin endpoints

These run only when `-admin-listen` is set. Keep that address private.

- `GET /healthz` returns `200` with JSON listing each backend and whether it is alive. It returns `503` when no backend is alive, or with status `draining` once shutdown has started.
- `GET /metrics` returns Prometheus text format:
  - `nexus_requests_total{code}`
  - `nexus_request_duration_seconds` (histogram)
  - `nexus_upstream_retries_total`
  - `nexus_retries_refused_total` (retries the retry budget did not allow)
  - `nexus_backend_ejections_total{backend}`
  - `nexus_backend_up{backend}`
  - `nexus_backend_inflight{backend}` (with `least-requests` and `p2c-ewma`)
  - `nexus_backend_latency_ewma_seconds{backend}` (with `p2c-ewma`, once a backend has samples)

## Status codes Nexus itself returns

| Code | When |
|---|---|
| `400` | Malformed `Upgrade` header |
| `405` | `CONNECT` request |
| `502` | Every backend it tried failed |
| `503` | No backend is alive |
| `504` | A backend didn't answer in time (`upstream-header-timeout`, or `request-timeout` for the whole request) |

Anything else came from a backend.

## Layout

```
cmd/nexus/          entry point: flags, signals, listeners
cmd/loadtest/       load-testing tool (see cmd/loadtest/README.md)
cmd/chaosbackend/   test backend that can be slow, fail or hang on demand
cmd/nexuslab/       compares the balancing algorithms under failure
internal/loadgen/   the load generator behind cmd/loadtest and the lab
internal/chaos/     the misbehaving backend behind cmd/chaosbackend
internal/lab/       scenarios and runner behind cmd/nexuslab
internal/config/    flags, environment variables, validation
internal/app/       wires everything together; servers and shutdown
internal/proxy/     request handling, retries, error codes, access log
internal/pool/      eligibility and passive ejection
internal/balance/   balancing algorithms (round-robin, weighted, least-requests, p2c-ewma)
internal/backend/   one backend: proxy, transport, health state
internal/health/    active HTTP health checker
internal/metrics/   Prometheus metrics and the admin handler
```

## Development

```bash
gofmt -l .                       # should print nothing
go vet ./...
go run honnef.co/go/tools/cmd/staticcheck@latest ./...   # needs a current Go release
go test -race ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
```

CI runs all of these on every push, plus a Docker build.

## Load testing

```bash
go run ./cmd/loadtest -url http://localhost:8000 -n 1000 -workers 20
```

It reports throughput, latency percentiles and status codes. Only 2xx responses count as successes. See [cmd/loadtest/README.md](cmd/loadtest/README.md).

## Performance

One measurement, to show the effect of the keep-alive pool size and not as a general claim. Nexus, three trivial Go backends and the load tester ran on the same 4-vCPU Linux machine; 30,000 GETs from 64 workers, access log off, three runs each:

| `-max-idle-conns-per-host` | Throughput | p50 | p99 |
|---|---|---|---|
| 2 (Go's default, used before) | 9,200 to 9,700 req/s | 6.0 ms | 19.3 ms |
| 64 (now the default) | 15,000 to 16,100 req/s | 3.7 ms | 11.4 ms |

Every request returned 200 in all six runs. Real numbers depend on your backends and network.

For how the balancing algorithms compare when a backend is slow, flaky or hung, see [docs/benchmarks.md](docs/benchmarks.md). To run the comparison yourself: `go run ./cmd/nexuslab`.

## Limits

- No TLS termination. Put Nexus behind something that terminates TLS, or on a private network.
- No rate limiting, request body size limit or connection limit.
- No sticky sessions.
- Backends are fixed at startup. Changing them needs a restart.
- Upgraded connections (WebSockets) are bounded only by the client and backend closing them; `idle-timeout` doesn't apply to them.

## License

MIT. See [LICENSE](LICENSE).
