# shadowgate

A reverse proxy for releasing a new version of a service safely. It does three things:

- **Canary routing:** a configured percentage of live traffic goes to the new version (the canary). The rest goes to
  the current one (the primary).
- **Traffic shadowing:** a copy of primary traffic is sent to another version (the shadow) in the background. The
  shadow's responses never reach clients. Each one is compared with the primary's, field by field, and differences
  are logged and counted.
- **Circuit breaking:** a canary or shadow that starts failing or slowing down is taken out of the path
  automatically, and tried again later.

Config changes apply without a restart (SIGHUP), and shutdown is graceful (SIGTERM).

## Architecture

```
                                   ┌──────────────────────────────────────────────────────────────┐
                                   │ gateway                                                      │
                                   │                                                              │
  client ──── :8080 ──────────────►│ router ──── weight % ──► canary breaker ── closed ──► canary │
                                   │    │                          │ open                         │
                                   │    │                          ▼                              │
                                   │    └──────── the rest ─────────────────────────────► primary │
                                   │                                                     │        │
                                   │   primary-routed requests, sampled:                 │        │
                                   │   copy the request ──► capture the primary's ◄──────┘        │
                                   │                        response as it streams                │
                                   │                              │                               │
                                   │                              ▼   once the client has its     │
                                   │                                  response                    │
                                   │   bounded queue ──► workers ──► shadow breaker ──► shadow    │
                                   │                       │                                      │
                                   │                       ▼                                      │
                                   │                   comparator ──► logs (slog JSON)            │
                                   │                                  metrics :9090/metrics       │
                                   └──────────────────────────────────────────────────────────────┘
```

### One request, step by step

1. The gateway sets a request ID. It keeps a valid `X-Request-Id` from the client and generates one otherwise. The
   primary, the shadow and every log line share it.
2. The **router** picks the upstream from an immutable snapshot of the routes. A request drawn for the canary goes
   to the primary instead while the canary's breaker refuses it.
3. Only requests going to the **primary** are mirrored. Comparing the shadow with the canary would mix two changes
   up. Mirroring is also limited to allowed methods (GET and HEAD by default, since mirroring a POST would repeat
   its side effects), skips protocol upgrades, and samples a percentage.
4. Before the primary consumes the request body, the gateway reserves room in the shadow queue's byte budget and
   copies the body. If the queue is already as deep as a worker can reach within `max_queue_wait`, the request is
   dropped up front, before any body is read.
5. The primary's response streams to the client unchanged. A copy of its body, up to the compare limit, is kept
   as it passes.
6. Once the client has been answered, the shadow copy is queued with the primary's outcome. A fixed pool of workers
   sends it to the shadow with its own HTTP client and timeout. The client never waits for the shadow.
7. The **comparator** checks status codes and diffs JSON bodies field by field. Each difference is reported as
   added, removed or changed at a path such as `user.name` or `items[2].id`, minus ignored fields. A mismatch is
   logged with its request ID and counted.

### Packages

| Package               | What it does                                                                                    |
|-----------------------|-------------------------------------------------------------------------------------------------|
| `cmd/gateway`         | Entry point: loads the config, serves, reloads on SIGHUP and shuts down on SIGTERM/SIGINT.      |
| `internal/proxy`      | The gateway: routing, the reverse proxy, request IDs, capturing responses and analyzing results. |
| `internal/shadow`     | Mirroring: copying requests, the bounded worker pool with its byte budget, sending to the shadow. |
| `internal/diff`       | The JSON comparator and the syntax of ignore patterns.                                          |
| `internal/resilience` | The circuit breaker.                                                                            |
| `internal/metrics`    | Prometheus metrics.                                                                             |
| `internal/config`     | Loading and validating the config, and which changes a reload can apply.                        |
| `mock/upstream`       | A configurable test upstream: latency, error rate, and injected field and status differences.   |

### Design choices

- **The request path never waits on the shadow.** The shadow queue is bounded by count, by bytes and by age. When
  it's full, requests are dropped up front rather than buffered, so a slow or dead shadow costs clients nothing.
  The load test shows this: p99 is unchanged with a shadow that takes 1s per request.
- **Bounded memory.** `max_queued_bytes` caps the bytes held by queued and in-flight shadow requests: their bodies
  plus the primary bodies kept for comparison. Without it, the worst case would be `queue_size × max_body_bytes`.
- **Breakers decide on what they can measure.** A breaker opens on error rate or on p95/p99 latency over a
  sliding window. The latency limits are fixed, so whether a percentile is over its limit is computed exactly from
  counts, with no histogram. A percentile is only checked once the window is large enough to tolerate one outlier:
  20 results for p95, 100 for p99.
- **Snapshots, not locks.** Routes and shadow targeting live behind `atomic.Pointer`, so a reload swaps them
  without blocking requests. A request sees either the old config or the new one, never a mix. A breaker's common
  checks (closed, or still open) read one atomic word and take no lock.
- **No breaker on the primary.** There's nothing to fall back to, so an open primary breaker would turn a slow
  primary into an outage.

## Running it

### With Docker Compose

```
docker compose up --build
```

This starts the gateway with three mock upstreams and Prometheus (config in [`deploy/`](deploy/)):

- the **primary** is v1;
- the **canary** is v2 and fails 60% of requests, so its breaker opens;
- the **shadow** is v2 with a bug in 10% of responses: `user.name` missing and `user.id` changed.

