package proxy

import (
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
	"github.com/subhamchbty/shadowgate/internal/shadow"
)

// Gateway proxies each request to the primary or the canary and, when a shadow is configured, mirrors it to the
// shadow in the background.
type Gateway struct {
	proxy  *httputil.ReverseProxy
	shadow *shadow.Shadower // nil when no shadow is configured
}

func New(cfg *config.Config) *Gateway {
	return newGateway(cfg, rand.IntN)
}

func newGateway(cfg *config.Config, intN func(int) int) *Gateway {
	r := &router{cfg: cfg, intN: intN}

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
		proxy: &httputil.ReverseProxy{
			Rewrite: func(req *httputil.ProxyRequest) {
				target := r.resolveWeightedUpstream()
				req.SetURL(target)
				req.SetXForwarded()
			},
			Transport: transport,
		},
	}

	if cfg.Shadow != nil {
		g.shadow = shadow.New(cfg.Shadow, cfg.Timeouts)
	}

	return g
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Mirror before proxying: the shadow needs its copy of the body before the primary consumes it.
	if g.shadow != nil {
		g.shadow.Mirror(r)
	}
	g.proxy.ServeHTTP(w, r)
}

// Close stops the shadow workers after they finish the shadow requests already queued, and closes idle upstream
// connections. Call it after the server has stopped sending requests to the gateway.
func (g *Gateway) Close() {
	if g.shadow != nil {
		g.shadow.Close()
	}
	g.proxy.Transport.(*http.Transport).CloseIdleConnections()
}

type router struct {
	cfg  *config.Config
	intN func(int) int
}

func (r *router) resolveWeightedUpstream() *url.URL {
	if r.cfg.Canary == nil {
		return r.cfg.Primary.URL
	}

	n := r.intN(100)

	if n < r.cfg.Canary.Weight {
		return r.cfg.Canary.URL.URL
	}

	return r.cfg.Primary.URL
}
