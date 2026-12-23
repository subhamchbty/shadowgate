package config

import (
	"math"
	"strings"
	"testing"
	"time"
)

func validBreaker() BreakerConfig {
	return BreakerConfig{
		Window:         10 * time.Second,
		MinRequests:    20,
		ErrorPercent:   50,
		P99Latency:     time.Second,
		OpenFor:        30 * time.Second,
		HalfOpenProbes: 5,
	}
}

func TestBreakerConfigValidate(t *testing.T) {
	cases := []struct {
		name    string
		change  func(b *BreakerConfig)
		wantErr string
	}{
		{name: "valid", change: func(b *BreakerConfig) {}},
		{name: "latency only", change: func(b *BreakerConfig) { b.ErrorPercent = 0 }},
		{name: "error rate only", change: func(b *BreakerConfig) { b.P99Latency = 0 }},
		{name: "window too short", change: func(b *BreakerConfig) { b.Window = time.Millisecond }, wantErr: "window must be at least 10ms"},
		{name: "min requests", change: func(b *BreakerConfig) { b.MinRequests = 0 }, wantErr: "min requests must be at least 1"},
		{name: "error percent over 100", change: func(b *BreakerConfig) { b.ErrorPercent = 101 }, wantErr: "error percent must be between 0 and 100"},
		{name: "error percent NaN", change: func(b *BreakerConfig) { b.ErrorPercent = math.NaN() }, wantErr: "error percent must be between 0 and 100"},
		{name: "negative latency", change: func(b *BreakerConfig) { b.P95Latency = -time.Second }, wantErr: "must not be negative"},
		{name: "no limit", change: func(b *BreakerConfig) { b.ErrorPercent, b.P99Latency = 0, 0 }, wantErr: "needs at least one of"},
		{name: "open for", change: func(b *BreakerConfig) { b.OpenFor = 0 }, wantErr: "open for must be greater than 0"},
		{name: "probes", change: func(b *BreakerConfig) { b.HalfOpenProbes = 0 }, wantErr: "half open probes must be at least 1"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := validBreaker()
			tc.change(&b)
			errs := b.validate("canary")
			if tc.wantErr == "" {
				if len(errs) > 0 {
					t.Fatalf("validate() = %v, want no errors", errs)
				}
				return
			}
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.wantErr) || !strings.HasPrefix(errs[0].Error(), "canary breaker") {
				t.Errorf("validate() = %v, want one error starting with %q and containing %q", errs, "canary breaker", tc.wantErr)
			}
		})
	}
}

func TestConfigValidatesBreakers(t *testing.T) {
	c := validConfig(t)
	bad := validBreaker()
	bad.HalfOpenProbes = 0
	c.Canary.Breaker = &bad
	c.Shadow.Breaker = &bad
	err := c.Validate()
	if err == nil {
		t.Fatal("Validate() accepted invalid breakers")
	}
	for _, want := range []string{"canary breaker half open probes", "shadow breaker half open probes"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Validate() = %v, want it to mention %q", err, want)
		}
	}

	good := validBreaker()
	c.Canary.Breaker = &good
	c.Shadow.Breaker = &good
	if err := c.Validate(); err != nil {
		t.Errorf("Validate() = %v, want valid breakers accepted", err)
	}
}
