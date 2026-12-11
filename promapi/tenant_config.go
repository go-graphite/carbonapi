package promapi

import (
	"errors"
	"fmt"
	"regexp"
)

var tenantID = regexp.MustCompile(`^[a-zA-Z0-9!_.*'()-]{1,150}$`)

// ValidateAllowedTenants checks the explicit tenant scope for an HTTP frontend.
func ValidateAllowedTenants(tenants []string) error {
	if len(tenants) == 0 {
		return errors.New("prometheus.allowed_tenants must list at least one tenant")
	}
	for _, tenant := range tenants {
		if !tenantID.MatchString(tenant) || tenant == "." || tenant == ".." {
			return fmt.Errorf("invalid tenant ID %q in prometheus.allowed_tenants", tenant)
		}
	}
	return nil
}
