package config

import (
	"errors"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func validConfig(t *testing.T) *Config {
	t.Helper()

	primaryURL, err := url.Parse("http://localhost:9001")
	if err != nil {
		t.Fatalf("failed to parse primary URL: %v", err)
	}

	canaryURL, err := url.Parse("http://localhost:9002")
	if err != nil {
		t.Fatalf("failed to parse canary URL: %v", err)
	}

	shadowURL, err := url.Parse("http://localhost:9003")
	if err != nil {
		t.Fatalf("failed to parse shadow URL: %v", err)
	}

	return &Config{
		Listen:  ":8080",
		Primary: URL{URL: primaryURL},
		Canary:  &CanaryConfig{URL: URL{URL: canaryURL}, Weight: 50},
		Shadow: &ShadowConfig{
			URL:            URL{URL: shadowURL},
			SamplePercent:  50,
			Timeout:        time.Second,
			MaxBodyBytes:   1 << 20,
			Workers:        4,
			QueueSize:      100,
			MaxQueuedBytes: 8 << 20,
			MaxQueueWait:   500 * time.Millisecond,
		},
		Timeouts: Timeouts{
			Dial:           2 * time.Second,
			TLSHandshake:   2 * time.Second,
			ResponseHeader: 2 * time.Second,
			Write:          10 * time.Second,
		},
	}
}

func TestConfigValidate(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(c *Config)
		wantErrs []string // each must appear in the error; empty means the config is valid
	}{
		{name: "valid config", mutate: func(c *Config) {}},
		{name: "no canary", mutate: func(c *Config) { c.Canary = nil }},
		{name: "empty listen", mutate: func(c *Config) { c.Listen = "" }, wantErrs: []string{"listen address"}},
		{name: "metrics listen", mutate: func(c *Config) { c.MetricsListen = ":9090" }},
		{name: "metrics listen same as listen", mutate: func(c *Config) { c.MetricsListen = c.Listen }, wantErrs: []string{"metrics listen address must differ"}},
		{name: "both on port 0", mutate: func(c *Config) { c.Listen, c.MetricsListen = "127.0.0.1:0", "127.0.0.1:0" }},
		{name: "no primary URL", mutate: func(c *Config) { c.Primary.URL = nil }, wantErrs: []string{"primary URL"}},
		{name: "no canary URL", mutate: func(c *Config) { c.Canary.URL.URL = nil }, wantErrs: []string{"canary URL"}},

		// Weight boundaries: the last valid and first invalid value on each side.
		{name: "weight -1", mutate: func(c *Config) { c.Canary.Weight = -1 }, wantErrs: []string{"canary weight"}},
		{name: "weight 0", mutate: func(c *Config) { c.Canary.Weight = 0 }},
		{name: "weight 100", mutate: func(c *Config) { c.Canary.Weight = 100 }},
		{name: "weight 101", mutate: func(c *Config) { c.Canary.Weight = 101 }, wantErrs: []string{"canary weight"}},

		{name: "no shadow", mutate: func(c *Config) { c.Shadow = nil }},
		{name: "no shadow URL", mutate: func(c *Config) { c.Shadow.URL.URL = nil }, wantErrs: []string{"shadow URL is required"}},
		{name: "shadow URL equals primary", mutate: func(c *Config) { c.Shadow.URL.URL = c.Primary.URL }, wantErrs: []string{"differ from the primary"}},
		{name: "shadow URL equals canary", mutate: func(c *Config) { c.Shadow.URL.URL = c.Canary.URL.URL }, wantErrs: []string{"differ from the canary"}},
		{name: "shadow check survives a missing canary URL", mutate: func(c *Config) { c.Canary.URL.URL = nil }, wantErrs: []string{"canary URL is required"}},
		{name: "sample percent -0.1", mutate: func(c *Config) { c.Shadow.SamplePercent = -0.1 }, wantErrs: []string{"sample percent"}},
		{name: "sample percent 0", mutate: func(c *Config) { c.Shadow.SamplePercent = 0 }},
		{name: "sample percent 0.5", mutate: func(c *Config) { c.Shadow.SamplePercent = 0.5 }},
		{name: "sample percent 100", mutate: func(c *Config) { c.Shadow.SamplePercent = 100 }},
		{name: "sample percent 100.1", mutate: func(c *Config) { c.Shadow.SamplePercent = 100.1 }, wantErrs: []string{"sample percent"}},
		{name: "sample percent NaN", mutate: func(c *Config) { c.Shadow.SamplePercent = math.NaN() }, wantErrs: []string{"sample percent"}},
		{name: "zero shadow timeout", mutate: func(c *Config) { c.Shadow.Timeout = 0 }, wantErrs: []string{"shadow timeout"}},
		{name: "zero max body bytes", mutate: func(c *Config) { c.Shadow.MaxBodyBytes = 0 }},
		{name: "negative max body bytes", mutate: func(c *Config) { c.Shadow.MaxBodyBytes = -1 }, wantErrs: []string{"max body bytes"}},
		{name: "negative max queued bytes", mutate: func(c *Config) { c.Shadow.MaxQueuedBytes = -1 }, wantErrs: []string{"max queued bytes must not be negative"}},
		{name: "zero max queued bytes while bodies are mirrored", mutate: func(c *Config) { c.Shadow.MaxQueuedBytes = 0 }, wantErrs: []string{"must be at least max body bytes + compare max body bytes"}},
		{name: "zero max queued bytes when no bodies are kept", mutate: func(c *Config) {
			c.Shadow.MaxBodyBytes = 0
			c.Shadow.Compare.MaxBodyBytes = 0
			c.Shadow.MaxQueuedBytes = 0
		}},
		{name: "zero max queued bytes when only response bodies are kept", mutate: func(c *Config) {
			c.Shadow.MaxBodyBytes = 0
			c.Shadow.Compare.MaxBodyBytes = 1
			c.Shadow.MaxQueuedBytes = 0
		}, wantErrs: []string{"must be at least max body bytes + compare max body bytes (1)"}},
		{name: "max queued bytes fits request and response bodies exactly", mutate: func(c *Config) {
			c.Shadow.Compare.MaxBodyBytes = 1 << 20
			c.Shadow.MaxQueuedBytes = 2 << 20
		}},
		{name: "max queued bytes one short of request and response bodies", mutate: func(c *Config) {
			c.Shadow.Compare.MaxBodyBytes = 1 << 20
			c.Shadow.MaxQueuedBytes = 2<<20 - 1
		}, wantErrs: []string{"must be at least"}},
		{name: "valid ignore fields", mutate: func(c *Config) { c.Shadow.Compare.IgnoreFields = []string{"version", "items[*].id", "user.*.at"} }},
		{name: "invalid ignore field", mutate: func(c *Config) { c.Shadow.Compare.IgnoreFields = []string{"items[x]"} }, wantErrs: []string{"ignore fields", "items[x]"}},
		{name: "negative compare max body bytes", mutate: func(c *Config) { c.Shadow.Compare.MaxBodyBytes = -1 }, wantErrs: []string{"compare max body bytes must not be negative"}},
		{name: "max queued bytes below max body bytes", mutate: func(c *Config) { c.Shadow.MaxQueuedBytes = c.Shadow.MaxBodyBytes - 1 }, wantErrs: []string{"must be at least max body bytes"}},
		{name: "max queued bytes equal to max body bytes", mutate: func(c *Config) { c.Shadow.MaxQueuedBytes = c.Shadow.MaxBodyBytes }},
		{name: "zero max queue wait", mutate: func(c *Config) { c.Shadow.MaxQueueWait = 0 }, wantErrs: []string{"max queue wait"}},
		{name: "zero workers", mutate: func(c *Config) { c.Shadow.Workers = 0 }, wantErrs: []string{"shadow workers"}},
		{name: "zero queue size", mutate: func(c *Config) { c.Shadow.QueueSize = 0 }, wantErrs: []string{"shadow queue size"}},

		{name: "custom shadow methods", mutate: func(c *Config) { c.Shadow.Methods = []string{"GET", "POST"} }},
		{name: "empty shadow method", mutate: func(c *Config) { c.Shadow.Methods = []string{""} }, wantErrs: []string{"empty method"}},
		{name: "lower case shadow method", mutate: func(c *Config) { c.Shadow.Methods = []string{"get"} }, wantErrs: []string{"must be upper case"}},
		{name: "shadow method with space", mutate: func(c *Config) { c.Shadow.Methods = []string{"GET POST"} }, wantErrs: []string{"whitespace"}},

		{name: "negative dial timeout", mutate: func(c *Config) { c.Timeouts.Dial = -1 }, wantErrs: []string{"dial timeout"}},
		{name: "zero TLS handshake timeout", mutate: func(c *Config) { c.Timeouts.TLSHandshake = 0 }, wantErrs: []string{"TLS handshake timeout must"}},
		{name: "negative response header timeout", mutate: func(c *Config) { c.Timeouts.ResponseHeader = -1 }, wantErrs: []string{"response header timeout must"}},
		{name: "zero write timeout", mutate: func(c *Config) { c.Timeouts.Write = 0 }, wantErrs: []string{"write timeout must be greater than 0"}},
		{name: "shutdown timeout set", mutate: func(c *Config) { c.Timeouts.Shutdown = 10 * time.Second }},
		{name: "negative shutdown timeout", mutate: func(c *Config) { c.Timeouts.Shutdown = -1 }, wantErrs: []string{"shutdown timeout must not be negative"}},
		{name: "drain delay", mutate: func(c *Config) { c.Timeouts.DrainDelay = 5 * time.Second }},
		{name: "negative drain delay", mutate: func(c *Config) { c.Timeouts.DrainDelay = -1 }, wantErrs: []string{"drain delay must not be negative"}},
		{name: "drain delay as long as the default shutdown", mutate: func(c *Config) { c.Timeouts.DrainDelay = DefaultShutdownTimeout }, wantErrs: []string{"must be shorter than the shutdown timeout"}},
		{name: "drain delay over the shutdown timeout", mutate: func(c *Config) { c.Timeouts.Shutdown, c.Timeouts.DrainDelay = 5*time.Second, 6*time.Second }, wantErrs: []string{"must be shorter than the shutdown timeout"}},

		// Budget boundary: dial + TLS + response header is 6s in validConfig.
		{name: "write timeout equal to budget", mutate: func(c *Config) { c.Timeouts.Write = 6 * time.Second }, wantErrs: []string{"must be greater than the sum"}},
		{name: "write timeout just above budget", mutate: func(c *Config) { c.Timeouts.Write = 6*time.Second + 1 }},

		{name: "multiple errors are all reported", mutate: func(c *Config) {
			c.Listen = ""
			c.Primary.URL = nil
		}, wantErrs: []string{"listen address", "primary URL"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig(t)
			tc.mutate(cfg)

			err := cfg.Validate()

			if len(tc.wantErrs) == 0 {
				if err != nil {
					t.Errorf("Validate() returned unexpected error: %v", err)
				}
				return
			}

			if err == nil {
				t.Fatalf("Validate() = nil, want error containing %q", tc.wantErrs)
			}
			for _, want := range tc.wantErrs {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Validate() error = %v, want substring %q", err, want)
				}
			}
		})
	}
}

