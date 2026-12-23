package resilience

import (
	"slices"
	"sync"
	"testing"
	"time"
)

// newTestBreaker returns a breaker on a fake clock that records its state changes.
func newTestBreaker() (*Breaker, *fakeClock, *[]string) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	var changes []string
	b := New(testConfig(), clock.now, func(from, to State) { changes = append(changes, from.String()+"->"+to.String()) })
	return b, clock, &changes
}

// trip opens b with failures.
func trip(t *testing.T, b *Breaker) {
	t.Helper()
	run(b, testConfig().MinRequests, true, 0)
	if s := b.State(); s != Open {
		t.Fatalf("state after failures = %v, want open", s)
	}
}

func TestBreakerOpenRefusesUntilOpenForHasPassed(t *testing.T) {
	b, clock, _ := newTestBreaker()
	trip(t, b)

	clock.advance(testConfig().OpenFor - time.Nanosecond)
	if _, ok := b.Allow(); ok {
		t.Fatal("open breaker allowed a request before OpenFor had passed")
	}
	clock.advance(time.Nanosecond)
	// State moves to half-open by itself, with no request needed, so the metric does not lag.
	if s := b.State(); s != HalfOpen {
		t.Errorf("state once OpenFor has passed = %v, want half_open", s)
	}
}

func TestBreakerHalfOpenAdmitsOnlyTheProbes(t *testing.T) {
	b, clock, _ := newTestBreaker()
	trip(t, b)
	clock.advance(testConfig().OpenFor)

	var tickets []Ticket
	for range testConfig().HalfOpenProbes {
		tk, ok := b.Allow()
		if !ok {
			t.Fatalf("half-open breaker refused probe %d", len(tickets)+1)
		}
		tickets = append(tickets, tk)
	}
	if _, ok := b.Allow(); ok {
		t.Fatal("half-open breaker allowed more requests than probes")
	}

	// A released probe frees its slot.
	tickets[0].Release()
	tk, ok := b.Allow()
	if !ok {
		t.Fatal("half-open breaker refused a probe after one was released")
	}
	tickets[0] = tk

	// A probe that succeeded still counts against the limit, so successes plus probes in flight never exceed it.
	tickets[1].Done(false, time.Millisecond)
	if _, ok := b.Allow(); ok {
		t.Error("half-open breaker allowed a probe beyond those still needed")
	}
}

func TestBreakerClosesWhenAllProbesSucceed(t *testing.T) {
	b, clock, changes := newTestBreaker()
	trip(t, b)
	clock.advance(testConfig().OpenFor)

	for i := range testConfig().HalfOpenProbes {
		tk, ok := b.Allow()
		if !ok {
			t.Fatalf("probe %d refused", i+1)
		}
		tk.Done(false, time.Millisecond)
	}
	if s := b.State(); s != Closed {
		t.Fatalf("state after all probes succeeded = %v, want closed", s)
	}
	want := []string{"closed->open", "open->half_open", "half_open->closed"}
	if !slices.Equal(*changes, want) {
		t.Errorf("changes = %v, want %v", *changes, want)
	}

	// The failures that opened it were cleared: a few more do not reopen it, although together with the old ones
	// they would be over the limit.
	run(b, testConfig().MinRequests-1, true, 0)
	if s := b.State(); s != Closed {
		t.Errorf("state = %v, want closed: the window must start empty after closing", s)
	}
}

func TestBreakerReopensOnFailedProbe(t *testing.T) {
	cases := []struct {
		name    string
		failed  bool
		latency time.Duration
	}{
		{name: "error", failed: true},
		{name: "slower than the larger latency limit", latency: testConfig().P99Latency + time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, clock, changes := newTestBreaker()
			trip(t, b)
			clock.advance(testConfig().OpenFor)

			ok1, _ := b.Allow()
			ok2, _ := b.Allow()
			ok1.Done(false, time.Millisecond)
			ok2.Done(tc.failed, tc.latency)
			if s := b.State(); s != Open {
				t.Fatalf("state after a failed probe = %v, want open", s)
			}
			want := []string{"closed->open", "open->half_open", "half_open->open"}
			if !slices.Equal(*changes, want) {
				t.Errorf("changes = %v, want %v", *changes, want)
			}

			// Open again for a full OpenFor from the failed probe.
			clock.advance(testConfig().OpenFor - time.Nanosecond)
			if _, ok := b.Allow(); ok {
				t.Error("reopened breaker allowed a request before a new OpenFor had passed")
			}
		})
	}
}

