package promapi

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
)

const tenantLabel = "__tenant_id__"
const originalTenantLabel = "original_" + tenantLabel

// Authorize the complete scope before issuing any reads. Only discovery
// accepts multiple tenants, and only when its federation cap is configured.
func (a *API) discoveryTenants(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	if tenant, ok := a.authorizedTenant(r); ok {
		return []string{tenant}, true
	}
	values := r.Header.Values(TenantHeader)
	cap := a.discovery.TenantFederationMaxTenants
	if cap == 0 || len(values) != 1 || !strings.Contains(values[0], "|") {
		writeUnauthorized(w)
		return nil, false
	}
	tenants := strings.Split(values[0], "|")
	for _, tenant := range tenants {
		if _, ok := a.tenants[tenant]; !ok {
			writeUnauthorized(w)
			return nil, false
		}
	}
	slices.Sort(tenants)
	tenants = slices.Compact(tenants)
	if len(tenants) > cap {
		writeQueryError(w, fmt.Errorf("too many tenant IDs present in the request. max: %d actual: %d", cap, len(tenants)))
		return nil, false
	}
	return tenants, true
}

// Match virtual tenant labels before fanout. The original source label is
// independent of tenant eligibility and stays a storage-side predicate.
func federationMatchers(ms []*labels.Matcher) (tenantMatchers, backendMatchers []*labels.Matcher) {
	backendMatchers = make([]*labels.Matcher, 0, len(ms))
	for _, m := range ms {
		switch m.Name {
		case tenantLabel:
			tenantMatchers = append(tenantMatchers, m)
		case originalTenantLabel:
			renamed := *m
			renamed.Name = tenantLabel
			backendMatchers = append(backendMatchers, &renamed)
		default:
			backendMatchers = append(backendMatchers, m)
		}
	}
	return tenantMatchers, backendMatchers
}

func eligibleTenant(tenant string, ms []*labels.Matcher) bool {
	for _, m := range ms {
		if !m.Matches(tenant) {
			return false
		}
	}
	return true
}

func withTenantLabel(ls labels.Labels, tenant string) labels.Labels {
	builder := labels.NewBuilder(ls)
	if ls.Has(tenantLabel) {
		builder.Set(originalTenantLabel, ls.Get(tenantLabel))
	}
	builder.Set(tenantLabel, tenant)
	return builder.Labels()
}
