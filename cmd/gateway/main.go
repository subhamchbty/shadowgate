package main

import (
	"flag"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
)

func main() {
	var cfgPath string
	flag.StringVar(&cfgPath, "config", "config.yaml", "Path to config file")
	flag.Parse()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}

	// Worst case on the upstream side is 2 s connect + 10 s TLS + 10 s waiting for headers = 22 s.
	// WriteTimeout is 30 s, so the proxy always has time to send its 502.

	// 100 idle connections per host, with a total of 200, is enough for two upstreams (primary and canary) at 100 each.
	// When adding a new shadow as a third upstream, raising MaxIdleConns to 300 is preferred
	// or the total becomes the limit.
	proxy := &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(cfg.ParsedPrimary)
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

	log.Printf("Gateway listening on %s, forwarding to %s", cfg.Listen, cfg.Primary)
	server := &http.Server{
		Addr:              cfg.Listen,
		Handler:           proxy,
		ReadHeaderTimeout: 5 * time.Second,    // 5 s for headers catches stalling clients quickly
		ReadTimeout:       30 * time.Second,   // 30 s total leaves room for a slow upload
		WriteTimeout:      cfg.Timeouts.Write, // should be greater than the upstream server's default response time to avoid premature timeouts
		IdleTimeout:       60 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}
