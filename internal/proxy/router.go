package proxy

import (
	"net/url"
	"sync/atomic"

	"github.com/subhamchbty/shadowgate/internal/config"
)

const (
	primaryName = "primary"
	canaryName  = "canary"
)

type upstream struct {
	name string // primaryName or canaryName
	url  *url.URL
}

// routes is one snapshot of where requests go. It is never changed after it is stored, so a request that has
// loaded it sees one consistent primary, canary and weight even while a new snapshot replaces it.
type routes struct {
	primary *url.URL
	canary  *url.URL // nil when there is no canary
	weight  int      // percent of requests sent to the canary
}

func newRoutes(cfg *config.Config) *routes {
	rt := &routes{primary: cfg.Primary.URL}
	if cfg.Canary != nil {
		rt.canary = cfg.Canary.URL.URL
		rt.weight = cfg.Canary.Weight
	}
	return rt
}

// router picks the upstream for each request from the current routes. The routes are held in an atomic pointer so
// that they can be replaced while requests are being served, without a lock on the request path.
type router struct {
	current atomic.Pointer[routes]
	intN    func(int) int
}

func newRouter(cfg *config.Config, intN func(int) int) *router {
	r := &router{intN: intN}
	r.set(cfg)
	return r
}

// set replaces the routes with the ones in cfg. Requests already routed keep the upstream they were given.
func (r *router) set(cfg *config.Config) { r.current.Store(newRoutes(cfg)) }

// pick loads the routes once, so that the canary URL and its weight always come from the same snapshot.
func (r *router) pick() upstream {
	rt := r.current.Load()
	if rt.canary != nil && r.intN(100) < rt.weight {
		return upstream{name: canaryName, url: rt.canary}
	}
	return upstream{name: primaryName, url: rt.primary}
}
