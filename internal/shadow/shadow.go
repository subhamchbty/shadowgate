// Package shadow mirrors live requests to a shadow upstream in the background.
// Shadow responses are read and thrown away; they never reach the client.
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
)

// maxDrainBytes is how much of a shadow response is read so that its connection can be reused.
// A larger response is cut off and its connection closed instead.
const maxDrainBytes = 256 << 10

type Shadower struct {
	target     *url.URL
	sampleRate float64
	maxBody    int64
	timeout    time.Duration
	methods    methodSet
	client     *http.Client
	randFloat  func() float64
	pool       *pool

	failed   atomic.Uint64
	tooLarge atomic.Uint64
}

// New starts the shadow workers, with an HTTP client of their own. timeouts supplies the dial and TLS handshake
// limits. Call Close to stop the workers.
func New(cfg *config.ShadowConfig, timeouts config.Timeouts) *Shadower {
	return newShadower(cfg, newClient(cfg, timeouts), rand.Float64)
}

func newShadower(cfg *config.ShadowConfig, client *http.Client, randFloat func() float64) *Shadower {
	s := &Shadower{
		target:     cfg.URL.URL,
		sampleRate: cfg.SamplePercent / 100, // as a fraction, to compare with rand.Float64 directly
		maxBody:    cfg.MaxBodyBytes,
		timeout:    cfg.Timeout,
		methods:    newMethodSet(cfg.AllowedMethods()),
		client:     client,
		randFloat:  randFloat,
	}
	s.pool = newPool(cfg.Workers, cfg.QueueSize, cfg.MaxQueuedBytes, cfg.MaxQueueWait, cfg.Timeout, s.send)
	return s
}

// Mirror queues a copy of r for the shadow when r is eligible. It is called on the request path before r is
// proxied, and it never waits for the shadow. It may replace r.Body with an equivalent reader.
func (s *Shadower) Mirror(r *http.Request) {
	// Cheap checks first, so that requests that will not be mirrored are never buffered.
	if !s.methods.allows(r.Method) {
		return
	}
	if s.sampleRate <= 0 || s.randFloat() >= s.sampleRate {
		return
	}

	// The most body bytes this request can need: none without a body, its Content-Length when the client sent one,
	// otherwise (a chunked body) the cap.
	bound := s.maxBody
	switch {
	case r.Body == nil || r.Body == http.NoBody:
		bound = 0
	case r.ContentLength > s.maxBody:
		s.tooLarge.Add(1) // announced too large to mirror: nothing is reserved or read
		return
	case r.ContentLength >= 0:
		bound = r.ContentLength
	}

	// Claim room in the queue before doing any work. When the shadow is slow and the queue is full, the request is
	// dropped here, before its body is read, copied and cloned only to be thrown away.
	res, ok := s.pool.reserve(bound)
	if !ok {
		return
	}

	// Reading at most bound bytes keeps the body within the reservation.
	body, err := bufferBody(r, bound)
	if err != nil {
		res.cancel()
		if errors.Is(err, errBodyTooLarge) {
			s.tooLarge.Add(1) // a chunked body that turned out larger than the cap
		}
		return
	}

	// The client's request ends, and its context is cancelled, as soon as the primary has answered, usually long
	// before the shadow is sent. WithoutCancel keeps the context's values (request ID, trace) but drops its
	// cancellation and deadline, so the shadow is not cut off when the client is done.
	ctx := context.WithoutCancel(r.Context())
	res.submit(newRequest(ctx, r, body, s.target), int64(len(body)))
}

func (s *Shadower) send(req *http.Request) {
	// The detached context has no deadline of its own, so this timeout is the only thing that stops a hanging
	// shadow from holding a worker forever. It starts when a worker picks the request up, not while it is queued.
	ctx, cancel := context.WithTimeout(req.Context(), s.timeout)
	defer cancel()

	resp, err := s.client.Do(req.WithContext(ctx))
	if err != nil {
		s.failed.Add(1)
		return
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
}

// Dropped reports how many shadow requests were discarded because the queue was as deep as is useful, its byte
// budget was full, or the Shadower was closed. A dropped request's body was never read for the shadow.
func (s *Shadower) Dropped() uint64 { return s.pool.dropped.Load() }

// Expired reports how many shadow requests were skipped because they waited in the queue longer than the
// configured maximum.
func (s *Shadower) Expired() uint64 { return s.pool.expired.Load() }

// TooLarge reports how many sampled requests were not mirrored because their body was larger than the cap,
// whether the client declared it in Content-Length or it was found while reading a chunked body.
func (s *Shadower) TooLarge() uint64 { return s.tooLarge.Load() }

// Failed reports how many shadow requests got no response (connection error or timeout).
func (s *Shadower) Failed() uint64 { return s.failed.Load() }

// Close stops accepting shadow requests, waits for queued ones to finish, then closes the idle keep-alive
// connections, whose read and write goroutines would otherwise outlive the Shadower.
func (s *Shadower) Close() {
	s.pool.close()
	s.client.CloseIdleConnections()
}
