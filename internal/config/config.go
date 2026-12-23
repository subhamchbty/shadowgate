// Package config loads and validates shadowgate's YAML configuration, and says which changes a reload can apply.
package config

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/subhamchbty/shadowgate/internal/diff"
)

// URL is an absolute http or https URL in the config file.
type URL struct{ *url.URL }

// UnmarshalYAML parses a URL and rejects anything but an absolute http or https URL.
func (u *URL) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return fmt.Errorf("decode URL: %w", err)
	}

	line := fmt.Sprintf("line %d:", value.Line)

	parsedURL, err := url.Parse(s)
	if err != nil {
		return fmt.Errorf("%s invalid URL %q: %w", line, s, err)
	}
	if parsedURL.Scheme == "" || parsedURL.Host == "" {
		return fmt.Errorf("%s URL %q must have a scheme and host", line, s)
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return fmt.Errorf("%s URL %q must use http or https scheme", line, s)
	}
	u.URL = parsedURL
	return nil
}

// Config is the whole configuration file.
type Config struct {
	Listen        string        `yaml:"listen"`
	MetricsListen string        `yaml:"metrics_listen"` // address for /metrics; left out, no metrics are served
	Primary       URL           `yaml:"primary"`
	Canary        *CanaryConfig `yaml:"canary"`
	Shadow        *ShadowConfig `yaml:"shadow"`
	Timeouts      Timeouts      `yaml:"timeouts"`
}

// CanaryConfig describes the upstream that receives a share of live traffic.
type CanaryConfig struct {
	URL    URL `yaml:"url"`
	Weight int `yaml:"weight"` // percentage of requests routed to the canary, 0 to 100
	// Breaker, when set, sends the canary's share to the primary while the canary is failing or slow.
	Breaker *BreakerConfig `yaml:"breaker"`
}

// ShadowConfig describes the upstream that receives a copy of live traffic.
// Its responses are never returned to the client.
type ShadowConfig struct {
	URL           URL           `yaml:"url"`
	SamplePercent float64       `yaml:"sample_percent"` // percentage of eligible requests to mirror, 0 to 100 (fractions allowed, e.g. 0.5)
	Timeout       time.Duration `yaml:"timeout"`        // hard limit on one shadow request, independent of the client
	MaxBodyBytes  int64         `yaml:"max_body_bytes"` // requests with a larger body are not mirrored; left out, it is 0 and only bodyless requests are mirrored
	Workers       int           `yaml:"workers"`        // fixed number of goroutines sending shadow requests
	QueueSize     int           `yaml:"queue_size"`     // most shadow requests waiting for a worker; fewer are admitted when the shadow is too slow to reach them within MaxQueueWait
	// MaxQueuedBytes caps the bytes held by shadow requests that are waiting or being sent: the request body plus the
	// primary's response body kept for comparison. More are dropped. It must be at least MaxBodyBytes +
	// Compare.MaxBodyBytes, so that the largest request fits; it may be left out (0) only when both are 0.
	// Without it the worst case is QueueSize × MaxBodyBytes.
	MaxQueuedBytes int64 `yaml:"max_queued_bytes"`
	// MaxQueueWait is how long a shadow request may wait for a worker before it is skipped as stale.
	// It also bounds how long shutdown spends draining the queue.
	MaxQueueWait time.Duration `yaml:"max_queue_wait"`
	Methods      []string      `yaml:"methods"` // methods that may be mirrored; defaults to DefaultShadowMethods
	Compare      CompareConfig `yaml:"compare"`
	// Breaker, when set, stops mirroring while the shadow is failing or slow, so a struggling shadow is not kept
	// under load.
	Breaker *BreakerConfig `yaml:"breaker"`
}

// CompareConfig controls how shadow responses are compared with primary responses.
type CompareConfig struct {
	// MaxBodyBytes is how much of each response body (primary and shadow) is kept for comparison. A longer body is
	// compared by status and latency only. Left out, it is 0 and bodies are not compared at all.
	MaxBodyBytes int64 `yaml:"max_body_bytes"`
	// IgnoreFields names JSON fields left out of the body comparison, such as timestamps and request IDs that
	// always differ. See diff.ParsePattern for the syntax.
	IgnoreFields []string `yaml:"ignore_fields"`
	// LogValues adds the differing values to mismatch logs. Off by default, because response bodies can hold
	// personal data; the paths are always logged.
	LogValues bool `yaml:"log_values"`
}

