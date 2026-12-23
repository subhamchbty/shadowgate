package shadow

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestPoolRunsQueuedRequests(t *testing.T) {
	var sent atomic.Int32
	p := newPool(2, 10, 1<<20, time.Minute, 0, func(*http.Request) bool { sent.Add(1); return true })

	for range 5 {
		if !p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil), 0) {
			t.Fatal("enqueue() = false, want true while the queue has room")
		}
	}
	p.close()

	if got := sent.Load(); got != 5 {
		t.Errorf("sent %d requests, want 5", got)
	}
	if got := p.droppedTotal(); got != 0 {
		t.Errorf("dropped = %d, want 0", got)
	}
}

func TestPoolDropsWhenFull(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	p := newPool(1, 1, 1<<20, time.Minute, 0, func(*http.Request) bool {
		started <- struct{}{}
		<-release
		return true
	})
	defer p.close()
	defer close(release)

	req := httptest.NewRequest(http.MethodGet, "/", nil)

	// The only worker picks up the first request and blocks; the second fills the queue.
	if !p.enqueue(req, 0) {
		t.Fatal("first enqueue() = false, want true")
	}
	<-started
	if !p.enqueue(req, 0) {
		t.Fatal("second enqueue() = false, want true")
	}

	done := make(chan bool)
	go func() { done <- p.enqueue(req, 0) }()
	select {
	case ok := <-done:
		if ok {
			t.Error("enqueue() on a full queue = true, want false")
		}
	case <-time.After(time.Second):
		t.Fatal("enqueue() blocked on a full queue")
	}

	if got := p.droppedTotal(); got != 1 {
		t.Errorf("dropped = %d, want 1", got)
	}
}

func TestPoolCloseWaitsForQueuedRequests(t *testing.T) {
	var sent atomic.Int32
	p := newPool(1, 10, 1<<20, time.Minute, 0, func(*http.Request) bool {
		time.Sleep(10 * time.Millisecond)
		sent.Add(1)
		return true
	})

	for range 3 {
		p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil), 0)
	}
	p.close()

	if got := sent.Load(); got != 3 {
		t.Errorf("sent %d requests before close returned, want 3", got)
	}
}

func TestPoolEnqueueAfterClose(t *testing.T) {
	p := newPool(1, 1, 1<<20, time.Minute, 0, func(*http.Request) bool { return true })
	p.close()
	p.close() // a second close is a no-op

	if p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil), 0) {
		t.Error("enqueue() after close = true, want false")
	}
	if got := p.droppedTotal(); got != 1 {
		t.Errorf("dropped = %d, want 1", got)
	}
}

func TestPoolDropsOverByteBudget(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	p := newPool(1, 10, 10, time.Minute, 0, func(*http.Request) bool {
		select {
		case started <- struct{}{}: // only the first request is waited for
		default:
		}
		<-release
		return true
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)

	// A request being sent still holds its body, so it counts against the budget.
	if !p.enqueue(req, 6) {
		t.Fatal("enqueue(6) = false, want true")
	}
	<-started
	if !p.enqueue(req, 4) {
		t.Fatal("enqueue(4) = false, want true: 6+4 is exactly the budget")
	}
	if p.enqueue(req, 1) {
		t.Error("enqueue(1) = true, want false: the budget is used up although the queue has room")
	}
	if !p.enqueue(req, 0) {
		t.Error("enqueue(0) = false, want true: a request without a body costs no budget")
	}
	if got := p.droppedTotal(); got != 1 {
		t.Errorf("dropped = %d, want 1", got)
	}

	close(release)
	p.close()
	if got := p.bytes.Load(); got != 0 {
		t.Errorf("bytes held after all requests finished = %d, want 0", got)
	}
}

// fakeClock is safe to read from the workers while the test moves it.
type fakeClock struct{ ns atomic.Int64 }

func (c *fakeClock) now() time.Time          { return time.Unix(0, c.ns.Load()) }
func (c *fakeClock) advance(d time.Duration) { c.ns.Add(int64(d)) }

func TestPoolSkipsRequestsThatWaitedTooLong(t *testing.T) {
	cases := []struct {
		name     string
		waited   time.Duration
		wantSent bool
	}{
		{name: "waited exactly the limit", waited: time.Second, wantSent: true},
		{name: "waited past the limit", waited: time.Second + 1, wantSent: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := &fakeClock{}
			started := make(chan struct{}, 1)
			release := make(chan struct{})
			var sent []string
			p := newPool(1, 10, 1<<20, time.Second, 0, func(r *http.Request) bool {
				sent = append(sent, r.URL.Path) // only the single worker touches this
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
				return true
			})
			p.now = clock.now // set before the first enqueue, so the worker sees it

			// The first request occupies the only worker; the second waits in the queue while the clock moves.
			p.enqueue(httptest.NewRequest(http.MethodGet, "/first", nil), 0)
			<-started
			p.enqueue(httptest.NewRequest(http.MethodGet, "/second", nil), 4)
			clock.advance(tc.waited)
			close(release)
			p.close()

			gotSent := len(sent) == 2
			if gotSent != tc.wantSent {
				t.Errorf("sent %v, want second request sent = %v", sent, tc.wantSent)
			}
			wantExpired := uint64(0)
			if !tc.wantSent {
				wantExpired = 1
			}
			if got := p.expired.Load(); got != wantExpired {
				t.Errorf("expired = %d, want %d", got, wantExpired)
			}
			if got := p.bytes.Load(); got != 0 {
				t.Errorf("bytes held = %d, want 0: a skipped request must give its budget back", got)
			}
		})
	}
}

