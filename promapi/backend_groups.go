//go:build !promreader

package promapi

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-graphite/carbonapi/zipper/types"
)

func selectBackends(urls []string, groups []types.BackendServer) ([]backend, error) {
	clients := make(map[string]*http.Client)
	for _, group := range groups {
		provider, ok := group.(interface{ PrometheusHTTPClient() *http.Client })
		if !ok {
			continue
		}
		client := *provider.PrometheusHTTPClient()
		// Tenant headers and request bodies belong to the configured endpoint.
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		for _, address := range group.Backends() {
			key := strings.TrimRight(address, "/")
			if _, ok := clients[key]; ok {
				clients[key] = nil // Ambiguous transport settings for this URL.
			} else {
				clients[key] = &client
			}
		}
	}
	backends := make([]backend, 0, len(urls))
	for _, address := range urls {
		base := strings.TrimRight(address, "/")
		client, ok := clients[base]
		if !ok {
			return nil, fmt.Errorf("prometheus backend %q is not a configured v2 or v3 upstream", base)
		}
		if client == nil {
			return nil, fmt.Errorf("prometheus backend %q matches multiple upstreams", base)
		}
		backends = append(backends, newBackend(base, client, len(backends)))
	}
	return backends, nil
}

// New binds the enabled endpoints to explicit upstream URLs and tenant IDs.
func New(urls, tenants []string, groups []types.BackendServer) (*API, error) {
	return NewWithSplitInterval(urls, tenants, groups, 0)
}

// NewWithSplitInterval enables range splitting at the supplied interval. Zero uses whole queries.
func NewWithSplitInterval(urls, tenants []string, groups []types.BackendServer, splitInterval time.Duration) (*API, error) {
	return NewWithOptions(urls, tenants, groups, splitInterval, DiscoveryOptions{})
}

// NewWithOptions configures the optional discovery controls alongside range splitting.
func NewWithOptions(urls, tenants []string, groups []types.BackendServer, splitInterval time.Duration, discovery DiscoveryOptions) (*API, error) {
	return NewWithQueryLimits(urls, tenants, groups, splitInterval, discovery, QueryLimits{})
}

// NewWithQueryLimits also applies operator-supplied query ceilings.
func NewWithQueryLimits(urls, tenants []string, groups []types.BackendServer, splitInterval time.Duration, discovery DiscoveryOptions, limits QueryLimits) (*API, error) {
	return NewWithFrontendOptions(urls, tenants, groups, splitInterval, discovery, limits, FrontendOptions{})
}

// NewWithFrontendOptions configures the Prometheus frontend's scheduling and reuse budgets.
func NewWithFrontendOptions(urls, tenants []string, groups []types.BackendServer, splitInterval time.Duration, discovery DiscoveryOptions, limits QueryLimits, frontend FrontendOptions) (*API, error) {
	return newWithBackends(tenants, splitInterval, discovery, limits, frontend, func() ([]backend, error) {
		return selectBackends(urls, groups)
	})
}