// BreakerConfig configures the circuit breaker of one upstream (see resilience.Breaker). It opens when, over the
// last Window, at least MinRequests requests were seen and any configured limit was crossed: the share of failures
// (connection errors and 5xx) reached ErrorPercent, or the p95 or p99 latency to response headers went over its
// limit. A limit left at 0 is not checked, but at least one must be set.
//
// A percentile needs enough outcomes to mean anything: below 100 the p99 is simply the slowest request, so one
// outlier would open the breaker. The p95 limit is therefore checked only from 20 outcomes in the window and the
// p99 only from 100, whatever MinRequests is. Under lighter traffic, use the p95, or the error rate alone.
type BreakerConfig struct {
	Window       time.Duration `yaml:"window"`        // how far back outcomes are counted
	MinRequests  int           `yaml:"min_requests"`  // fewer outcomes than this in the window never open the breaker
	ErrorPercent float64       `yaml:"error_percent"` // 0 to 100
	P95Latency   time.Duration `yaml:"p95_latency"`
	P99Latency   time.Duration `yaml:"p99_latency"`
	// OpenFor is how long the breaker stays open before it lets probes through.
	OpenFor time.Duration `yaml:"open_for"`
	// HalfOpenProbes is how many probes must all succeed to close the breaker. A probe fails if it errors or takes
	// longer than the larger of the two latency limits.
	HalfOpenProbes int `yaml:"half_open_probes"`
}

func (b *BreakerConfig) validate(name string) []error {
	var errs []error
	// 10 buckets of at least 1ms each.
	if b.Window < 10*time.Millisecond {
		errs = append(errs, fmt.Errorf("%s breaker window must be at least 10ms, got %s", name, b.Window))
	}
	if b.MinRequests < 1 {
		errs = append(errs, fmt.Errorf("%s breaker min requests must be at least 1, got %d", name, b.MinRequests))
	}
	if !(b.ErrorPercent >= 0 && b.ErrorPercent <= 100) {
		errs = append(errs, fmt.Errorf("%s breaker error percent must be between 0 and 100, got %v", name, b.ErrorPercent))
	}
	if b.P95Latency < 0 || b.P99Latency < 0 {
		errs = append(errs, fmt.Errorf("%s breaker latency limits must not be negative", name))
	}
	if b.ErrorPercent == 0 && b.P95Latency <= 0 && b.P99Latency <= 0 {
		errs = append(errs, fmt.Errorf("%s breaker needs at least one of error_percent, p95_latency or p99_latency", name))
	}
	if b.OpenFor <= 0 {
		errs = append(errs, fmt.Errorf("%s breaker open for must be greater than 0", name))
	}
	if b.HalfOpenProbes < 1 {
		errs = append(errs, fmt.Errorf("%s breaker half open probes must be at least 1, got %d", name, b.HalfOpenProbes))
	}
	return errs
}

// DefaultShadowMethods are the methods mirrored when none are configured. Only safe methods are on by default:
// mirroring a POST would run its side effect (a payment, an email) a second time on the shadow.
var DefaultShadowMethods = []string{"GET", "HEAD"}

// AllowedMethods returns the configured methods, or DefaultShadowMethods when none are configured.
func (s *ShadowConfig) AllowedMethods() []string {
	if len(s.Methods) == 0 {
		return DefaultShadowMethods
	}
	return s.Methods
}

// Timeouts bounds the gateway's work with upstreams and clients, and its shutdown.
type Timeouts struct {
	Dial           time.Duration `yaml:"dial"`
	TLSHandshake   time.Duration `yaml:"tls_handshake"`
	ResponseHeader time.Duration `yaml:"response_header"`
	Write          time.Duration `yaml:"write"`
	// Shutdown is how long a graceful shutdown may take in all: the drain delay, finishing requests in flight,
	// then draining the shadow queue. Left out, it is DefaultShutdownTimeout.
	Shutdown time.Duration `yaml:"shutdown"`
	// DrainDelay is how long, once shutdown starts, the gateway keeps serving normally while /readyz reports 503,
	// before it closes its listener. Load balancers and orchestrators take a few seconds to stop sending new
	// connections after a process is told to stop; without the delay those connections are refused. It counts
	// toward Shutdown. Left out, it is 0 and the listener closes at once.
	DrainDelay time.Duration `yaml:"drain_delay"`
}

