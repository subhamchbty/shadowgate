package shadow

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
	"github.com/subhamchbty/shadowgate/internal/resilience"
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
		URL:            config.URL{URL: u},
		SamplePercent:  100,
		Timeout:        time.Second,
		MaxBodyBytes:   16,
		Workers:        1,
		QueueSize:      10,
		MaxQueuedBytes: 1 << 20,
		MaxQueueWait:   time.Minute, // long enough that the queue depth limit never applies unless a test lowers it
	}
}

func TestMirror(t *testing.T) {
	srv, got := newShadowServer(t)
	cfg := shadowConfig(t, srv.URL)
	cfg.Methods = []string{"POST"}
	s := newShadower(cfg, srv.Client(), rand.Float64, nil, nil)

	req := httptest.NewRequest(http.MethodPost, "/orders", strings.NewReader("payload"))
	mirror(s, req)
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
		name    string
		method  string
		body    string
		percent float64
		roll    float64
	}{
		{name: "method not allowed", method: http.MethodPost, percent: 100, roll: 0},
		{name: "sample percent 0", method: http.MethodGet, percent: 0, roll: 0},
		{name: "roll not under sample percent", method: http.MethodGet, percent: 30, roll: 0.3},
		{name: "body over the cap", method: http.MethodGet, body: strings.Repeat("x", 17), percent: 100, roll: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, got := newShadowServer(t)
			cfg := shadowConfig(t, srv.URL)
			cfg.SamplePercent = tc.percent
			s := newShadower(cfg, srv.Client(), func() float64 { return tc.roll }, nil, nil)

			req := httptest.NewRequest(tc.method, "/", strings.NewReader(tc.body))
			req.ContentLength = -1
			mirror(s, req)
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

func TestMirrorSamplePercent(t *testing.T) {
	srv, got := newShadowServer(t)
	cfg := shadowConfig(t, srv.URL)
	cfg.SamplePercent = 30
	s := newShadower(cfg, srv.Client(), func() float64 { return 0.29 }, nil, nil)

	mirror(s, httptest.NewRequest(http.MethodGet, "/", nil))
	s.Close()

	if len(got) != 1 {
		t.Errorf("shadow received %d requests, want 1 for a roll under the sample percent", len(got))
	}
}

func TestSendCountsFailures(t *testing.T) {
	srv, _ := newShadowServer(t)
	cfg := shadowConfig(t, srv.URL)
	s := newShadower(cfg, srv.Client(), rand.Float64, nil, nil)
	srv.Close() // nothing is listening any more

	mirror(s, httptest.NewRequest(http.MethodGet, "/", nil))
	s.Close()

	if got := s.Failed(); got != 1 {
		t.Errorf("Failed() = %d, want 1", got)
	}
}

func TestMirrorOutlivesClientRequest(t *testing.T) {
	type ctxKey struct{}
	gotValue := make(chan any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()

	// Record the context the shadow request is sent with.
	client := srv.Client()
	base := client.Transport
	client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotValue <- r.Context().Value(ctxKey{})
		return base.RoundTrip(r)
	})
	s := newShadower(shadowConfig(t, srv.URL), client, rand.Float64, nil, nil)

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "request-id"))
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	mirror(s, req)
	cancel() // the client is done before the shadow has been sent
	s.Close()

	if got := s.Failed(); got != 0 {
		t.Errorf("Failed() = %d, want 0: the shadow must not be cancelled with the client request", got)
	}
	select {
	case v := <-gotValue:
		if v != "request-id" {
			t.Errorf("shadow context value = %v, want %q", v, "request-id")
		}
	default:
		t.Fatal("shadow request was not sent")
	}
}

func TestSendTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release // hang until the test ends
	}))
	defer srv.Close()
	defer close(release)

	cfg := shadowConfig(t, srv.URL)
	cfg.Timeout = 50 * time.Millisecond
	s := newShadower(cfg, srv.Client(), rand.Float64, nil, nil)

	start := time.Now()
	mirror(s, httptest.NewRequest(http.MethodGet, "/", nil))
	s.Close()

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("hanging shadow held the worker for %v, want about %v", elapsed, cfg.Timeout)
	}
	if got := s.Failed(); got != 1 {
		t.Errorf("Failed() = %d, want 1 for a timed-out shadow", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMirrorRespectsByteBudget(t *testing.T) {
	release := make(chan struct{})
	got := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
		<-release
	}))
	defer srv.Close()

	cfg := shadowConfig(t, srv.URL)
	cfg.Methods = []string{"POST"}
	cfg.MaxQueuedBytes = 16 // room for two 8-byte bodies
	s := newShadower(cfg, srv.Client(), rand.Float64, nil, nil)

	for range 3 {
		mirror(s, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("12345678")))
	}
	close(release)
	s.Close()

	if n := len(got); n != 2 {
		t.Errorf("shadow received %d requests, want 2", n)
	}
	if d := s.Dropped(); d != 1 {
		t.Errorf("Dropped() = %d, want 1", d)
	}
}

// blockedShadower returns a Shadower with one worker stuck on a request to a shadow that does not answer until
// release is called. cfg must allow GET, which is what the stuck request uses.
func blockedShadower(t *testing.T, cfg *config.ShadowConfig) (s *Shadower, release func()) {
	t.Helper()
	arrived := make(chan struct{}, 1)
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-done
	}))
	t.Cleanup(srv.Close)

	u, _ := url.Parse(srv.URL)
	cfg.URL = config.URL{URL: u}
	cfg.Workers = 1
	s = newShadower(cfg, srv.Client(), rand.Float64, nil, nil)

	mirror(s, httptest.NewRequest(http.MethodGet, "/", nil))
	<-arrived
	return s, func() { close(done) }
}

func TestMirrorDoesNotReadBodyWhenQueueIsFull(t *testing.T) {
	cfg := shadowConfig(t, "http://unused")
	cfg.QueueSize = 1
	cfg.Methods = []string{"GET", "POST"}
	s, release := blockedShadower(t, cfg)
	defer s.Close()
	defer release()

	mirror(s, httptest.NewRequest(http.MethodGet, "/", nil)) // takes the only queue slot

	body := &countingReader{r: strings.NewReader("payload")}
	req := httptest.NewRequest(http.MethodPost, "/", body)
	req.ContentLength = -1
	origBody := req.Body
	mirror(s, req)

	if s.Dropped() != 1 {
		t.Fatalf("Dropped() = %d, want 1", s.Dropped())
	}
	if body.n != 0 {
		t.Errorf("read %d body bytes for a request that was dropped, want 0", body.n)
	}
	if req.Body != origBody {
		t.Error("r.Body was replaced for a request that was dropped")
	}
}

func TestMirrorReservesOnlyWhatTheBodyNeeds(t *testing.T) {
	cfg := shadowConfig(t, "http://unused")
	cfg.Methods = []string{"GET", "POST"}
	cfg.MaxBodyBytes = 100
	cfg.MaxQueuedBytes = 100
	s, release := blockedShadower(t, cfg)
	defer s.Close()
	defer release()

	// Unknown length: 100 bytes are reserved while reading, and 95 are given back once the body is known.
	chunked := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("12345"))
	chunked.ContentLength = -1
	mirror(s, chunked)
	if got := s.pool.bytes.Load(); got != 5 {
		t.Errorf("bytes held after a chunked 5-byte body = %d, want 5", got)
	}

	// Known length: exactly Content-Length is reserved, so a 95-byte body fits next to the 5 bytes held.
	mirror(s, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", 95))))
	if got := s.pool.bytes.Load(); got != 100 {
		t.Errorf("bytes held = %d, want 100", got)
	}
	if got := s.Dropped(); got != 0 {
		t.Errorf("Dropped() = %d, want 0", got)
	}

	// The budget is used up: an unknown-length body is dropped before it is read.
	body := &countingReader{r: strings.NewReader("1")}
	req := httptest.NewRequest(http.MethodPost, "/", body)
	req.ContentLength = -1
	mirror(s, req)
	if s.Dropped() != 1 || body.n != 0 {
		t.Errorf("Dropped() = %d, bytes read = %d, want 1 and 0", s.Dropped(), body.n)
	}
}

