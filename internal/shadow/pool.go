package shadow

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// pool runs shadow requests (items of type T) on a fixed number of workers fed by a bounded queue.
//
// The request path never blocks on the pool, so a slow shadow never adds latency to the client or grows the number
// of goroutines. What a queued request costs is mostly its buffered body, so the queue is bounded twice: by count
// (queue size) and by the total body bytes held by queued and in-flight requests (maxBytes). Without the byte
// limit the worst case would be queue size × max body size.
//
// Bytes are reserved before the caller does any work for a request (see reserve), and the depth is checked then and
// again when the request is queued. When the pool is full the request is dropped up front, so under sustained
// pressure the caller does not read, copy and clone a body only to throw it away.
//
// A queued request is also bounded in age: one that has waited longer than maxWait is skipped instead of sent.
// It would be stale for comparison, and without the limit a queue of a slow shadow could hold work for
// queue size / workers × shadow timeout, which is also how long close would take to drain it.
//
// The age limit also caps how deep the queue is worth filling: a worker reaches a request within maxWait only
// if at most about workers × maxWait / latency requests are ahead of it. Admitting more would read, copy and
// clone bodies that can only expire. So reserve admits at most that many, using a moving average of how long
// sends take, and queueSize is only a hard ceiling. Expiry remains as the backstop for a sudden slowdown.
type pool[T any] struct {
	jobs      chan job[T]
	send      func(T) bool // reports whether it did the work, so that a skipped send is not measured
	workers   int64
	queueSize int64
	maxBytes  int64
	maxWait   time.Duration
	now       func() time.Time // replaced in tests
	wg        sync.WaitGroup

	mu     sync.RWMutex // guards closed, so that submit never sends on a closed channel
	closed bool

	// slots counts jobs in the channel. submit keeps it at most usefulDepth, which is at most queueSize (the
	// channel's capacity), so a send into the channel never blocks.
	slots atomic.Int64
	bytes atomic.Int64 // body bytes reserved or held by queued and in-flight jobs

	// latency is a moving average of send durations in nanoseconds. It starts at a pessimistic estimate (the
	// shadow timeout), which the first real send replaces, so a burst at startup cannot fill the queue before
	// anything has been measured. measured records whether that first send has happened.
	latency  atomic.Int64
	measured atomic.Bool

	dropped [numDropReasons]atomic.Uint64 // indexed by DropReason
	expired atomic.Uint64
}

// DropReason says why a request was dropped instead of queued.
type DropReason int

const (
	DropQueueDepth DropReason = iota // the queue was as deep as a worker can reach within the queue wait
	DropByteBudget                   // the byte budget was used up
	DropClosed                       // the pool was closing
	numDropReasons
)

// String is the reason's metric label.
func (r DropReason) String() string {
	switch r {
	case DropQueueDepth:
		return "queue_depth"
	case DropByteBudget:
		return "byte_budget"
	case DropClosed:
		return "closed"
	}
	return "unknown"
}

// DropReasons lists every DropReason.
var DropReasons = []DropReason{DropQueueDepth, DropByteBudget, DropClosed}

func (p *pool[T]) drop(r DropReason) { p.dropped[r].Add(1) }

// droppedTotal is the number of drops for every reason together.
func (p *pool[T]) droppedTotal() uint64 {
	var n uint64
	for i := range p.dropped {
		n += p.dropped[i].Load()
	}
	return n
}

type job[T any] struct {
	item     T
	size     int64 // body bytes the job holds until it is done
	enqueued time.Time
}