// DefaultShutdownTimeout is the shutdown limit when none is configured. It is under the 30s grace period
// orchestrators commonly give before killing a process, minus a margin.
const DefaultShutdownTimeout = 25 * time.Second

// ShutdownTimeout returns the configured shutdown limit, or DefaultShutdownTimeout.
func (t Timeouts) ShutdownTimeout() time.Duration {
	if t.Shutdown == 0 {
		return DefaultShutdownTimeout
	}
	return t.Shutdown
}

// Validate checks every setting and returns all problems found, joined into one error.
func (c *Config) Validate() error {
	var errs []error

	if c.Listen == "" {
		errs = append(errs, errors.New("listen address is required"))
	}
	// Compares the addresses as written, so ":8080" and "0.0.0.0:8080" are not caught; the second listener then
	// fails to start. Port 0 is allowed twice, since each listener gets its own free port.
	if _, port, _ := net.SplitHostPort(c.Listen); c.MetricsListen != "" && c.MetricsListen == c.Listen && port != "0" {
		errs = append(errs, errors.New("metrics listen address must differ from the listen address, so that /metrics is never proxied"))
	}

	if c.Primary.URL == nil {
		errs = append(errs, errors.New("primary URL is required"))
	}

	if c.Canary != nil {
		if c.Canary.URL.URL == nil {
			errs = append(errs, errors.New("canary URL is required"))
		}

		if c.Canary.Weight < 0 || c.Canary.Weight > 100 {
			errs = append(errs, fmt.Errorf("canary weight must be between 0 and 100, got %d", c.Canary.Weight))
		}
		if c.Canary.Breaker != nil {
			errs = append(errs, c.Canary.Breaker.validate("canary")...)
		}
	}

	if c.Shadow != nil {
		errs = append(errs, c.Shadow.validate(c)...)
	}

	if c.Timeouts.Dial <= 0 {
		errs = append(errs, errors.New("dial timeout must be greater than 0"))
	}
	if c.Timeouts.TLSHandshake <= 0 {
		errs = append(errs, errors.New("TLS handshake timeout must be greater than 0"))
	}
	if c.Timeouts.ResponseHeader <= 0 {
		errs = append(errs, errors.New("response header timeout must be greater than 0"))
	}
	if c.Timeouts.Write <= 0 {
		errs = append(errs, errors.New("write timeout must be greater than 0"))
	}
	if c.Timeouts.Shutdown < 0 {
		errs = append(errs, errors.New("shutdown timeout must not be negative"))
	}
	if c.Timeouts.DrainDelay < 0 {
		errs = append(errs, errors.New("drain delay must not be negative"))
	} else if c.Timeouts.DrainDelay > 0 && c.Timeouts.DrainDelay >= c.Timeouts.ShutdownTimeout() {
		errs = append(errs, fmt.Errorf("drain delay %s must be shorter than the shutdown timeout %s, which includes it", c.Timeouts.DrainDelay, c.Timeouts.ShutdownTimeout()))
	}
	// If the write deadline could fire before the upstream deadlines, a slow upstream would leave the client with an
	// empty reply instead of a 502.
	budget := c.Timeouts.Dial + c.Timeouts.TLSHandshake + c.Timeouts.ResponseHeader
	if budget >= c.Timeouts.Write {
		errs = append(errs, fmt.Errorf("write timeout %s must be greater than the sum of dial + TLS handshake + response header timeouts (%s)", c.Timeouts.Write, budget))
	}

	if len(errs) > 0 {
		return fmt.Errorf("invalid config: %w", errors.Join(errs...))
	}

	return nil
}

// Warnings lists settings that are valid but have a cost worth knowing about.
func (c *Config) Warnings() []string {
	var w []string
	// Requests in flight get what is left of the shutdown timeout after the drain delay. A request allowed to run
	// up to the write timeout may not fit, and is cut off when the deadline hits. That can be the right trade-off
	// (an orchestrator's grace period caps the shutdown anyway), so it is not an error.
	if left := c.Timeouts.ShutdownTimeout() - c.Timeouts.DrainDelay; left < c.Timeouts.Write {
		w = append(w, fmt.Sprintf("shutdown timeout leaves %s for requests in flight after the drain delay, less than the write timeout %s: a slow request can be cut off during shutdown", left, c.Timeouts.Write))
	}
	// /readyz lives on the metrics listener. Without it nothing reports the drain, and the delay only helps where
	// the balancer stops routing on its own when the process is told to stop (a Kubernetes endpoint, for one).
	if c.Timeouts.DrainDelay > 0 && c.MetricsListen == "" {
		w = append(w, fmt.Sprintf("drain delay %s is set but metrics_listen is not, so there is no /readyz to report draining", c.Timeouts.DrainDelay))
	}
	return w
}

