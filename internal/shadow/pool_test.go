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
	p := newPool(2, 10, func(*http.Request) { sent.Add(1) })

	for range 5 {
		if !p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil)) {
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
	p := newPool(1, 1, func(*http.Request) {
		started <- struct{}{}
		<-release
	})
	defer p.close()
	defer close(release)

	req := httptest.NewRequest(http.MethodGet, "/", nil)

	// The only worker picks up the first request and blocks; the second fills the queue.
	if !p.enqueue(req) {
		t.Fatal("first enqueue() = false, want true")
	}
	<-started
	if !p.enqueue(req) {
		t.Fatal("second enqueue() = false, want true")
	}

	done := make(chan bool)
	go func() { done <- p.enqueue(req) }()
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
	p := newPool(1, 10, func(*http.Request) {
		time.Sleep(10 * time.Millisecond)
		sent.Add(1)
	})

	for range 3 {
		p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil))
	}
	p.close()

	if got := sent.Load(); got != 3 {
		t.Errorf("sent %d requests before close returned, want 3", got)
	}
}

func TestPoolEnqueueAfterClose(t *testing.T) {
	p := newPool(1, 1, func(*http.Request) {})
	p.close()
	p.close() // a second close is a no-op

	if p.enqueue(httptest.NewRequest(http.MethodGet, "/", nil)) {
		t.Error("enqueue() after close = true, want false")
	}
	if got := p.dropped.Load(); got != 1 {
		t.Errorf("dropped = %d, want 1", got)
	}
}
