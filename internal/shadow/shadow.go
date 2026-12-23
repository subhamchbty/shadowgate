// Package shadow mirrors live requests to a shadow upstream in the background.
// Shadow responses are read and thrown away; they never reach the client.
package shadow

import (
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sync/atomic"

	"github.com/subhamchbty/shadowgate/internal/config"
)

// maxDrainBytes is how much of a shadow response is read so that its connection can be reused.
// A larger response is cut off and its connection closed instead.
const maxDrainBytes = 256 << 10

type Shadower struct {
	target     *url.URL
	sampleRate float64
	maxBody    int64
	methods    methodSet
	client     *http.Client
	randFloat  func() float64
	pool       *pool

	failed atomic.Uint64
}

// New starts the shadow workers. Call Close to stop them.
func New(cfg *config.ShadowConfig, client *http.Client) *Shadower {
	return newShadower(cfg, client, rand.Float64)
}

func newShadower(cfg *config.ShadowConfig, client *http.Client, randFloat func() float64) *Shadower {
	s := &Shadower{
		target:     cfg.URL.URL,
		sampleRate: cfg.SampleRate,
		maxBody:    cfg.MaxBodyBytes,
		methods:    newMethodSet(cfg.AllowedMethods()),
		client:     client,
		randFloat:  randFloat,
	}
	s.pool = newPool(cfg.Workers, cfg.QueueSize, s.send)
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
	body, ok := bufferBody(r, s.maxBody)
	if !ok {
		return
	}

	s.pool.enqueue(newRequest(r.Context(), r, body, s.target))
}

func (s *Shadower) send(req *http.Request) {
	resp, err := s.client.Do(req)
	if err != nil {
		s.failed.Add(1)
		return
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
}

// Dropped reports how many shadow requests were discarded because the queue was full.
func (s *Shadower) Dropped() uint64 { return s.pool.dropped.Load() }

// Failed reports how many shadow requests got no response (connection error or timeout).
func (s *Shadower) Failed() uint64 { return s.failed.Load() }

// Close stops accepting shadow requests and waits for queued ones to finish.
func (s *Shadower) Close() { s.pool.close() }
