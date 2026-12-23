package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
	"github.com/subhamchbty/shadowgate/internal/shadow"
)

// newTestAnalyzer returns an analyzer that logs JSON lines, from debug level up, into the returned buffer.
func newTestAnalyzer(t *testing.T, cfg config.CompareConfig) (*analyzer, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a, err := newAnalyzer(cfg, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	return a, &buf
}

// logLines decodes the JSON log lines in buf.
func logLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		lines = append(lines, m)
	}
	return lines
}

func result(primaryStatus int, primaryBody string, shadowStatus int, shadowBody string) shadow.Result {
	return shadow.Result{
		RequestID: "req-1",
		Method:    http.MethodGet,
		Target:    "/users/1?x=y",
		Primary:   shadow.Response{Status: primaryStatus, Body: []byte(primaryBody), Latency: 10 * time.Millisecond},
		Shadow:    shadow.Response{Status: shadowStatus, Body: []byte(shadowBody), Latency: 35 * time.Millisecond},
	}
}

func TestAnalyzerLogsMismatch(t *testing.T) {
	a, buf := newTestAnalyzer(t, config.CompareConfig{MaxBodyBytes: 1024, IgnoreFields: []string{"version"}})

	a.handle(result(200, `{"version":"v1","name":"Ann","id":1}`, 503, `{"version":"v2","id":1}`))

	lines := logLines(t, buf)
	if len(lines) != 1 {
		t.Fatalf("logged %d lines, want 1", len(lines))
	}
	l := lines[0]
	want := map[string]any{
		"level": "WARN", "msg": "shadow mismatch", "request_id": "req-1", "method": "GET", "target": "/users/1?x=", // query values left out
		"primary_status": 200.0, "shadow_status": 503.0, "latency_delta_ms": 25.0,
	}
	for k, v := range want {
		if l[k] != v {
			t.Errorf("%s = %v, want %v", k, l[k], v)
		}
	}
	fields, _ := l["fields"].([]any)
	if len(fields) != 1 {
		t.Fatalf("fields = %v, want only name (version is ignored)", l["fields"])
	}
	f := fields[0].(map[string]any)
	if f["path"] != "name" || f["kind"] != "removed" {
		t.Errorf("field = %v, want path name, kind removed", f)
	}
	if _, ok := f["primary"]; ok {
		t.Errorf("field = %v, want no values unless log_values is on", f)
	}
}

func TestAnalyzerLogsValuesWhenEnabled(t *testing.T) {
	a, buf := newTestAnalyzer(t, config.CompareConfig{MaxBodyBytes: 1024, LogValues: true})

	long := strings.Repeat("x", 300)
	a.handle(result(200, `{"name":"Ann","bio":"`+long+`"}`, 200, `{"name":"Bob","bio":"y"}`))

	line := logLines(t, buf)[0]
	if line["target"] != "/users/1?x=y" {
		t.Errorf("target = %v, want the full query when values are logged", line["target"])
	}
	fields := line["fields"].([]any)
	bio, name := fields[0].(map[string]any), fields[1].(map[string]any)
	if name["primary"] != "Ann" || name["shadow"] != "Bob" {
		t.Errorf("name = %v, want primary Ann, shadow Bob", name)
	}
	if got := bio["primary"].(string); len(got) > maxLoggedValue+len("…") {
		t.Errorf("logged a %d-byte value, want it cut at %d", len(got), maxLoggedValue)
	}
}

func TestAnalyzerQuietWhenEqual(t *testing.T) {
	a, buf := newTestAnalyzer(t, config.CompareConfig{MaxBodyBytes: 1024})

	a.handle(result(200, `{"a":1}`, 200, `{"a":1.0}`))

	if buf.Len() != 0 {
		t.Errorf("logged %q, want nothing for matching responses", buf.String())
	}
}

func TestAnalyzerSkippedIsDebug(t *testing.T) {
	a, buf := newTestAnalyzer(t, config.CompareConfig{})
	r := result(200, `{}`, 0, "")
	r.Shadow = shadow.Response{Err: errors.New("timeout")}

	a.handle(r)

	lines := logLines(t, buf)
	if len(lines) != 1 || lines[0]["level"] != "DEBUG" || lines[0]["reason"] != "shadow_error" {
		t.Errorf("logged %v, want one DEBUG line with reason shadow_error", lines)
	}
}

