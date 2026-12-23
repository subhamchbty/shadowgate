package proxy

import (
	"net/url"
	"sync/atomic"
	"time"

	"github.com/subhamchbty/shadowgate/internal/config"
	"github.com/subhamchbty/shadowgate/internal/resilience"
)

const (
	primaryName = "primary"
	canaryName  = "canary"
)

type upstream struct {
	name string // primaryName or canaryName
	url  *url.URL
	// ticket is the canary breaker's permission, to be finished with the request's outcome; zero (and a no-op) for
	// the primary.
	ticket resilience.Ticket
	// rerouted means the request was drawn for the canary but sent to the primary because the breaker refused it.
	rerouted bool
}

// routes is one snapshot of where requests go. It is never changed after it is stored, so a request that has
// loaded it sees one consistent primary, canary and weight even while a new snapshot replaces it.
type routes struct {
	primary *url.URL
	canary  *url.URL // nil when there is no canary
	weight  int      // percent of requests sent to the canary

	breaker    *resilience.Breaker   // the canary's; nil when there is none
	breakerCfg *config.BreakerConfig // what breaker was built from
}

// newRoutes builds the routes for cfg. The canary's breaker, with its counts and state, is kept from old when the
// canary URL and the breaker settings are unchanged; otherwise it starts over, since its counts were about another
// deployment or other limits.
func (r *router) newRoutes(cfg *config.Config, old *routes) *routes {
	rt := &routes{primary: cfg.Primary.URL}
	if cfg.Canary == nil {
		return rt
	}
	rt.canary = cfg.Canary.URL.URL
	rt.weight = cfg.Canary.Weight
	switch bc := cfg.Canary.Breaker; {
	case bc == nil:
	case old != nil && old.breaker != nil && *old.breakerCfg == *bc && old.canary.String() == rt.canary.String():
		rt.breaker, rt.breakerCfg = old.breaker, old.breakerCfg
	default:
		c := *bc
		rt.breaker, rt.breakerCfg = resilience.New(c, time.Now, r.onBreakerChange), &c
	}
	return rt
}

// router picks the upstream for each request from the current routes. The routes are held in an atomic pointer so
// that they can be replaced while requests are being served, without a lock on the request path.
type router struct {
	current         atomic.Pointer[routes]
	intN            func(int) int
	onBreakerChange func(from, to resilience.State) // may be nil
}

func newRouter(cfg *config.Config, intN func(int) int, onBreakerChange func(from, to resilience.State)) *router {
	r := &router{intN: intN, onBreakerChange: onBreakerChange}
	r.set(cfg)
	return r
}

// set replaces the routes with the ones in cfg. Requests already routed keep the upstream they were given. It
// must not be called concurrently with itself.
func (r *router) set(cfg *config.Config) { r.current.Store(r.newRoutes(cfg, r.current.Load())) }

// pick loads the routes once, so that the canary URL, its weight and its breaker always come from the same
// snapshot. A request drawn for the canary goes to the primary instead while the canary's breaker refuses it.
func (r *router) pick() upstream {
	rt := r.current.Load()
	primary := upstream{name: primaryName, url: rt.primary}
	if rt.canary == nil || r.intN(100) >= rt.weight {
		return primary
	}
	ticket, ok := rt.breaker.Allow()
	if !ok {
		primary.rerouted = true
		return primary
	}
	return upstream{name: canaryName, url: rt.canary, ticket: ticket}
}

// breakerState reports the state of the canary's breaker; Closed when there is no canary or no breaker.
func (r *router) breakerState() resilience.State { return r.current.Load().breaker.State() }
