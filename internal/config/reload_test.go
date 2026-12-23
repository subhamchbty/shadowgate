package config

import (
	"net/url"
	"slices"
	"testing"
	"time"
)

func TestRestartRequired(t *testing.T) {
	cases := []struct {
		name   string
		change func(c *Config)
		want   []string
	}{
		{name: "nothing changed", change: func(c *Config) {}},
		{
			name: "per-request settings reload",
			change: func(c *Config) {
				c.Primary.URL = mustParse(t, "http://localhost:9101")
				c.Canary.Weight = 75
				c.Canary.URL.URL = mustParse(t, "http://localhost:9102")
				c.Shadow.URL.URL = mustParse(t, "http://localhost:9103")
				c.Shadow.SamplePercent = 5
				c.Shadow.Methods = []string{"GET"}
			},
		},
		{name: "canary removed reloads", change: func(c *Config) { c.Canary = nil }},
		{name: "listen", change: func(c *Config) { c.Listen = ":8081" }, want: []string{"listen"}},
		{name: "metrics listen", change: func(c *Config) { c.MetricsListen = ":9091" }, want: []string{"metrics_listen"}},
		{name: "timeouts", change: func(c *Config) { c.Timeouts.Dial = time.Second }, want: []string{"timeouts"}},
		{name: "shadow removed", change: func(c *Config) { c.Shadow = nil }, want: []string{"shadow"}},
		{
			name: "shadow pool and compare settings",
			change: func(c *Config) {
				c.Shadow.Workers++
				c.Shadow.QueueSize++
				c.Shadow.Compare.IgnoreFields = []string{"other"}
			},
			want: []string{"shadow.workers", "shadow.queue_size", "shadow.compare"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			running := validConfig(t)
			next := validConfig(t)
			tc.change(next)
			if got := RestartRequired(running, next); !slices.Equal(got, tc.want) {
				t.Errorf("RestartRequired() = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("shadow added", func(t *testing.T) {
		running := validConfig(t)
		running.Shadow = nil
		if got := RestartRequired(running, validConfig(t)); !slices.Equal(got, []string{"shadow"}) {
			t.Errorf("RestartRequired() = %v, want [shadow]", got)
		}
	})
}

func mustParse(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