// writeConfig writes content to a config file in a per-test temp directory and returns its path.
func writeConfig(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config file: %v", err)
	}
	return path
}

const validYAML = `
listen: ":8080"
primary: "http://localhost:9001"
canary:
  url: "http://localhost:9002"
  weight: 50
shadow:
  url: "http://localhost:9003"
  sample_percent: 50
  timeout: 1s
  max_body_bytes: 1048576
  workers: 4
  queue_size: 100
  max_queued_bytes: 8388608
  max_queue_wait: 500ms
  methods: ["GET", "PUT"]
  compare:
    max_body_bytes: 65536
    ignore_fields: ["version", "meta.*"]
timeouts:
  dial: 2s
  tls_handshake: 2s
  response_header: 2s
  write: 10s
`

func TestLoadConfig(t *testing.T) {
	cfg, err := Load(writeConfig(t, validYAML))
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	if cfg.Listen != ":8080" {
		t.Errorf("Listen = %q, want %q", cfg.Listen, ":8080")
	}
	if got := cfg.Primary.URL.String(); got != "http://localhost:9001" {
		t.Errorf("Primary = %q, want %q", got, "http://localhost:9001")
	}
	if cfg.Canary == nil {
		t.Fatal("Canary = nil, want a canary config")
	}
	if got := cfg.Canary.URL.URL.String(); got != "http://localhost:9002" {
		t.Errorf("Canary.URL = %q, want %q", got, "http://localhost:9002")
	}
	if cfg.Canary.Weight != 50 {
		t.Errorf("Canary.Weight = %d, want 50", cfg.Canary.Weight)
	}

	wantShadow := ShadowConfig{
		SamplePercent:  50,
		Timeout:        time.Second,
		MaxBodyBytes:   1 << 20,
		Workers:        4,
		QueueSize:      100,
		MaxQueuedBytes: 8 << 20,
		MaxQueueWait:   500 * time.Millisecond,
		Methods:        []string{"GET", "PUT"},
		Compare:        CompareConfig{MaxBodyBytes: 64 << 10, IgnoreFields: []string{"version", "meta.*"}},
	}
	if cfg.Shadow == nil {
		t.Fatal("Shadow = nil, want a shadow config")
	}
	if got := cfg.Shadow.URL.URL.String(); got != "http://localhost:9003" {
		t.Errorf("Shadow.URL = %q, want %q", got, "http://localhost:9003")
	}
	gotShadow := *cfg.Shadow
	gotShadow.URL = URL{}
	if !reflect.DeepEqual(gotShadow, wantShadow) {
		t.Errorf("Shadow = %+v, want %+v", gotShadow, wantShadow)
	}

	wantTimeouts := Timeouts{
		Dial:           2 * time.Second,
		TLSHandshake:   2 * time.Second,
		ResponseHeader: 2 * time.Second,
		Write:          10 * time.Second,
	}
	if cfg.Timeouts != wantTimeouts {
		t.Errorf("Timeouts = %+v, want %+v", cfg.Timeouts, wantTimeouts)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{name: "empty file", yaml: "", wantErr: "is empty"},
		{name: "unknown key", yaml: validYAML + "bogus: 1\n", wantErr: "field bogus not found"},
		{name: "primary without scheme", yaml: strings.Replace(validYAML, "http://localhost:9001", "localhost:9001", 1), wantErr: "must have a scheme and host"},
		{name: "primary with ftp scheme", yaml: strings.Replace(validYAML, "http://localhost:9001", "ftp://localhost:9001", 1), wantErr: "must use http or https"},
		{name: "duration as bare number", yaml: strings.Replace(validYAML, "dial: 2s", "dial: 5", 1), wantErr: "time.Duration"},
		{name: "shadow with unknown key", yaml: strings.Replace(validYAML, "  queue_size: 100", "  queue_size: 100\n  rate: 1", 1), wantErr: "field rate not found"},
		{name: "shadow fails validation", yaml: strings.Replace(validYAML, "sample_percent: 50", "sample_percent: 150", 1), wantErr: "sample percent"},
		{name: "parses but fails validation", yaml: strings.Replace(validYAML, "weight: 50", "weight: 150", 1), wantErr: "canary weight"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tc.yaml))
			if err == nil {
				t.Fatalf("Load() = nil error, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Load() error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		_, err := Load(filepath.Join(t.TempDir(), "does-not-exist.yaml"))
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Load() error = %v, want fs.ErrNotExist", err)
		}
	})
}

