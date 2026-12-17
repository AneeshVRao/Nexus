# Nexus

Nexus is a small HTTP load balancer written in Go, using only the standard library. It spreads requests across a pool of backends with round-robin, takes failing backends out of rotation, retries safe requests on another backend, and puts backends back once they recover.

It is a learning project with real tests, not a replacement for NGINX, HAProxy or Envoy. The [Limits](#limits) section says what it does not do yet.

## What it does

- **Round-robin** across healthy backends, evenly under concurrency.
- **Active health checks:** an HTTP `GET` to a configurable path on every backend. A 2xx or 3xx passes. A backend goes down after `health-fall` failed probes in a row and comes back after `health-rise` good ones, so one slow probe doesn't flap it. Probes run concurrently, and the first round finishes before Nexus starts serving.
- **Passive ejection:** a backend that fails `failure-threshold` requests in a row (connection error, timeout, or a 502/503/504 from it) is taken out of rotation until health checks bring it back. Ordinary application errors such as 500 or 501 do not count, and neither do clients that disconnect. Passive ejection never removes more than `max-ejection-percent` of the pool, and never the last healthy backend.
- **Retries:** a failed `GET`, `HEAD` or `OPTIONS` request without a body is retried on a different backend, up to `max-attempts` backends in total. Other methods are never retried, because the backend may already have acted on them.
- **Timeouts everywhere:** client header, body, write and idle timeouts; a per-request deadline; backend connect and response-header timeouts. A backend that accepts connections but never answers costs one request a few seconds, then gets ejected.
- **Forwarding headers you can trust:** client-supplied `X-Forwarded-For`, `X-Forwarded-Host`, `X-Forwarded-Proto` and `Forwarded` are removed and rebuilt from the real connection. The original `Host` header is passed to the backend.
- **Graceful shutdown** on `SIGINT` or `SIGTERM`: stops accepting, drains in-flight requests up to `shutdown-timeout`, then stops health checks.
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
docker run --rm -p 8000:8000 -p 9000:9000 \
  -e NEXUS_BACKENDS=http://host.docker.internal:8081,http://host.docker.internal:8082 \
  nexus
```

The image is about 16 MB, runs as a non-root user and serves the admin endpoints on port 9000.

## Configuration

Every setting is a command-line flag and also an environment variable: `-health-path` becomes `NEXUS_HEALTH_PATH`. Flags win over the environment. Run `./nexus -h` for the full list.

| Flag | Default | What it does |
|---|---|---|
| `-listen` | `:8000` | Address for client traffic |
| `-admin-listen` | empty (off) | Address for `/healthz` and `/metrics` |
| `-backends` | `http://localhost:8081,…8083` | Comma-separated backend URLs (`http` or `https`) |
| `-health-path` | `/` | Path probed on each backend |
| `-health-interval` | `10s` | Time between probe rounds |
| `-health-timeout` | `2s` | Timeout for one probe |
| `-health-fall` | `2` | Failed probes in a row before a backend goes down |
| `-health-rise` | `2` | Good probes in a row before it comes back |
| `-failure-threshold` | `3` | Failed requests in a row before passive ejection |
| `-max-ejection-percent` | `50` | Most of the pool passive ejection may remove |
| `-max-attempts` | `3` | Backends one idempotent request may try |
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

## Admin endpoints

These run only when `-admin-listen` is set. Keep that address private.

- `GET /healthz` returns `200` with JSON listing each backend and whether it is alive, or `503` when no backend is alive.
- `GET /metrics` returns Prometheus text format:
  - `nexus_requests_total{code}`
  - `nexus_request_duration_seconds` (histogram)
  - `nexus_upstream_retries_total`
  - `nexus_backend_ejections_total{backend}`
  - `nexus_backend_up{backend}`

## Status codes Nexus itself returns

| Code | When |
|---|---|
| `502` | Every backend it tried failed |
| `503` | No backend is alive |
| `504` | The request deadline ran out |

Anything else came from a backend.

## Layout

```
cmd/nexus/          entry point: flags, signals, listeners
cmd/loadtest/       load-testing tool (see cmd/loadtest/README.md)
internal/config/    flags, environment variables, validation
internal/app/       wires everything together; servers and shutdown
internal/proxy/     request handling, retries, error codes, access log
internal/pool/      round-robin selection and passive ejection
internal/backend/   one backend: proxy, transport, health state
internal/health/    active HTTP health checker
internal/metrics/   Prometheus metrics and the admin handler
```

## Development

```bash
gofmt -l .                       # should print nothing
go vet ./...
go run honnef.co/go/tools/cmd/staticcheck@latest ./...
go test -race ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
```

CI runs all of these on every push, plus a Docker build.

## Load testing

```bash
go run ./cmd/loadtest -url http://localhost:8000 -n 1000 -workers 20
```

It reports throughput, latency percentiles and status codes. Only 2xx responses count as successes. See [cmd/loadtest/README.md](cmd/loadtest/README.md).

## Limits

- No TLS termination. Put Nexus behind something that terminates TLS, or on a private network.
- No rate limiting, request body size limit or connection limit.
- Round-robin only: no weights, least-connections or sticky sessions.
- Backends are fixed at startup. Changing them needs a restart.
- No published benchmark yet.

## License

MIT. See [LICENSE](LICENSE).
