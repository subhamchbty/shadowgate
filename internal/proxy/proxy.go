package proxy

import (
	"context"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httputil"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/subhamchbty/shadowgate/internal/config"
	"github.com/subhamchbty/shadowgate/internal/metrics"
	"github.com/subhamchbty/shadowgate/internal/resilience"
	"github.com/subhamchbty/shadowgate/internal/shadow"
)

// Gateway proxies each request to the primary or the canary and, when a shadow is configured, mirrors requests that
// go to the primary to the shadow in the background, with the primary's response kept for comparison.
type Gateway struct {
	router  *router
	metrics *metrics.Metrics // nil records nothing
	log     *slog.Logger
	proxy   *httputil.ReverseProxy
	shadow  *shadow.Shadower // nil when no shadow is configured

	reloadMu sync.Mutex     // serializes Reload
	started  *config.Config // the config the gateway was built with, which holds the settings Reload cannot change
}

// New builds the gateway. Shadow mismatches are logged to log, and metrics are registered with reg.
func New(cfg *config.Config, log *slog.Logger, reg prometheus.Registerer) (*Gateway, error) {
	m := metrics.New(reg)
	var onResult func(shadow.Result)
	if cfg.Shadow != nil {
		a, err := newAnalyzer(cfg.Shadow.Compare, log, m)
		if err != nil {
			return nil, err
		}
		onResult = a.handle
	}
	g := newGateway(cfg, rand.IntN, onResult, m)
	g.log = log
	// The canary's state is registered even without a canary, since a reload can add one.
	metrics.RegisterBreakerState(reg, canaryName, g.router.breakerState)
	if g.shadow != nil {
		metrics.RegisterShadow(reg, g.shadow)
		metrics.RegisterBreakerState(reg, "shadow", g.shadow.BreakerState)
	}
	return g, nil
}

// newGateway builds a Gateway with its random source, the receiver of shadow results and the metrics given, for
// tests; m may be nil.
func newGateway(cfg *config.Config, intN func(int) int, onResult func(shadow.Result), m *metrics.Metrics) *Gateway {
	// 100 idle connections per host, with a total of 200, is enough for two upstreams (primary and canary) at 100 each.
	// The shadow has a transport of its own, so it never takes connections from this pool.
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: cfg.Timeouts.Dial}).DialContext, // Set a timeout for establishing connections
		TLSHandshakeTimeout:   cfg.Timeouts.TLSHandshake,
		ResponseHeaderTimeout: cfg.Timeouts.ResponseHeader, // Set a timeout for reading response headers from the upstream server
		MaxIdleConns:          200,                         // Limit the total number of idle connections across all hosts, limiting the number of idle connections helps to prevent resource exhaustion and manage connection reuse efficiently
		MaxIdleConnsPerHost:   100,                         // Limit the number of idle connections per host, how many concurrent connections can be kept alive to the upstream server
		IdleConnTimeout:       90 * time.Second,
	}

	g := &Gateway{
		started: cfg,
		metrics: m,
		log:     slog.Default(),
		proxy: &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				a := attemptFrom(pr.In.Context())
				a.sent = time.Now()
				pr.SetURL(a.up.url)
				pr.SetXForwarded()
				if p := pendingFrom(pr.In.Context()); p != nil {
					p.MarkSent()
				}
			},
			ModifyResponse: func(resp *http.Response) error {
				attemptFrom(resp.Request.Context()).answered(resp)
				if p := pendingFrom(resp.Request.Context()); p != nil {
					p.CaptureResponse(resp)
				}
				return nil
			},
			Transport: transport,
		},
	}
	g.proxy.ErrorHandler = g.proxyError
	g.router = newRouter(cfg, intN, g.breakerChanged(canaryName))

	if cfg.Shadow != nil {
		g.shadow = shadow.New(cfg.Shadow, cfg.Timeouts, onResult, g.breakerChanged("shadow"))
	}

	return g
}