func TestMirrorCountsTooLarge(t *testing.T) {
	srv, got := newShadowServer(t)
	cfg := shadowConfig(t, srv.URL) // MaxBodyBytes is 16
	cfg.Methods = []string{"POST"}
	s := newShadower(cfg, srv.Client(), rand.Float64, nil, nil)

	declared := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", 17)))
	mirror(s, declared) // Content-Length 17

	chunked := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", 17)))
	chunked.ContentLength = -1
	mirror(s, chunked)

	fits := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", 16)))
	mirror(s, fits)

	unreadable := httptest.NewRequest(http.MethodPost, "/", errReader{errors.New("client went away")})
	unreadable.ContentLength = -1
	mirror(s, unreadable)
	s.Close()

	if n := s.TooLarge(); n != 2 {
		t.Errorf("TooLarge() = %d, want 2 (declared and chunked); a body that fits or cannot be read is not too large", n)
	}
	if n := len(got); n != 1 {
		t.Errorf("shadow received %d requests, want 1", n)
	}
	if n := s.Dropped(); n != 0 {
		t.Errorf("Dropped() = %d, want 0: a body that is too large is not a drop", n)
	}
	if n := s.Unreadable(); n != 1 {
		t.Errorf("Unreadable() = %d, want 1", n)
	}
}

// mirror runs a request through Prepare and Submit as the gateway does, without a primary response.
func mirror(s *Shadower, r *http.Request) {
	if p := s.Prepare(r, ""); p != nil {
		p.Submit()
	}
}

func TestUpdateChangesTargetRateAndMethods(t *testing.T) {
	first, gotFirst := newShadowServer(t)
	second, gotSecond := newShadowServer(t)
	cfg := shadowConfig(t, first.URL)
	s := newShadower(cfg, first.Client(), func() float64 { return 0.5 }, nil, nil)
	defer s.Close()

	waitOne := func(got <-chan received, name string) {
		t.Helper()
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s shadow received nothing", name)
		}
	}

	mirror(s, httptest.NewRequest(http.MethodGet, "/", nil))
	waitOne(gotFirst, "first")

	next := shadowConfig(t, second.URL)
	s.Update(next)
	mirror(s, httptest.NewRequest(http.MethodGet, "/", nil))
	waitOne(gotSecond, "second")

	// A rate the roll is not under, and a method list without GET, both stop mirroring.
	next.SamplePercent = 40
	s.Update(next)
	if p := s.Prepare(httptest.NewRequest(http.MethodGet, "/", nil), ""); p != nil {
		t.Error("Prepare mirrored a request after the sample percent was lowered below the roll")
	}
	next.SamplePercent = 100
	next.Methods = []string{"POST"}
	s.Update(next)
	if p := s.Prepare(httptest.NewRequest(http.MethodGet, "/", nil), ""); p != nil {
		t.Error("Prepare mirrored a GET after GET was removed from the methods")
	}
}

func TestOpenShadowBreakerStopsMirroring(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	cfg := shadowConfig(t, srv.URL)
	cfg.Breaker = &config.BreakerConfig{Window: time.Minute, MinRequests: 2, ErrorPercent: 50, OpenFor: time.Hour, HalfOpenProbes: 1}
	var changes []string // appended on a worker before its result is sent, read after the results are received
	results := make(chan struct{}, 2)
	s := newShadower(cfg, srv.Client(), rand.Float64, func(Result) { results <- struct{}{} }, func(from, to resilience.State) {
		changes = append(changes, from.String()+"->"+to.String())
	})
	defer s.Close()

	for range 2 {
		mirror(s, httptest.NewRequest(http.MethodGet, "/", nil))
		<-results // one at a time, so both outcomes are recorded before the next step
	}
	if st := s.BreakerState(); st != resilience.Open {
		t.Fatalf("breaker state after 2 failures = %v, want open", st)
	}

	if p := s.Prepare(httptest.NewRequest(http.MethodGet, "/", nil), ""); p != nil {
		t.Error("Prepare mirrored a request while the shadow's breaker was open")
	}
	if n := s.BreakerSkipped(); n != 1 {
		t.Errorf("BreakerSkipped() = %d, want 1", n)
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("shadow received %d requests, want 2", n)
	}
	if len(changes) != 1 || changes[0] != "closed->open" {
		t.Errorf("breaker changes = %v, want [closed->open]", changes)
	}
}

