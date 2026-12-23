package shadow

import (
	"net"
	"net/http"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
)

// newClient builds the HTTP client for shadow requests. It has a transport of its own instead of sharing the
// primary's, for two reasons:
//
//   - A slow shadow holds its connections for as long as its timeout. On a shared transport those connections, and
//     the shared idle pool, would count against the limits that the primary's requests need.
//   - The shadow's limits can match its real concurrency: there are never more than Workers shadow requests in
//     flight, so more connections than that would only be waste.
func newClient(cfg *config.ShadowConfig, timeouts config.Timeouts) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               nil, // the shadow is an internal upstream; do not route it through HTTP_PROXY
			DialContext:         (&net.Dialer{Timeout: timeouts.Dial}).DialContext,
			TLSHandshakeTimeout: timeouts.TLSHandshake,
			MaxConnsPerHost:     cfg.Workers,
			MaxIdleConns:        cfg.Workers,
			MaxIdleConnsPerHost: cfg.Workers,
			IdleConnTimeout:     90 * time.Second,
		},
		// Return a redirect as it is instead of following it: following could send the copy to a host that is not
		// the shadow, and a comparison with the primary needs the shadow's own response.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		// No Client.Timeout: each request carries its own deadline from the shadow timeout (see Shadower.send).
	}
}
