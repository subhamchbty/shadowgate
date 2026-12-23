package resilience

import (
	"math"
	"time"
)

// numBuckets is how many slices the window is cut into. The window slides one bucket at a time, so it covers
// between (numBuckets-1)/numBuckets and all of the configured length.
const numBuckets = 10

// counts are the outcomes recorded in one bucket, or summed over the window.
type counts struct {
	total   int
	failed  int
	overP95 int // slower than the p95 limit
	overP99 int // slower than the p99 limit
}

func (c *counts) add(o counts) {
	c.total += o.total
	c.failed += o.failed
	c.overP95 += o.overP95
	c.overP99 += o.overP99
}

type bucket struct {
	id int64 // which slice of time the bucket holds: its start divided by the bucket width
	counts
}

// window counts outcomes over the last window of time in a fixed ring of buckets, so memory does not grow with
// traffic and old outcomes fall out without a timer. Not safe for concurrent use; the breaker locks around it.
//
// Latency percentiles are not estimated from samples. The limits are fixed, so each bucket only counts the
// outcomes slower than each limit, and whether a percentile is over its limit follows exactly from that count
// (see overPercentile).
type window struct {
	width   time.Duration // of one bucket
	buckets [numBuckets]bucket
}

func newWindow(length time.Duration) *window {
	return &window{width: max(length/numBuckets, 1)}
}

func (w *window) id(now time.Time) int64 { return now.UnixNano() / int64(w.width) }

// record adds one outcome at now.
func (w *window) record(now time.Time, c counts) {
	id := w.id(now)
	b := &w.buckets[id%numBuckets]
	if b.id != id {
		*b = bucket{id: id} // the slot held an older slice of time, which has left the window
	}
	b.add(c)
}

// sum adds up the buckets still inside the window at now.
func (w *window) sum(now time.Time) counts {
	id := w.id(now)
	var c counts
	for i := range w.buckets {
		if b := &w.buckets[i]; b.id > id-numBuckets && b.id <= id {
			c.add(b.counts)
		}
	}
	return c
}

func (w *window) reset() { w.buckets = [numBuckets]bucket{} }

// overPercentile reports whether the q-th percentile (0 < q < 1) of total samples is over a limit, given that
// over of them were. With the nearest-rank definition the percentile is the sample at rank ceil(q × total), so it
// is over the limit exactly when fewer than that many samples are within it, that is when more than
// total - ceil(q × total) are over.
func overPercentile(over, total int, q float64) bool {
	// The small subtraction keeps an exact product such as 0.95 × 20, which comes out as 19.000000000000004, from
	// rounding up to 20.
	rank := int(math.Ceil(q*float64(total) - 1e-9))
	return over > total-rank
}