// blockedPool returns a pool with one worker that is busy with a request until release is called, so that
// everything else stays in the queue.
func blockedPool(t *testing.T, queueSize int, maxBytes int64) (p *pool[*http.Request], release func()) {
	t.Helper()
	started := make(chan struct{}, 1)
	done := make(chan struct{})
	p = newPool(1, queueSize, maxBytes, time.Minute, 0, func(*http.Request) bool {
		select {
		case started <- struct{}{}:
		default:
		}
		<-done
		return true
	})
	// The busy request has no body, and once a worker holds it, it no longer takes a queue slot.
	if !p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil), 0) {
		t.Fatal("enqueue() of the busy request = false")
	}
	<-started
	return p, func() { close(done) }
}

func TestReservationDoesNotHoldQueueSlot(t *testing.T) {
	p, release := blockedPool(t, 2, 1<<20)
	defer p.close()
	defer release()

	// Reservations hold bytes only, so more can be held than the queue has room for, as while waiting for a
	// slow primary.
	var held []*reservation[*http.Request]
	for range 3 {
		res, ok := p.reserve(0)
		if !ok {
			t.Fatal("reserve() = false with an empty queue")
		}
		held = append(held, res)
	}

	// The depth is checked again on submit: the third finds the queue full and is dropped.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if !held[0].submit(req, 0) || !held[1].submit(req, 0) {
		t.Fatal("submit() = false while the queue has room")
	}
	if held[2].submit(req, 0) {
		t.Error("submit() = true with the queue full, want false")
	}
	if got := p.droppedTotal(); got != 1 {
		t.Errorf("dropped = %d, want 1", got)
	}

	// With the queue full, a new reservation is refused up front.
	if _, ok := p.reserve(0); ok {
		t.Error("reserve() = true with the queue full, want false")
	}
}

func TestReservationSubmitGivesBackUnusedBytes(t *testing.T) {
	p, release := blockedPool(t, 10, 100)

	res, ok := p.reserve(60)
	if !ok {
		t.Fatal("reserve(60) = false")
	}
	if _, ok := p.reserve(50); ok {
		t.Error("reserve(50) = true with 60 of 100 bytes reserved, want false")
	}

	res.submit(httptest.NewRequest(http.MethodPost, "/", nil), 10)
	if got := p.bytes.Load(); got != 10 {
		t.Errorf("bytes held after submit = %d, want the 10 actually used", got)
	}
	if _, ok := p.reserve(50); !ok {
		t.Error("reserve(50) = false after submit gave back 50 unused bytes")
	}

	release()
	p.close()
}

func TestReservationCancelIsNotADrop(t *testing.T) {
	p := newPool(1, 1, 100, time.Minute, 0, func(*http.Request) bool { return true })
	defer p.close()

	res, _ := p.reserve(40)
	res.cancel()

	if p.bytes.Load() != 0 || p.slots.Load() != 0 || p.droppedTotal() != 0 {
		t.Errorf("after cancel: bytes = %d, slots = %d, dropped = %d, want all 0",
			p.bytes.Load(), p.slots.Load(), p.droppedTotal())
	}
}

