package promapi

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// BuildInfo is the Prometheus-compatible identity advertised to API clients.
type BuildInfo struct {
	Application string            `json:"application" mapstructure:"application"`
	Version     string            `json:"version" mapstructure:"version"`
	Revision    string            `json:"revision" mapstructure:"revision"`
	Branch      string            `json:"branch" mapstructure:"branch"`
	GoVersion   string            `json:"goVersion" mapstructure:"go_version"`
	Features    BuildInfoFeatures `json:"features" mapstructure:"features"`
}

// BuildInfoFeatures holds the feature values advertised by buildinfo.
type BuildInfoFeatures struct {
	RulerConfigAPI        string `json:"ruler_config_api,omitempty" mapstructure:"ruler_config_api"`
	AlertmanagerConfigAPI string `json:"alertmanager_config_api,omitempty" mapstructure:"alertmanager_config_api"`
	QuerySharding         string `json:"query_sharding,omitempty" mapstructure:"query_sharding"`
	FederatedRules        string `json:"federated_rules,omitempty" mapstructure:"federated_rules"`
}

func (info BuildInfo) defaults() BuildInfo {
	if info.Application == "" {
		info.Application = "Grafana Mimir"
	}
	if info.Version == "" {
		info.Version = "3.0.1"
	}
	return info
}

// RegisterControl mounts build information and cardinality alongside the
// existing direct-querier and frontend query routes.
func (a *API) RegisterControl(mux *http.ServeMux, prefix string) {
	direct := prefix + "/api/v1/"
	frontend := prefix + "/prometheus/api/v1/"
	mux.HandleFunc(direct+"status/buildinfo", a.serveBuildInfo)
	mux.HandleFunc(frontend+"status/buildinfo", a.serveBuildInfo)
	mux.HandleFunc(prefix+"/alertmanager/api/v1/status/buildinfo", a.alertmanagerBuildInfo)
	for _, endpoint := range []string{"label_names", "label_values", "active_series", "active_native_histogram_metrics"} {
		mux.HandleFunc(direct+"cardinality/"+endpoint, a.cardinalityHandler(endpoint, false))
		mux.HandleFunc(frontend+"cardinality/"+endpoint, a.cardinalityHandler(endpoint, true))
	}
}

func (a *API) serveBuildInfo(w http.ResponseWriter, r *http.Request) {
	if prometheusMethod(w, r, true) {
		writeFrontendResponse(w, r, a.writeBuildInfo)
	}
}

func (a *API) writeBuildInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, response{Status: "success", Data: a.buildInfo}, true)
}

func (a *API) alertmanagerBuildInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		a.serveBuildInfo(w, r)
		return
	}
	writeFrontendResponse(w, r, func(w http.ResponseWriter, r *http.Request) {
		if _, ok := a.controlTenant(w, r); ok {
			http.Error(w, "route not supported by distributor", http.StatusNotFound)
		}
	})
}

// ValidateTenantID checks the tenant ID syntax accepted by the HTTP API.
func ValidateTenantID(tenant string) error {
	if len(tenant) == 0 || tenant == "." || tenant == ".." {
		return fmt.Errorf("tenant ID '%s' is unsafe", tenant)
	}
	if len(tenant) > 150 {
		return fmt.Errorf("tenant ID '%s' is too long: max length is 150", tenant)
	}
	for i := 0; i < len(tenant); i++ {
		c := tenant[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.ContainsRune("!_.*'()-", rune(c))) {
			return fmt.Errorf("tenant ID '%s' contains unsupported character '%c'", tenant, c)
		}
	}
	return nil
}

func (a *API) controlTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	if tenant, ok := a.authorizedTenant(r); ok {
		return tenant, true
	}
	values := r.Header.Values(TenantHeader)
	if len(values) == 0 || len(values) == 1 && values[0] == "" {
		writeMissingTenant(w, r)
		return "", false
	}
	if len(values) != 1 {
		writeUnauthorized(w)
		return "", false
	}
	ids := strings.Split(values[0], "|")
	for _, id := range ids {
		if err := ValidateTenantID(id); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return "", false
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) != 1 {
		http.Error(w, fmt.Sprintf("too many tenant IDs present in the request. max: 1 actual: %d", len(ids)), http.StatusUnprocessableEntity)
		return "", false
	}
	if _, ok := a.tenants[ids[0]]; !ok {
		writeUnauthorized(w)
		return "", false
	}
	return ids[0], true
}
