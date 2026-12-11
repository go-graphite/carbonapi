package http

import (
	"net/http"

	"github.com/go-graphite/carbonapi/cmd/carbonapi/config"
	"github.com/go-graphite/carbonapi/promapi"
	"github.com/go-graphite/carbonapi/zipper/types"
)

// RegisterPrometheus adds the instant-query endpoint to the shared HTTP mux.
func RegisterPrometheus(mux *http.ServeMux, prefix string, cfg config.PrometheusConfig, groups []types.BackendServer) error {
	if !cfg.Enabled {
		return nil
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	api, err := promapi.New(cfg.Backends, cfg.AllowedTenants, groups)
	if err != nil {
		return err
	}
	mux.HandleFunc(prefix+"/api/v1/query", api.Query)
	return nil
}
