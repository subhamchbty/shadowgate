package shadow

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBufferBody(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		max      int64
		wantOK   bool
		wantCopy string // what the shadow gets when wantOK is true
	}{
		{name: "smaller than max", body: "hello", max: 10, wantOK: true, wantCopy: "hello"},
		{name: "exactly max", body: "hello", max: 5, wantOK: true, wantCopy: "hello"},
		{name: "one byte over max", body: "hello!", max: 5, wantOK: false},
		{name: "empty body", body: "", max: 0, wantOK: true, wantCopy: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			// Hide the length so that the size cap, not the Content-Length shortcut, is what is tested.
			req.ContentLength = -1

			got, err := bufferBody(req, tc.max)
			ok := err == nil
			if !ok && !errors.Is(err, errBodyTooLarge) {
				t.Fatalf("bufferBody() error = %v, want errBodyTooLarge", err)
			}

			if ok != tc.wantOK {
				t.Fatalf("bufferBody() ok = %v, want %v", ok, tc.wantOK)
			}
			if ok && string(got) != tc.wantCopy {
				t.Errorf("shadow body = %q, want %q", got, tc.wantCopy)
			}
			// Whatever happened, the primary must still read the full original body.
			primary, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("read primary body: %v", err)
			}
			if string(primary) != tc.body {
				t.Errorf("primary body = %q, want %q", primary, tc.body)
			}
		})
	}
}

func TestBufferBodyNoBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)

	got, err := bufferBody(req, 0)
	if err != nil || got != nil {
		t.Errorf("bufferBody() = %q, %v, want nil, nil", got, err)
	}
}

func TestBufferBodyContentLengthTooLarge(t *testing.T) {
	body := &countingReader{r: strings.NewReader("0123456789")}
	req := httptest.NewRequest(http.MethodPost, "/", body)
	req.ContentLength = 10

	if _, err := bufferBody(req, 5); !errors.Is(err, errBodyTooLarge) {
		t.Fatalf("bufferBody() error = %v, want errBodyTooLarge for a Content-Length over the cap", err)
	}
	if body.n != 0 {
		t.Errorf("read %d bytes, want 0: an announced oversize body should not be read", body.n)
	}
}

func TestBufferBodyGivesIndependentReaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("payload"))

	got, err := bufferBody(req, 100)
	if err != nil {
		t.Fatalf("bufferBody() error = %v", err)
	}
	// Draining the primary's reader must not consume the shadow's copy.
	io.Copy(io.Discard, req.Body)
	if string(got) != "payload" {
		t.Errorf("shadow body after primary read = %q, want %q", got, "payload")
	}
	if req.ContentLength != int64(len("payload")) {
		t.Errorf("ContentLength = %d, want %d", req.ContentLength, len("payload"))
	}
}

func TestBufferBodyReadError(t *testing.T) {
	readErr := errors.New("client went away")
	closer := &closeRecorder{}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(strings.NewReader("part"), errReader{readErr}), closer}
	req.ContentLength = -1

	if _, err := bufferBody(req, 100); !errors.Is(err, readErr) {
		t.Fatalf("bufferBody() error = %v, want the read error %v", err, readErr)
	}
	// The primary sees the bytes read so far and then the same error, so the proxy can fail the request properly.
	got, err := io.ReadAll(req.Body)
	if string(got) != "part" || !errors.Is(err, readErr) {
		t.Errorf("primary read = %q, %v, want %q, %v", got, err, "part", readErr)
	}
	req.Body.Close()
	if !closer.closed {
		t.Error("original body was not closed")
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

type closeRecorder struct{ closed bool }

func (c *closeRecorder) Close() error {
	c.closed = true
	return nil
}
