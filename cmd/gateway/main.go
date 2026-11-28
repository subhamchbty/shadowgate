package main

import (
	"flag"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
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

	proxy := &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(cfg.primary)
			req.SetXForwarded()
		},
	}

	log.Printf("Gateway listening on %s, forwarding to %s", cfg.listen, cfg.primary.String())
	log.Fatal(http.ListenAndServe(cfg.listen, proxy))
}
