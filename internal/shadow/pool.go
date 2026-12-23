package shadow

import (
	"net/http"
	"sync"
	"sync/atomic"
)

// pool runs shadow requests on a fixed number of workers fed by a bounded queue.
//
// The request path only ever does a non-blocking send into the queue. When the shadow is slow the queue fills up
// and new shadow requests are dropped and counted, so a slow shadow costs memory up to the queue size and never
// adds latency to the client or grows the number of goroutines.
type pool struct {
	jobs chan *http.Request
	send func(*http.Request)
	wg   sync.WaitGroup

	mu     sync.RWMutex // guards closed, so that enqueue never sends on a closed channel
	closed bool

	dropped atomic.Uint64
}

func newPool(workers, queueSize int, send func(*http.Request)) *pool {
	p := &pool{
		jobs: make(chan *http.Request, queueSize),
		send: send,
	}
	p.wg.Add(workers)
	for range workers {
		go p.work()
	}
	return p
}

func (p *pool) work() {
	defer p.wg.Done()
	for req := range p.jobs {
		p.send(req)
	}
}

// enqueue hands req to a worker without blocking. It returns false, and counts a drop, when the queue is full or
// the pool is closed.
func (p *pool) enqueue(req *http.Request) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.closed {
		p.dropped.Add(1)
		return false
	}
	select {
	case p.jobs <- req:
		return true
	default:
		p.dropped.Add(1)
		return false
	}
}

// close stops accepting requests and waits for the workers to finish the ones already queued.
func (p *pool) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	close(p.jobs)
	p.mu.Unlock()

	p.wg.Wait()
}
