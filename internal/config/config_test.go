package config

import (
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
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

	return &Config{
		Listen:  ":8080",
		Primary: URL{URL: primaryURL},
		Canary:  &CanaryConfig{URL: URL{URL: canaryURL}, Weight: 50},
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
		{name: "no primary URL", mutate: func(c *Config) { c.Primary.URL = nil }, wantErrs: []string{"primary URL"}},
		{name: "no canary URL", mutate: func(c *Config) { c.Canary.URL.URL = nil }, wantErrs: []string{"canary URL"}},

		// Weight boundaries: the last valid and first invalid value on each side.
		{name: "weight -1", mutate: func(c *Config) { c.Canary.Weight = -1 }, wantErrs: []string{"canary weight"}},
		{name: "weight 0", mutate: func(c *Config) { c.Canary.Weight = 0 }},
		{name: "weight 100", mutate: func(c *Config) { c.Canary.Weight = 100 }},
		{name: "weight 101", mutate: func(c *Config) { c.Canary.Weight = 101 }, wantErrs: []string{"canary weight"}},

		{name: "negative dial timeout", mutate: func(c *Config) { c.Timeouts.Dial = -1 }, wantErrs: []string{"dial timeout"}},
		{name: "zero TLS handshake timeout", mutate: func(c *Config) { c.Timeouts.TLSHandshake = 0 }, wantErrs: []string{"TLS handshake timeout must"}},
		{name: "negative response header timeout", mutate: func(c *Config) { c.Timeouts.ResponseHeader = -1 }, wantErrs: []string{"response header timeout must"}},
		{name: "zero write timeout", mutate: func(c *Config) { c.Timeouts.Write = 0 }, wantErrs: []string{"write timeout must be greater than 0"}},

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
