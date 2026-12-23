// Package shadow mirrors live requests to a shadow upstream in the background and captures both the primary's and
// the shadow's response for comparison. Shadow responses never reach the client.
package shadow

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
	"github.com/subhamchbty/shadowgate/internal/resilience"
)

// maxDrainBytes is how much of a shadow response is read past the captured part so that its connection can be
// reused. A larger response is cut off and its connection closed instead.
const maxDrainBytes = 256 << 10

// Response is what is kept of one upstream response for comparison. Headers are not kept: only the status, the
// body and the latency are compared.
type Response struct {
	Status int
	Body   []byte // at most the compare limit
	// Truncated means Body is not the whole body: it was longer than the compare limit, the byte budget ran out,
	// bodies are not compared at all, or the body was not read to the end.
	Truncated bool
	Latency   time.Duration // until the response headers arrived
	Err       error         // set when there was no response; the other fields are then zero
}

// Result is one mirrored request together with both responses.
type Result struct {
	RequestID string
	Method    string
	Target    string // path and query, as the client sent them
	Primary   Response
	Shadow    Response
}

// Shadower mirrors requests to the shadow upstream. Create it with New; its methods are safe for concurrent use,
// except that Update must not run concurrently with itself.
type Shadower struct {
	route      atomic.Pointer[route] // replaced by Update
	maxBody    int64
	compareMax int64
	timeout    time.Duration
	client     *http.Client
	randFloat  func() float64
	onResult   func(Result)
	pool       *pool[*task]

	onBreakerChange func(from, to resilience.State)

	failed         atomic.Uint64
	tooLarge       atomic.Uint64
	unreadable     atomic.Uint64
	breakerSkipped atomic.Uint64
}

// route is the part of the config that Update can change while requests are being served: where shadow requests
// go and which ones are sent. It is never changed after it is stored.
type route struct {
	target     *url.URL
	sampleRate float64 // as a fraction, to compare with rand.Float64 directly
	methods    methodSet
	breaker    *resilience.Breaker   // nil when none is configured
	breakerCfg *config.BreakerConfig // what breaker was built from
}

// newRoute builds the route for cfg. It keeps old's breaker, with its counts and state, when the shadow URL and the
// breaker settings are unchanged; otherwise the breaker starts over, since its counts were about another upstream
// or other limits.
func (s *Shadower) newRoute(cfg *config.ShadowConfig, old *route) *route {
	rt := &route{target: cfg.URL.URL, sampleRate: cfg.SamplePercent / 100, methods: newMethodSet(cfg.AllowedMethods())}
	switch {
	case cfg.Breaker == nil:
	case old != nil && old.breaker != nil && *old.breakerCfg == *cfg.Breaker && old.target.String() == rt.target.String():
		rt.breaker, rt.breakerCfg = old.breaker, old.breakerCfg
	default:
		bc := *cfg.Breaker
		rt.breaker, rt.breakerCfg = resilience.New(bc, time.Now, s.onBreakerChange), &bc
	}
	return rt
}

// task is one queued shadow request with the primary's outcome.
type task struct {
	req       *http.Request
	requestID string
	method    string
	target    string
	primary   Response
	breaker   *resilience.Breaker // the breaker of the route the request was prepared with
}

// New starts the shadow workers, with an HTTP client of their own. timeouts supplies the dial and TLS handshake
// limits. onResult, if not nil, is called on a worker with each request that got a shadow response or failed; it
// should be quick, since the worker is busy until it returns. onBreakerChange, if not nil, is called when the
// shadow's breaker changes state. Call Close to stop the workers.
func New(cfg *config.ShadowConfig, timeouts config.Timeouts, onResult func(Result), onBreakerChange func(from, to resilience.State)) *Shadower {
	return newShadower(cfg, newClient(cfg, timeouts), rand.Float64, onResult, onBreakerChange)
}

