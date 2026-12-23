package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
	"github.com/subhamchbty/shadowgate/internal/shadow"
)

// newJSONServer returns an upstream that answers every request with status and body after delay.
func newJSONServer(t *testing.T, status int, body string, delay time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func captureConfig(t *testing.T, primaryURL, shadowURL string) *config.Config {
	t.Helper()
	cfg := shadowedConfig(t, primaryURL, shadowURL, time.Second, 2, 10)
	cfg.Shadow.Compare.MaxBodyBytes = 1024
	return cfg
}

func waitResult(t *testing.T, results <-chan shadow.Result) shadow.Result {
	t.Helper()
	select {
	case r := <-results:
		return r
	case <-time.After(2 * time.Second):
		t.Fatal("no shadow result")
		return shadow.Result{}
	}
}

func TestGatewayCapturesPrimaryAndShadow(t *testing.T) {
	primary := newJSONServer(t, http.StatusOK, `{"v":1}`, 30*time.Millisecond)
	shadowUpstream := newJSONServer(t, http.StatusNotFound, `{"v":2}`, 0)

	results := make(chan shadow.Result, 1)
	g := newGateway(captureConfig(t, primary.URL, shadowUpstream.URL), func(int) int { return 0 }, func(r shadow.Result) { results <- r }, nil)
	defer g.Close()

	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/items?id=7", nil))

	if rec.Code != http.StatusOK || rec.Body.String() != `{"v":1}` {
		t.Fatalf("client got %d %q, want the primary's 200 {\"v\":1}", rec.Code, rec.Body.String())
	}

	r := waitResult(t, results)
	if r.Target != "/items?id=7" {
		t.Errorf("Target = %q, want /items?id=7", r.Target)
	}
	if r.Primary.Status != http.StatusOK || string(r.Primary.Body) != `{"v":1}` || r.Primary.Truncated {
		t.Errorf("primary = %d %q truncated=%v, want 200 {\"v\":1}", r.Primary.Status, r.Primary.Body, r.Primary.Truncated)
	}
	if r.Shadow.Status != http.StatusNotFound || string(r.Shadow.Body) != `{"v":2}` {
		t.Errorf("shadow = %d %q, want 404 {\"v\":2}", r.Shadow.Status, r.Shadow.Body)
	}
	// Latency is measured from when the request is sent, so it includes the primary's 30ms.
	if r.Primary.Latency < 30*time.Millisecond {
		t.Errorf("primary latency = %v, want at least 30ms", r.Primary.Latency)
	}
}

func TestGatewayDoesNotMirrorCanaryTraffic(t *testing.T) {
	primary := newJSONServer(t, http.StatusOK, "primary", 0)
	canary := newJSONServer(t, http.StatusOK, "canary", 0)
	shadowUpstream := newJSONServer(t, http.StatusOK, "shadow", 0)

	results := make(chan shadow.Result, 10)
	cfg := captureConfig(t, primary.URL, shadowUpstream.URL)
	cfg.Canary = &config.CanaryConfig{URL: config.URL{URL: mustParseURL(t, canary.URL)}, Weight: 50}

	roll := 0
	g := newGateway(cfg, func(int) int { return roll }, func(r shadow.Result) { results <- r }, nil)

	roll = 10 // under the weight: canary
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Body.String() != "canary" {
		t.Fatalf("client got %q, want the canary", rec.Body.String())
	}

	roll = 90 // primary
	g.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	g.Close()

	if n := len(results); n != 1 {
		t.Fatalf("%d results, want 1: only the request served by the primary is mirrored", n)
	}
	if r := <-results; string(r.Primary.Body) != "primary" {
		t.Errorf("result compares against %q, want the primary", r.Primary.Body)
	}
}

func TestGatewayCapturesPrimaryError(t *testing.T) {
	down := newJSONServer(t, http.StatusOK, "", 0)
	downURL := down.URL
	down.Close() // nothing listens there any more
	shadowUpstream := newJSONServer(t, http.StatusOK, "shadow", 0)

	results := make(chan shadow.Result, 1)
	g := newGateway(captureConfig(t, downURL, shadowUpstream.URL), func(int) int { return 0 }, func(r shadow.Result) { results <- r }, nil)
	defer g.Close()

	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusBadGateway {
		t.Errorf("client got %d, want 502", rec.Code)
	}

	r := waitResult(t, results)
	if r.Primary.Err == nil {
		t.Errorf("primary = %+v, want Err set", r.Primary)
	}
	if r.Shadow.Status != http.StatusOK {
		t.Errorf("shadow status = %d, want 200: the shadow is still sent", r.Shadow.Status)
	}
}