// newPool starts workers goroutines that call send for each queued item. send returns false when it skipped the
// item without doing the work (the shadow's breaker refused it); such a send is not measured, for the same reason an
// expired one is not. initialLatency is the send duration assumed until the first send has been measured; 0 means
// no assumption.
func newPool[T any](workers, queueSize int, maxBytes int64, maxWait, initialLatency time.Duration, send func(T) bool) *pool[T] {
	p := &pool[T]{
		jobs:      make(chan job[T], queueSize),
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

func (p *pool[T]) work() {
	defer p.wg.Done()
	for j := range p.jobs {
		p.slots.Add(-1) // the job has left the queue
		if start := p.now(); start.Sub(j.enqueued) > p.maxWait {
			// Not measured: a skipped request takes no time, and counting it would make the shadow look fast.
			p.expired.Add(1)
		} else if p.send(j.item) {
			p.observe(p.now().Sub(start))
		}
		p.bytes.Add(-j.size)
	}
}

// observe adds one send duration to the moving average, weighting the newest send 1/8.
//
// If two workers finish their first sends at the same moment, one can win the Swap and the other can run its
// compare-and-swap before the winner's Store, which then overwrites it. At most one sample is lost, once, at
// startup. That is harmless for an estimate, so it is not worth a lock on every send.
func (p *pool[T]) observe(d time.Duration) {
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
func (p *pool[T]) usefulDepth() int64 {
	lat := p.latency.Load()
	if lat <= 0 {
		return p.queueSize
	}
	return max(min(p.workers*int64(p.maxWait)/lat, p.queueSize), 1)
}

// reservation is body bytes held while the caller prepares a request: up to size bytes of the request body, plus
// whatever the caller adds with grow. It does not hold a queue slot: a caller may hold it for as long as the primary
// takes to answer, and slots held that long would stop mirroring whenever the primary is slow. Exactly one of
// submit or cancel must be called on it.
type reservation[T any] struct {
	p    *pool[T]
	size int64
}

// reserve claims maxSize body bytes without blocking. It returns false, and counts a drop, when the queue is
// already as deep as is useful (see usefulDepth), the byte budget would be exceeded, or the pool is closed.
// Nothing has to be released then.
//
// The bytes are reserved first and given back on failure. Two racing callers can each see the other's reservation
// and both drop; that errs on the side of doing less work, never more.
func (p *pool[T]) reserve(maxSize int64) (*reservation[T], bool) {
	p.mu.RLock()
	closed := p.closed
	p.mu.RUnlock()
	if closed {
		p.drop(DropClosed)
		return nil, false
	}

	if p.slots.Load() >= p.usefulDepth() {
		p.drop(DropQueueDepth)
		return nil, false
	}
	if p.bytes.Add(maxSize) > p.maxBytes {
		p.bytes.Add(-maxSize)
		p.drop(DropByteBudget)
		return nil, false
	}
	return &reservation[T]{p: p, size: maxSize}, true
}

// grow adds n bytes to the reservation, for data collected after reserving (the primary's response body). It
// returns false, and changes nothing, when the byte budget would be exceeded.
func (r *reservation[T]) grow(n int64) bool {
	if r.p.bytes.Add(n) > r.p.maxBytes {
		r.p.bytes.Add(-n)
		return false
	}
	r.size += n
	return true
}

// submit queues item, which holds size bytes, and gives back the reserved bytes it does not need. size must not
// exceed the reserved size. It never blocks. It returns false, and counts a drop, when the queue has become as
// deep as is useful since the reservation was made, or the pool was closed.
func (r *reservation[T]) submit(item T, size int64) bool {
	p := r.p
	p.bytes.Add(size - r.size)

	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		p.bytes.Add(-size)
		p.drop(DropClosed)
		return false
	}
	if p.slots.Add(1) > p.usefulDepth() {
		p.slots.Add(-1)
		p.bytes.Add(-size)
		p.drop(DropQueueDepth)
		return false
	}
	select {
	case p.jobs <- job[T]{item: item, size: size, enqueued: p.now()}:
		return true
	default: // unreachable while slots stays within the channel's capacity; kept so a mistake drops, not blocks
		p.slots.Add(-1)
		p.bytes.Add(-size)
		p.drop(DropQueueDepth)
		return false
	}
}

// cancel gives the bytes back, for a request that turned out not to be mirrored. It is not a drop.
func (r *reservation[T]) cancel() {
	r.p.bytes.Add(-r.size)
}

// enqueue reserves and submits in one step, for an item whose body is already in memory.
func (p *pool[T]) enqueue(item T, size int64) bool {
	res, ok := p.reserve(size)
	if !ok {
		return false
	}
	return res.submit(item, size)
}

// close stops accepting requests and waits for the workers to finish the ones already queued. Because a request
// older than maxWait is skipped, close returns within about maxWait plus the time of one send.
func (p *pool[T]) close() { p.shutdown(context.Background()) }

// shutdown is close with a deadline: it stops accepting requests and waits for the queue to drain, but returns
// ctx.Err() if ctx ends first. The workers then keep going on their own until the queue is empty; the caller is
// expected to be exiting. It may be called more than once.
func (p *pool[T]) shutdown(ctx context.Context) error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.jobs)
	}
	p.mu.Unlock()

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
