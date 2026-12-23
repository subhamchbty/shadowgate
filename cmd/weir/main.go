// Command weir runs a reverse proxy that routes traffic between a primary and a canary, mirrors
// primary traffic to a shadow and compares the responses, and protects both with circuit breakers.
//
// Usage:
//
//	weir [-config path] [-healthcheck url] [-version]
//
// SIGHUP reloads the config file; SIGTERM and SIGINT shut down gracefully.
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
	"runtime/debug"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/subhamchbty/weir/internal/config"
	"github.com/subhamchbty/weir/internal/proxy"
)

// version is set at build time by release builds, with -ldflags "-X main.version=v1.2.3".
var version = ""

func main() {
	var cfgPath, checkURL string
	var showVersion bool
	flag.StringVar(&cfgPath, "config", "config.yaml", "Path to config file")
	flag.StringVar(&checkURL, "healthcheck", "", "Instead of serving, GET this URL and exit 0 if it answers 200, 1 otherwise (for container health checks in images without curl)")
	flag.BoolVar(&showVersion, "version", false, "Print the version and exit")
	flag.Parse()

	if showVersion {
		fmt.Println("weir", buildVersion())
		return
	}
	if checkURL != "" {
		os.Exit(healthcheck(checkURL))
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}

	// Structured logs, so that shadow mismatches can be searched by request ID, path or field.
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(logger)
	for _, w := range cfg.Warnings() {
		logger.Warn(w)
	}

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
		log.Printf("Starting weir %s on %s with primary %s and canary %s (weight %d)", buildVersion(), a.addr(), cfg.Primary.URL, cfg.Canary.URL.URL, cfg.Canary.Weight)
	} else {
		log.Printf("Starting weir %s on %s with primary %s", buildVersion(), a.addr(), cfg.Primary.URL)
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
	draining  atomic.Bool // set when shutdown starts; /readyz then reports 503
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
			ReadHeaderTimeout: 5 * time.Second,    // drops clients that stall before sending their headers
			ReadTimeout:       30 * time.Second,   // leaves room for a slow upload
			WriteTimeout:      cfg.Timeouts.Write, // covers the whole proxied response, so it must exceed the upstream's response time
			IdleTimeout:       60 * time.Second,
		},
	}
	if a.ln, err = net.Listen("tcp", cfg.Listen); err != nil {
		g.Close()
		return nil, err
	}
	if cfg.MetricsListen != "" {
		a.metrics = newMetricsServer(cfg.MetricsListen, reg, func() bool { return !a.draining.Load() })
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

	// One deadline for the whole shutdown, drain delay included.
	sctx, cancel := context.WithTimeout(context.Background(), a.cfg.Timeouts.ShutdownTimeout())
	defer cancel()
	a.draining.Store(true)
	// Clients on persistent connections, load balancers included, would keep sending on them until Shutdown closes
	// them all at once. Without keep-alives each response carries Connection: close, so clients move to another
	// instance one by one during the drain delay.
	a.server.SetKeepAlivesEnabled(false)
	// After a server failure there is nothing to keep serving, so the delay is skipped.
	if d := a.cfg.Timeouts.DrainDelay; d > 0 && err == nil {
		a.log.Info("draining: /readyz reports 503, still serving", slog.String("for", d.String()))
		select {
		case <-time.After(d):
		case <-sctx.Done():
		}
	}
	return errors.Join(err, a.shutdown(sctx))
}

// shutdown stops the gateway in order, within ctx (the rest of the shutdown timeout):
//
//  1. The proxy server stops accepting connections and waits for requests in flight. Each queues its shadow copy
//     as it finishes, so this must come before the shadow queue is drained.
//  2. The shadow queue drains. That takes at most about max_queue_wait plus one shadow timeout, but the deadline
//     cuts it short if the timeout is shorter.
//  3. The metrics server stops last, so the drain can still be scraped.
//
// Upgraded connections (WebSockets) are not waited for: http.Server.Shutdown does not track hijacked connections,
// and they end when the process exits.
func (a *app) shutdown(ctx context.Context) error {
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

// buildVersion returns the version set at build time, or else the module version that the go command records: the
// tag for go install ...@v1.2.3, or a pseudo-version built from the commit for a build in a git checkout. Without
// either, as in a build from a copy of the source with no .git, it returns "dev".
func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

// healthcheck GETs url and returns the process exit code: 0 for a 200, 1 for anything else. The distroless image has
// no shell or curl, so a container health check runs the gateway binary itself in this mode, typically against
// /readyz.
func healthcheck(url string) int {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, resp.Status)
		return 1
	}
	return 0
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

// newMetricsServer serves /metrics and /readyz on their own address. Keeping them off the proxy's listener means a
// request for either on the gateway is always proxied like any other path, and they can be exposed only
// internally. /readyz answers 200 while ready() is true and 503 once it is false (the gateway is draining), so a
// load balancer stops sending new connections before the listener closes.
func newMetricsServer(addr string, reg *prometheus.Registry, ready func() bool) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg}))
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if !ready() {
			http.Error(w, "draining", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok\n"))
	})
	return &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}