func TestReservationSubmitAfterClose(t *testing.T) {
	p := newPool(1, 1, 100, time.Minute, 0, func(*http.Request) bool { return true })

	res, ok := p.reserve(40)
	if !ok {
		t.Fatal("reserve() = false")
	}
	p.close()

	if res.submit(httptest.NewRequest(http.MethodGet, "/", nil), 40) {
		t.Error("submit() after close = true, want false")
	}
	if p.bytes.Load() != 0 || p.slots.Load() != 0 || p.droppedTotal() != 1 {
		t.Errorf("after submit on a closed pool: bytes = %d, slots = %d, dropped = %d, want 0, 0, 1",
			p.bytes.Load(), p.slots.Load(), p.droppedTotal())
	}
}

func TestPoolAdmitsOnlyUsefulDepth(t *testing.T) {
	cases := []struct {
		name    string
		latency time.Duration
		want    int64
	}{
		// 2 workers × 100ms / 50ms: the 4th request in the queue is reached just within 100ms.
		{name: "fast shadow", latency: 50 * time.Millisecond, want: 4},
		{name: "capped by queue size", latency: time.Millisecond, want: 10},
		{name: "slower than the wait allows, floor of 1", latency: time.Second, want: 1},
		{name: "nothing measured", latency: 0, want: 10},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPool(2, 10, 1<<20, 100*time.Millisecond, tc.latency, func(*http.Request) bool { return true })
			defer p.close()

			if got := p.usefulDepth(); got != tc.want {
				t.Errorf("usefulDepth() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestEnqueueStopsAtUsefulDepth(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	p := newPool(2, 100, 1<<20, 100*time.Millisecond, 50*time.Millisecond, func(*http.Request) bool {
		started <- struct{}{}
		<-release
		return true
	})
	defer p.close()
	defer close(release)
	req := httptest.NewRequest(http.MethodGet, "/", nil)

	// Occupy both workers, so that everything after waits in the queue.
	p.enqueue(req, 0)
	p.enqueue(req, 0)
	<-started
	<-started

	queued := 0
	for p.enqueue(req, 0) {
		queued++
	}
	if queued != 4 {
		t.Errorf("queued %d requests, want 4 (2 workers × 100ms / 50ms) although the queue holds 100", queued)
	}
	if got := p.droppedTotal(); got != 1 {
		t.Errorf("dropped = %d, want 1", got)
	}
	// Keep draining started, so that the workers do not block on it while the queued requests finish.
	go func() {
		for range started {
		}
	}()
}

func TestObserveMovingAverage(t *testing.T) {
	p := newPool(1, 1, 1<<20, time.Second, 2*time.Second, func(*http.Request) bool { return true })
	defer p.close()

	// The first measurement replaces the pessimistic initial estimate outright.
	p.observe(80 * time.Millisecond)
	if got := time.Duration(p.latency.Load()); got != 80*time.Millisecond {
		t.Fatalf("latency after the first send = %v, want 80ms", got)
	}
	// Later ones move it by 1/8 of the difference.
	p.observe(160 * time.Millisecond)
	if got := time.Duration(p.latency.Load()); got != 90*time.Millisecond {
		t.Errorf("latency = %v, want 90ms", got)
	}
}

func TestPoolCountsDropReasons(t *testing.T) {
	p, release := blockedPool(t, 1, 10)

	// The byte budget is checked after the depth, so it is tested while the queue still has room.
	if _, ok := p.reserve(11); ok { // byte_budget
		t.Fatal("reserve(11) = true over a 10-byte budget")
	}
	p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil), 0) // fills the only queue slot
	p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil), 0) // queue_depth
	release()
	p.close()
	p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil), 0) // closed

	for r, want := range map[DropReason]uint64{DropQueueDepth: 1, DropByteBudget: 1, DropClosed: 1} {
		if got := p.dropped[r].Load(); got != want {
			t.Errorf("dropped[%s] = %d, want %d", r, got, want)
		}
	}
	if got := p.droppedTotal(); got != 3 {
		t.Errorf("droppedTotal() = %d, want 3", got)
	}
}

func TestPoolShutdownStopsWaitingAtTheDeadline(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	p := newPool(1, 10, 1<<20, time.Minute, 0, func(*http.Request) bool {
		close(started)
		<-release
		return true
	})
	if !p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil), 0) {
		t.Fatal("enqueue failed")
	}
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := p.shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("shutdown() = %v, want context.DeadlineExceeded while a send is stuck", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("shutdown took %v, want it to stop waiting at the deadline", d)
	}
	if p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil), 0) {
		t.Error("enqueue succeeded after shutdown")
	}

	// Once the send finishes, a second call drains normally.
	close(release)
	if err := p.shutdown(context.Background()); err != nil {
		t.Errorf("second shutdown() = %v, want nil", err)
	}
}
