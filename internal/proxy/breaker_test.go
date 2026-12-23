package proxy

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
	"github.com/subhamchbty/shadowgate/internal/resilience"
)

func testBreakerConfig() *config.BreakerConfig {
	return &config.BreakerConfig{
		Window:         time.Minute,
		MinRequests:    3,
		ErrorPercent:   50,
		OpenFor:        time.Hour, // stays open for the whole test
		HalfOpenProbes: 1,
	}
}

func TestOpenCanaryBreakerRoutesToPrimary(t *testing.T) {
	primary := newFakeUpstreamServer(t, "primary")
	defer primary.Close()
	var canaryHits atomic.Int32
	canary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		canaryHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer canary.Close()

	cfg := &config.Config{
		Primary: config.URL{URL: mustParseURL(t, primary.URL)},
		Canary: &config.CanaryConfig{
			URL:     config.URL{URL: mustParseURL(t, canary.URL)},
			Weight:  100,
			Breaker: testBreakerConfig(),
		},
		Timeouts: config.Timeouts{Dial: time.Second, TLSHandshake: time.Second, ResponseHeader: time.Second, Write: 5 * time.Second},
	}
	var logs bytes.Buffer
	g := newGateway(cfg, func(int) int { return 0 }, nil, nil)
	g.log = slog.New(slog.NewJSONHandler(&logs, nil))
	defer g.Close()

	serve := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest("GET", "/test", nil))
		return rec
	}

	for range 3 {
		if rec := serve(); rec.Code != http.StatusInternalServerError {
			t.Fatalf("while closed: got %d, want the canary's 500", rec.Code)
		}
	}
	if s := g.router.breakerState(); s != resilience.Open {
		t.Fatalf("breaker state after 3 failures = %v, want open", s)
	}
	for range 5 {
		if rec := serve(); rec.Code != http.StatusOK || rec.Body.String() != "primary" {
			t.Fatalf("while open: got %d %q, want the primary's answer", rec.Code, rec.Body.String())
		}
	}
	if n := canaryHits.Load(); n != 3 {
		t.Errorf("canary received %d requests, want 3: none after the breaker opened", n)
	}
	if !strings.Contains(logs.String(), `"msg":"breaker state changed","upstream":"canary","from":"closed","to":"open"`) {
		t.Errorf("want the state change logged, got:\n%s", logs.String())
	}
}

func TestClientGoneDoesNotCountAgainstCanary(t *testing.T) {
	a := &attempt{sent: time.Now()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.failedWith(ctx)
	if !a.clientGone {
		t.Error("an error after the client went away must not be blamed on the upstream")
	}
}

func TestReloadKeepsOrReplacesCanaryBreaker(t *testing.T) {
	cfg := &config.Config{
		Primary: config.URL{URL: mustParseURL(t, "http://localhost:9001")},
		Canary: &config.CanaryConfig{
			URL:     config.URL{URL: mustParseURL(t, "http://localhost:9002")},
			Weight:  10,
			Breaker: testBreakerConfig(),
		},
	}
	r := newRouter(cfg, func(int) int { return 0 }, nil)
	first := r.current.Load().breaker

	// Only the weight changes: same canary, same limits, so its counts still apply.
	next := *cfg
	canary := *cfg.Canary
	canary.Weight = 50
	canary.Breaker = testBreakerConfig() // equal settings in a new value
	next.Canary = &canary
	r.set(&next)
	if r.current.Load().breaker != first {
		t.Error("breaker replaced although the canary URL and breaker settings did not change")
	}

	canary.URL = config.URL{URL: mustParseURL(t, "http://localhost:9012")}
	r.set(&next)
	second := r.current.Load().breaker
	if second == first {
		t.Error("breaker kept although the canary URL changed")
	}

	canary.Breaker = testBreakerConfig()
	canary.Breaker.MinRequests = 10
	r.set(&next)
	if r.current.Load().breaker == second {
		t.Error("breaker kept although its settings changed")
	}

	canary.Breaker = nil
	r.set(&next)
	if r.current.Load().breaker != nil {
		t.Error("breaker kept after it was removed from the config")
	}
}
