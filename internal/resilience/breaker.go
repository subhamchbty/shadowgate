// Package resilience protects the gateway from an upstream that is failing or slow.
package resilience

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
)

// State is a breaker's state. The values are what the breaker state metric reports.
type State int

const (
	Closed   State = iota // requests flow and their outcomes are counted
	HalfOpen              // a few probe requests test whether the upstream has recovered
	Open                  // requests are refused until OpenFor has passed
)

// String returns the state's name as used in logs: closed, half_open or open.
func (s State) String() string {
	switch s {
	case Closed:
		return "closed"
	case HalfOpen:
		return "half_open"
	case Open:
		return "open"
	}
	return "unknown"
}

// Breaker is a circuit breaker for one upstream.
//
// Closed, it lets every request through and counts outcomes over a sliding window. Once the window holds at least
// MinRequests outcomes, it opens when the failure rate reaches ErrorPercent or the p95 or p99 latency is over its
// limit. A latency limit also waits for enough outcomes to tolerate one outlier: 20 for p95, 100 for p99.
//
// Open, it refuses requests for OpenFor, then turns half-open and lets HalfOpenProbes requests through. If all of
// them succeed it closes with an empty window; the first one that fails or is too slow opens it again.
//
// A nil *Breaker lets everything through, so callers need no checks when no breaker is configured.
//
// Allow and State are called on the request path, so their common cases take no lock: the state and its
// generation live in one atomic word, and the time the breaker opened in another. A closed breaker admits, and an
// open one refuses until OpenFor has passed, from those alone. The mutex is taken only to change state, to record
// an outcome (Done), and while half-open, where probes have to be counted.
type Breaker struct {
	cfg      config.BreakerConfig
	now      func() time.Time
	onChange func(from, to State)

	// status packs the generation and the state as gen<<2 | state, so that one load gives a consistent pair. The
	// generation is incremented on every state change, so outcomes of requests let in before it are ignored.
	// Written only with mu held.
	status   atomic.Uint64
	openedAt atomic.Int64 // UnixNano of the last move to open; written with mu held, before status

	mu        sync.Mutex // guards the fields below and every change of status
	window    *window
	inFlight  int // probes let in and not yet done, while half-open
	successes int // probes that succeeded, while half-open
}

func unpack(status uint64) (State, uint64) { return State(status & 3), status >> 2 }

// New creates a closed breaker. now is the clock (time.Now outside tests). onChange, if not nil, is called after
// every state change, outside the breaker's lock; it runs on the goroutine of the request that caused the change.
func New(cfg config.BreakerConfig, now func() time.Time, onChange func(from, to State)) *Breaker {
	return &Breaker{cfg: cfg, now: now, onChange: onChange, window: newWindow(cfg.Window)}
}

// Ticket is the permission for one request. Exactly one of Done or Release should be called on it; a request
// whose ticket is never finished holds one probe slot while the breaker is half-open, until the breaker changes
// state.
type Ticket struct {
	b     *Breaker
	gen   uint64
	probe bool
}

// openForPassed reports whether OpenFor has passed since the breaker last opened.
func (b *Breaker) openForPassed() bool {
	return b.now().Sub(time.Unix(0, b.openedAt.Load())) >= b.cfg.OpenFor
}

// Allow reports whether a request may go to the upstream, and returns its ticket if so.
func (b *Breaker) Allow() (Ticket, bool) {
	if b == nil {
		return Ticket{}, true
	}
	switch state, gen := unpack(b.status.Load()); {
	case state == Closed:
		return Ticket{b: b, gen: gen}, true
	case state == Open && !b.openForPassed():
		return Ticket{}, false
	}

	b.mu.Lock()
	changed := b.advance()
	t, ok := b.admitLocked()
	b.mu.Unlock()
	if changed != nil {
		changed()
	}
	return t, ok
}

// Admits reports whether Allow would let a request in now, without taking a probe slot. It is for work done ahead
// of Allow (buffering a shadow request that is sent later), so that the work is skipped once the probes are taken.
// The answer can be stale by the time Allow is called; Allow still decides.
func (b *Breaker) Admits() bool {
	if b == nil {
		return true
	}
	switch state, _ := unpack(b.status.Load()); {
	case state == Closed:
		return true
	case state == Open && !b.openForPassed():
		return false
	}

	b.mu.Lock()
	changed := b.advance()
	state, _ := unpack(b.status.Load())
	admits := state == Closed || (state == HalfOpen && b.inFlight+b.successes < b.cfg.HalfOpenProbes)
	b.mu.Unlock()
	if changed != nil {
		changed()
	}
	return admits
}

