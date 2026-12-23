package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
	"github.com/subhamchbty/shadowgate/internal/shadow"
)

func mustParseURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatalf("failed to parse URL %q: %v", s, err)
	}
	return u
}

func newFakeUpstreamServer(t *testing.T, name string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/test" {
			t.Errorf("%s upstream received unexpected path: got %v want %v", name, r.URL.Path, "/test")
		}
		if r.Header.Get("X-Forwarded-For") != "192.0.2.1" {
			t.Errorf("%s upstream X-Forwarded-For: got %q want %q", name, r.Header.Get("X-Forwarded-For"), "192.0.2.1")
		}

		w.Write([]byte(name))
	}))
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

			r := newRouter(cfg, func(n int) int {
				if n != 100 {
					t.Errorf("intN called with %d, want 100", n)
				}
				return tc.roll
			}, nil)

			got := r.pick()
			if got.url != tc.want {
				t.Errorf("pick() = %v, want %v", got.url, tc.want)
			}
			wantName := primaryName
			if tc.want == canaryURL {
				wantName = canaryName
			}
			if got.name != wantName {
				t.Errorf("pick() name = %q, want %q", got.name, wantName)
			}
		})
	}
}

func TestProxyRoutesToSelectedUpstream(t *testing.T) {
	primaryUpstream := newFakeUpstreamServer(t, "primary")
	canaryUpstream := newFakeUpstreamServer(t, "canary")

	defer primaryUpstream.Close()
	defer canaryUpstream.Close()

	primaryURL := mustParseURL(t, primaryUpstream.URL)
	canaryURL := mustParseURL(t, canaryUpstream.URL)

	cfg := &config.Config{
		Primary: config.URL{URL: primaryURL},
		Canary:  &config.CanaryConfig{URL: config.URL{URL: canaryURL}, Weight: 50},
		Timeouts: config.Timeouts{
			Dial:           2 * time.Second,
			TLSHandshake:   2 * time.Second,
			ResponseHeader: 2 * time.Second,
			Write:          10 * time.Second,
		},
	}

	cases := []struct {
		name string
		roll int
		want string
	}{
		{
			name: "roll < weight, should route to canary",
			roll: 25,
			want: "canary",
		},
		{
			name: "roll >= weight, should route to primary",
			roll: 75,
			want: "primary",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := newGateway(cfg, func(n int) int {
				if n != 100 {
					t.Errorf("intN called with %d, want 100", n)
				}
				return tc.roll
			}, nil, nil)

			req := httptest.NewRequest("GET", "/test", nil)
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("handler returned wrong status code: got %v want %v", rec.Code, http.StatusOK)
			}

			if rec.Body.String() != tc.want {
				t.Errorf("handler returned unexpected body: got %v want %v", rec.Body.String(), tc.want)
			}
		})
	}
}

func TestGatewayMirrorsToShadow(t *testing.T) {
	primary := newFakeUpstreamServer(t, "primary")
	defer primary.Close()

	shadowGot := make(chan string, 1)
	shadowUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		shadowGot <- r.URL.Path + " " + r.Header.Get(shadow.Header)
		w.Write([]byte("shadow"))
	}))
	defer shadowUpstream.Close()

	cfg := &config.Config{
		Primary: config.URL{URL: mustParseURL(t, primary.URL)},
		Shadow: &config.ShadowConfig{
			URL:            config.URL{URL: mustParseURL(t, shadowUpstream.URL)},
			SamplePercent:  100,
			Timeout:        time.Second,
			MaxBodyBytes:   1024,
			Workers:        1,
			QueueSize:      10,
			MaxQueuedBytes: 1 << 20,
			MaxQueueWait:   time.Second,
		},
		Timeouts: config.Timeouts{
			Dial:           2 * time.Second,
			TLSHandshake:   2 * time.Second,
			ResponseHeader: 2 * time.Second,
			Write:          10 * time.Second,
		},
	}
	g := newGateway(cfg, func(int) int { return 0 }, nil, nil)
	defer g.Close()

	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test", nil))

	if rec.Body.String() != "primary" {
		t.Errorf("client got %q, want the primary's response", rec.Body.String())
	}
	select {
	case got := <-shadowGot:
		if got != "/test true" {
			t.Errorf("shadow received %q, want %q", got, "/test true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shadow received nothing")
	}
}