func newShadower(cfg *config.ShadowConfig, client *http.Client, randFloat func() float64, onResult func(Result), onBreakerChange func(from, to resilience.State)) *Shadower {
	s := &Shadower{
		maxBody:         cfg.MaxBodyBytes,
		compareMax:      cfg.Compare.MaxBodyBytes,
		timeout:         cfg.Timeout,
		client:          client,
		randFloat:       randFloat,
		onResult:        onResult,
		onBreakerChange: onBreakerChange,
	}
	s.route.Store(s.newRoute(cfg, nil))
	s.pool = newPool(cfg.Workers, cfg.QueueSize, cfg.MaxQueuedBytes, cfg.MaxQueueWait, cfg.Timeout, s.send)
	return s
}

// Prepare decides whether r is mirrored and, if so, copies what the shadow needs; requestID is carried through to
// the Result. It returns nil when r is not mirrored. It is called on the request path before r is proxied, never
// waits for the shadow, and may replace r.Body with an equivalent reader.
//
// The caller proxies r, reports the primary's response with the Pending's capture methods, and then calls Submit.
// It must call Cancel if it does not get that far (Cancel after Submit does nothing, so it can be deferred).
func (s *Shadower) Prepare(r *http.Request, requestID string) *Pending {
	// One load, so that the methods, the rate and the target all come from the same config.
	rt := s.route.Load()

	// Cheap checks first, so that requests that will not be mirrored are never buffered.
	if !rt.methods.allows(r.Method) {
		return nil
	}
	// A protocol upgrade (a WebSocket handshake, for example) is never mirrored. The shadow copy loses its Upgrade
	// header with the other hop-by-hop headers, so the shadow would see a plain GET, and after the handshake there
	// is no response to compare anyway.
	if isUpgrade(r.Header) {
		return nil
	}
	if rt.sampleRate <= 0 || s.randFloat() >= rt.sampleRate {
		return nil
	}
	// An open breaker stops mirroring here, before any work, and so does a half-open one whose probes are all
	// taken. The probes themselves are taken when requests are sent (see send), so while some are still free a
	// few more requests than needed may be prepared; send skips the extra ones.
	if !rt.breaker.Admits() {
		s.breakerSkipped.Add(1)
		return nil
	}

	// The most body bytes this request can need: none without a body, its Content-Length when the client sent one,
	// otherwise (a chunked body) the cap.
	bound := s.maxBody
	switch {
	case r.Body == nil || r.Body == http.NoBody:
		bound = 0
	case r.ContentLength > s.maxBody:
		s.tooLarge.Add(1) // announced too large to mirror: nothing is reserved or read
		return nil
	case r.ContentLength >= 0:
		bound = r.ContentLength
	}

	// Claim room before doing any work. When the shadow is slow and the queue is full, the request is dropped here,
	// before its body is read, copied and cloned only to be thrown away.
	res, ok := s.pool.reserve(bound)
	if !ok {
		return nil
	}

	// Reading at most bound bytes keeps the body within the reservation.
	body, err := bufferBody(r, bound)
	if err != nil {
		res.cancel()
		if errors.Is(err, errBodyTooLarge) {
			s.tooLarge.Add(1) // a chunked body that turned out larger than the cap
		} else {
			s.unreadable.Add(1)
		}
		return nil
	}

	// The client's request ends, and its context is cancelled, as soon as the primary has answered, usually before
	// the shadow is sent. WithoutCancel keeps the context's values (request ID, trace) but drops its cancellation
	// and deadline, so the shadow is not cut off when the client is done.
	ctx := context.WithoutCancel(r.Context())
	return &Pending{
		s:         s,
		res:       res,
		req:       newRequest(ctx, r, body, rt.target),
		reqSize:   int64(len(body)),
		requestID: requestID,
		method:    r.Method,
		target:    r.URL.RequestURI(),
		breaker:   rt.breaker,
	}
}

