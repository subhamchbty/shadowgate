package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/subhamchbty/weir/internal/config"
)

func TestMetricsServer(t *testing.T) {
	reg := prometheus.NewRegistry()
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: "weir_test_total", Help: "test"})
	reg.MustRegister(c)
	c.Inc()

	srv := httptest.NewServer(newMetricsServer(":0", reg, func() bool { return true }).Handler)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "weir_test_total 1") {
		t.Errorf("/metrics = %d %q, want 200 with the registered counter", resp.StatusCode, body)
	}

	for _, path := range []string{"/", "/other"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s = %d, want 404: the metrics listener serves only /metrics", path, resp.StatusCode)
		}
	}
}

type fakeReloader struct {
	got         []*config.Config
	needRestart []string
}

func (f *fakeReloader) Reload(cfg *config.Config) []string {
	f.got = append(f.got, cfg)
	return f.needRestart
}

const reloadYAML = `
listen: ":8080"
primary: "http://localhost:9001"
canary:
  url: "http://localhost:9002"
  weight: %d
timeouts:
  dial: 2s
  tls_handshake: 2s
  response_header: 2s
  write: 10s
`

func TestReloadOnSignal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	g := &fakeReloader{}
	// Each step writes the file, sends one signal and waits for the loop to finish, so the file never changes
	// while it is being read.
	step := func(content string) {
		t.Helper()
		write(content)
		sig := make(chan os.Signal, 1)
		sig <- syscall.SIGHUP
		close(sig)
		reloadOnSignal(sig, path, g, log)
	}

	step(fmt.Sprintf(reloadYAML, 30))
	step("listen: [not a string")      // broken YAML: must be ignored
	step(fmt.Sprintf(reloadYAML, 101)) // parses, but fails validation
	step(fmt.Sprintf(reloadYAML, 60))

	if len(g.got) != 2 {
		t.Fatalf("Reload called %d times, want 2 (the invalid files must be skipped)", len(g.got))
	}
	if w := g.got[0].Canary.Weight; w != 30 {
		t.Errorf("first reload weight = %d, want 30", w)
	}
	if w := g.got[1].Canary.Weight; w != 60 {
		t.Errorf("second reload weight = %d, want 60", w)
	}
	if n := strings.Count(logs.String(), "config reload failed"); n != 2 {
		t.Errorf("logged %d reload failures, want 2:\n%s", n, logs.String())
	}
}

func TestReloadOnSignalWarnsAboutRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(reloadYAML, 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	sig := make(chan os.Signal, 1)
	sig <- syscall.SIGHUP
	close(sig)
	reloadOnSignal(sig, path, &fakeReloader{needRestart: []string{"listen", "shadow.workers"}}, slog.New(slog.NewJSONHandler(&logs, nil)))

	if !strings.Contains(logs.String(), `"msg":"config changes need a restart to take effect"`) ||
		!strings.Contains(logs.String(), `"settings":["listen","shadow.workers"]`) {
		t.Errorf("want a warning naming the settings that need a restart, got:\n%s", logs.String())
	}
}

