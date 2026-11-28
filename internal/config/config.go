package config

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen        string        `yaml:"listen"`
	Primary       string        `yaml:"primary"`
	ParsedPrimary *url.URL      `yaml:"-"`
	Canary        *CanaryConfig `yaml:"canary"`
	ParsedCanary  *url.URL      `yaml:"-"`
	Timeouts      Timeouts      `yaml:"timeouts"`
}

type CanaryConfig struct {
	URL    string `yaml:"url"`
	Weight int    `yaml:"weight"`
}

type Timeouts struct {
	Dial           time.Duration `yaml:"dial"`
	TLSHandshake   time.Duration `yaml:"tls_handshake"`
	ResponseHeader time.Duration `yaml:"response_header"`
	Write          time.Duration `yaml:"write"`
}

func Load(path string) (*Config, error) {
	var cfg Config

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("config file %s is empty: %w", path, err)
	}
	defer f.Close()

	decoder := yaml.NewDecoder(f)
	decoder.KnownFields(true)

	err = decoder.Decode(&cfg)
	if err != nil {
		return nil, fmt.Errorf("decode config %s: %w", path, err)
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate config %s: %w", path, err)
	}

	return &cfg, nil
}

func (c *Config) Validate() error {
	var errs []error

	if c.Listen == "" {
		errs = append(errs, errors.New("listen address is required"))
	}

	if url, err := validateURL(c.Primary); err != nil {
		errs = append(errs, fmt.Errorf("invalid primary host %q: %w", c.Primary, err))
	} else {
		c.ParsedPrimary = url
	}

	if c.Canary != nil {
		if url, err := validateURL(c.Canary.URL); err != nil {
			errs = append(errs, fmt.Errorf("invalid canary host %q: %w", c.Canary.URL, err))
		} else {
			c.ParsedCanary = url
		}
		if c.Canary.Weight < 0 || c.Canary.Weight > 100 {
			errs = append(errs, fmt.Errorf("canary weight must be between 0 and 100, got %d", c.Canary.Weight))
		}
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
	if c.Timeouts.Dial+c.Timeouts.TLSHandshake+c.Timeouts.ResponseHeader > c.Timeouts.Write {
		errs = append(errs, errors.New("sum of dial, TLS handshake, and response header timeouts must be less than or equal to write timeout"))
	}

	if len(errs) > 0 {
		return fmt.Errorf("invalid config: %w", errors.Join(errs...))
	}

	return nil
}

func validateURL(rawURL string) (*url.URL, error) {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}
	if parsedURL.Scheme == "" || parsedURL.Host == "" {
		return nil, errors.New("URL need scheme and host")
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return nil, errors.New("URL must use http or https scheme")
	}
	return parsedURL, nil
}