// breakerChanged returns the callback that logs state changes of the named upstream's breaker. Opening is a
// warning, since traffic is being turned away from that upstream; closing again is routine.
func (g *Gateway) breakerChanged(upstream string) func(from, to resilience.State) {
	return func(from, to resilience.State) {
		level := slog.LevelWarn
		if to == resilience.Closed {
			level = slog.LevelInfo
		}
		g.log.LogAttrs(context.Background(), level, "breaker state changed",
			slog.String("upstream", upstream),
			slog.String("from", from.String()),
			slog.String("to", to.String()),
		)
	}
}

// proxyError answers 502 when the upstream gave no usable response, as the reverse proxy's default handler does,
// but logs with the request ID so the error can be tied to the request, its shadow and its mismatch line.
// r is the outgoing request, so its URL is the upstream's. Query values are always left out: this runs with or
// without a shadow, so the shadow's log_values setting does not apply, and they can hold tokens.
func (g *Gateway) proxyError(w http.ResponseWriter, r *http.Request, err error) {
	a := attemptFrom(r.Context())
	a.failedWith(r.Context())
	if p := pendingFrom(r.Context()); p != nil {
		p.CaptureError(err)
	}
	g.log.LogAttrs(r.Context(), slog.LevelError, "proxy error",
		slog.String("request_id", r.Header.Get(RequestIDHeader)),
		slog.String("upstream", a.up.name),
		slog.String("method", r.Method),
		slog.String("url", withoutQueryValues(r.URL.String())),
		slog.String("error", err.Error()),
	)
	w.WriteHeader(http.StatusBadGateway)
}

type ctxKey int

const (
	attemptKey ctxKey = iota // the request's *attempt
	pendingKey               // the request's *shadow.Pending, when it is mirrored
)

// attempt is one request's trip to its upstream, filled in by the reverse proxy's hooks, which all run on the
// goroutine serving the request.
type attempt struct {
	up         upstream
	sent       time.Time
	latency    time.Duration // until the response headers, or until the error
	failed     bool          // no response, a 5xx, or the body failed partway through
	clientGone bool          // the client went away before the upstream answered, which says nothing about the upstream
}

// answered records the response headers. For the canary it also watches the body, so that an upstream that sends
// good headers and then drops the connection counts as failing; without that, a canary that always died partway
// through its bodies would never open its breaker. A two-way body (an upgraded connection) is left as it is, since
// the reverse proxy needs its io.ReadWriteCloser.
func (a *attempt) answered(resp *http.Response) {
	a.latency = time.Since(a.sent)
	a.failed = resp.StatusCode >= http.StatusInternalServerError
	if _, twoWay := resp.Body.(io.ReadWriteCloser); a.up.name == canaryName && !twoWay {
		resp.Body = &watchedBody{ReadCloser: resp.Body, a: a, ctx: resp.Request.Context()}
	}
}

// watchedBody marks the attempt failed when the upstream's body breaks off with an error.
type watchedBody struct {
	io.ReadCloser
	a   *attempt
	ctx context.Context // the outgoing request's: done when the client has gone away
}

func (w *watchedBody) Read(b []byte) (int, error) {
	n, err := w.ReadCloser.Read(b)
	// A read cut short because the client went away (the transport cancels the request) is not the upstream's
	// fault, so only errors while the client is still there count.
	if err != nil && err != io.EOF && w.ctx.Err() == nil {
		w.a.failed = true
	}
	return n, err
}

// failedWith records that the upstream gave no response. ctx is the request's: if it is done, the client went away
// (or the server is shutting down) and the error came from that, not from the upstream.
func (a *attempt) failedWith(ctx context.Context) {
	a.latency = time.Since(a.sent)
	a.failed = true
	a.clientGone = ctx.Err() != nil
}

// finish reports the outcome to the canary's breaker; it does nothing for the primary. aborted means the reverse
// proxy gave up partway through the response. A request whose client went away gives its ticket back without an
// outcome, so a burst of impatient clients cannot open the breaker; so does an abort with no upstream error seen,
// which is the client going away mid-body.
func (a *attempt) finish(aborted bool) {
	if a.clientGone || (aborted && !a.failed) {
		a.up.ticket.Release()
		return
	}
	a.up.ticket.Done(a.failed, a.latency)
}

