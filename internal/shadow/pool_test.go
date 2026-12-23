package shadow

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestPoolRunsQueuedRequests(t *testing.T) {
	var sent atomic.Int32
	p := newPool(2, 10, 1<<20, time.Minute, func(*http.Request) { sent.Add(1) })

	for range 5 {
		if !p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil), 0) {
			t.Fatal("enqueue() = false, want true while the queue has room")
		}
	}
	p.close()

	if got := sent.Load(); got != 5 {
		t.Errorf("sent %d requests, want 5", got)
	}
	if got := p.dropped.Load(); got != 0 {
		t.Errorf("dropped = %d, want 0", got)
	}
}

func TestPoolDropsWhenFull(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	p := newPool(1, 1, 1<<20, time.Minute, func(*http.Request) {
		started <- struct{}{}
		<-release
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

	if got := p.dropped.Load(); got != 1 {
		t.Errorf("dropped = %d, want 1", got)
	}
}

func TestPoolCloseWaitsForQueuedRequests(t *testing.T) {
	var sent atomic.Int32
	p := newPool(1, 10, 1<<20, time.Minute, func(*http.Request) {
		time.Sleep(10 * time.Millisecond)
		sent.Add(1)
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
	p := newPool(1, 1, 1<<20, time.Minute, func(*http.Request) {})
	p.close()
	p.close() // a second close is a no-op

	if p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil), 0) {
		t.Error("enqueue() after close = true, want false")
	}
	if got := p.dropped.Load(); got != 1 {
		t.Errorf("dropped = %d, want 1", got)
	}
}

func TestPoolDropsOverByteBudget(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	p := newPool(1, 10, 10, time.Minute, func(*http.Request) {
		select {
		case started <- struct{}{}: // only the first request is waited for
		default:
		}
		<-release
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
	if got := p.dropped.Load(); got != 1 {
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
			p := newPool(1, 10, 1<<20, time.Second, func(r *http.Request) {
				sent = append(sent, r.URL.Path) // only the single worker touches this
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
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
