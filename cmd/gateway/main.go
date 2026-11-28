package main

import (
	"flag"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"
)

type config struct {
	listen  string
	primary *url.URL
}

func main() {
	var cfg config
	var primary string

	flag.StringVar(&cfg.listen, "listen", ":8080", "Listen address (e.g. :8080 or 127.0.0.1:8080)")
	flag.StringVar(&primary, "primary", "http://localhost:9001", "Primary server host")
	flag.Parse()

	parsedPrimary, err := url.Parse(primary)
	if err != nil {
		log.Fatalf("invalid -primary %q: %v", primary, err)
	}
	if parsedPrimary.Scheme == "" || parsedPrimary.Host == "" {
		log.Fatalf("invalid -primary %q: need scheme and host", primary)
	}
	if parsedPrimary.Scheme != "http" && parsedPrimary.Scheme != "https" {
		log.Fatalf("invalid -primary %q: must use http or https scheme", primary)
	}
	cfg.primary = parsedPrimary

	// Worst case on the upstream side is 2 s connect + 10 s TLS + 10 s waiting for headers = 22 s.
	// WriteTimeout is 30 s, so the proxy always has time to send its 502.

	// 100 idle connections per host, with a total of 200, is enough for two upstreams (primary and canary) at 100 each.
	// When adding a new shadow as a third upstream, raising MaxIdleConns to 300 is preferred
	// or the total becomes the limit.
	proxy := &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(cfg.primary)
			req.SetXForwarded()
		},
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 2 * time.Second}).DialContext, // Set a timeout for establishing connections
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
			MaxIdleConns:          200, // Limit the total number of idle connections across all hosts, limiting the number of idle connections helps to prevent resource exhaustion and manage connection reuse efficiently
			MaxIdleConnsPerHost:   100, // Limit the number of idle connections per host, how many concurrent connections can be kept alive to the upstream server
			IdleConnTimeout:       90 * time.Second,
		},
	}

	log.Printf("Gateway listening on %s, forwarding to %s", cfg.listen, cfg.primary.String())
	server := &http.Server{
		Addr:              cfg.listen,
		Handler:           proxy,
		ReadHeaderTimeout: 5 * time.Second,  // 5 s for headers catches stalling clients quickly
		ReadTimeout:       30 * time.Second, // 30 s total leaves room for a slow upload
		WriteTimeout:      30 * time.Second, // should be greater than the upstream server's default response time to avoid premature timeouts
		IdleTimeout:       60 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}