func TestShadowAllowedMethods(t *testing.T) {
	if got := (&ShadowConfig{}).AllowedMethods(); !reflect.DeepEqual(got, DefaultShadowMethods) {
		t.Errorf("AllowedMethods() with none configured = %v, want %v", got, DefaultShadowMethods)
	}

	want := []string{"GET", "POST"}
	if got := (&ShadowConfig{Methods: want}).AllowedMethods(); !reflect.DeepEqual(got, want) {
		t.Errorf("AllowedMethods() = %v, want %v", got, want)
	}
}

func TestWarnings(t *testing.T) {
	c := validConfig(t) // write 10s, shutdown left at the 25s default
	if w := c.Warnings(); len(w) != 0 {
		t.Errorf("Warnings() = %v, want none", w)
	}
	c.MetricsListen = ":9090"
	c.Timeouts.DrainDelay = 20 * time.Second // leaves 5s
	if w := c.Warnings(); len(w) != 1 || !strings.Contains(w[0], "less than the write timeout") {
		t.Errorf("Warnings() = %v, want one about the write timeout", w)
	}

	c.Timeouts.DrainDelay = 5 * time.Second
	c.MetricsListen = ""
	if w := c.Warnings(); len(w) != 1 || !strings.Contains(w[0], "no /readyz to report draining") {
		t.Errorf("Warnings() = %v, want one about the missing /readyz", w)
	}
}

func TestShutdownTimeoutDefault(t *testing.T) {
	if got := (Timeouts{}).ShutdownTimeout(); got != DefaultShutdownTimeout {
		t.Errorf("ShutdownTimeout() with nothing set = %v, want %v", got, DefaultShutdownTimeout)
	}
	if got := (Timeouts{Shutdown: 5 * time.Second}).ShutdownTimeout(); got != 5*time.Second {
		t.Errorf("ShutdownTimeout() = %v, want 5s", got)
	}
}
