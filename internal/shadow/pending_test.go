package shadow

import (
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newCaptureShadower returns a Shadower whose results arrive on the returned channel, with a shadow that answers
// with shadowBody.
func newCaptureShadower(t *testing.T, compareMax, maxQueued int64, shadowBody string) (*Shadower, <-chan Result) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, shadowBody)
	}))
	t.Cleanup(srv.Close)

	results := make(chan Result, 10)
	cfg := shadowConfig(t, srv.URL)
	cfg.Compare.MaxBodyBytes = compareMax
	cfg.MaxQueuedBytes = maxQueued
	s := newShadower(cfg, srv.Client(), rand.Float64, func(r Result) { results <- r })
	t.Cleanup(s.Close)
	return s, results
}

// primaryResponse stands in for what the reverse proxy hands to ModifyResponse.
func primaryResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// proxyThrough does what the gateway does around one proxied request, with the client reading the whole body.
func proxyThrough(t *testing.T, s *Shadower, primaryBody string) (clientGot string) {
	t.Helper()
	p := s.Prepare(httptest.NewRequest(http.MethodGet, "/items?id=7", nil), "")
	if p == nil {
		t.Fatal("Prepare() = nil, want the request mirrored")
	}
	p.MarkSent()
	resp := primaryResponse(primaryBody)
	p.CaptureResponse(resp)
	b, _ := io.ReadAll(resp.Body)
	p.Submit()
	return string(b)
}

func receive(t *testing.T, results <-chan Result) Result {
	t.Helper()
	select {
	case r := <-results:
		return r
	case <-time.After(2 * time.Second):
		t.Fatal("no result")
		return Result{}
	}
}

func TestCaptureBothResponses(t *testing.T) {
	s, results := newCaptureShadower(t, 100, 1<<20, `{"v":2}`)

	if got := proxyThrough(t, s, `{"v":1}`); got != `{"v":1}` {
		t.Errorf("client got %q, want the primary body unchanged", got)
	}
	r := receive(t, results)

	if r.Method != http.MethodGet || r.Target != "/items?id=7" {
		t.Errorf("request = %s %s, want GET /items?id=7", r.Method, r.Target)
	}
	if r.Primary.Status != http.StatusOK || string(r.Primary.Body) != `{"v":1}` || r.Primary.Truncated {
		t.Errorf("primary = %d %q truncated=%v, want 200 {\"v\":1} complete", r.Primary.Status, r.Primary.Body, r.Primary.Truncated)
	}
	if r.Primary.Header.Get("Content-Type") != "application/json" {
		t.Errorf("primary Content-Type = %q, want application/json", r.Primary.Header.Get("Content-Type"))
	}
	if r.Shadow.Status != http.StatusAccepted || string(r.Shadow.Body) != `{"v":2}` || r.Shadow.Truncated {
		t.Errorf("shadow = %d %q truncated=%v, want 202 {\"v\":2} complete", r.Shadow.Status, r.Shadow.Body, r.Shadow.Truncated)
	}
	if r.Shadow.Latency <= 0 {
		t.Errorf("shadow latency = %v, want > 0", r.Shadow.Latency)
	}
}

func TestCaptureLimit(t *testing.T) {
	cases := []struct {
		name          string
		compareMax    int64
		body          string
		wantBody      string
		wantTruncated bool
	}{
		{name: "exactly the limit", compareMax: 5, body: "12345", wantBody: "12345"},
		{name: "over the limit", compareMax: 5, body: "123456", wantBody: "12345", wantTruncated: true},
		{name: "bodies not compared", compareMax: 0, body: "1", wantBody: "", wantTruncated: true},
		{name: "empty body, bodies not compared", compareMax: 0, body: "", wantBody: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, results := newCaptureShadower(t, tc.compareMax, 1<<20, tc.body)

			if got := proxyThrough(t, s, tc.body); got != tc.body {
				t.Errorf("client got %q, want %q: the limit must not cut the client's body", got, tc.body)
			}
			r := receive(t, results)

			for name, resp := range map[string]Response{"primary": r.Primary, "shadow": r.Shadow} {
				if string(resp.Body) != tc.wantBody || resp.Truncated != tc.wantTruncated {
					t.Errorf("%s = %q truncated=%v, want %q truncated=%v", name, resp.Body, resp.Truncated, tc.wantBody, tc.wantTruncated)
				}
			}
		})
	}
}

func TestCaptureStopsAtByteBudget(t *testing.T) {
	// 10 bytes in all: the 20-byte primary body can only be partly kept.
	s, results := newCaptureShadower(t, 100, 10, "")

	body := strings.Repeat("x", 20)
	if got := proxyThrough(t, s, body); got != body {
		t.Errorf("client got %q, want the whole body", got)
	}
	r := receive(t, results)

	if !r.Primary.Truncated || len(r.Primary.Body) > 10 {
		t.Errorf("primary kept %d bytes truncated=%v, want at most 10 and truncated", len(r.Primary.Body), r.Primary.Truncated)
	}
	s.Close()
	if got := s.pool.bytes.Load(); got != 0 {
		t.Errorf("bytes held after the request finished = %d, want 0", got)
	}
}

func TestCaptureBodyNotReadToEnd(t *testing.T) {
	s, results := newCaptureShadower(t, 100, 1<<20, "")

	p := s.Prepare(httptest.NewRequest(http.MethodGet, "/", nil), "")
	resp := primaryResponse("0123456789")
	p.CaptureResponse(resp)
	io.ReadFull(resp.Body, make([]byte, 4)) // the client went away after 4 bytes
	p.Submit()

	r := receive(t, results)
	if string(r.Primary.Body) != "0123" || !r.Primary.Truncated {
		t.Errorf("primary = %q truncated=%v, want %q truncated", r.Primary.Body, r.Primary.Truncated, "0123")
	}
}

