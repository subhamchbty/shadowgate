package metrics

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/subhamchbty/shadowgate/internal/config"
	"github.com/subhamchbty/shadowgate/internal/diff"
	"github.com/subhamchbty/shadowgate/internal/resilience"
	"github.com/subhamchbty/shadowgate/internal/shadow"
)

func TestObserveRequest(t *testing.T) {
	m := New(prometheus.NewRegistry())

	m.ObserveRequest("primary", 200, 10*time.Millisecond)
	m.ObserveRequest("primary", 200, 20*time.Millisecond)
	m.ObserveRequest("canary", 503, time.Millisecond)

	if got := testutil.ToFloat64(m.requests.WithLabelValues("primary", "200")); got != 2 {
		t.Errorf("requests{primary,200} = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.requests.WithLabelValues("canary", "503")); got != 1 {
		t.Errorf("requests{canary,503} = %v, want 1", got)
	}
	if got := testutil.CollectAndCount(m.duration); got != 2 {
		t.Errorf("duration series = %d, want 2 (one per upstream)", got)
	}
}

func TestObserveComparison(t *testing.T) {
	cases := []struct {
		name       string
		report     diff.Report
		result     string
		mismatches map[string]float64
	}{
		{name: "match", report: diff.Report{PrimaryStatus: 200, ShadowStatus: 200}, result: ResultMatch},
		{name: "status mismatch", report: diff.Report{PrimaryStatus: 200, ShadowStatus: 500}, result: ResultMismatch,
			mismatches: map[string]float64{"status": 1}},
		{name: "status and body mismatch", report: diff.Report{PrimaryStatus: 200, ShadowStatus: 500, Fields: []diff.Field{{Path: "a"}}},
			result: ResultMismatch, mismatches: map[string]float64{"status": 1, "body": 1}},
		{name: "error", report: diff.Report{Skipped: diff.SkipShadowError}, result: ResultError},
		{name: "truncated, equal status", report: diff.Report{Skipped: diff.SkipTruncated, PrimaryStatus: 200, ShadowStatus: 200}, result: ResultTruncated},
		{name: "body disabled, equal status", report: diff.Report{Skipped: diff.SkipBodyDisabled, PrimaryStatus: 200, ShadowStatus: 200}, result: ResultBodyDisabled},
		{name: "truncated, status differs", report: diff.Report{Skipped: diff.SkipTruncated, PrimaryStatus: 200, ShadowStatus: 404}, result: ResultMismatch,
			mismatches: map[string]float64{"status": 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := New(prometheus.NewRegistry())
			m.ObserveComparison(tc.report, 5*time.Millisecond)

			for _, result := range []string{ResultMatch, ResultMismatch, ResultError, ResultTruncated, ResultBodyDisabled} {
				want := 0.0
				if result == tc.result {
					want = 1
				}
				if got := testutil.ToFloat64(m.comparisons.WithLabelValues(result)); got != want {
					t.Errorf("comparisons{%s} = %v, want %v", result, got, want)
				}
			}
			for _, kind := range []string{"status", "body"} {
				if got := testutil.ToFloat64(m.mismatches.WithLabelValues(kind)); got != tc.mismatches[kind] {
					t.Errorf("mismatches{%s} = %v, want %v", kind, got, tc.mismatches[kind])
				}
			}
		})
	}
}

func TestNilMetricsRecordNothing(t *testing.T) {
	var m *Metrics
	m.ObserveRequest("primary", 200, time.Millisecond)
	m.ObserveComparison(diff.Report{}, time.Millisecond)
}

func TestRegisterShadow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	u, _ := url.Parse(srv.URL)
	s := shadow.New(&config.ShadowConfig{
		URL: config.URL{URL: u}, SamplePercent: 100, Timeout: time.Second, MaxBodyBytes: 4,
		Workers: 1, QueueSize: 1, MaxQueuedBytes: 4, MaxQueueWait: time.Minute,
	}, config.Timeouts{Dial: time.Second, TLSHandshake: time.Second}, nil, nil)
	srv.Close() // so the request below fails

	if p := s.Prepare(httptest.NewRequest(http.MethodGet, "/", nil), ""); p != nil {
		p.Submit()
	}
	s.Prepare(httptest.NewRequest(http.MethodGet, "/", strings.NewReader("too large")), "")
	s.Close()
	s.Prepare(httptest.NewRequest(http.MethodGet, "/", nil), "") // after Close: dropped as closed

	reg := prometheus.NewRegistry()
	RegisterShadow(reg, s)

	want := `
# HELP shadowgate_shadow_dropped_total Shadow requests dropped before being queued, by reason: queue_depth, byte_budget or closed.
# TYPE shadowgate_shadow_dropped_total counter
shadowgate_shadow_dropped_total{reason="byte_budget"} 0
shadowgate_shadow_dropped_total{reason="closed"} 1
shadowgate_shadow_dropped_total{reason="queue_depth"} 0
# HELP shadowgate_shadow_failed_total Shadow requests that got no response (connection error or timeout).
# TYPE shadowgate_shadow_failed_total counter
shadowgate_shadow_failed_total 1
# HELP shadowgate_shadow_too_large_total Sampled requests not mirrored because the request body was over the limit.
# TYPE shadowgate_shadow_too_large_total counter
shadowgate_shadow_too_large_total 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want),
		"shadowgate_shadow_dropped_total", "shadowgate_shadow_failed_total", "shadowgate_shadow_too_large_total"); err != nil {
		t.Error(err)
	}
}

func TestBreakerMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := New(reg)
	m.ObserveCanaryRejected()
	m.ObserveCanaryRejected()
	state := resilience.Open
	RegisterBreakerState(reg, "canary", func() resilience.State { return state })
	RegisterBreakerState(reg, "shadow", func() resilience.State { return resilience.Closed })

	want := `
# HELP shadowgate_breaker_state State of the upstream's circuit breaker: 0 closed, 1 half-open, 2 open. 0 when it has no breaker.
# TYPE shadowgate_breaker_state gauge
shadowgate_breaker_state{upstream="canary"} 2
shadowgate_breaker_state{upstream="shadow"} 0
# HELP shadowgate_canary_breaker_rejected_total Requests drawn for the canary but sent to the primary because the canary's breaker was open or half-open with its probes taken.
# TYPE shadowgate_canary_breaker_rejected_total counter
shadowgate_canary_breaker_rejected_total 2
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want),
		"shadowgate_breaker_state", "shadowgate_canary_breaker_rejected_total"); err != nil {
		t.Error(err)
	}

	// Read on every scrape, so a change shows without registering again.
	state = resilience.HalfOpen
	if err := testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP shadowgate_breaker_state State of the upstream's circuit breaker: 0 closed, 1 half-open, 2 open. 0 when it has no breaker.
# TYPE shadowgate_breaker_state gauge
shadowgate_breaker_state{upstream="canary"} 1
shadowgate_breaker_state{upstream="shadow"} 0
`), "shadowgate_breaker_state"); err != nil {
		t.Error(err)
	}
}
