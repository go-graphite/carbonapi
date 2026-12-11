package http

import (
	"net/http"

	"github.com/go-graphite/carbonapi/cmd/carbonapi/config"
	"github.com/go-graphite/carbonapi/promapi"
	"github.com/go-graphite/carbonapi/zipper/types"
	"github.com/gorilla/handlers"
)

// RegisterPrometheus adds the Prometheus endpoints to the supplied HTTP mux.
func RegisterPrometheus(mux *http.ServeMux, prefix string, cfg config.PrometheusConfig, groups []types.BackendServer) error {
	if !cfg.Enabled {
		return nil
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	api, err := promapi.NewWithFrontendOptions(cfg.Backends, cfg.AllowedTenants, groups, cfg.SplitQueriesByInterval, cfg.Discovery, cfg.QueryLimits, cfg.Frontend)
	if err != nil {
		return err
	}
	api.RegisterQueries(mux, prefix)
	api.RegisterDiscovery(mux, prefix)
	api.RegisterControl(mux, prefix)
	return nil
}

// WithPrometheus dispatches registered API routes ahead of the Graphite mux.
// The existing listener middleware continues to own all Graphite responses.
func WithPrometheus(graphite http.Handler, mux *http.ServeMux) http.Handler {
	prometheus := handlers.ProxyHeaders(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern != "" {
			prometheus.ServeHTTP(w, r)
			return
		}
		graphite.ServeHTTP(w, r)
	})
}