func testAppConfig(t *testing.T, primaryURL string) *config.Config {
	t.Helper()
	cfg, err := config.Load(writeTestConfig(t, fmt.Sprintf(`
listen: "127.0.0.1:0"
metrics_listen: "127.0.0.1:0"
primary: %q
timeouts:
  dial: 1s
  tls_handshake: 1s
  response_header: 5s
  write: 10s
  shutdown: 5s
`, primaryURL)))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func writeTestConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAppFinishesRequestsInFlightOnShutdown(t *testing.T) {
	arrived := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		time.Sleep(300 * time.Millisecond) // still working when the shutdown starts
		w.Write([]byte("done"))
	}))
	defer upstream.Close()

	a, err := newApp(testAppConfig(t, upstream.URL), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- a.run(ctx) }()

	type result struct {
		body string
		err  error
	}
	got := make(chan result, 1)
	go func() {
		resp, err := http.Get("http://" + a.addr() + "/")
		if err != nil {
			got <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		got <- result{string(b), err}
	}()

	<-arrived
	cancel() // the signal arrives while the request is at the upstream

	if r := <-got; r.err != nil || r.body != "done" {
		t.Errorf("request in flight got %q, %v; want it to finish with %q", r.body, r.err, "done")
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("run() = %v, want nil after a clean shutdown", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after shutdown")
	}
	if _, err := http.Get("http://" + a.addr() + "/"); err == nil {
		t.Error("a new request was accepted after shutdown")
	}
}

func TestNewAppFailsOnBusyPort(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()

	cfg := testAppConfig(t, "http://127.0.0.1:1")
	cfg.MetricsListen = busy.Addr().String()
	if _, err := newApp(cfg, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("newApp() succeeded with the metrics port in use, want an error at startup")
	}
}

func TestAppDrainsBeforeClosing(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }))
	defer upstream.Close()
	cfg := testAppConfig(t, upstream.URL)
	cfg.Timeouts.DrainDelay = 500 * time.Millisecond

	a, err := newApp(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- a.run(ctx) }()

	status := func(url string) int {
		t.Helper()
		resp, err := http.Get(url)
		if err != nil {
			return 0 // refused: the listener is closed
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	readyz := "http://" + a.metricsLn.Addr().String() + "/readyz"
	proxied := "http://" + a.addr() + "/"

	if got := status(readyz); got != http.StatusOK {
		t.Fatalf("/readyz before shutdown = %d, want 200", got)
	}
	start := time.Now()
	cancel()
	// Wait for the drain to begin: /readyz turns 503 while the proxy keeps serving.
	for status(readyz) != http.StatusServiceUnavailable {
		if time.Since(start) > time.Second {
			t.Fatal("/readyz did not report 503 after shutdown began")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := status(proxied); got != http.StatusOK {
		t.Errorf("new request during the drain delay = %d, want 200: the listener must stay open", got)
	}
	// Keep-alives are off while draining, so clients reconnect elsewhere instead of reusing this connection.
	if resp, err := http.Get(proxied); err != nil {
		t.Errorf("request during the drain delay: %v", err)
	} else {
		resp.Body.Close()
		if !resp.Close {
			t.Error("response during the drain delay did not carry Connection: close")
		}
	}

	if err := <-stopped; err != nil {
		t.Errorf("run() = %v, want nil", err)
	}
	if d := time.Since(start); d < cfg.Timeouts.DrainDelay {
		t.Errorf("shutdown took %v, want at least the drain delay %v", d, cfg.Timeouts.DrainDelay)
	}
	if got := status(proxied); got != 0 {
		t.Errorf("request after shutdown = %d, want the connection refused", got)
	}
}

func TestReadyz(t *testing.T) {
	var ready atomic.Bool
	ready.Store(true)
	srv := httptest.NewServer(newMetricsServer(":0", prometheus.NewRegistry(), ready.Load).Handler)
	defer srv.Close()

	for _, tc := range []struct {
		ready bool
		want  int
	}{{true, http.StatusOK}, {false, http.StatusServiceUnavailable}} {
		ready.Store(tc.ready)
		resp, err := http.Get(srv.URL + "/readyz")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("/readyz with ready=%v = %d, want %d", tc.ready, resp.StatusCode, tc.want)
		}
	}
}

func TestHealthcheck(t *testing.T) {
	code := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
	defer srv.Close()

	if got := healthcheck(srv.URL); got != 0 {
		t.Errorf("healthcheck on 200 = %d, want 0", got)
	}
	code = http.StatusServiceUnavailable
	if got := healthcheck(srv.URL); got != 1 {
		t.Errorf("healthcheck on 503 = %d, want 1", got)
	}
	srv.Close()
	if got := healthcheck(srv.URL); got != 1 {
		t.Errorf("healthcheck with nothing listening = %d, want 1", got)
	}
}

// TestVersionFlag builds the binary as release builds do, setting main.version with -ldflags, so that renaming the
// variable fails here and not in a release that reports the wrong version.
func TestVersionFlag(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "weir")
	build := exec.Command("go", "build", "-ldflags", "-X main.version=v1.2.3", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	out, err := exec.Command(bin, "-version").CombinedOutput()
	if err != nil {
		t.Fatalf("weir -version: %v\n%s", err, out)
	}
	if got, want := string(out), "weir v1.2.3\n"; got != want {
		t.Errorf("weir -version printed %q, want %q", got, want)
	}
}
