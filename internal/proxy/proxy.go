package proxy

import (
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
)

func New(cfg *config.Config) *httputil.ReverseProxy {

	// 100 idle connections per host, with a total of 200, is enough for two upstreams (primary and canary) at 100 each.
	// When adding a new shadow as a third upstream, raising MaxIdleConns to 300 is preferred
	// or the total becomes the limit.
	return &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			target := resolveWeightedUpstream(cfg)
			req.SetURL(target)
			req.SetXForwarded()
		},
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: cfg.Timeouts.Dial}).DialContext, // Set a timeout for establishing connections
			TLSHandshakeTimeout:   cfg.Timeouts.TLSHandshake,
			ResponseHeaderTimeout: cfg.Timeouts.ResponseHeader, // Set a timeout for reading response headers from the upstream server
			MaxIdleConns:          200,                         // Limit the total number of idle connections across all hosts, limiting the number of idle connections helps to prevent resource exhaustion and manage connection reuse efficiently
			MaxIdleConnsPerHost:   100,                         // Limit the number of idle connections per host, how many concurrent connections can be kept alive to the upstream server
			IdleConnTimeout:       90 * time.Second,
		},
	}
}

func resolveWeightedUpstream(cfg *config.Config) *url.URL {
	if cfg.Canary == nil {
		return cfg.Primary.URL
	}

	n := rand.IntN(100)

	if n < cfg.Canary.Weight {
		return cfg.Canary.URL.URL
	}

	return cfg.Primary.URL
}
