package resilience

import (
	"testing"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
)

// fakeClock is a clock that moves only when told to.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func testConfig() config.BreakerConfig {
	return config.BreakerConfig{
		Window:         10 * time.Second,
		MinRequests:    10,
		ErrorPercent:   50,
		P95Latency:     100 * time.Millisecond,
		P99Latency:     500 * time.Millisecond,
		OpenFor:        30 * time.Second,
		HalfOpenProbes: 3,
	}
}

// run sends n requests through b with the given outcome and reports how many were allowed.
func run(b *Breaker, n int, failed bool, latency time.Duration) (allowed int) {
	for range n {
		if t, ok := b.Allow(); ok {
			allowed++
			t.Done(failed, latency)
		}
	}
	return allowed
}

func TestBreakerTrips(t *testing.T) {
	cases := []struct {
		name     string
		noP95    bool // leave the p95 limit unset, so that only the p99 can trip
		send     func(b *Breaker)
		wantOpen bool
	}{
		{
			name:     "too few requests never trip",
			send:     func(b *Breaker) { run(b, 9, true, 0) },
			wantOpen: false,
		},
		{
			name:     "error rate reached",
			send:     func(b *Breaker) { run(b, 5, false, 0); run(b, 5, true, 0) },
			wantOpen: true,
		},
		{
			name:     "error rate under the limit",
			send:     func(b *Breaker) { run(b, 6, false, 0); run(b, 4, true, 0) },
			wantOpen: false,
		},
		{
			name: "p95 over its limit",
			// 2 of 20 over 100ms: the p95 is the 19th sample, which is slow.
			send:     func(b *Breaker) { run(b, 18, false, time.Millisecond); run(b, 2, false, 200*time.Millisecond) },
			wantOpen: true,
		},
		{
			name: "p95 within its limit",
			// 1 of 20 slow: the 19th sample is still fast.
			send:     func(b *Breaker) { run(b, 19, false, time.Millisecond); run(b, 1, false, 200*time.Millisecond) },
			wantOpen: false,
		},
		{
			name:  "p99 over its limit",
			noP95: true,
			// 1 of 10 over 500ms: with 10 samples the slowest one is the p99.
			send:     func(b *Breaker) { run(b, 9, false, time.Millisecond); run(b, 1, false, time.Second) },
			wantOpen: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			if tc.noP95 {
				cfg.P95Latency = 0
			}
			clock := &fakeClock{t: time.Unix(1000, 0)}
			b := New(cfg, clock.now, nil)
			tc.send(b)
			if got := b.State() == Open; got != tc.wantOpen {
				t.Errorf("open = %v, want %v", got, tc.wantOpen)
			}
		})
	}
}

func TestNilBreakerAllowsEverything(t *testing.T) {
	var b *Breaker
	tk, ok := b.Allow()
	if !ok {
		t.Fatal("nil breaker refused a request")
	}
	tk.Done(true, time.Hour)
	tk.Release()
	if b.State() != Closed {
		t.Errorf("nil breaker state = %v, want closed", b.State())
	}
}
