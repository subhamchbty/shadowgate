package proxy

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
)

// newHangingServer returns an upstream that does not answer until the caller gives up or release is called.
// Call release before closing the gateway: Close drains the queue, which against a hanging shadow would take
// (queued requests / workers) * shadow timeout.
func newHangingServer(t *testing.T) (srv *httptest.Server, release func()) {
	t.Helper()
	done := make(chan struct{})
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	t.Cleanup(srv.Close)
	var once sync.Once
	return srv, func() { once.Do(func() { close(done) }) }
}

func newFastServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("primary"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func shadowedConfig(t *testing.T, primaryURL, shadowURL string, shadowTimeout time.Duration, workers, queue int) *config.Config {
	t.Helper()
	return &config.Config{
		Primary: config.URL{URL: mustParseURL(t, primaryURL)},
		Shadow: &config.ShadowConfig{
			URL:            config.URL{URL: mustParseURL(t, shadowURL)},
			SamplePercent:  100,
			Timeout:        shadowTimeout,
			MaxBodyBytes:   1024,
			Workers:        workers,
			QueueSize:      queue,
			MaxQueuedBytes: 1 << 20,
			MaxQueueWait:   5 * time.Second,
		},
		Timeouts: config.Timeouts{
			Dial:           2 * time.Second,
			TLSHandshake:   2 * time.Second,
			ResponseHeader: 2 * time.Second,
			Write:          10 * time.Second,
		},
	}
}

// get sends one request through the gateway and returns how long the client waited.
func get(t *testing.T, g *Gateway) time.Duration {
	t.Helper()
	rec := httptest.NewRecorder()
	start := time.Now()
	g.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	elapsed := time.Since(start)

	if rec.Code != http.StatusOK || rec.Body.String() != "primary" {
		t.Fatalf("client got %d %q, want 200 %q", rec.Code, rec.Body.String(), "primary")
	}
	return elapsed
}

func TestHangingShadowAddsNoLatency(t *testing.T) {
	primary := newFastServer(t)
	shadowUpstream, release := newHangingServer(t)

	// The shadow timeout is far longer than any client should wait.
	g := newGateway(shadowedConfig(t, primary.URL, shadowUpstream.URL, 5*time.Second, 2, 100), func(int) int { return 0 }, nil, nil)
	defer g.Close()
	defer release()

	for i := range 20 {
		if elapsed := get(t, g); elapsed > 500*time.Millisecond {
			t.Fatalf("request %d took %v with a hanging shadow, want it unaffected", i, elapsed)
		}
	}
}

func TestFullShadowQueueDropsInsteadOfBlocking(t *testing.T) {
	primary := newFastServer(t)
	shadowUpstream, release := newHangingServer(t)

	// One worker and one queue slot: at most two shadow requests are held, every other one is dropped.
	g := newGateway(shadowedConfig(t, primary.URL, shadowUpstream.URL, 5*time.Second, 1, 1), func(int) int { return 0 }, nil, nil)
	defer g.Close()
	defer release()

	const n = 10
	for i := range n {
		if elapsed := get(t, g); elapsed > 500*time.Millisecond {
			t.Fatalf("request %d took %v with a full shadow queue, want it unaffected", i, elapsed)
		}
	}

	if got := g.shadow.Dropped(); got < n-2 {
		t.Errorf("Dropped() = %d, want at least %d", got, n-2)
	}
}

func TestGatewayCloseLeaksNoGoroutines(t *testing.T) {
	primary := newFastServer(t)
	// No release: the 50ms shadow timeout is what frees the workers here.
	shadowUpstream, _ := newHangingServer(t)
	before := runtime.NumGoroutine()

	g := newGateway(shadowedConfig(t, primary.URL, shadowUpstream.URL, 50*time.Millisecond, 4, 100), func(int) int { return 0 }, nil, nil)
	for range 10 {
		get(t, g)
	}
	g.Close()

	// Goroutines on both sides of a closed connection exit asynchronously, so give them a moment.
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("goroutines: %d before, %d after Close\n%s", before, runtime.NumGoroutine(), buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestGatewayCloseWithHangingShadowIsFast checks that Close returns quickly when the shadow hangs. With a 100ms
// shadow timeout and a 150ms queue wait, the admission limit lets about one request queue at a time, so the drain
// is short because almost nothing was queued, not because stale requests were skipped. Skipping stale requests is
// covered by TestPoolSkipsRequestsThatWaitedTooLong.
func TestGatewayCloseWithHangingShadowIsFast(t *testing.T) {
	primary := newFastServer(t)
	shadowUpstream, _ := newHangingServer(t) // never released: every shadow request runs to its timeout

	const shadowTimeout = 100 * time.Millisecond
	cfg := shadowedConfig(t, primary.URL, shadowUpstream.URL, shadowTimeout, 1, 100)
	cfg.Shadow.MaxQueueWait = 150 * time.Millisecond
	g := newGateway(cfg, func(int) int { return 0 }, nil, nil)

	const n = 20
	for range n {
		get(t, g)
	}
	start := time.Now()
	g.Close()
	elapsed := time.Since(start)

	// About one timeout for the request in flight plus one queued; the rest is slack for a slow machine.
	if elapsed > time.Second {
		t.Errorf("Close took %v, want well under a second", elapsed)
	}
	if sent := n - int(g.shadow.Expired()) - int(g.shadow.Dropped()); sent > 5 {
		t.Errorf("%d requests were sent to the hanging shadow, want only the few the admission limit let in", sent)
	}
}

func TestRequestsThatWouldExpireAreDroppedUpFront(t *testing.T) {
	primary := newFastServer(t)
	shadowUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
	}))
	defer shadowUpstream.Close()

	// One worker at 50ms per request reaches about 4 queued requests within 200ms; the queue would take 1000.
	cfg := shadowedConfig(t, primary.URL, shadowUpstream.URL, time.Second, 1, 1000)
	cfg.Shadow.MaxQueueWait = 200 * time.Millisecond
	g := newGateway(cfg, func(int) int { return 0 }, nil, nil)

	// Let one send (50ms) finish so that the latency is measured rather than assumed to be the 1s timeout.
	get(t, g)
	time.Sleep(200 * time.Millisecond)

	const n = 50
	for range n {
		get(t, g)
	}
	g.Close()

	// The few at the edge of the useful depth may still expire when timing is uneven; without the limit, about
	// 45 of the 50 were buffered and cloned only to expire.
	if got := g.shadow.Expired(); got > 3 {
		t.Errorf("Expired() = %d, want at most 3: requests that cannot be reached in time should be dropped up front", got)
	}
	if got := g.shadow.Dropped(); got < n-10 {
		t.Errorf("Dropped() = %d, want at least %d", got, n-10)
	}
}

func TestGatewayShutdownHonoursDeadline(t *testing.T) {
	primary := newFastServer(t)
	shadowSrv, release := newHangingServer(t)
	defer release()
	g := newGateway(shadowedConfig(t, primary.URL, shadowSrv.URL, time.Minute, 1, 10), rand.IntN, nil, nil)

	get(t, g) // its shadow copy hangs on the only worker

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := g.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown() = %v, want context.DeadlineExceeded with a hanging shadow", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("Shutdown took %v, want it to give up at the deadline", d)
	}
}