func attemptFrom(ctx context.Context) *attempt { return ctx.Value(attemptKey).(*attempt) }

func pendingFrom(ctx context.Context) *shadow.Pending {
	p, _ := ctx.Value(pendingKey).(*shadow.Pending)
	return p
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w}
	w = rec

	// Set the request ID before anything copies the headers, so that the primary, the shadow and the logs share it.
	// The header map belongs to this request, so it can be changed in place.
	id := requestID(r)
	r.Header.Set(RequestIDHeader, id)

	// Choose the upstream first, so that whether to mirror can depend on it and the proxy uses the same choice.
	up := g.router.pick()
	if up.rerouted {
		g.metrics.ObserveCanaryRejected()
	}
	a := &attempt{up: up}
	ctx := context.WithValue(r.Context(), attemptKey, a)

	// Only requests that go to the primary are mirrored: the shadow is compared with the primary, and comparing it
	// with the canary would mix up two changes. Prepare runs before proxying because the shadow needs its copy of
	// the body before the primary consumes it.
	var pending *shadow.Pending
	if g.shadow != nil && up.name == primaryName {
		pending = g.shadow.Prepare(r, id)
	}
	if pending != nil {
		ctx = context.WithValue(ctx, pendingKey, pending)
		defer pending.Cancel() // releases the reservation if the proxy panics; does nothing after Submit
	}

	// The proxy can abort (see below); the deferred call still settles the canary breaker's ticket then.
	finished := false
	defer func() {
		if !finished {
			a.finish(true)
		}
	}()
	g.proxy.ServeHTTP(w, r.WithContext(ctx))
	finished = true
	a.finish(false)
	// Known gap: when the reverse proxy aborts (it panics with http.ErrAbortHandler if the client goes away or the
	// upstream fails partway through a body), this line is skipped, so such requests are missing from
	// requests_total and the duration histogram. That is why the totals can come out below the number of
	// requests received.
	g.metrics.ObserveRequest(up.name, rec.status(), time.Since(start))

	if pending != nil {
		// The primary's response has been written, so the shadow request can go with its outcome.
		pending.Submit()
	}
}

// statusRecorder remembers the status code written to the client. Unwrap lets http.ResponseController, which the
// reverse proxy uses to flush and to take over upgraded connections, reach the real writer.
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(code int) {
	// Informational responses (1xx) can come before the real one; only the first final status counts, except a
	// 101 switch, which is final.
	if s.code == 0 && (code >= 200 || code == http.StatusSwitchingProtocols) {
		s.code = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusRecorder) status() int {
	if s.code == 0 {
		return http.StatusOK // nothing written: net/http sends 200 when the handler returns
	}
	return s.code
}

// Close stops the shadow workers after they finish the shadow requests already queued, and closes idle upstream
// connections. Call it after the server has stopped sending requests to the gateway.
func (g *Gateway) Close() { g.Shutdown(context.Background()) }

// Shutdown is Close with a deadline: if ctx ends before the shadow queue has drained, it returns ctx.Err() and
// stops waiting.
func (g *Gateway) Shutdown(ctx context.Context) error {
	var err error
	if g.shadow != nil {
		err = g.shadow.Shutdown(ctx)
	}
	g.proxy.Transport.(*http.Transport).CloseIdleConnections()
	return err
}

// Reload switches the gateway to cfg, which must already be valid (config.Load validates it). It applies what can
// change while serving (routes, and the shadow's URL, sample percent and methods) and returns the names of the
// changed settings that need a restart (see config.RestartRequired); those keep their running values. Requests in
// flight finish with the settings they started with; the next request uses the new ones. Safe to call while
// serving.
func (g *Gateway) Reload(cfg *config.Config) (needRestart []string) {
	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()
	g.router.set(cfg)
	if g.shadow != nil && cfg.Shadow != nil {
		g.shadow.Update(cfg.Shadow)
	}
	return config.RestartRequired(g.started, cfg)
}
