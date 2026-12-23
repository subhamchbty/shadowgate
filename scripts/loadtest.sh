#!/usr/bin/env bash
# Load tests for the gateway, run against local builds of the gateway and the mock upstream.
#
#   scripts/loadtest.sh            # all scenarios
#   scripts/loadtest.sh shadow     # one of: shadow, breaker, reload
#   RATE=500 DURATION=20s scripts/loadtest.sh shadow
#
# Scenarios:
#   shadow   the same load without a shadow, then with a shadow that takes 1s per request: client latency
#            should not change, because shadow requests are queued and sent in the background.
#   breaker  a canary that fails 60% of requests: its breaker opens and its share goes to the primary.
#   reload   SIGHUP twice during the load, moving canary weight 0 -> 50 -> 100: no request fails.
#
# Uses vegeta (https://github.com/tsenart/vegeta) at a fixed version, installed into a temp directory. It sends at
# a constant rate, so a slow response does not hold back the next request and latency is not understated.
# Ports 18080 (proxy), 19090 (metrics) and 19001-19004 (mocks) must be free.

set -euo pipefail

RATE=${RATE:-200}         # requests per second
DURATION=${DURATION:-10s} # per attack
VEGETA_VERSION=v12.13.0

cd "$(dirname "$0")/.."
work=$(mktemp -d)
pids=()        # mocks
gateway_pid=   # the gateway, while one is running

# cleanup stops everything this script started, however it exits (an error under set -e, or Ctrl-C), so that a
# failed run does not leave a gateway or mock holding the ports and break the next one.
cleanup() {
	if [ -n "$gateway_pid" ]; then kill "$gateway_pid" 2>/dev/null || true; fi
	for pid in ${pids[@]+"${pids[@]}"}; do kill "$pid" 2>/dev/null || true; done
	wait 2>/dev/null || true
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM # exit through the EXIT trap on Ctrl-C or kill, too

echo "Building the gateway, the mock and vegeta ${VEGETA_VERSION}..."
go build -o "$work/gateway" ./cmd/gateway
go build -o "$work/mock" ./mock/upstream
GOBIN="$work" go install "github.com/tsenart/vegeta/v12@${VEGETA_VERSION}"
vegeta="$work/vegeta"

# mock NAME ARGS... starts a mock upstream in the background.
mock() {
	local name=$1
	shift
	"$work/mock" "$@" >"$work/$name.log" 2>&1 &
	pids+=($!)
}

stop_mocks() {
	for pid in ${pids[@]+"${pids[@]}"}; do kill "$pid" 2>/dev/null || true; done
	wait 2>/dev/null || true
	pids=()
}

# config [EXTRA_YAML] writes $work/config.yaml: a primary on 19001 plus whatever EXTRA_YAML adds.
config() {
	cat >"$work/config.yaml" <<EOF
listen: "127.0.0.1:18080"
metrics_listen: "127.0.0.1:19090"
primary: "http://127.0.0.1:19001"
${1:-}
timeouts:
  dial: 2s
  tls_handshake: 2s
  response_header: 10s
  write: 30s
  shutdown: 10s
EOF
}

start_gateway() {
	"$work/gateway" -config "$work/config.yaml" >"$work/gateway.log" 2>&1 &
	gateway_pid=$!
	for _ in $(seq 50); do
		curl -sf -o /dev/null http://127.0.0.1:19090/metrics && return
		sleep 0.1
	done
	echo "gateway did not start:" >&2
	cat "$work/gateway.log" >&2
	exit 1
}

stop_gateway() {
	kill -TERM "$gateway_pid"
	wait "$gateway_pid" || true
	gateway_pid=
}

# attack [DURATION] sends GET /api at RATE for DURATION and prints vegeta's report.
attack() {
	echo "GET http://127.0.0.1:18080/api" |
		"$vegeta" attack -rate="$RATE" -duration="${1:-$DURATION}" |
		"$vegeta" report
}

# metrics PATTERN prints the gateway's metrics whose names match PATTERN.
metrics() {
	curl -s http://127.0.0.1:19090/metrics | grep -E "^shadowgate_($1)" || true
}

scenario_shadow() {
	echo
	echo "=== shadow: does a slow shadow add latency? (${RATE}/s for ${DURATION}) ==="
	mock primary -port 19001 -latency 10ms
	mock shadow -port 19003 -latency 1s
	sleep 0.5

	echo
	echo "--- without a shadow ---"
	config
	start_gateway
	attack
	stop_gateway

	echo
	echo "--- with every request mirrored to a shadow that takes 1s ---"
	config "shadow:
  url: \"http://127.0.0.1:19003\"
  sample_percent: 100
  timeout: 2s
  workers: 8
  queue_size: 200
  max_queued_bytes: 1048576
  max_queue_wait: 500ms"
	start_gateway
	attack
	echo
	echo "Shadow requests (8 workers at 1s each can send about 8/s; the rest are dropped, never waited for):"
	metrics 'shadow_(dropped|expired|failed)_total|shadow_duration_seconds_count'
	stop_gateway
	stop_mocks
}

scenario_breaker() {
	echo
	echo "=== breaker: a canary failing 60% of requests (${RATE}/s for ${DURATION}) ==="
	mock primary -port 19001 -latency 10ms
	mock canary -port 19002 -latency 10ms -error-rate 0.6
	sleep 0.5
	config "canary:
  url: \"http://127.0.0.1:19002\"
  weight: 20
  breaker:
    window: 10s
    min_requests: 20
    error_percent: 50
    open_for: 5s
    half_open_probes: 5"
	start_gateway
	attack
	echo
	echo "Breaker (2 = open) and where requests went:"
	metrics 'breaker_state\{upstream="canary"|canary_breaker_rejected_total|requests_total'
	echo
	echo "State changes:"
	grep '"breaker state changed"' "$work/gateway.log" || true
	stop_gateway
	stop_mocks
}

scenario_reload() {
	echo
	echo "=== reload: canary weight 0 -> 50 -> 100 by SIGHUP during the load (${RATE}/s for 15s) ==="
	mock primary -port 19001 -latency 10ms
	mock canary -port 19004 -latency 10ms -version v2
	sleep 0.5
	canary() {
		config "canary:
  url: \"http://127.0.0.1:19004\"
  weight: $1"
	}
	canary 0
	start_gateway

	attack 15s >"$work/reload-report.txt" &
	local attack_pid=$!
	sleep 5
	canary 50
	kill -HUP "$gateway_pid"
	sleep 5
	canary 100
	kill -HUP "$gateway_pid"
	wait "$attack_pid"

	cat "$work/reload-report.txt"
	echo
	echo "Where requests went:"
	metrics 'requests_total'
	echo
	echo "Reloads:"
	grep -E '"config reload' "$work/gateway.log" || true
	stop_gateway
	stop_mocks
}

case "${1:-all}" in
shadow) scenario_shadow ;;
breaker) scenario_breaker ;;
reload) scenario_reload ;;
all)
	scenario_shadow
	scenario_breaker
	scenario_reload
	;;
*)
	echo "unknown scenario: $1 (want shadow, breaker, reload or nothing for all)" >&2
	exit 2
	;;
esac