func TestRouterSetReplacesRoutes(t *testing.T) {
	primaryURL := mustParseURL(t, "http://localhost:9001")
	canaryURL := mustParseURL(t, "http://localhost:9002")
	otherURL := mustParseURL(t, "http://localhost:9004")

	r := newRouter(&config.Config{Primary: config.URL{URL: primaryURL}}, func(int) int { return 0 }, nil)
	if got := r.pick(); got.name != primaryName {
		t.Fatalf("before set: pick() = %q, want %q", got.name, primaryName)
	}

	r.set(&config.Config{
		Primary: config.URL{URL: otherURL},
		Canary:  &config.CanaryConfig{URL: config.URL{URL: canaryURL}, Weight: 100},
	})
	if got := r.pick(); got.name != canaryName || got.url != canaryURL {
		t.Errorf("after adding a canary: pick() = %q %v, want %q %v", got.name, got.url, canaryName, canaryURL)
	}

	r.set(&config.Config{Primary: config.URL{URL: otherURL}})
	if got := r.pick(); got.name != primaryName || got.url != otherURL {
		t.Errorf("after removing the canary: pick() = %q %v, want %q %v", got.name, got.url, primaryName, otherURL)
	}
}

func TestGatewayReloadSwitchesUpstream(t *testing.T) {
	primary := newFakeUpstreamServer(t, "primary")
	defer primary.Close()
	canary := newFakeUpstreamServer(t, "canary")
	defer canary.Close()

	cfg := &config.Config{
		Primary:  config.URL{URL: mustParseURL(t, primary.URL)},
		Timeouts: config.Timeouts{Dial: time.Second, TLSHandshake: time.Second, ResponseHeader: time.Second, Write: 5 * time.Second},
	}
	g := newGateway(cfg, func(int) int { return 0 }, nil, nil)
	defer g.Close()

	serve := func() string {
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest("GET", "/test", nil))
		return rec.Body.String()
	}
	if got := serve(); got != "primary" {
		t.Fatalf("before reload: got %q, want primary", got)
	}

	next := *cfg
	next.Canary = &config.CanaryConfig{URL: config.URL{URL: mustParseURL(t, canary.URL)}, Weight: 100}
	g.Reload(&next)
	if got := serve(); got != "canary" {
		t.Errorf("after reload: got %q, want canary", got)
	}
}

func TestGatewayReloadReportsRestartOnlyChanges(t *testing.T) {
	primary := newFakeUpstreamServer(t, "primary")
	defer primary.Close()

	cfg := &config.Config{
		Listen:   ":8080",
		Primary:  config.URL{URL: mustParseURL(t, primary.URL)},
		Timeouts: config.Timeouts{Dial: time.Second, TLSHandshake: time.Second, ResponseHeader: time.Second, Write: 5 * time.Second},
	}
	g := newGateway(cfg, func(int) int { return 0 }, nil, nil)
	defer g.Close()

	next := *cfg
	next.Listen = ":8081"
	next.Timeouts.Dial = 2 * time.Second
	if got := g.Reload(&next); !slices.Equal(got, []string{"listen", "timeouts"}) {
		t.Errorf("Reload() = %v, want [listen timeouts]", got)
	}
	// Compared with the config the gateway started with, so the warning repeats until the gateway is restarted.
	if got := g.Reload(&next); !slices.Equal(got, []string{"listen", "timeouts"}) {
		t.Errorf("second Reload() = %v, want [listen timeouts]", got)
	}
}