func TestBreakerProbeBetweenLimitsSucceeds(t *testing.T) {
	// A probe between the p95 and p99 limits is within the larger one, so it counts as a success: one sample says
	// nothing about the p95.
	b, clock, _ := newTestBreaker()
	trip(t, b)
	clock.advance(testConfig().OpenFor)
	for range testConfig().HalfOpenProbes {
		tk, _ := b.Allow()
		tk.Done(false, testConfig().P95Latency+time.Millisecond)
	}
	if s := b.State(); s != Closed {
		t.Errorf("state = %v, want closed", s)
	}
}

func TestBreakerIgnoresOutcomesFromBeforeAStateChange(t *testing.T) {
	b, clock, _ := newTestBreaker()
	stale, _ := b.Allow() // let in while closed, finishes after the breaker has moved on
	trip(t, b)
	clock.advance(testConfig().OpenFor)

	probe, _ := b.Allow()
	stale.Done(true, 0) // would reopen a half-open breaker if it counted
	if s := b.State(); s != HalfOpen {
		t.Fatalf("state after a stale failure = %v, want half_open", s)
	}
	stale.Release() // nor may it free a probe slot it never held
	probe.Done(false, 0)
	if s := b.State(); s != HalfOpen {
		t.Errorf("state = %v, want still half_open with %d of %d probes done", s, 1, testConfig().HalfOpenProbes)
	}
}

func TestBreakerForgetsOldFailures(t *testing.T) {
	b, clock, _ := newTestBreaker()
	run(b, testConfig().MinRequests-1, true, 0)
	clock.advance(testConfig().Window)
	run(b, 1, true, 0)
	if s := b.State(); s != Closed {
		t.Errorf("state = %v, want closed: the earlier failures have left the window", s)
	}
}

func TestBreakerConcurrentUse(t *testing.T) {
	// For the race detector: Allow, Done, Release and State from many goroutines while the breaker trips and recovers.
	cfg := testConfig()
	cfg.OpenFor = time.Millisecond
	b := New(cfg, time.Now, nil)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 2000 {
				tk, ok := b.Allow()
				if !ok {
					b.State()
					continue
				}
				switch (g + i) % 3 {
				case 0:
					tk.Done(true, 0)
				case 1:
					tk.Done(false, time.Millisecond)
				default:
					tk.Release()
				}
			}
		})
	}
	wg.Wait()
}

func TestBreakerFastPathsTakeNoLock(t *testing.T) {
	b, clock, _ := newTestBreaker()

	// With the mutex held elsewhere, the closed and still-open answers must come back without waiting for it.
	check := func(name string, wantAllowed bool, wantState State) {
		t.Helper()
		b.mu.Lock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			if _, ok := b.Allow(); ok != wantAllowed {
				t.Errorf("%s: Allow() = %v, want %v", name, ok, wantAllowed)
			}
			if s := b.State(); s != wantState {
				t.Errorf("%s: State() = %v, want %v", name, s, wantState)
			}
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: Allow or State waited for the mutex", name)
		}
		b.mu.Unlock()
	}

	check("closed", true, Closed)
	trip(t, b)
	clock.advance(testConfig().OpenFor / 2)
	check("open", false, Open)
}

func TestBreakerAdmitsTakesNoProbe(t *testing.T) {
	b, clock, _ := newTestBreaker()
	if !b.Admits() {
		t.Fatal("closed breaker does not admit")
	}
	trip(t, b)
	if b.Admits() {
		t.Fatal("open breaker admits before OpenFor has passed")
	}
	clock.advance(testConfig().OpenFor)

	// Asking does not use up the probes.
	for range 10 {
		if !b.Admits() {
			t.Fatal("half-open breaker with free probes does not admit")
		}
	}
	var tickets []Ticket
	for range testConfig().HalfOpenProbes {
		tk, ok := b.Allow()
		if !ok {
			t.Fatal("Admits used up a probe slot")
		}
		tickets = append(tickets, tk)
	}
	if b.Admits() {
		t.Error("half-open breaker admits with all its probes taken")
	}
	tickets[0].Release()
	if !b.Admits() {
		t.Error("half-open breaker does not admit after a probe was released")
	}
}
