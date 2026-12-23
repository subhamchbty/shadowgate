package main

import (
	"flag"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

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

	// Structured logs, so that shadow mismatches can be searched by request ID, path or field.
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(logger)

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	handler, err := proxy.New(cfg, logger, reg)
	if err != nil {
		log.Fatalf("failed to build gateway: %v", err)
	}

	if cfg.Canary != nil {
		log.Printf("Starting gateway on %s with primary %s and canary %s (weight %d)", cfg.Listen, cfg.Primary.URL, cfg.Canary.URL.URL, cfg.Canary.Weight)
	} else {
		log.Printf("Starting gateway on %s with primary %s", cfg.Listen, cfg.Primary.URL)
	}
	if cfg.Shadow != nil {
		log.Printf("Mirroring %v requests to shadow %s (%v%% sampled)", cfg.Shadow.AllowedMethods(), cfg.Shadow.URL, cfg.Shadow.SamplePercent)
	}
	// SIGHUP reloads the config file. The channel holds one signal, so several sent during a reload cause one
	// more reload, not one each.
	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, syscall.SIGHUP)
	go reloadOnSignal(sighup, cfgPath, handler, logger)

	if cfg.MetricsListen != "" {
		log.Printf("Serving metrics on %s/metrics", cfg.MetricsListen)
		go func() { log.Fatal(newMetricsServer(cfg.MetricsListen, reg).ListenAndServe()) }()
	}

	server := &http.Server{
		Addr:              cfg.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,    // 5 s for headers catches stalling clients quickly
		ReadTimeout:       30 * time.Second,   // 30 s total leaves room for a slow upload
		WriteTimeout:      cfg.Timeouts.Write, // should be greater than the upstream server's default response time to avoid premature timeouts
		IdleTimeout:       60 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}

// reloader is the part of the gateway that takes a new config.
type reloader interface {
	Reload(*config.Config) (needRestart []string)
}

// reloadOnSignal reloads the config at path each time a signal arrives, until sig is closed. A file that cannot be
// read or is invalid is logged and ignored, and the running config stays in place, so a typo in an edit never
// takes the gateway down or half-applies. Changes to settings that need a restart are logged as a warning, so it is
// clear they did not take effect.
func reloadOnSignal(sig <-chan os.Signal, path string, g reloader, log *slog.Logger) {
	for range sig {
		cfg, err := config.Load(path)
		if err != nil {
			log.Error("config reload failed, keeping the running config", slog.String("path", path), slog.String("error", err.Error()))
			continue
		}
		needRestart := g.Reload(cfg)
		log.Info("config reloaded", slog.String("path", path))
		if len(needRestart) > 0 {
			log.Warn("config changes need a restart to take effect", slog.String("path", path), slog.Any("settings", needRestart))
		}
	}
}

// newMetricsServer serves /metrics on its own address. Keeping it off the proxy's listener means a request for
// /metrics on the gateway is always proxied like any other path, and the metrics can be exposed only internally.
func newMetricsServer(addr string, reg *prometheus.Registry) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg}))
	return &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}
