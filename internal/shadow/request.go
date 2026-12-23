package shadow

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httputil"
	"net/textproto"
	"net/url"
	"strings"
)

// Header marks a request as mirrored traffic, so that the shadow (and its logs) can tell it apart from real traffic
// and skip anything that must not happen twice.
const Header = "X-Shadowgate-Shadow"

// methodSet is the allowlist of methods that may be mirrored.
type methodSet map[string]struct{}

func newMethodSet(methods []string) methodSet {
	s := make(methodSet, len(methods))
	for _, m := range methods {
		s[m] = struct{}{}
	}
	return s
}

func (s methodSet) allows(method string) bool {
	_, ok := s[method]
	return ok
}

// hopByHop headers describe one connection, not the request, so they must not be forwarded (RFC 9110, section 7.6.1).
var hopByHop = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// newRequest builds the request sent to the shadow from the incoming request in and its buffered body.
// in is not modified: the copy gets its own headers and its own reader over body.
func newRequest(ctx context.Context, in *http.Request, body []byte, target *url.URL) *http.Request {
	out := in.Clone(ctx)
	out.RequestURI = "" // must be empty on a client request
	out.Close = false
	out.TransferEncoding = nil

	out.ContentLength = int64(len(body))
	if len(body) == 0 {
		out.Body = http.NoBody
		out.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	} else {
		out.Body = io.NopCloser(bytes.NewReader(body))
		out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	}

	removeHopByHop(out.Header)
	// Clear any forwarding headers the client sent; SetXForwarded rebuilds them the same way it does for the primary.
	out.Header.Del("Forwarded")
	out.Header.Del("X-Forwarded-For")
	out.Header.Del("X-Forwarded-Host")
	out.Header.Del("X-Forwarded-Proto")

	// Reuse the reverse proxy's URL joining so the shadow gets exactly the path and query the primary gets.
	pr := &httputil.ProxyRequest{In: in, Out: out}
	pr.SetURL(target)
	pr.SetXForwarded()

	out.Header.Set(Header, "true")
	return out
}

// isUpgrade reports whether a request asks to switch protocols, by the same rule the reverse proxy uses: Connection
// lists the upgrade token and Upgrade names a protocol. An Upgrade header without that Connection token is only a
// hop-by-hop header, which removeHopByHop drops from the shadow copy.
func isUpgrade(h http.Header) bool {
	if h.Get("Upgrade") == "" {
		return false
	}
	for _, v := range h.Values("Connection") {
		for _, token := range strings.Split(v, ",") {
			if strings.EqualFold(textproto.TrimString(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

func removeHopByHop(h http.Header) {
	// Headers named in Connection are hop-by-hop for this connection too.
	for _, v := range h.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			if name = textproto.TrimString(name); name != "" {
				h.Del(name)
			}
		}
	}
	for _, name := range hopByHop {
		h.Del(name)
	}
}
