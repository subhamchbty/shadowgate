package proxy

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/subhamchbty/shadowgate/internal/config"
	"github.com/subhamchbty/shadowgate/internal/diff"
	"github.com/subhamchbty/shadowgate/internal/metrics"
	"github.com/subhamchbty/shadowgate/internal/shadow"
)

// RequestIDHeader carries the ID that ties a client request to its primary request, its shadow copy and the logs.
const RequestIDHeader = "X-Request-Id"

// requestID returns the client's request ID when it looks like one, or a new random ID. A client-supplied value
// ends up in logs and in upstream requests, so anything long or unusual is replaced rather than trusted.
func requestID(r *http.Request) string {
	if id := r.Header.Get(RequestIDHeader); validRequestID(id) {
		return id
	}
	return rand.Text()
}

func validRequestID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == ':':
		default:
			return false
		}
	}
	return true
}

// maxLoggedValue is how much of each differing value is logged when values are logged at all.
const maxLoggedValue = 200

// analyzer compares each shadow result with its primary response and logs the mismatches.
type analyzer struct {
	cmp       *diff.Comparator
	metrics   *metrics.Metrics
	log       *slog.Logger
	logValues bool
}

func newAnalyzer(cfg config.CompareConfig, log *slog.Logger, m *metrics.Metrics) (*analyzer, error) {
	// With no body kept (max_body_bytes 0), bodies are reported as not compared rather than as truncated.
	cmp, err := diff.New(diff.Options{Ignore: cfg.IgnoreFields, SkipBodies: cfg.MaxBodyBytes == 0})
	if err != nil {
		return nil, err
	}
	return &analyzer{cmp: cmp, metrics: m, log: log, logValues: cfg.LogValues}, nil
}

// handle runs on a shadow worker, so it only compares, counts and logs.
func (a *analyzer) handle(r shadow.Result) {
	report := a.cmp.Compare(toSide(r.Primary), toSide(r.Shadow))
	a.metrics.ObserveComparison(report, r.Shadow.Latency)

	attrs := []slog.Attr{
		slog.String("request_id", r.RequestID),
		slog.String("method", r.Method),
		slog.String("target", a.loggedTarget(r.Target)),
	}
	if report.Skipped == diff.SkipPrimaryError || report.Skipped == diff.SkipShadowError {
		attrs = append(attrs, slog.String("reason", report.Skipped))
		a.log.LogAttrs(context.Background(), slog.LevelDebug, "shadow comparison skipped", attrs...)
		return
	}
	if !report.Mismatch() {
		return
	}

	attrs = append(attrs,
		slog.Int("primary_status", report.PrimaryStatus),
		slog.Int("shadow_status", report.ShadowStatus),
		slog.Float64("latency_delta_ms", float64(report.LatencyDelta.Microseconds())/1000),
	)
	if report.Skipped == diff.SkipTruncated || report.Skipped == diff.SkipBodyDisabled {
		attrs = append(attrs, slog.String("body_skipped", report.Skipped))
	}
	if len(report.Fields) > 0 {
		attrs = append(attrs, slog.Any("fields", a.fields(report.Fields)))
	}
	if report.MoreFields > 0 {
		attrs = append(attrs, slog.Int("more_fields", report.MoreFields))
	}
	a.log.LogAttrs(context.Background(), slog.LevelWarn, "shadow mismatch", attrs...)
}

// loggedTarget is the request's path and query as logged: query values can hold tokens and email addresses, so
// they are kept only when values are logged at all.
func (a *analyzer) loggedTarget(target string) string {
	if a.logValues {
		return target
	}
	return withoutQueryValues(target)
}

// withoutQueryValues keeps a path or URL and the names of its query parameters, and drops the values:
// "/users?token=abc&email=x" becomes "/users?email=&token=". Names say what kind of request it was without carrying
// the data. A query that does not parse is dropped whole.
func withoutQueryValues(s string) string {
	base, query, ok := strings.Cut(s, "?")
	if !ok {
		return s
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		return base + "?"
	}
	for k := range values {
		values[k] = []string{""}
	}
	return base + "?" + values.Encode()
}

type loggedField struct {
	Path    string `json:"path"`
	Kind    string `json:"kind"`
	Primary string `json:"primary,omitempty"`
	Shadow  string `json:"shadow,omitempty"`
}

func (a *analyzer) fields(fields []diff.Field) []loggedField {
	out := make([]loggedField, len(fields))
	for i, f := range fields {
		out[i] = loggedField{Path: f.Path, Kind: string(f.Kind)}
		if a.logValues {
			out[i].Primary = loggedValue(f.Primary)
			out[i].Shadow = loggedValue(f.Shadow)
		}
	}
	return out
}

func loggedValue(v any) string {
	if v == nil {
		return ""
	}
	s := fmt.Sprint(v)
	if len(s) > maxLoggedValue {
		s = s[:maxLoggedValue] + "…"
	}
	return s
}

func toSide(r shadow.Response) diff.Side {
	return diff.Side{Status: r.Status, Body: r.Body, Truncated: r.Truncated, Latency: r.Latency, Err: r.Err}
}