func TestValidRequestID(t *testing.T) {
	for _, ok := range []string{"abc", "A-1_b.c:d", strings.Repeat("a", 128)} {
		if !validRequestID(ok) {
			t.Errorf("validRequestID(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", strings.Repeat("a", 129), "a b", "a\nb", "a\"b", "é"} {
		if validRequestID(bad) {
			t.Errorf("validRequestID(%q) = true, want false", bad)
		}
	}
}

func TestGatewayRequestIDReachesEveryone(t *testing.T) {
	cases := []struct {
		name     string
		clientID string
		keep     bool
	}{
		{name: "client ID kept", clientID: "client-42", keep: true},
		{name: "unusual client ID replaced", clientID: "has spaces", keep: false},
		{name: "missing ID generated", clientID: "", keep: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(chan string, 2)
			echo := func(w http.ResponseWriter, r *http.Request) { seen <- r.Header.Get(RequestIDHeader) }
			primary := httptest.NewServer(http.HandlerFunc(echo))
			defer primary.Close()
			shadowUpstream := httptest.NewServer(http.HandlerFunc(echo))
			defer shadowUpstream.Close()

			results := make(chan shadow.Result, 1)
			g := newGateway(captureConfig(t, primary.URL, shadowUpstream.URL), func(int) int { return 0 }, func(r shadow.Result) { results <- r }, nil)

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.clientID != "" {
				req.Header.Set(RequestIDHeader, tc.clientID)
			}
			g.ServeHTTP(httptest.NewRecorder(), req)
			g.Close()

			primaryID, shadowID, resultID := <-seen, <-seen, (<-results).RequestID
			if primaryID == "" || primaryID != shadowID || primaryID != resultID {
				t.Fatalf("IDs: primary %q, shadow %q, result %q; want one non-empty ID everywhere", primaryID, shadowID, resultID)
			}
			if got := primaryID == tc.clientID; got != tc.keep {
				t.Errorf("ID = %q, client sent %q; kept = %v, want %v", primaryID, tc.clientID, got, tc.keep)
			}
		})
	}
}

func TestAnalyzerBodyDisabled(t *testing.T) {
	a, buf := newTestAnalyzer(t, config.CompareConfig{MaxBodyBytes: 0})
	r := result(200, "", 503, "")
	r.Primary.Truncated, r.Shadow.Truncated = true, true // what the capture reports when no body is kept

	a.handle(r)

	lines := logLines(t, buf)
	if len(lines) != 1 || lines[0]["body_skipped"] != "body_disabled" {
		t.Errorf("logged %v, want one mismatch with body_skipped body_disabled", lines)
	}
}

func TestProxyErrorIsLoggedWithRequestID(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	downURL := down.URL
	down.Close()

	cfg := captureConfig(t, downURL, downURL+"/shadow")
	cfg.Shadow = nil
	g := newGateway(cfg, func(int) int { return 0 }, nil, nil)
	defer g.Close()
	var buf bytes.Buffer
	g.log = slog.New(slog.NewJSONHandler(&buf, nil))

	req := httptest.NewRequest(http.MethodGet, "/users/1?token=secret&email=a@example.com", nil)
	req.Header.Set(RequestIDHeader, "req-502")
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
	lines := logLines(t, &buf)
	if len(lines) != 1 {
		t.Fatalf("logged %d lines, want 1", len(lines))
	}
	l := lines[0]
	if l["level"] != "ERROR" || l["msg"] != "proxy error" || l["request_id"] != "req-502" || l["upstream"] != "primary" ||
		l["url"] != downURL+"/users/1?email=&token=" || !strings.Contains(l["error"].(string), "connection refused") {
		t.Errorf("logged %v, want an ERROR proxy error line with request_id, upstream, url and error", l)
	}
}

func TestWithoutQueryValues(t *testing.T) {
	cases := map[string]string{
		"/users":                       "/users",
		"/users?token=abc&email=a@b.c": "/users?email=&token=",
		"/users?a=1&a=2":               "/users?a=",
		"/users?":                      "/users?",
		"/users?bad=%zz":               "/users?",
		"http://up:9001/x?key=secret":  "http://up:9001/x?key=",
	}
	for in, want := range cases {
		if got := withoutQueryValues(in); got != want {
			t.Errorf("withoutQueryValues(%q) = %q, want %q", in, got, want)
		}
	}
}
