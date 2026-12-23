package proxy

import (
	"context"
	"log"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
	"github.com/subhamchbty/shadowgate/internal/shadow"
)

// Gateway proxies each request to the primary or the canary and, when a shadow is configured, mirrors requests that
// go to the primary to the shadow in the background, with the primary's response kept for comparison.
type Gateway struct {
	router *router
	proxy  *httputil.ReverseProxy
	shadow *shadow.Shadower // nil when no shadow is configured
}

// New builds the gateway. Shadow mismatches are logged to log.
func New(cfg *config.Config, log *slog.Logger) (*Gateway, error) {
	var onResult func(shadow.Result)
	if cfg.Shadow != nil {
		a, err := newAnalyzer(cfg.Shadow.Compare, log)
		if err != nil {
			return nil, err
		}
		onResult = a.handle
	}
	return newGateway(cfg, rand.IntN, onResult), nil
}

// newGateway builds a Gateway with its random source and the receiver of shadow results given, for tests.
func newGateway(cfg *config.Config, intN func(int) int, onResult func(shadow.Result)) *Gateway {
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
		router: &router{cfg: cfg, intN: intN},
		proxy: &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(upstreamFrom(pr.In.Context()).url)
				pr.SetXForwarded()
				if p := pendingFrom(pr.In.Context()); p != nil {
					p.MarkSent()
				}
			},
			ModifyResponse: func(resp *http.Response) error {
				if p := pendingFrom(resp.Request.Context()); p != nil {
					p.CaptureResponse(resp)
				}
				return nil
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				if p := pendingFrom(r.Context()); p != nil {
					p.CaptureError(err)
				}
				// The same as the reverse proxy's default handler.
				log.Printf("http: proxy error: %v", err)
				w.WriteHeader(http.StatusBadGateway)
			},
			Transport: transport,
		},
	}

	if cfg.Shadow != nil {
		g.shadow = shadow.New(cfg.Shadow, cfg.Timeouts, onResult)
	}

	return g
}

type ctxKey int

const (
	upstreamKey ctxKey = iota // the upstream chosen for the request
	pendingKey                // the request's *shadow.Pending, when it is mirrored
)

func upstreamFrom(ctx context.Context) upstream { return ctx.Value(upstreamKey).(upstream) }

func pendingFrom(ctx context.Context) *shadow.Pending {
	p, _ := ctx.Value(pendingKey).(*shadow.Pending)
	return p
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Set the request ID before anything copies the headers, so that the primary, the shadow and the logs share it.
	// The header map belongs to this request, so it can be changed in place.
	id := requestID(r)
	r.Header.Set(RequestIDHeader, id)

	// Choose the upstream first, so that whether to mirror can depend on it and the proxy uses the same choice.
	up := g.router.pick()
	ctx := context.WithValue(r.Context(), upstreamKey, up)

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

	g.proxy.ServeHTTP(w, r.WithContext(ctx))

	if pending != nil {
		// The primary's response has been written, so the shadow request can go with its outcome.
		pending.Submit()
	}
}

// Close stops the shadow workers after they finish the shadow requests already queued, and closes idle upstream
// connections. Call it after the server has stopped sending requests to the gateway.
func (g *Gateway) Close() {
	if g.shadow != nil {
		g.shadow.Close()
	}
	g.proxy.Transport.(*http.Transport).CloseIdleConnections()
}

const (
	primaryName = "primary"
	canaryName  = "canary"
)

type upstream struct {
	name string // primaryName or canaryName
	url  *url.URL
}

type router struct {
	cfg  *config.Config
	intN func(int) int
}

func (r *router) pick() upstream {
	primary := upstream{name: primaryName, url: r.cfg.Primary.URL}
	if r.cfg.Canary == nil {
		return primary
	}
	if r.intN(100) < r.cfg.Canary.Weight {
		return upstream{name: canaryName, url: r.cfg.Canary.URL.URL}
	}
	return primary
}
