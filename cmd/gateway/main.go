package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
	"github.com/subhamchbty/shadowgate/internal/proxy"
)

func main() {
	var cfgPath string
	flag.StringVar(&cfgPath, "config", "config.yaml", "Path to config file")
	flag.Parse()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}

	proxy := proxy.New(cfg)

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
