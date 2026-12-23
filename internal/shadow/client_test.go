package shadow

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
)

func TestNewClient(t *testing.T) {
	cfg := &config.ShadowConfig{Workers: 3}
	timeouts := config.Timeouts{Dial: time.Second, TLSHandshake: 2 * time.Second}

	c := newClient(cfg, timeouts)

	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport = %T, want *http.Transport", c.Transport)
	}
	if tr == http.DefaultTransport {
		t.Error("shadow client uses http.DefaultTransport, want a transport of its own")
	}
	if tr.MaxConnsPerHost != 3 || tr.MaxIdleConnsPerHost != 3 || tr.MaxIdleConns != 3 {
		t.Errorf("connection limits = %d/%d/%d, want all equal to the worker count 3",
			tr.MaxConnsPerHost, tr.MaxIdleConnsPerHost, tr.MaxIdleConns)
	}
	if tr.TLSHandshakeTimeout != 2*time.Second {
		t.Errorf("TLSHandshakeTimeout = %v, want %v", tr.TLSHandshakeTimeout, 2*time.Second)
	}
	if tr.Proxy != nil {
		t.Error("Proxy is set, want shadow requests sent directly")
	}
}

func TestNewClientDoesNotFollowRedirects(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()

	c := newClient(&config.ShadowConfig{Workers: 1}, config.Timeouts{Dial: time.Second, TLSHandshake: time.Second})
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusFound {
		t.Errorf("status = %d, want the redirect itself (%d)", resp.StatusCode, http.StatusFound)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("server hit %d times, want 1", got)
	}
}
