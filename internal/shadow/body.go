package shadow

import (
	"bytes"
	"errors"
	"io"
	"net/http"
)

// errBodyTooLarge reports a body larger than the cap, as opposed to one that could not be read.
var errBodyTooLarge = errors.New("request body larger than the shadow cap")

// bufferBody reads the request body once so that the primary and the shadow can each get their own reader.
//
// It returns the body when the whole body fits in maxBytes. r.Body is then replaced by a reader over the buffered
// bytes, and the caller can give the shadow another reader over the same slice.
//
// It returns errBodyTooLarge when the body is larger than maxBytes, or the read error when it cannot be read.
// r.Body is then left so that the primary still sees the full, unmodified stream (the bytes already read followed
// by the rest), and the request is not mirrored. A larger body is never read past maxBytes+1 bytes.
func bufferBody(r *http.Request, maxBytes int64) ([]byte, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	// The client announced a body that is too large: skip it without reading anything.
	if r.ContentLength > maxBytes {
		return nil, errBodyTooLarge
	}

	orig := r.Body
	// One extra byte tells "exactly maxBytes" apart from "more".
	buf, err := io.ReadAll(io.LimitReader(orig, maxBytes+1))
	if err == nil && int64(len(buf)) > maxBytes {
		err = errBodyTooLarge
	}
	if err != nil {
		r.Body = readCloser{io.MultiReader(bytes.NewReader(buf), orig), orig}
		return nil, err
	}

	// The whole body is in memory; the original can be closed now.
	orig.Close()
	r.Body = io.NopCloser(bytes.NewReader(buf))
	r.ContentLength = int64(len(buf))
	return buf, nil
}

// readCloser reads from one reader and closes another, so a partly read body still closes the client's stream.
type readCloser struct {
	io.Reader
	io.Closer
}
