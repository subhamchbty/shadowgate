package main

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/subhamchbty/shadowgate/internal/config"
)

func TestMetricsServer(t *testing.T) {
	reg := prometheus.NewRegistry()
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: "shadowgate_test_total", Help: "test"})
	reg.MustRegister(c)
	c.Inc()

	srv := httptest.NewServer(newMetricsServer(":0", reg).Handler)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "shadowgate_test_total 1") {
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