// admitLocked admits a request in the current state, taking a probe slot when half-open. Called with mu held.
func (b *Breaker) admitLocked() (Ticket, bool) {
	state, gen := unpack(b.status.Load())
	switch state {
	case Closed:
		return Ticket{b: b, gen: gen}, true
	case HalfOpen:
		// Let in only as many probes as are still needed, so a burst of traffic is not sent to an upstream that
		// has not shown it has recovered.
		if b.inFlight+b.successes < b.cfg.HalfOpenProbes {
			b.inFlight++
			return Ticket{b: b, gen: gen, probe: true}, true
		}
	}
	return Ticket{}, false
}

// State returns the current state. It also makes the move from open to half-open once OpenFor has passed, so the
// state reported (to the metric, for one) does not wait for the next request.
func (b *Breaker) State() State {
	if b == nil {
		return Closed
	}
	state, _ := unpack(b.status.Load())
	if state != Open || !b.openForPassed() {
		return state
	}
	b.mu.Lock()
	changed := b.advance()
	state, _ = unpack(b.status.Load())
	b.mu.Unlock()
	if changed != nil {
		changed()
	}
	return state
}

// Done records the outcome of the request: whether it failed, and how long the upstream took to answer.
func (t Ticket) Done(failed bool, latency time.Duration) {
	b := t.b
	if b == nil {
		return
	}
	b.mu.Lock()
	var changed func()
	defer func() {
		b.mu.Unlock()
		if changed != nil {
			changed()
		}
	}()

	state, gen := unpack(b.status.Load())
	if t.gen != gen {
		return // let in before the last state change: says nothing about the current state
	}
	switch state {
	case Closed:
		b.window.record(b.now(), b.outcome(failed, latency))
		if b.tripped() {
			changed = b.set(Open)
		}
	case HalfOpen:
		b.inFlight--
		// One probe is too few to judge a percentile, so a probe slower than the most lenient latency limit counts
		// as a failure.
		if failed || (b.probeLimit() > 0 && latency > b.probeLimit()) {
			changed = b.set(Open)
			return
		}
		b.successes++
		if b.successes >= b.cfg.HalfOpenProbes {
			changed = b.set(Closed)
		}
	}
}

// Release gives the ticket back without an outcome, for a request whose result says nothing about the upstream:
// the client went away, or the request was never sent.
func (t Ticket) Release() {
	b := t.b
	if b == nil || !t.probe {
		return
	}
	b.mu.Lock()
	if state, gen := unpack(b.status.Load()); t.gen == gen && state == HalfOpen {
		b.inFlight--
	}
	b.mu.Unlock()
}

// advance moves an open breaker to half-open once OpenFor has passed. Called with mu held.
func (b *Breaker) advance() (changed func()) {
	if state, _ := unpack(b.status.Load()); state == Open && b.openForPassed() {
		return b.set(HalfOpen)
	}
	return nil
}

// set changes the state and returns the notification to run once mu is released. Called with mu held.
func (b *Breaker) set(to State) (changed func()) {
	from, gen := unpack(b.status.Load())
	b.inFlight, b.successes = 0, 0
	switch to {
	case Open:
		// Stored before the state, so that a lock-free reader that sees Open also sees when it opened.
		b.openedAt.Store(b.now().UnixNano())
	case Closed:
		b.window.reset() // start clean: the outcomes that opened the breaker are history
	}
	b.status.Store((gen+1)<<2 | uint64(to))
	if b.onChange == nil {
		return nil
	}
	return func() { b.onChange(from, to) }
}

func (b *Breaker) outcome(failed bool, latency time.Duration) counts {
	c := counts{total: 1}
	if failed {
		c.failed = 1
	}
	if b.cfg.P95Latency > 0 && latency > b.cfg.P95Latency {
		c.overP95 = 1
	}
	if b.cfg.P99Latency > 0 && latency > b.cfg.P99Latency {
		c.overP99 = 1
	}
	return c
}

// The fewest samples a percentile limit is checked on. With fewer, the percentile is the slowest sample (for
// p99, below 100 samples; for p95, below 20), so a single slow request would open the breaker. From these counts
// on, at least one outlier is tolerated: n - ceil(q × n) >= 1 needs n >= 1/(1-q).
const (
	p95Samples = 20
	p99Samples = 100
)

// tripped reports whether the outcomes in the window call for opening. Called with mu held.
func (b *Breaker) tripped() bool {
	c := b.window.sum(b.now())
	if c.total < b.cfg.MinRequests {
		return false
	}
	switch {
	case b.cfg.ErrorPercent > 0 && float64(c.failed)*100 >= b.cfg.ErrorPercent*float64(c.total):
		return true
	case b.cfg.P95Latency > 0 && c.total >= p95Samples && overPercentile(c.overP95, c.total, 0.95):
		return true
	case b.cfg.P99Latency > 0 && c.total >= p99Samples && overPercentile(c.overP99, c.total, 0.99):
		return true
	}
	return false
}

// probeLimit is the latency a probe must stay within: the larger of the configured limits, or 0 if neither is set.
func (b *Breaker) probeLimit() time.Duration { return max(b.cfg.P95Latency, b.cfg.P99Latency) }