func (s *ShadowConfig) validate(c *Config) []error {
	var errs []error

	if s.URL.URL == nil {
		errs = append(errs, errors.New("shadow URL is required"))
	} else {
		// Mirroring to an upstream that already serves live traffic would send it every request twice. This is only a
		// guard against copy-paste mistakes: it compares the URLs as written, so the same server reached another way
		// (localhost and 127.0.0.1, a trailing slash, a DNS alias, a load balancer in front) is not caught.
		if c.Primary.URL != nil && s.URL.String() == c.Primary.URL.String() {
			errs = append(errs, errors.New("shadow URL must differ from the primary URL"))
		}
		if c.Canary != nil && c.Canary.URL.URL != nil && s.URL.String() == c.Canary.URL.String() {
			errs = append(errs, errors.New("shadow URL must differ from the canary URL"))
		}
	}

	// Written as a negated range so that NaN is rejected too.
	if !(s.SamplePercent >= 0 && s.SamplePercent <= 100) {
		errs = append(errs, fmt.Errorf("shadow sample percent must be between 0 and 100, got %v", s.SamplePercent))
	}
	if s.Timeout <= 0 {
		errs = append(errs, errors.New("shadow timeout must be greater than 0"))
	}
	if s.MaxBodyBytes < 0 {
		errs = append(errs, fmt.Errorf("shadow max body bytes must not be negative, got %d", s.MaxBodyBytes))
	}
	if _, err := diff.New(diff.Options{Ignore: s.Compare.IgnoreFields}); err != nil {
		errs = append(errs, fmt.Errorf("shadow compare ignore fields: %w", err))
	}
	if s.Compare.MaxBodyBytes < 0 {
		errs = append(errs, fmt.Errorf("shadow compare max body bytes must not be negative, got %d", s.Compare.MaxBodyBytes))
	}
	// Only request bodies and captured primary bodies are charged to this budget. When neither is kept, 0 (or
	// leaving it out) is allowed; otherwise the second check requires a budget the largest request fits in.
	if need := s.MaxBodyBytes + max(s.Compare.MaxBodyBytes, 0); s.MaxQueuedBytes < 0 {
		errs = append(errs, fmt.Errorf("shadow max queued bytes must not be negative, got %d", s.MaxQueuedBytes))
	} else if s.MaxQueuedBytes < need {
		errs = append(errs, fmt.Errorf("shadow max queued bytes (%d) must be at least max body bytes + compare max body bytes (%d)", s.MaxQueuedBytes, need))
	}
	if s.MaxQueueWait <= 0 {
		errs = append(errs, errors.New("shadow max queue wait must be greater than 0"))
	}
	if s.Workers <= 0 {
		errs = append(errs, fmt.Errorf("shadow workers must be greater than 0, got %d", s.Workers))
	}
	if s.QueueSize <= 0 {
		errs = append(errs, fmt.Errorf("shadow queue size must be greater than 0, got %d", s.QueueSize))
	}

	if s.Breaker != nil {
		errs = append(errs, s.Breaker.validate("shadow")...)
	}

	for _, m := range s.Methods {
		switch {
		case m == "":
			errs = append(errs, errors.New("shadow methods must not contain an empty method"))
		case strings.ContainsAny(m, " \t"):
			errs = append(errs, fmt.Errorf("shadow method %q must not contain whitespace", m))
		case m != strings.ToUpper(m):
			// Methods are case-sensitive, so "get" would silently never match a GET request.
			errs = append(errs, fmt.Errorf("shadow method %q must be upper case (methods are case-sensitive)", m))
		}
	}

	return errs
}

// Load reads the config file at path, rejecting unknown keys, and validates it.
func Load(path string) (*Config, error) {
	var cfg Config

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	defer f.Close()

	decoder := yaml.NewDecoder(f)
	decoder.KnownFields(true)

	err = decoder.Decode(&cfg)
	if errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("config file %s is empty: %w", path, err)
	}
	if err != nil {
		return nil, fmt.Errorf("decode config %s: %w", path, err)
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate config %s: %w", path, err)
	}

	return &cfg, nil
}