```
curl localhost:8080/api                          # proxied
curl -s localhost:9090/metrics | grep shadowgate # metrics
docker compose logs -f gateway                   # shadow mismatches and breaker changes
open http://localhost:9091                       # Prometheus, e.g. shadowgate_breaker_state
```

Edit `deploy/config.yaml` and run `docker compose kill -s HUP gateway` to reload it.

### Locally

Requires Go 1.26 or later.

```
go run ./mock/upstream -port 9001 -version v1 &
go run ./mock/upstream -port 9002 -version v2 &
go run ./mock/upstream -port 9003 -version v2 -set-fields user.id=2 -bug-rate 0.1 &
go run ./cmd/gateway -config config.yaml
```

### Images

```
docker build --target gateway -t shadowgate .
docker build --target mock -t shadowgate-mock .
docker run -v "$PWD/deploy:/etc/shadowgate:ro" -p 8080:8080 -p 9090:9090 shadowgate
```

Both are static binaries on distroless, running as a non-root user. Mount a directory, not a single file, over
`/etc/shadowgate`: editors often replace the file on save, and a single-file bind mount doesn't follow that.

## Configuration

[`config.yaml`](config.yaml) is the annotated reference. In short:

| Key                   | Purpose                                                                               |
|-----------------------|---------------------------------------------------------------------------------------|
| `listen`              | Proxy address.                                                                        |
| `metrics_listen`      | Address for `/metrics` and `/readyz`. Kept separate, so those paths on the proxy are proxied. |
| `primary`             | URL of the current version.                                                           |
| `canary`              | `url`, `weight` (percent of traffic) and an optional `breaker`.                       |
| `shadow`              | `url`, `sample_percent`, `methods`, queue sizing, `compare` settings and an optional `breaker`. |
| `shadow.compare`      | How much of each body to compare, `ignore_fields` (patterns with `*` and `[*]`) and `log_values`. |
| `timeouts`            | Dial, TLS handshake, response header, write, `shutdown` and `drain_delay`.            |

Field values never appear in mismatch logs unless `shadow.compare.log_values` is on, since bodies can hold personal
data. Query values are left out of logs for the same reason.

### Reload and shutdown

- **SIGHUP** reloads the config file. A file that doesn't parse or validate is logged and ignored, and the running
  config stays.
  - **Applied immediately:** the primary and canary (URL, weight, breaker), and the shadow's URL, `sample_percent`,
    `methods` and `breaker`.
  - **Restart only:** everything else, such as listen addresses, timeouts and the shadow's queue sizing. These are
    logged as a warning.
  - **Breakers:** a breaker whose upstream URL or settings changed starts over, closed.
- **SIGTERM / SIGINT** shuts down gracefully, all within `timeouts.shutdown` (25s by default):
  1. `/readyz` on the metrics listener turns from 200 to 503, and the proxy keeps serving for `timeouts.drain_delay`.
     That gives load balancers time to stop sending new connections, which would otherwise be refused. Keep-alives
     are turned off at the same time, so each response carries `Connection: close` and clients on persistent
     connections move elsewhere one by one, not all at once when the listener closes.
  2. The listener closes and requests in flight finish.
  3. The shadow queue drains, and the metrics server stops.

  A second Ctrl-C exits at once.

## Metrics

All are prefixed `shadowgate_`.

| Metric                                   | Type      | Labels           |
|------------------------------------------|-----------|------------------|
| `requests_total`                         | counter   | `upstream`, `code` |
| `request_duration_seconds`               | histogram | `upstream`       |
| `shadow_comparisons_total`               | counter   | `result`: `match`, `mismatch`, `error`, `truncated`, `body_disabled` |
| `shadow_mismatches_total`                | counter   | `kind`: `status`, `body` |
| `shadow_duration_seconds`                | histogram |                  |
| `shadow_dropped_total`                   | counter   | `reason`: `queue_depth`, `byte_budget`, `closed` |
| `shadow_expired_total`, `shadow_too_large_total`, `shadow_unreadable_total`, `shadow_failed_total` | counter | |
| `breaker_state`                          | gauge     | `upstream`: 0 closed, 1 half-open, 2 open |
| `canary_breaker_rejected_total`          | counter   |                  |
| `shadow_breaker_skipped_total`           | counter   |                  |

The standard Go runtime and process metrics are served too.

## Testing

```
go vet ./...
go test -race ./...
scripts/loadtest.sh    # shadow overhead, the breaker tripping, reloads under load
```

The tests cover reloads under concurrent load (run with `-race`), every breaker transition on a fake clock, a
50-case comparator table, the shadow pool's limits, and graceful shutdown with a request in flight. Load test
results are in [docs/load-test.md](docs/load-test.md).

CI ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)) checks `gofmt`, runs `go vet` and `go test -race`, and
builds both images on every pull request.

## Known limitations

- Arrays are compared by position, so a reordered list shows up as changes.
- Only JSON bodies are diffed field by field. Other bodies are compared as a whole.
- A request aborted partway through, because the client left or the upstream broke off, is missing from
  `requests_total` and `request_duration_seconds`.
- The shadow's response buffer is capped by `compare.max_body_bytes`, but isn't counted in the byte budget.
- WebSocket and other upgraded connections are proxied but never mirrored, and shutdown doesn't wait for them.
