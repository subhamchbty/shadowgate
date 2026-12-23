package shadow

import (
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// pool runs shadow requests on a fixed number of workers fed by a bounded queue.
//
// The request path only ever does a non-blocking send into the queue, so a slow shadow never adds latency to the
// client or grows the number of goroutines. What a queued request costs is mostly its buffered body, so the queue
// is bounded twice: by count (queue size) and by the total body bytes held by queued and in-flight requests
// (maxBytes). Without the byte limit the worst case would be queue size × max body size. A request that would go
// over either limit is dropped and counted.
//
// A queued request is also bounded in age: one that has waited longer than maxWait is skipped instead of sent.
// It would be stale for comparison, and without the limit a queue of a slow shadow could hold work for
// queue size / workers × shadow timeout, which is also how long close would take to drain it.
type pool struct {
	jobs     chan job
	send     func(*http.Request)
	maxBytes int64
	maxWait  time.Duration
	now      func() time.Time // replaced in tests
	wg       sync.WaitGroup

	mu     sync.RWMutex // guards closed, so that enqueue never sends on a closed channel
	closed bool

	bytes   atomic.Int64 // body bytes held by queued and in-flight jobs
	dropped atomic.Uint64
	expired atomic.Uint64
}

type job struct {
	req      *http.Request
	size     int64 // body bytes the job holds until it is done
	enqueued time.Time
}

func newPool(workers, queueSize int, maxBytes int64, maxWait time.Duration, send func(*http.Request)) *pool {
	p := &pool{
		jobs:     make(chan job, queueSize),
		send:     send,
		maxBytes: maxBytes,
		maxWait:  maxWait,
		now:      time.Now,
	}
	p.wg.Add(workers)
	for range workers {
		go p.work()
	}
	return p
}

func (p *pool) work() {
	defer p.wg.Done()
	for j := range p.jobs {
		if p.now().Sub(j.enqueued) > p.maxWait {
			p.expired.Add(1)
		} else {
			p.send(j.req)
		}
		p.bytes.Add(-j.size)
	}
}

// enqueue hands req, whose buffered body is size bytes, to a worker without blocking. It returns false, and counts
// a drop, when the queue is full, the byte budget would be exceeded, or the pool is closed.
func (p *pool) enqueue(req *http.Request, size int64) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.closed {
		p.dropped.Add(1)
		return false
	}
	// Reserve first and give the bytes back on failure. Two racing callers can each see the other's reservation
	// and both drop; that errs on the side of using less memory, never more.
	if p.bytes.Add(size) > p.maxBytes {
		p.bytes.Add(-size)
		p.dropped.Add(1)
		return false
	}
	select {
	case p.jobs <- job{req: req, size: size, enqueued: p.now()}:
		return true
	default:
		p.bytes.Add(-size)
		p.dropped.Add(1)
		return false
	}
}

// close stops accepting requests and waits for the workers to finish the ones already queued. Because a request
// older than maxWait is skipped, close returns within about maxWait plus the time of one send.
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
