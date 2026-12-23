// Package metrics exposes the gateway's Prometheus metrics: proxied requests, shadow traffic and comparisons.
package metrics

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/subhamchbty/shadowgate/internal/diff"
	"github.com/subhamchbty/shadowgate/internal/resilience"
	"github.com/subhamchbty/shadowgate/internal/shadow"
)

const namespace = "shadowgate"

// Comparison results, the values of the result label of shadow_comparisons_total.
const (
	ResultMatch        = "match"
	ResultMismatch     = "mismatch"
	ResultError        = "error"         // one side gave no response, so nothing was compared
	ResultTruncated    = "truncated"     // statuses are equal but a body was not kept whole, so bodies were not compared
	ResultBodyDisabled = "body_disabled" // statuses are equal and body comparison is turned off
)

// Metrics records the gateway's metrics. A nil *Metrics records nothing, so code paths without metrics (tests)
// need no checks.
type Metrics struct {
	requests       *prometheus.CounterVec
	duration       *prometheus.HistogramVec
	comparisons    *prometheus.CounterVec
	mismatches     *prometheus.CounterVec
	shadowDuration prometheus.Histogram
	canaryRejected prometheus.Counter
}

// New creates the metrics and registers them with reg.
func New(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "requests_total",
			Help:      "Requests proxied, by upstream (primary or canary) and status code returned to the client.",
		}, []string{"upstream", "code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "request_duration_seconds",
			Help:      "Time to serve a proxied request, by upstream, from receiving it to finishing the response.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"upstream"}),
		comparisons: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "shadow_comparisons_total",
			Help:      "Shadow responses compared with the primary's, by result: match, mismatch, error (a side gave no response), truncated (statuses equal, a body was cut off) or body_disabled (statuses equal, body comparison turned off).",
		}, []string{"result"}),
		mismatches: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "shadow_mismatches_total",
			Help:      "Shadow mismatches by kind: status or body. One comparison can count as both.",
		}, []string{"kind"}),
		shadowDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace,
			Name:      "shadow_duration_seconds",
			Help:      "Time until the shadow's response headers arrived.",
			Buckets:   prometheus.DefBuckets,
		}),
		canaryRejected: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "canary_breaker_rejected_total",
			Help:      "Requests drawn for the canary but sent to the primary because the canary's breaker was open or half-open with its probes taken.",
		}),
	}
	reg.MustRegister(m.requests, m.duration, m.comparisons, m.mismatches, m.shadowDuration, m.canaryRejected)
	return m
}

// ObserveRequest records one proxied request.
func (m *Metrics) ObserveRequest(upstream string, code int, d time.Duration) {
	if m == nil {
		return
	}
	m.requests.WithLabelValues(upstream, strconv.Itoa(code)).Inc()
	m.duration.WithLabelValues(upstream).Observe(d.Seconds())
}

// ObserveCanaryRejected records one request sent to the primary because the canary's breaker refused it.
func (m *Metrics) ObserveCanaryRejected() {
	if m == nil {
		return
	}
	m.canaryRejected.Inc()
}

// ObserveComparison records one comparison; shadowLatency is the shadow's time to response headers.
func (m *Metrics) ObserveComparison(r diff.Report, shadowLatency time.Duration) {
	if m == nil {
		return
	}
	switch {
	case r.Skipped == diff.SkipPrimaryError || r.Skipped == diff.SkipShadowError:
		m.comparisons.WithLabelValues(ResultError).Inc()
		return
	case r.Mismatch():
		m.comparisons.WithLabelValues(ResultMismatch).Inc()
	case r.Skipped == diff.SkipTruncated:
		m.comparisons.WithLabelValues(ResultTruncated).Inc()
	case r.Skipped == diff.SkipBodyDisabled:
		m.comparisons.WithLabelValues(ResultBodyDisabled).Inc()
	default:
		m.comparisons.WithLabelValues(ResultMatch).Inc()
	}
	if r.StatusMismatch() {
		m.mismatches.WithLabelValues("status").Inc()
	}
	if r.BodyMismatch() {
		m.mismatches.WithLabelValues("body").Inc()
	}
	m.shadowDuration.Observe(shadowLatency.Seconds())
}

// RegisterShadow exposes the shadower's own counters. They are read when Prometheus scrapes, so the shadow
// package needs no metrics code and its hot path stays a single atomic add.
func RegisterShadow(reg prometheus.Registerer, s *shadow.Shadower) {
	counter := func(name, help string, value func() uint64, labels prometheus.Labels) prometheus.CounterFunc {
		return prometheus.NewCounterFunc(prometheus.CounterOpts{
			Namespace:   namespace,
			Name:        name,
			Help:        help,
			ConstLabels: labels,
		}, func() float64 { return float64(value()) })
	}

	for _, r := range shadow.DropReasons {
		reg.MustRegister(counter("shadow_dropped_total",
			"Shadow requests dropped before being queued, by reason: queue_depth, byte_budget or closed.",
			func() uint64 { return s.DroppedFor(r) }, prometheus.Labels{"reason": r.String()}))
	}
	reg.MustRegister(
		counter("shadow_expired_total", "Shadow requests skipped because they waited in the queue too long.", s.Expired, nil),
		counter("shadow_too_large_total", "Sampled requests not mirrored because the request body was over the limit.", s.TooLarge, nil),
		counter("shadow_unreadable_total", "Sampled requests not mirrored because the request body could not be read.", s.Unreadable, nil),
		counter("shadow_failed_total", "Shadow requests that got no response (connection error or timeout).", s.Failed, nil),
		counter("shadow_breaker_skipped_total", "Sampled requests not sent to the shadow because its breaker was open or half-open with its probes taken.", s.BreakerSkipped, nil),
	)
}

// RegisterBreakerState exposes the state of one upstream's breaker as breaker_state{upstream}: 0 closed,
// 1 half-open, 2 open. An upstream without a breaker reports 0. state is read on each scrape, so it follows a
// breaker that a reload replaced.
func RegisterBreakerState(reg prometheus.Registerer, upstream string, state func() resilience.State) {
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace:   namespace,
		Name:        "breaker_state",
		Help:        "State of the upstream's circuit breaker: 0 closed, 1 half-open, 2 open. 0 when it has no breaker.",
		ConstLabels: prometheus.Labels{"upstream": upstream},
	}, func() float64 { return float64(state()) }))
}