// send sends one shadow request. It returns false if the breaker refused it, so nothing was sent.
func (s *Shadower) send(t *task) bool {
	// Asked here rather than only in Prepare because the queue wait can be long enough for the breaker to have
	// opened since, and because half-open it lets through only a few probes.
	ticket, ok := t.breaker.Allow()
	if !ok {
		s.breakerSkipped.Add(1)
		return false
	}

	// The detached context has no deadline of its own, so this timeout is the only thing that stops a hanging
	// shadow from holding a worker forever. It starts when a worker picks the request up, not while it is queued.
	ctx, cancel := context.WithTimeout(t.req.Context(), s.timeout)
	defer cancel()

	var shadow Response
	start := time.Now()
	resp, err := s.client.Do(t.req.WithContext(ctx))
	latency := time.Since(start)
	shadow.Latency = latency
	if err != nil {
		s.failed.Add(1)
		shadow = Response{Err: err}
	} else {
		shadow.Status = resp.StatusCode
		shadow.Body, shadow.Truncated = readCapped(resp.Body, s.compareMax)
		io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		resp.Body.Close()
	}
	// A timeout counts as a failure, so a shadow that hangs opens its breaker.
	ticket.Done(err != nil || shadow.Status >= 500, latency)

	if s.onResult != nil {
		s.onResult(Result{RequestID: t.requestID, Method: t.method, Target: t.target, Primary: t.primary, Shadow: shadow})
	}
	return true
}

// readCapped reads up to limit bytes of body. truncated reports that the body was longer or could not be read to
// the end.
func readCapped(body io.Reader, limit int64) (b []byte, truncated bool) {
	b, err := io.ReadAll(io.LimitReader(body, limit))
	if err != nil {
		return b, true
	}
	// Anything left means the body was longer than the limit. ReadFull, unlike a single Read, does not take an
	// empty read (0, nil) for the end of the body. Only a clean EOF proves the body is complete.
	var one [1]byte
	n, err := io.ReadFull(body, one[:])
	return b, n > 0 || err != io.EOF
}

// Dropped reports how many shadow requests were discarded because the queue was as deep as is useful, its byte
// budget was full, or the Shadower was closed.
func (s *Shadower) Dropped() uint64 { return s.pool.droppedTotal() }

// DroppedFor reports how many shadow requests were dropped for one reason.
func (s *Shadower) DroppedFor(r DropReason) uint64 { return s.pool.dropped[r].Load() }

// Unreadable reports how many sampled requests were not mirrored because their body could not be read, usually
// because the client went away while sending it.
func (s *Shadower) Unreadable() uint64 { return s.unreadable.Load() }

// Expired reports how many shadow requests were skipped because they waited in the queue longer than the
// configured maximum.
func (s *Shadower) Expired() uint64 { return s.pool.expired.Load() }

// TooLarge reports how many sampled requests were not mirrored because their body was larger than the cap,
// whether the client declared it in Content-Length or it was found while reading a chunked body.
func (s *Shadower) TooLarge() uint64 { return s.tooLarge.Load() }

// Failed reports how many shadow requests got no response (connection error or timeout).
func (s *Shadower) Failed() uint64 { return s.failed.Load() }

// Update switches to the shadow URL, sample percent, methods and breaker settings in cfg. Requests already
// prepared still go to the old URL. The other settings (workers, queue, byte budget, timeout, body limits) size
// the pool and the client, so they are fixed when the Shadower is created and Update ignores them.
//
// Update must not be called concurrently with itself.
func (s *Shadower) Update(cfg *config.ShadowConfig) { s.route.Store(s.newRoute(cfg, s.route.Load())) }

// BreakerState reports the state of the shadow's breaker; Closed when none is configured.
func (s *Shadower) BreakerState() resilience.State { return s.route.Load().breaker.State() }

// BreakerSkipped reports how many sampled requests were not sent because the shadow's breaker was open, or was
// half-open and already had its probes.
func (s *Shadower) BreakerSkipped() uint64 { return s.breakerSkipped.Load() }

// Close stops accepting shadow requests, waits for queued ones to finish, then closes the idle keep-alive
// connections, whose read and write goroutines would otherwise outlive the Shadower.
func (s *Shadower) Close() { s.Shutdown(context.Background()) }

// Shutdown is Close with a deadline. If ctx ends before the queue has drained, it returns ctx.Err() and the
// remaining shadow requests are left to the workers, which the exiting process stops.
func (s *Shadower) Shutdown(ctx context.Context) error {
	err := s.pool.shutdown(ctx)
	s.client.CloseIdleConnections()
	return err
}
