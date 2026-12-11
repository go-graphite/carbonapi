package http

import (
	"net/http"

	"github.com/go-graphite/carbonapi/cmd/carbonapi/config"
	"github.com/go-graphite/carbonapi/promapi"
	"github.com/go-graphite/carbonapi/zipper/types"
)

// RegisterPrometheus adds the Prometheus endpoints to the shared HTTP mux.
func RegisterPrometheus(mux *http.ServeMux, prefix string, cfg config.PrometheusConfig, groups []types.BackendServer) error {
	if !cfg.Enabled {
		return nil
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	api, err := promapi.NewWithOptions(cfg.Backends, cfg.AllowedTenants, groups, cfg.SplitQueriesByInterval, cfg.Discovery)
	if err != nil {
		return err
	}
	mux.HandleFunc(prefix+"/api/v1/query", api.Query)
	mux.HandleFunc(prefix+"/api/v1/query_range", api.QueryRange)
	api.RegisterDiscovery(mux, prefix)
	return nil
}
