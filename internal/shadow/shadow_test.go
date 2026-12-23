package shadow

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
)

type received struct {
	method, path, body, header string
}

// newShadowServer returns a shadow upstream that reports every request it receives on the returned channel.
func newShadowServer(t *testing.T) (*httptest.Server, <-chan received) {
	t.Helper()
	got := make(chan received, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- received{r.Method, r.URL.Path, string(b), r.Header.Get(Header)}
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func shadowConfig(t *testing.T, rawURL string) *config.ShadowConfig {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return &config.ShadowConfig{
		URL:          config.URL{URL: u},
		SampleRate:   1,
		Timeout:      time.Second,
		MaxBodyBytes: 16,
		Workers:      1,
		QueueSize:    10,
	}
}

func TestMirror(t *testing.T) {
	srv, got := newShadowServer(t)
	cfg := shadowConfig(t, srv.URL)
	cfg.Methods = []string{"POST"}
	s := New(cfg, srv.Client())

	req := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader("payload"))
	s.Mirror(req)
	s.Close()

	select {
	case r := <-got:
		want := received{"POST", "/orders", "payload", "true"}
		if r != want {
			t.Errorf("shadow received %+v, want %+v", r, want)
		}
	default:
		t.Fatal("shadow received nothing")
	}

	// The primary still gets the body.
	if b, _ := io.ReadAll(req.Body); string(b) != "payload" {
		t.Errorf("primary body = %q, want %q", b, "payload")
	}
}

func TestMirrorSkips(t *testing.T) {
	cases := []struct {
		name   string
		method string
		body   string
		rate   float64
		roll   float64
	}{
		{name: "method not allowed", method: http.MethodPost, rate: 1, roll: 0},
		{name: "sample rate 0", method: http.MethodGet, rate: 0, roll: 0},
		{name: "roll not under sample rate", method: http.MethodGet, rate: 0.3, roll: 0.3},
		{name: "body over the cap", method: http.MethodGet, body: strings.Repeat("x", 17), rate: 1, roll: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, got := newShadowServer(t)
			cfg := shadowConfig(t, srv.URL)
			cfg.SampleRate = tc.rate
			s := newShadower(cfg, srv.Client(), func() float64 { return tc.roll })

			req := httptest.NewRequest(tc.method, "/", strings.NewReader(tc.body))
			req.ContentLength = -1
			s.Mirror(req)
			s.Close()

			select {
			case r := <-got:
				t.Errorf("shadow received %+v, want nothing", r)
			default:
			}
			if b, _ := io.ReadAll(req.Body); string(b) != tc.body {
				t.Errorf("primary body = %q, want %q", b, tc.body)
			}
		})
	}
}

func TestMirrorSampleRate(t *testing.T) {
	srv, got := newShadowServer(t)
	cfg := shadowConfig(t, srv.URL)
	cfg.SampleRate = 0.3
	s := newShadower(cfg, srv.Client(), func() float64 { return 0.29 })

	s.Mirror(httptest.NewRequest(http.MethodGet, "/", nil))
	s.Close()

	if len(got) != 1 {
		t.Errorf("shadow received %d requests, want 1 for a roll under the sample rate", len(got))
	}
}

func TestSendCountsFailures(t *testing.T) {
	srv, _ := newShadowServer(t)
	cfg := shadowConfig(t, srv.URL)
	s := New(cfg, srv.Client())
	srv.Close() // nothing is listening any more

	s.Mirror(httptest.NewRequest(http.MethodGet, "/", nil))
	s.Close()

	if got := s.Failed(); got != 1 {
		t.Errorf("Failed() = %d, want 1", got)
	}
}