func TestShadowSendSkipsWhenBreakerRefuses(t *testing.T) {
	srv, got := newShadowServer(t)
	cfg := shadowConfig(t, srv.URL)
	cfg.Breaker = &config.BreakerConfig{Window: time.Minute, MinRequests: 1, ErrorPercent: 50, OpenFor: time.Hour, HalfOpenProbes: 1}
	s := newShadower(cfg, srv.Client(), rand.Float64, nil, nil)

	// Prepared while the breaker was closed; it opens before a worker gets to the request.
	p := s.Prepare(httptest.NewRequest(http.MethodGet, "/", nil), "")
	if p == nil {
		t.Fatal("Prepare returned nil with a closed breaker")
	}
	tk, _ := s.route.Load().breaker.Allow()
	tk.Done(true, 0)
	p.Submit()
	s.Close()

	if len(got) != 0 {
		t.Error("a request was sent to the shadow after its breaker opened")
	}
	if n := s.BreakerSkipped(); n != 1 {
		t.Errorf("BreakerSkipped() = %d, want 1", n)
	}
}

func TestUpdateKeepsOrReplacesShadowBreaker(t *testing.T) {
	cfg := shadowConfig(t, "http://localhost:9003")
	cfg.Breaker = &config.BreakerConfig{Window: time.Minute, MinRequests: 1, ErrorPercent: 50, OpenFor: time.Hour, HalfOpenProbes: 1}
	s := newShadower(cfg, http.DefaultClient, rand.Float64, nil, nil)
	defer s.Close()
	first := s.route.Load().breaker

	next := *cfg
	next.SamplePercent = 10
	b := *cfg.Breaker
	next.Breaker = &b
	s.Update(&next)
	if s.route.Load().breaker != first {
		t.Error("breaker replaced although the shadow URL and breaker settings did not change")
	}

	u, err := url.Parse("http://localhost:9013")
	if err != nil {
		t.Fatal(err)
	}
	next.URL = config.URL{URL: u}
	s.Update(&next)
	if s.route.Load().breaker == first {
		t.Error("breaker kept although the shadow URL changed")
	}
}

func TestHalfOpenShadowBreakerStopsPreparingOnceProbesAreTaken(t *testing.T) {
	srv, _ := newShadowServer(t)
	cfg := shadowConfig(t, srv.URL)
	cfg.Breaker = &config.BreakerConfig{Window: time.Minute, MinRequests: 1, ErrorPercent: 50, OpenFor: time.Millisecond, HalfOpenProbes: 1}
	s := newShadower(cfg, srv.Client(), rand.Float64, nil, nil)
	defer s.Close()

	b := s.route.Load().breaker
	tk, _ := b.Allow()
	tk.Done(true, 0) // opens, and turns half-open after OpenFor
	deadline := time.Now().Add(5 * time.Second)
	for b.State() != resilience.HalfOpen && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if st := b.State(); st != resilience.HalfOpen {
		t.Fatalf("state = %v, want half_open", st)
	}

	p := s.Prepare(httptest.NewRequest(http.MethodGet, "/", nil), "")
	if p == nil {
		t.Fatal("Prepare refused a request while a probe was free")
	}
	defer p.Cancel()
	probe, ok := b.Allow() // what send does: takes the only probe
	if !ok {
		t.Fatal("no probe available")
	}
	defer probe.Release()

	skipped := s.BreakerSkipped()
	if p := s.Prepare(httptest.NewRequest(http.MethodGet, "/", nil), ""); p != nil {
		p.Cancel()
		t.Error("Prepare buffered a request although the half-open breaker had no probes left")
	}
	if s.BreakerSkipped() != skipped+1 {
		t.Error("the refused request was not counted as skipped by the breaker")
	}
}
