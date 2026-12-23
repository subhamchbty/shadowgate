package proxy

import (
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
)

// TestReloadUnderConcurrentLoad swaps configs as fast as it can while requests are served from several goroutines.
// Run with -race: it checks that a request never sees a half-built config and that nothing reads routes or breaker
// state without synchronization. Every response must come whole from one of the upstreams.
func TestReloadUnderConcurrentLoad(t *testing.T) {
	primary := newFakeUpstreamServer(t, "primary")
	defer primary.Close()
	canaryA := newFakeUpstreamServer(t, "canary-a")
	defer canaryA.Close()
	canaryB := newFakeUpstreamServer(t, "canary-b")
	defer canaryB.Close()
	shadowA := newFastServer(t)
	shadowB := newFastServer(t)

	base := shadowedConfig(t, primary.URL, shadowA.URL, time.Second, 4, 100)
	breaker := testBreakerConfig()
	breaker.OpenFor = time.Millisecond

	// Each variant changes everything a reload can change: the canary (present or not, URL, weight, breaker) and
	// the shadow (URL, sample percent, methods, breaker).
	variant := func(i int) *config.Config {
		c := *base
		shadow := *base.Shadow
		c.Shadow = &shadow
		switch i % 4 {
		case 0:
			c.Canary = nil
		case 1:
			c.Canary = &config.CanaryConfig{URL: config.URL{URL: mustParseURL(t, canaryA.URL)}, Weight: 50, Breaker: breaker}
		case 2:
			c.Canary = &config.CanaryConfig{URL: config.URL{URL: mustParseURL(t, canaryB.URL)}, Weight: 100}
		case 3:
			b := *breaker
			b.MinRequests = 5
			c.Canary = &config.CanaryConfig{URL: config.URL{URL: mustParseURL(t, canaryA.URL)}, Weight: 20, Breaker: &b}
		}
		if i%2 == 0 {
			shadow.URL = config.URL{URL: mustParseURL(t, shadowB.URL)}
			shadow.Breaker = breaker
		}
		shadow.SamplePercent = float64(i % 101)
		if i%3 == 0 {
			shadow.Methods = []string{"POST"}
		}
		return &c
	}
	variants := make([]*config.Config, 12)
	for i := range variants {
		variants[i] = variant(i)
	}

	g := newGateway(base, rand.IntN, nil, nil)
	defer g.Close()

	valid := map[string]bool{"primary": true, "canary-a": true, "canary-b": true}
	var served atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				rec := httptest.NewRecorder()
				g.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test", nil))
				if rec.Code != http.StatusOK || !valid[rec.Body.String()] {
					t.Errorf("got %d %q, want 200 from one of the upstreams", rec.Code, rec.Body.String())
					return
				}
				served.Add(1)
			}
		})
	}

	reloads := 0
	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); reloads++ {
		g.Reload(variants[reloads%len(variants)])
	}
	close(stop)
	wg.Wait()
	t.Logf("%d reloads while serving %d requests", reloads, served.Load())
	if served.Load() == 0 {
		t.Fatal("no requests were served while reloading")
	}

	// Once reloads stop, every new request follows the last one.
	last := variant(2) // all traffic to canary-b
	g.Reload(last)
	for range 20 {
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test", nil))
		if rec.Body.String() != "canary-b" {
			t.Fatalf("after the final reload got %q, want canary-b", rec.Body.String())
		}
	}
}
