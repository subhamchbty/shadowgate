# shadowgate

[![CI](https://github.com/subhamchbty/shadowgate/actions/workflows/ci.yml/badge.svg)](https://github.com/subhamchbty/shadowgate/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

A reverse proxy for releasing new versions of HTTP services safely, with canary routing, traffic shadowing with
response diffing, and circuit breakers.

Put shadowgate in front of a service and point it at the current version (the **primary**). Then:

- send a percentage of live traffic to a new version (the **canary**);
- mirror traffic to another version (the **shadow**) in the background, without affecting clients, and see exactly
  which JSON fields its responses get wrong;
- let circuit breakers take a failing or slow canary or shadow out of the path automatically.

## Features

- **Weighted canary routing:** a configurable percentage of requests goes to the canary.
- **Traffic shadowing:** requests to the primary are copied to the shadow by a bounded worker pool. Clients never
  wait for the shadow, and a slow or failing shadow adds no latency.
- **Response diffing:** status codes and JSON bodies are compared field by field. Differences are reported at paths
  such as `user.name` or `items[2].id`, and volatile fields can be ignored with patterns.
- **Circuit breakers:** for the canary and the shadow, over a sliding window of error rate and p95/p99 latency, with
  half-open probing.
- **Hot reload:** `SIGHUP` applies routing, shadowing and breaker changes without dropping requests. An invalid file
  is rejected and the running config kept.
- **Graceful shutdown:** a readiness endpoint, a drain delay for load balancers, and a bounded drain of requests in
  flight and of the shadow queue.
- **Observability:** Prometheus metrics, structured JSON logs, and request IDs shared by the client, the primary,
  the shadow and every log line.
- **Bounded resources:** the shadow queue is limited by count, bytes and age, so memory stays bounded under any load.
- **Small footprint:** one static binary, and a distroless container image of about 20 MB.

## Quick start

The Compose stack runs shadowgate in front of three mock upstreams, with Prometheus:

- the **primary** is v1;
- the **canary** is v2 and fails 60% of requests;
- the **shadow** is v2 with a bug in 10% of responses.

```sh
git clone https://github.com/subhamchbty/shadowgate.git
cd shadowgate
docker compose up --build
```

Then:

```sh
curl localhost:8080/api                    # proxied to the primary or the canary
docker compose logs -f gateway             # shadow mismatches and breaker state changes
curl -s localhost:9090/metrics | grep '^shadowgate_'
open http://localhost:9091                 # Prometheus
```

Within seconds the canary's breaker opens and its traffic moves to the primary. The shadow's bug shows up in the logs:

```json
{"level":"WARN","msg":"shadow mismatch","request_id":"7XUNLZ7YPTPWTGN66FCBKPQ5HA","method":"GET","target":"/api",
 "primary_status":200,"shadow_status":200,"latency_delta_ms":6.3,
 "fields":[{"path":"user.id","kind":"changed"},{"path":"user.name","kind":"removed"}]}
```

## Installation

shadowgate requires Go 1.26 or later to build.

```sh
go install github.com/subhamchbty/shadowgate/cmd/gateway@latest
```

This installs a binary named `gateway`. To build the container images from source:

```sh
docker build --target gateway -t shadowgate .
docker build --target mock -t shadowgate-mock .   # the mock upstream used in the examples
```

## Usage

```sh
gateway -config /path/to/config.yaml
```

| Flag               | Description                                                                                  |
|--------------------|----------------------------------------------------------------------------------------------|
| `-config PATH`     | Config file. Default `config.yaml`.                                                          |
| `-healthcheck URL` | Instead of serving, GET the URL and exit 0 on a 200 and 1 otherwise. For container health checks in images without curl, typically against `/readyz`. |

| Signal              | Effect                                                     |
|---------------------|------------------------------------------------------------|
| `SIGHUP`            | Reload the config file (see [Reloading](#reloading)).      |
| `SIGTERM`, `SIGINT` | Shut down gracefully (see [Shutdown](#shutdown)). A second `SIGINT` exits at once. |

In a container, mount a directory over `/etc/shadowgate` rather than a single file:

```sh
docker run -v "$PWD/deploy:/etc/shadowgate:ro" -p 8080:8080 -p 9090:9090 shadowgate
```

Editors often save by replacing the file, and a single-file bind mount keeps showing the old one after a reload. The
image's built-in config is the Compose stack's, and it expects upstreams named `primary`, `canary` and `shadow`.

## Configuration

A minimal config:

```yaml
listen: ":8080"
metrics_listen: ":9090"
primary: "http://app-v1:8080"
canary:
  url: "http://app-v2:8080"
  weight: 10
timeouts:
  dial: 2s
  tls_handshake: 2s
  response_header: 10s
  write: 30s
```

[`config.yaml`](config.yaml) is a fully annotated example, and [`deploy/config.yaml`](deploy/config.yaml) is the one
the Compose stack uses. Unknown keys are rejected, and every value is validated at startup and on reload. The last
column says whether a change takes effect on reload (yes) or only after a restart (no).

### Top level

| Key              | Description                                                                         | Default  | Reload |
|------------------|-------------------------------------------------------------------------------------|----------|--------|
| `listen`         | Proxy address. Required.                                                            |          | no     |
| `metrics_listen` | Address for `/metrics` and `/readyz`. Kept off the proxy's listener, so requests for those paths on the proxy are proxied like any other. | off | no |
| `primary`        | URL of the current version. Required.                                               |          | yes    |
| `canary`         | Optional; see below.                                                                | none     | yes    |
| `shadow`         | Optional; see below.                                                                | none     | adding or removing it needs a restart |
| `timeouts`       | See below.                                                                          |          | no     |

### `canary`

| Key       | Description                                                                  | Default |
|-----------|------------------------------------------------------------------------------|---------|
| `url`     | URL of the new version. Required.                                            |         |
| `weight`  | Percent of requests sent to the canary, 0–100.                               | 0       |
| `breaker` | Optional [breaker](#breaker). While it is open, the canary's share goes to the primary. | none |

All canary settings apply on reload.

### `shadow`

| Key                | Description                                                                                   | Default      | Reload |
|--------------------|-----------------------------------------------------------------------------------------------|--------------|--------|
| `url`              | URL of the version to mirror to. Required; must differ from the primary and canary URLs.     |              | yes    |
| `sample_percent`   | Percent of eligible requests to mirror, 0–100. Fractions such as `0.5` are allowed. `0` stops mirroring. | 0  | yes    |
| `methods`          | Methods that may be mirrored, upper case. Mirroring a method with side effects runs them twice. | `GET`, `HEAD` | yes |
| `breaker`          | Optional [breaker](#breaker). While it is open, nothing is mirrored.                          | none         | yes    |
| `timeout`          | Limit on one shadow request. Required.                                                        |              | no     |
| `max_body_bytes`   | Requests with a larger body are not mirrored. `0` mirrors only requests without a body.      | 0            | no     |
| `workers`          | Number of concurrent shadow requests. Required.                                               |              | no     |
| `queue_size`       | Upper limit on queued shadow requests. Fewer are admitted when the shadow is too slow to reach them within `max_queue_wait`. Required. | | no |
| `max_queued_bytes` | Upper limit on bytes held by queued and in-flight shadow requests: request bodies plus primary bodies kept for comparison. Must be at least `max_body_bytes` + `compare.max_body_bytes`. | 0 | no |
| `max_queue_wait`   | A shadow request waiting longer than this is skipped. This also bounds the drain at shutdown. Required. | | no |
| `compare`          | See below.                                                                                    |              | no     |

Only requests routed to the primary are mirrored, since comparing the shadow with the canary would mix up two
changes. Protocol upgrades (WebSocket) are never mirrored. Shadow requests carry the header
`X-Shadowgate-Shadow: true`.

### `shadow.compare`

| Key              | Description                                                                                       | Default |
|------------------|---------------------------------------------------------------------------------------------------|---------|
| `max_body_bytes` | How much of each response body is kept for comparison. Longer bodies are compared by status only. `0` turns body comparison off. | 0 |
| `ignore_fields`  | JSON fields left out of the comparison, such as timestamps and versions. A pattern also covers everything below it: `version`, `meta.*`, `items[*].updated_at`. | none |
| `log_values`     | Include the differing values in mismatch logs. Off by default, because response bodies can hold personal data. | false |

### `breaker`

The same block configures the canary's and the shadow's breakers. A breaker opens when the window holds at least
`min_requests` results and any configured limit is crossed. At least one of `error_percent`, `p95_latency` and
`p99_latency` is required.

| Key                | Description                                                                                         |
|--------------------|-----------------------------------------------------------------------------------------------------|
| `window`           | How far back results are counted (10 buckets, sliding).                                             |
| `min_requests`     | The breaker never opens on fewer results than this.                                                 |
| `error_percent`    | Open when this share of requests fails (connection errors, 5xx responses, bodies that break off). `0` disables it. |
| `p95_latency`      | Open when the p95 time to response headers exceeds this. Checked only from 20 results in the window. `0` disables it. |
| `p99_latency`      | The same for p99, checked only from 100 results, since below that the p99 is the single slowest request. `0` disables it. |
| `open_for`         | How long the breaker stays open before letting probes through.                                      |
| `half_open_probes` | Probes that must all succeed, within the larger latency limit, to close the breaker. One failure reopens it. |

All breaker settings are required when the block is present. A breaker whose settings or upstream URL change on
reload starts over, closed.

### `timeouts`

| Key               | Description                                                                                          | Default |
|-------------------|------------------------------------------------------------------------------------------------------|---------|
| `dial`            | Connecting to an upstream. Required.                                                                 |         |
| `tls_handshake`   | TLS handshake with an upstream. Required.                                                            |         |
| `response_header` | Waiting for an upstream's response headers. Required.                                                |         |
| `write`           | Writing a response to the client. Required; must exceed `dial` + `tls_handshake` + `response_header`. |        |
| `shutdown`        | Total time for a graceful shutdown, drain delay included.                                            | 25s     |
| `drain_delay`     | How long to keep serving after `/readyz` turns 503 at shutdown. Must be shorter than `shutdown`.      | 0       |

## Operations

### Reloading

`SIGHUP` re-reads the config file. If it doesn't parse or validate, the error is logged and the running config stays
in place. Otherwise the settings marked "yes" above take effect for the next request, and requests in flight finish
with the config they started with. Changes to restart-only settings are logged as a warning naming them.

```sh
kill -HUP "$(pidof gateway)"
docker compose kill -s HUP gateway
```

### Shutdown

On `SIGTERM` or `SIGINT`, all within `timeouts.shutdown`:

1. `/readyz` turns from 200 to 503, and keep-alives are turned off so every response carries `Connection: close`.
   The proxy keeps serving for `timeouts.drain_delay`, so load balancers can stop routing to the instance before its
   listener closes.
2. The listener closes and requests in flight finish.
3. The shadow queue drains, and the metrics server stops.

Behind a load balancer or in Kubernetes, set `drain_delay` to a few seconds and the orchestrator's grace period
(`terminationGracePeriodSeconds`, `stop_grace_period`) above `shutdown`.

### Health checks

`GET /readyz` on `metrics_listen` returns 200 while serving and 503 once shutdown has started. In images without
curl, use the binary itself:

```yaml
healthcheck:
  test: ["CMD", "/gateway", "-healthcheck", "http://127.0.0.1:9090/readyz"]
```

### Logs

Logs are JSON on stderr. Each request gets an ID: a valid `X-Request-Id` from the client is kept (up to 128 letters,
digits and `-_.:`), and one is generated otherwise. It's forwarded to the primary and the shadow, and included in
every log line about the request.

| Message                   | Level | Fields                                                                             |
|---------------------------|-------|------------------------------------------------------------------------------------|
| `shadow mismatch`         | WARN  | `request_id`, `method`, `target`, `primary_status`, `shadow_status`, `latency_delta_ms`, `fields` (path and kind of each difference, plus values with `log_values`), `more_fields`, `body_skipped` (why bodies were not compared, if they were not) |
| `shadow comparison skipped` | DEBUG | `request_id`, `method`, `target`, `reason` (`primary_error` or `shadow_error`)   |
| `proxy error`             | ERROR | `request_id`, `upstream`, `method`, `url`, `error`                                 |
| `breaker state changed`   | WARN (INFO when closing) | `upstream`, `from`, `to`                                        |

Query string values are left out of logged URLs unless `log_values` is on.

### Metrics

All metrics are prefixed `shadowgate_`, alongside the standard Go runtime and process metrics.

| Metric                          | Type      | Labels / description                                                  |
|---------------------------------|-----------|-----------------------------------------------------------------------|
| `requests_total`                | counter   | `upstream`, `code`                                                    |
| `request_duration_seconds`      | histogram | `upstream`                                                            |
| `shadow_comparisons_total`      | counter   | `result`: `match`, `mismatch`, `error`, `truncated`, `body_disabled`  |
| `shadow_mismatches_total`       | counter   | `kind`: `status`, `body`                                              |
| `shadow_duration_seconds`       | histogram | Shadow time to response headers.                                      |
| `shadow_dropped_total`          | counter   | `reason`: `queue_depth`, `byte_budget`, `closed`                      |
| `shadow_expired_total`          | counter   | Waited longer than `max_queue_wait`.                                  |
| `shadow_too_large_total`        | counter   | Body over `max_body_bytes`.                                           |
| `shadow_unreadable_total`       | counter   | Request body could not be read.                                       |
| `shadow_failed_total`           | counter   | No response from the shadow.                                          |
| `shadow_breaker_skipped_total`  | counter   | Not mirrored because the shadow's breaker refused.                    |
| `canary_breaker_rejected_total` | counter   | Sent to the primary because the canary's breaker refused.             |
| `breaker_state`                 | gauge     | `upstream`: 0 closed, 1 half-open, 2 open                             |

## How it works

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

1. The router picks the upstream from an immutable snapshot of the routes. A request drawn for the canary goes to
   the primary while the canary's breaker refuses it.
2. For a request going to the primary that is sampled for shadowing, room is reserved in the shadow queue's byte
   budget and the body is copied, before the primary consumes it. If the queue is already as deep as a worker can
   reach within `max_queue_wait`, the request is dropped at this point, before its body is read.
3. The primary's response streams to the client unchanged, and a copy of its body, up to the compare limit, is
   kept as it passes.
4. Once the client has its response, the shadow request is queued with the primary's outcome. Workers send it with
   their own HTTP client and timeout, and the comparator diffs the two responses.

### Design notes

- **The request path never waits on the shadow.** The queue is bounded by count, bytes and age. When it's full,
  requests are dropped up front instead of buffered, so a slow or dead shadow costs clients nothing.
- **Memory is bounded.** `max_queued_bytes` caps everything held for shadowing. Without it the worst case would be
  `queue_size × max_body_bytes`.
- **Percentiles are exact.** The latency limits are fixed, so each window bucket only counts results over each limit,
  and whether a percentile is over its limit follows exactly from those counts, with no histogram. A percentile is
  checked only once the window can tolerate one outlier.
- **Reloads swap snapshots.** Routes and shadow targeting sit behind `atomic.Pointer`, so a reload never blocks a
  request, and a request never sees half of one config and half of another. A breaker's common checks (closed, or
  still open) read one atomic word and take no lock.
- **The primary has no breaker.** There's nothing to fall back to, so an open breaker would turn a slow primary into
  an outage.

## Performance

From [`scripts/loadtest.sh`](scripts/loadtest.sh), at 200 requests per second against a primary that takes 10ms.
Full results are in [docs/load-test.md](docs/load-test.md).

| Scenario                                             | Result                                              |
|------------------------------------------------------|-----------------------------------------------------|
| Every request mirrored to a shadow that takes 1s     | p99 11.28ms, against 11.30ms with no shadow         |
| Canary failing 60% of its 20% share                  | 13 client errors in 2,000, against about 240 without a breaker |
| Two reloads during a 15s run                         | 3,000 of 3,000 requests succeeded                   |

## Limitations

- Arrays are compared by position, so a reordered list shows up as changes.
- Only JSON bodies are diffed field by field. Other bodies are compared as a whole.
- A request aborted partway through, because the client left or the upstream broke off, is missing from
  `requests_total` and `request_duration_seconds`.
- The shadow's response buffer is capped by `compare.max_body_bytes`, but isn't counted in `max_queued_bytes`.
- WebSocket and other upgraded connections are proxied but never mirrored, and shutdown doesn't wait for them.
- Upstreams are single URLs. Load balancing across several instances of a version is left to a load balancer or
  service in front of them.

## Development

```sh
go vet ./...
go test -race ./...
scripts/loadtest.sh            # needs ports 18080, 19090 and 19001–19004
```

| Path                  | Contents                                                                        |
|-----------------------|---------------------------------------------------------------------------------|
| `cmd/gateway`         | The binary: config loading, servers, reload and shutdown.                       |
| `internal/proxy`      | Routing, the reverse proxy, request IDs, response capture and result analysis.  |
| `internal/shadow`     | Request copying, the bounded worker pool and sending to the shadow.            |
| `internal/diff`       | The JSON comparator and ignore patterns.                                        |
| `internal/resilience` | The circuit breaker.                                                            |
| `internal/metrics`    | Prometheus metrics.                                                             |
| `internal/config`     | Config loading, validation and which changes a reload applies.                  |
| `mock/upstream`       | A test upstream with configurable latency, errors and injected response differences. |
| `deploy/`             | Config for the Compose stack and Prometheus.                                    |

CI runs `gofmt`, `go vet` and `go test -race`, and builds both images, on every pull request.

## Contributing

Issues and pull requests are welcome. Please make sure `gofmt`, `go vet` and `go test -race ./...` pass, and add tests
for behaviour changes. For a larger change, open an issue first to discuss the approach.

## License

shadowgate is released under the [MIT License](LICENSE).
