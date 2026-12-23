package proxy

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestStatusRecorder(t *testing.T) {
	cases := []struct {
		name  string
		write func(w http.ResponseWriter)
		want  int
	}{
		{name: "explicit status", write: func(w http.ResponseWriter) { w.WriteHeader(http.StatusTeapot) }, want: http.StatusTeapot},
		{name: "implicit 200 on write", write: func(w http.ResponseWriter) { w.Write([]byte("x")) }, want: http.StatusOK},
		{name: "nothing written", write: func(w http.ResponseWriter) {}, want: http.StatusOK},
		{name: "1xx before the final status", write: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusCreated)
		}, want: http.StatusCreated},
		{name: "only the first final status", write: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusAccepted)
			w.WriteHeader(http.StatusInternalServerError) // ignored by net/http too
		}, want: http.StatusAccepted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &statusRecorder{ResponseWriter: httptest.NewRecorder()}
			tc.write(rec)
			if got := rec.status(); got != tc.want {
				t.Errorf("status() = %d, want %d", got, tc.want)
			}
		})
	}

	inner := httptest.NewRecorder()
	if got := (&statusRecorder{ResponseWriter: inner}).Unwrap(); got != inner {
		t.Error("Unwrap() does not return the wrapped writer")
	}
}

func TestGatewayMetrics(t *testing.T) {
	primary := newJSONServer(t, http.StatusOK, `{"a":1}`, 0)
	shadowUpstream := newJSONServer(t, http.StatusOK, `{"a":2}`, 0)

	reg := prometheus.NewRegistry()
	g, err := New(captureConfig(t, primary.URL, shadowUpstream.URL), slog.New(slog.NewTextHandler(io.Discard, nil)), reg)
	if err != nil {
		t.Fatal(err)
	}
	g.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	g.Close() // waits for the shadow comparison

	want := `
# HELP shadowgate_requests_total Requests proxied, by upstream (primary or canary) and status code returned to the client.
# TYPE shadowgate_requests_total counter
shadowgate_requests_total{code="200",upstream="primary"} 1
# HELP shadowgate_shadow_comparisons_total Shadow responses compared with the primary's, by result: match, mismatch, error (a side gave no response), truncated (statuses equal, a body was cut off) or body_disabled (statuses equal, body comparison turned off).
# TYPE shadowgate_shadow_comparisons_total counter
shadowgate_shadow_comparisons_total{result="mismatch"} 1
# HELP shadowgate_shadow_mismatches_total Shadow mismatches by kind: status or body. One comparison can count as both.
# TYPE shadowgate_shadow_mismatches_total counter
shadowgate_shadow_mismatches_total{kind="body"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want),
		"shadowgate_requests_total", "shadowgate_shadow_comparisons_total", "shadowgate_shadow_mismatches_total"); err != nil {
		t.Error(err)
	}
	// The shadow's own counters are registered too.
	if n, err := testutil.GatherAndCount(reg, "shadowgate_shadow_dropped_total"); err != nil || n != 3 {
		t.Errorf("shadow_dropped_total series = %d (%v), want 3, one per reason", n, err)
	}
}
