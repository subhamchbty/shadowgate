# Load test results

Produced by `scripts/loadtest.sh` on an Apple Silicon Mac (Go 1.27.5), with the gateway, the mock upstreams and
[vegeta](https://github.com/tsenart/vegeta) on the same machine. Every attack sends `GET /api` at a constant 200
requests per second. The mock primary takes 10ms per request, so 10ms is the floor for every latency below.

Numbers from other machines will differ. What should hold is how the runs compare with each other.

## A slow shadow adds no latency

The same load twice: first without a shadow, then with every request mirrored to a shadow that takes **1 second**
per request.

| Latency     | No shadow | Shadow at 1s per request |
|-------------|----------:|-------------------------:|
| p50         |   10.40ms |                  10.43ms |
| p90         |   10.59ms |                  10.57ms |
| p95         |   10.67ms |                  10.67ms |
| p99         |   11.02ms |                  10.85ms |
| max         |   14.08ms |                  13.32ms |
| Success     |      100% |                     100% |

The two runs are within noise of each other. The shadow can't keep up: 8 workers at 1s each send about 8 requests a
second against 200 arriving. The gateway doesn't wait for it. It admits only what a worker can reach within
`max_queue_wait`, and drops the rest without reading their bodies:

```
shadowgate_shadow_dropped_total{reason="queue_depth"} 1891
shadowgate_shadow_expired_total 26
shadowgate_shadow_duration_seconds_count 72
```

## The breaker takes a failing canary out

The canary gets 20% of traffic and fails 60% of its requests. Its breaker opens at a 50% error rate once it has 20
outcomes in a 10s window.

```
Status Codes  [code:count]  200:1989  500:11
Success       [ratio]       99.45%
```

Clients saw 11 errors out of 2,000. Without the breaker, about 240 requests would have failed (20% of 2,000 is
400 canary requests, and 60% of those fail). The breaker opened within the first second. After that, 387 requests
drawn for the canary went to the primary:

```
shadowgate_breaker_state{upstream="canary"} 2
shadowgate_canary_breaker_rejected_total 387
shadowgate_requests_total{code="200",upstream="primary"} 1979
shadowgate_requests_total{code="500",upstream="canary"} 11
```

After `open_for` (5s) it let 5 probes through. The canary was still failing, so one probe failed and the breaker
opened again:

```
breaker state changed  closed -> open
breaker state changed  open -> half_open     (5s later)
breaker state changed  half_open -> open     (12ms later)
```

## Reloading under load drops nothing

A 15s attack. After 5s, `kill -HUP` moves the canary's weight from 0 to 50; after 10s, to 100.

```
Requests      [total]   3000
Success       [ratio]   100.00%
Status Codes            200:3000
Latencies     p99 11.50ms, max 22.53ms

shadowgate_requests_total{code="200",upstream="canary"} 1492
shadowgate_requests_total{code="200",upstream="primary"} 1508
```

No request failed across both reloads. The split matches the schedule: 5s at 0%, 5s at 50% and 5s at 100% puts
about half the traffic on each upstream.

## Running it

```
scripts/loadtest.sh                         # all three scenarios, about 50s
scripts/loadtest.sh shadow                  # or breaker, or reload
RATE=500 DURATION=20s scripts/loadtest.sh shadow
```

It needs Go and ports 18080, 19090 and 19001–19004. Vegeta is installed into a temporary directory at a pinned
version.
