package shadow

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestMethodSet(t *testing.T) {
	s := newMethodSet([]string{"GET", "HEAD"})

	for _, m := range []string{"GET", "HEAD"} {
		if !s.allows(m) {
			t.Errorf("allows(%q) = false, want true", m)
		}
	}
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH", "get"} {
		if s.allows(m) {
			t.Errorf("allows(%q) = true, want false", m)
		}
	}
}

func TestNewRequest(t *testing.T) {
	target, err := url.Parse("http://shadow.internal:9003/base")
	if err != nil {
		t.Fatal(err)
	}

	in := httptest.NewRequest(http.MethodPut, "http://gateway.example/items/1?x=1", nil)
	in.RemoteAddr = "192.0.2.1:1234"
	in.Header.Set("Authorization", "Bearer token")
	in.Header.Set("Connection", "X-Custom-Hop")
	in.Header.Set("X-Custom-Hop", "1")
	in.Header.Set("Keep-Alive", "timeout=5")
	in.Header.Set("X-Forwarded-For", "203.0.113.9") // spoofed by the client

	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "v")

	out := newRequest(ctx, in, []byte("body"), target)

	if got := out.URL.String(); got != "http://shadow.internal:9003/base/items/1?x=1" {
		t.Errorf("URL = %q, want %q", got, "http://shadow.internal:9003/base/items/1?x=1")
	}
	// An empty Host makes the client send the target's host, not the gateway's.
	if out.Host != "" {
		t.Errorf("Host = %q, want empty so the target host is used", out.Host)
	}
	if out.Method != http.MethodPut {
		t.Errorf("Method = %q, want %q", out.Method, http.MethodPut)
	}
	if out.RequestURI != "" {
		t.Errorf("RequestURI = %q, want empty for a client request", out.RequestURI)
	}
	if out.Context().Value(ctxKey{}) != "v" {
		t.Error("shadow request does not carry the given context")
	}

	if got := out.Header.Get(Header); got != "true" {
		t.Errorf("%s = %q, want %q", Header, got, "true")
	}
	if got := out.Header.Get("Authorization"); got != "Bearer token" {
		t.Errorf("Authorization = %q, want it forwarded", got)
	}
	for _, h := range []string{"Connection", "X-Custom-Hop", "Keep-Alive"} {
		if got := out.Header.Get(h); got != "" {
			t.Errorf("hop-by-hop header %s = %q, want it removed", h, got)
		}
	}
	// A client-supplied value is not trusted, the same as for the primary: only the real client IP is sent.
	if got := out.Header.Get("X-Forwarded-For"); got != "192.0.2.1" {
		t.Errorf("X-Forwarded-For = %q, want %q", got, "192.0.2.1")
	}

	if out.ContentLength != 4 {
		t.Errorf("ContentLength = %d, want 4", out.ContentLength)
	}
	b, _ := io.ReadAll(out.Body)
	if string(b) != "body" {
		t.Errorf("body = %q, want %q", b, "body")
	}
	again, _ := out.GetBody()
	b, _ = io.ReadAll(again)
	if string(b) != "body" {
		t.Errorf("GetBody() body = %q, want %q", b, "body")
	}

	// The incoming request is untouched.
	if in.Header.Get(Header) != "" || in.Header.Get("Keep-Alive") == "" || in.URL.Host != "gateway.example" {
		t.Error("newRequest modified the incoming request")
	}
}

func TestNewRequestWithoutBody(t *testing.T) {
	target, _ := url.Parse("http://shadow.internal")
	in := httptest.NewRequest(http.MethodGet, "/", nil)

	out := newRequest(context.Background(), in, nil, target)

	if out.Body != http.NoBody || out.ContentLength != 0 {
		t.Errorf("Body = %v, ContentLength = %d, want http.NoBody and 0", out.Body, out.ContentLength)
	}
}

func TestIsUpgrade(t *testing.T) {
	cases := []struct {
		name       string
		connection []string
		upgrade    string
		want       bool
	}{
		{name: "websocket handshake", connection: []string{"Upgrade"}, upgrade: "websocket", want: true},
		{name: "token among others, any case", connection: []string{"keep-alive, upgrade"}, upgrade: "websocket", want: true},
		{name: "token in a second Connection header", connection: []string{"keep-alive", "Upgrade"}, upgrade: "h2c", want: true},
		{name: "Upgrade without the Connection token", connection: []string{"keep-alive"}, upgrade: "websocket"},
		{name: "Upgrade and no Connection", upgrade: "websocket"},
		{name: "Connection token without Upgrade", connection: []string{"Upgrade"}},
		{name: "token as part of a longer word", connection: []string{"upgrade-insecure"}, upgrade: "websocket"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for _, c := range tc.connection {
				h.Add("Connection", c)
			}
			if tc.upgrade != "" {
				h.Set("Upgrade", tc.upgrade)
			}
			if got := isUpgrade(h); got != tc.want {
				t.Errorf("isUpgrade(%v) = %v, want %v", h, got, tc.want)
			}
		})
	}
}
