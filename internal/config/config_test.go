package config

import (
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
		name    string
		mutate  func(c *Config)
		wantErr string // substring of expected error; "" means valid
	}{
		{name: "valid config", mutate: func(c *Config) {}, wantErr: ""},
		{name: "weight over 100", mutate: func(c *Config) { c.Canary.Weight = 101 }, wantErr: "canary weight"},
		{name: "no canary", mutate: func(c *Config) { c.Canary = nil }, wantErr: ""},
		{name: "empty listen", mutate: func(c *Config) { c.Listen = "" }, wantErr: "listen address"},
		{name: "no primary URL", mutate: func(c *Config) { c.Primary.URL = nil }, wantErr: "primary URL"},
		{name: "no canary URL", mutate: func(c *Config) { c.Canary.URL.URL = nil }, wantErr: "canary URL"},
		{name: "negative weight", mutate: func(c *Config) { c.Canary.Weight = -1 }, wantErr: "canary weight"},
		{name: "negative dial timeout", mutate: func(c *Config) { c.Timeouts.Dial = -1 }, wantErr: "dial timeout"},
		{name: "zero TLS handshake timeout", mutate: func(c *Config) { c.Timeouts.TLSHandshake = 0 }, wantErr: "TLS handshake"},
		{name: "negative response header timeout", mutate: func(c *Config) { c.Timeouts.ResponseHeader = -1 }, wantErr: "response header"},
		{name: "zero write timeout", mutate: func(c *Config) { c.Timeouts.Write = 0 }, wantErr: "write timeout"},
		{name: "write timeout less than dial + TLS + response header", mutate: func(c *Config) { c.Timeouts.Write = 6 * time.Second }, wantErr: "must be greater than sum"},
		{name: "errors.Join reports multiple errors", mutate: func(c *Config) {
			c.Listen = ""
			c.Primary.URL = nil
		}, wantErr: "listen address must not be empty; primary URL must not be empty"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig(t)
			tc.mutate(cfg)

			err := cfg.Validate()
			if tc.wantErr == "" && err != nil {
				t.Errorf("Validate() returned unexpected error: %v", err)
			} else if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("Validate() error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestLoadConfig(t *testing.T) {
	// write a temporary config file for testing
	configYAML := `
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
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte(configYAML), 0o600); err != nil {
		t.Fatalf("write config file: %v", err)
	}

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	if cfg.Listen != ":8080" {
		t.Errorf("Listen = %q, want %q", cfg.Listen, ":8080")
	}

	if cfg.Canary != nil {
		if cfg.Canary.Weight < 0 || cfg.Canary.Weight > 100 {
			t.Errorf("Canary weight %d, want: 0 - 100", cfg.Canary.Weight)
		}
	}
}
