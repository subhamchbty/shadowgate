package shadow

import (
	"io"
	"net/http"
	"time"

	"github.com/subhamchbty/shadowgate/internal/resilience"
)

// Pending is a mirrored request between Prepare and Submit: its shadow copy is ready and the primary's response is
// being captured. All its methods are called from the goroutine serving the client request, so it needs no locking.
type Pending struct {
	s         *Shadower
	res       *reservation[*task]
	req       *http.Request
	reqSize   int64
	requestID string
	method    string
	target    string
	breaker   *resilience.Breaker

	sent         time.Time
	primary      Response
	bodyComplete bool // the primary body was read to the end
	done         bool
}

// MarkSent records that the primary request is about to be sent, so that latency excludes reading the client's
// body and the gateway's own work.
func (p *Pending) MarkSent() { p.sent = time.Now() }

// CaptureResponse records the primary's response and wraps resp.Body so that the body is copied, up to the compare
// limit, as it is streamed to the client. It does not read anything itself, so the client is not delayed.
//
// A body that is also writable (the two-way connection of a 101 Switching Protocols response) is left as it is:
// the reverse proxy needs its io.ReadWriteCloser to relay the upgraded connection, and a wrapper would hide it.
// Such a body is not captured, so it is marked truncated and not compared.
func (p *Pending) CaptureResponse(resp *http.Response) {
	p.primary.Status = resp.StatusCode
	if !p.sent.IsZero() {
		p.primary.Latency = time.Since(p.sent)
	}
	if _, twoWay := resp.Body.(io.ReadWriteCloser); twoWay {
		p.primary.Truncated = true
		return
	}
	resp.Body = &captureBody{ReadCloser: resp.Body, p: p}
}

// CaptureError records that the primary gave no response.
func (p *Pending) CaptureError(err error) {
	p.primary = Response{Err: err}
	if !p.sent.IsZero() {
		p.primary.Latency = time.Since(p.sent)
	}
}

// Submit queues the shadow request with the primary's outcome. Call it after the primary's response has been
// written to the client.
func (p *Pending) Submit() {
	if p.done {
		return
	}
	p.done = true
	if p.primary.Err == nil && !p.bodyComplete {
		p.primary.Truncated = true
	}
	t := &task{req: p.req, requestID: p.requestID, method: p.method, target: p.target, primary: p.primary, breaker: p.breaker}
	p.res.submit(t, p.reqSize+int64(len(p.primary.Body)))
}

// Cancel gives back what Prepare reserved. It does nothing after Submit.
func (p *Pending) Cancel() {
	if p.done {
		return
	}
	p.done = true
	p.res.cancel()
}

// keep appends b to the captured primary body, within the compare limit and the byte budget.
func (p *Pending) keep(b []byte) {
	if p.primary.Truncated {
		return
	}
	room := p.s.compareMax - int64(len(p.primary.Body))
	n := min(int64(len(b)), room)
	if n < int64(len(b)) {
		p.primary.Truncated = true
	}
	if n <= 0 {
		return
	}
	if !p.res.grow(n) {
		p.primary.Truncated = true
		return
	}
	p.primary.Body = append(p.primary.Body, b[:n]...)
}

// captureBody passes the primary's response body through to the client and keeps a copy of what passes.
type captureBody struct {
	io.ReadCloser
	p *Pending
}

func (c *captureBody) Read(b []byte) (int, error) {
	n, err := c.ReadCloser.Read(b)
	if n > 0 {
		c.p.keep(b[:n])
	}
	if err == io.EOF {
		c.p.bodyComplete = true
	}
	return n, err
}
