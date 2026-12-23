package shadow

import (
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// pool runs shadow requests on a fixed number of workers fed by a bounded queue.
//
// The request path never blocks on the pool, so a slow shadow never adds latency to the client or grows the number
// of goroutines. What a queued request costs is mostly its buffered body, so the queue is bounded twice: by count
// (queue size) and by the total body bytes held by queued and in-flight requests (maxBytes). Without the byte
// limit the worst case would be queue size × max body size.
//
// Room is reserved before the caller does any work for a request (see reserve). When the pool is full the request
// is dropped up front, so under pressure the caller does not read, copy and clone a body only to throw it away.
//
// A queued request is also bounded in age: one that has waited longer than maxWait is skipped instead of sent.
// It would be stale for comparison, and without the limit a queue of a slow shadow could hold work for
// queue size / workers × shadow timeout, which is also how long close would take to drain it.
//
// The age limit also caps how deep the queue is worth filling: a worker reaches a request within maxWait only
// if at most about workers × maxWait / latency requests are ahead of it. Admitting more would read, copy and
// clone bodies that can only expire. So reserve admits at most that many, using a moving average of how long
// sends take, and queueSize is only a hard ceiling. Expiry remains as the backstop for a sudden slowdown.
type pool struct {
	jobs      chan job
	send      func(*http.Request)
	workers   int64
	queueSize int64
	maxBytes  int64
	maxWait   time.Duration
	now       func() time.Time // replaced in tests
	wg        sync.WaitGroup

	mu     sync.RWMutex // guards closed, so that submit never sends on a closed channel
	closed bool

	// slots counts reservations plus jobs still in the channel. It never exceeds queueSize (the channel's
	// capacity), so a holder of a reservation always finds room in the channel.
	slots atomic.Int64
	bytes atomic.Int64 // body bytes reserved or held by queued and in-flight jobs

	// latency is a moving average of send durations in nanoseconds. It starts at a pessimistic estimate (the
	// shadow timeout), which the first real send replaces, so a burst at startup cannot fill the queue before
	// anything has been measured. measured records whether that first send has happened.
	latency  atomic.Int64
	measured atomic.Bool

	dropped atomic.Uint64
	expired atomic.Uint64
}

type job struct {
	req      *http.Request
	size     int64 // body bytes the job holds until it is done
	enqueued time.Time
}

// initialLatency is the send duration assumed until the first send has been measured; 0 means no assumption.
func newPool(workers, queueSize int, maxBytes int64, maxWait, initialLatency time.Duration, send func(*http.Request)) *pool {
	p := &pool{
		jobs:      make(chan job, queueSize),
		send:      send,
		workers:   int64(workers),
		queueSize: int64(queueSize),
		maxBytes:  maxBytes,
		maxWait:   maxWait,
		now:       time.Now,
	}
	p.latency.Store(int64(initialLatency))
	p.wg.Add(workers)
	for range workers {
		go p.work()
	}
	return p
}

func (p *pool) work() {
	defer p.wg.Done()
	for j := range p.jobs {
		p.slots.Add(-1) // the job has left the queue
		if start := p.now(); start.Sub(j.enqueued) > p.maxWait {
			// Not measured: a skipped request takes no time, and counting it would make the shadow look fast.
			p.expired.Add(1)
		} else {
			p.send(j.req)
			p.observe(p.now().Sub(start))
		}
		p.bytes.Add(-j.size)
	}
}

// observe adds one send duration to the moving average, weighting the newest send 1/8.
//
// Known race, left on purpose: if two workers finish their first sends at the same time, one can win the Swap and
// the other can run its compare-and-swap before the winner's Store, which then overwrites it. One sample is lost
// once, at startup; the average is an estimate either way, so it does no harm.
func (p *pool) observe(d time.Duration) {
	if !p.measured.Swap(true) {
		p.latency.Store(int64(d)) // the first real measurement replaces the initial estimate
		return
	}
	for {
		old := p.latency.Load()
		if p.latency.CompareAndSwap(old, old+(int64(d)-old)/8) {
			return
		}
	}
}

// usefulDepth is how many requests may wait in the queue and still be reached by a worker within maxWait:
// workers × maxWait / latency, at most queueSize and at least 1. The floor keeps requests flowing to a very slow
// shadow, so that its latency keeps being measured and the depth can grow again when it recovers.
func (p *pool) usefulDepth() int64 {
	lat := p.latency.Load()
	if lat <= 0 {
		return p.queueSize
	}
	return max(min(p.workers*int64(p.maxWait)/lat, p.queueSize), 1)
}

// reservation is a queue slot and up to size body bytes, held while the caller prepares a request.
// Exactly one of submit or cancel must be called on it.
type reservation struct {
	p    *pool
	size int64
}

// reserve claims a queue slot and maxSize body bytes without blocking. It returns false, and counts a drop, when
// the queue is as deep as is useful (see usefulDepth), the byte budget would be exceeded, or the pool is closed.
// Nothing has to be released then.
//
// Each counter is reserved first and given back on failure. Two racing callers can each see the other's
// reservation and both drop; that errs on the side of doing less work, never more.
func (p *pool) reserve(maxSize int64) (reservation, bool) {
	p.mu.RLock()
	closed := p.closed
	p.mu.RUnlock()
	if closed {
		p.dropped.Add(1)
		return reservation{}, false
	}

	if p.slots.Add(1) > p.usefulDepth() {
		p.slots.Add(-1)
		p.dropped.Add(1)
		return reservation{}, false
	}
	if p.bytes.Add(maxSize) > p.maxBytes {
		p.bytes.Add(-maxSize)
		p.slots.Add(-1)
		p.dropped.Add(1)
		return reservation{}, false
	}
	return reservation{p: p, size: maxSize}, true
}

// submit queues req, whose buffered body is size bytes, and gives back the reserved bytes it does not need.
// size must not exceed the reserved size. It never blocks: the reservation guarantees room in the queue. It
// returns false, and counts a drop, only when the pool was closed after the reservation was made.
func (r reservation) submit(req *http.Request, size int64) bool {
	p := r.p
	p.bytes.Add(size - r.size)

	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		p.bytes.Add(-size)
		p.slots.Add(-1)
		p.dropped.Add(1)
		return false
	}
	p.jobs <- job{req: req, size: size, enqueued: p.now()}
	return true
}

// cancel gives the slot and bytes back, for a request that turned out not to be mirrored. It is not a drop.
func (r reservation) cancel() {
	r.p.bytes.Add(-r.size)
	r.p.slots.Add(-1)
}

// enqueue reserves and submits in one step, for a request whose body is already in memory.
func (p *pool) enqueue(req *http.Request, size int64) bool {
	res, ok := p.reserve(size)
	if !ok {
		return false
	}
	return res.submit(req, size)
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
