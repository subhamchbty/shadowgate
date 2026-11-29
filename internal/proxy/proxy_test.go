package proxy

import (
	"net/url"
	"testing"

	"github.com/subhamchbty/shadowgate/internal/config"
)

func mustParseURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatalf("failed to parse URL %q: %v", s, err)
	}
	return u
}

func TestResolveWeightedUpstream(t *testing.T) {
	primaryURL := mustParseURL(t, "http://localhost:9001")
	canaryURL := mustParseURL(t, "http://localhost:9002")

	cases := []struct {
		name   string
		canary *config.CanaryConfig
		roll   int
		want   *url.URL
	}{
		{
			name:   "no canary, should return primary",
			canary: nil,
			roll:   0,
			want:   primaryURL,
		},
		{
			name:   "canary, but weight is 0, should return primary",
			canary: &config.CanaryConfig{URL: config.URL{URL: canaryURL}, Weight: 0},
			roll:   0,
			want:   primaryURL,
		},
		{
			name:   "canary, weight is 100, should return canary",
			canary: &config.CanaryConfig{URL: config.URL{URL: canaryURL}, Weight: 100},
			roll:   99,
			want:   canaryURL,
		},
		{
			name:   "canary, weight is 20, roll is 19, should return canary",
			canary: &config.CanaryConfig{URL: config.URL{URL: canaryURL}, Weight: 20},
			roll:   19,
			want:   canaryURL,
		},
		{
			name:   "canary, weight is 20, roll is 20, should return primary",
			canary: &config.CanaryConfig{URL: config.URL{URL: canaryURL}, Weight: 20},
			roll:   20,
			want:   primaryURL,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{
				Primary: config.URL{URL: primaryURL},
				Canary:  tc.canary,
			}

			r := &router{
				cfg: cfg,
				intN: func(n int) int {
					if n != 100 {
						t.Errorf("intN called with %d, want 100", n)
					}
					return tc.roll
				},
			}

			got := r.resolveWeightedUpstream()
			if got != tc.want {
				t.Errorf("resolveWeightedUpstream() = %v, want %v", got, tc.want)
			}
		})
	}
}
