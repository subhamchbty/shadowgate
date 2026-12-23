package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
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

	// SIGTERM (from an orchestrator) or SIGINT (Ctrl-C) starts a graceful shutdown. Once it has started the
	// signals are handed back to the default handling, so a second Ctrl-C kills the process at once.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	context.AfterFunc(ctx, stop)

	a, err := newApp(cfg, logger)
	if err != nil {
		log.Fatalf("failed to start: %v", err)
	}

	if cfg.Canary != nil {
		log.Printf("Starting gateway on %s with primary %s and canary %s (weight %d)", a.addr(), cfg.Primary.URL, cfg.Canary.URL.URL, cfg.Canary.Weight)
	} else {
		log.Printf("Starting gateway on %s with primary %s", a.addr(), cfg.Primary.URL)
	}
	if cfg.Shadow != nil {
		log.Printf("Mirroring %v requests to shadow %s (%v%% sampled)", cfg.Shadow.AllowedMethods(), cfg.Shadow.URL, cfg.Shadow.SamplePercent)
	}
	if a.metricsLn != nil {
		log.Printf("Serving metrics on %s/metrics", a.metricsLn.Addr())
	}

	// SIGHUP reloads the config file. The channel holds one signal, so several sent during a reload cause one
	// more reload, not one each.
	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, syscall.SIGHUP)
	go reloadOnSignal(sighup, cfgPath, a.gateway, logger)

	if err := a.run(ctx); err != nil {
		logger.Error("gateway stopped with an error", slog.String("error", err.Error()))
		os.Exit(1)
	}
	logger.Info("gateway stopped")
}

// app is the running gateway: the proxy server, the metrics server and the gateway behind them.
type app struct {
	cfg       *config.Config
	log       *slog.Logger
	gateway   *proxy.Gateway
	server    *http.Server
	ln        net.Listener
	metrics   *http.Server // nil without metrics_listen
	metricsLn net.Listener
}

// newApp builds the gateway and opens its listeners. Opening them here, before anything is served, makes a port
// that is in use an error at startup rather than in a goroutine later.
func newApp(cfg *config.Config, logger *slog.Logger) (*app, error) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	g, err := proxy.New(cfg, logger, reg)
	if err != nil {
		return nil, fmt.Errorf("build gateway: %w", err)
	}

	a := &app{
		cfg:     cfg,
		log:     logger,
		gateway: g,
		server: &http.Server{
			Handler:           g,
			ReadHeaderTimeout: 5 * time.Second,    // 5 s for headers catches stalling clients quickly
			ReadTimeout:       30 * time.Second,   // 30 s total leaves room for a slow upload
			WriteTimeout:      cfg.Timeouts.Write, // should be greater than the upstream server's default response time to avoid premature timeouts
			IdleTimeout:       60 * time.Second,
		},
	}
	if a.ln, err = net.Listen("tcp", cfg.Listen); err != nil {
		g.Close()
		return nil, err
	}
	if cfg.MetricsListen != "" {
		a.metrics = newMetricsServer(cfg.MetricsListen, reg)
		if a.metricsLn, err = net.Listen("tcp", cfg.MetricsListen); err != nil {
			a.ln.Close()
			g.Close()
			return nil, err
		}
	}
	return a, nil
}

// addr is the address the proxy listens on, with the real port when the config asked for port 0.
func (a *app) addr() string { return a.ln.Addr().String() }

// run serves until ctx is done or a server fails, then shuts down gracefully.
func (a *app) run(ctx context.Context) error {
	errc := make(chan error, 2)
	serve := func(srv *http.Server, ln net.Listener) {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}
	go serve(a.server, a.ln)
	if a.metrics != nil {
		go serve(a.metrics, a.metricsLn)
	}

	var err error
	select {
	case <-ctx.Done():
		a.log.Info("shutting down", slog.String("timeout", a.cfg.Timeouts.ShutdownTimeout().String()))
	case err = <-errc:
		a.log.Error("server failed, shutting down", slog.String("error", err.Error()))
	}
	return errors.Join(err, a.shutdown())
}

// shutdown stops the gateway in order, all within the shutdown timeout:
//
//  1. The proxy server stops accepting connections and waits for requests in flight. Each queues its shadow copy
//     as it finishes, so this must come before the shadow queue is drained.
//  2. The shadow queue drains. That takes at most about max_queue_wait plus one shadow timeout, but the deadline
//     cuts it short if the timeout is shorter.
//  3. The metrics server stops last, so the drain can still be scraped.
//
// Upgraded connections (WebSockets) are not waited for: http.Server.Shutdown does not track hijacked connections,
// and they end when the process exits.
func (a *app) shutdown() error {
	ctx, cancel := context.WithTimeout(context.Background(), a.cfg.Timeouts.ShutdownTimeout())
	defer cancel()

	var errs []error
	if err := a.server.Shutdown(ctx); err != nil {
		errs = append(errs, fmt.Errorf("finish requests in flight: %w", err))
	}
	if err := a.gateway.Shutdown(ctx); err != nil {
		errs = append(errs, fmt.Errorf("drain shadow queue: %w", err))
	}
	if a.metrics != nil {
		if err := a.metrics.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("stop metrics server: %w", err))
		}
	}
	return errors.Join(errs...)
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
