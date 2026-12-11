package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/go-graphite/carbonapi/promapi"
)

// PrometheusConfig controls the optional Prometheus query endpoints.
type PrometheusConfig struct {
	Enabled                bool                     `mapstructure:"enabled"`
	Backends               []string                 `mapstructure:"backends"`
	AllowedTenants         []string                 `mapstructure:"allowed_tenants"`
	SplitQueriesByInterval time.Duration            `mapstructure:"split_queries_by_interval"`
	Discovery              promapi.DiscoveryOptions `mapstructure:",squash"`
	QueryLimits            promapi.QueryLimits      `mapstructure:",squash"`
	Frontend               promapi.FrontendOptions  `mapstructure:",squash"`
}

// IsZero omits the disabled Prometheus settings from serialized configuration.
func (c PrometheusConfig) IsZero() bool { return !c.Enabled }

var tenantID = regexp.MustCompile(`^[a-zA-Z0-9!_.*'()-]{1,150}$`)

func (c PrometheusConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	if c.SplitQueriesByInterval < 0 || c.SplitQueriesByInterval%time.Millisecond != 0 {
		return errors.New("prometheus.split_queries_by_interval must be zero or a positive whole number of milliseconds")
	}
	if err := c.Frontend.Validate(); err != nil {
		return err
	}
	if err := c.QueryLimits.Validate(); err != nil {
		return err
	}
	if err := c.Discovery.Validate(); err != nil {
		return err
	}
	if len(c.Backends) == 0 {
		return errors.New("prometheus.backends must list at least one v2 or v3 upstream")
	}
	seen := make(map[string]bool, len(c.Backends))
	for _, backend := range c.Backends {
		u, err := url.Parse(backend)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
			u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(backend, "#") {
			return errors.New("prometheus.backends requires HTTP(S) base URLs without credentials, queries or fragments")
		}
		key := strings.TrimRight(backend, "/")
		if seen[key] {
			return fmt.Errorf("duplicate prometheus backend %q", key)
		}
		seen[key] = true
	}
	if len(c.AllowedTenants) == 0 {
		return errors.New("prometheus.allowed_tenants must list at least one tenant")
	}
	for _, tenant := range c.AllowedTenants {
		if !tenantID.MatchString(tenant) || tenant == "." || tenant == ".." {
			return fmt.Errorf("invalid tenant ID %q in prometheus.allowed_tenants", tenant)
		}
	}
	return nil
}