func TestCaptureError(t *testing.T) {
	s, results := newCaptureShadower(t, 100, 1<<20, "")
	upstreamErr := errors.New("connection refused")

	p := s.Prepare(httptest.NewRequest(http.MethodGet, "/", nil), "")
	p.MarkSent()
	p.CaptureError(upstreamErr)
	p.Submit()

	r := receive(t, results)
	if !errors.Is(r.Primary.Err, upstreamErr) || r.Primary.Status != 0 || r.Primary.Truncated {
		t.Errorf("primary = %+v, want only Err = %v", r.Primary, upstreamErr)
	}
}

func TestPendingCancelAndSubmitAreExclusive(t *testing.T) {
	s, results := newCaptureShadower(t, 100, 1<<20, "")

	p := s.Prepare(httptest.NewRequest(http.MethodPost, "/", strings.NewReader("body")), "")
	if p != nil {
		t.Fatal("Prepare() of a POST = non-nil, want nil: only GET and HEAD are mirrored by default")
	}

	p = s.Prepare(httptest.NewRequest(http.MethodGet, "/", nil), "")
	p.Cancel()
	p.Submit() // does nothing after Cancel
	p.Cancel() // nor does a second Cancel

	q := s.Prepare(httptest.NewRequest(http.MethodGet, "/", nil), "")
	q.Submit()
	q.Cancel() // does nothing after Submit, which is why the gateway can defer it
	receive(t, results)

	s.Close()
	if n := len(results); n != 0 {
		t.Errorf("%d more results, want only the submitted request", n)
	}
	if got := s.pool.bytes.Load(); got != 0 {
		t.Errorf("bytes held = %d, want 0", got)
	}
}

func TestShadowFailureIsReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	results := make(chan Result, 1)
	s := newShadower(shadowConfig(t, srv.URL), srv.Client(), rand.Float64, func(r Result) { results <- r })
	srv.Close()

	mirror(s, httptest.NewRequest(http.MethodGet, "/", nil))
	s.Close()

	r := receive(t, results)
	if r.Shadow.Err == nil || r.Shadow.Status != 0 {
		t.Errorf("shadow = %+v, want Err set and no status", r.Shadow)
	}
}

// emptyReads returns (0, nil) n times before reporting EOF, as a slow stream can.
type emptyReads struct{ n int }

func (e *emptyReads) Read([]byte) (int, error) {
	if e.n == 0 {
		return 0, io.EOF
	}
	e.n--
	return 0, nil
}

func TestReadCapped(t *testing.T) {
	cases := []struct {
		body          string
		limit         int64
		want          string
		wantTruncated bool
	}{
		{body: "abc", limit: 3, want: "abc"},
		{body: "abcd", limit: 3, want: "abc", wantTruncated: true},
		{body: "", limit: 0, want: ""},
		{body: "a", limit: 0, want: "", wantTruncated: true},
	}
	for _, tc := range cases {
		got, truncated := readCapped(strings.NewReader(tc.body), tc.limit)
		if string(got) != tc.want || truncated != tc.wantTruncated {
			t.Errorf("readCapped(%q, %d) = %q, %v, want %q, %v", tc.body, tc.limit, got, truncated, tc.want, tc.wantTruncated)
		}
	}

	if _, truncated := readCapped(errReader{errors.New("reset")}, 10); !truncated {
		t.Error("readCapped() of a failing body: truncated = false, want true")
	}

	// A body that pauses (an empty read) right at the limit still has more to come.
	paused := io.MultiReader(strings.NewReader("abc"), &emptyReads{n: 2}, strings.NewReader("d"))
	if got, truncated := readCapped(paused, 3); string(got) != "abc" || !truncated {
		t.Errorf("readCapped() of a pausing body = %q, %v, want %q, true", got, truncated, "abc")
	}

	// An error after exactly limit bytes means the end was never confirmed.
	cut := io.MultiReader(strings.NewReader("abc"), errReader{errors.New("reset")})
	if _, truncated := readCapped(cut, 3); !truncated {
		t.Error("readCapped() of a body that fails at the limit: truncated = false, want true")
	}
}

func TestPrepareSkipsUpgrades(t *testing.T) {
	s, _ := newCaptureShadower(t, 100, 1<<20, "")

	r := httptest.NewRequest(http.MethodGet, "/ws", nil)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")

	if p := s.Prepare(r, ""); p != nil {
		p.Cancel()
		t.Error("Prepare() of an upgrade request = non-nil, want it not mirrored")
	}
}

// twoWayBody stands in for the connection the reverse proxy gets with a 101 response.
type twoWayBody struct {
	io.Reader
	io.Writer
	io.Closer
}

func TestCaptureLeavesTwoWayBodyAlone(t *testing.T) {
	s, results := newCaptureShadower(t, 100, 1<<20, "")

	p := s.Prepare(httptest.NewRequest(http.MethodGet, "/", nil), "")
	body := twoWayBody{strings.NewReader("frames"), io.Discard, io.NopCloser(nil)}
	resp := &http.Response{StatusCode: http.StatusSwitchingProtocols, Header: http.Header{}, Body: body}
	p.CaptureResponse(resp)

	if _, ok := resp.Body.(io.ReadWriteCloser); !ok {
		t.Fatal("CaptureResponse hid the body's io.ReadWriteCloser, which the reverse proxy needs for upgrades")
	}
	p.Submit()
	if r := receive(t, results); !r.Primary.Truncated || len(r.Primary.Body) != 0 {
		t.Errorf("primary = %q truncated=%v, want nothing captured and truncated", r.Primary.Body, r.Primary.Truncated)
	}
}
