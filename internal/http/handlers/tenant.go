package handlers

import (
	"net/http"

	"github.com/Bengo-Hub/httpware"
)

// resolveTenantID extracts the target tenant ID string from the request.
//
// Platform owners: X-Tenant-ID header / ?tenantId= param are OPTIONAL.
// When present they select which tenant to manage; when absent the request is
// treated as platform-wide and "" is returned.
//
// Regular tenants: the tenant TenantV2 resolved and checked against the token; the
// X-Tenant-ID header is never read directly for them.
func resolveTenantID(r *http.Request) string {
	ctx := r.Context()

	if httpware.IsPlatformOwner(ctx) {
		// Header override (subscriptions-ui apiClient injects X-Tenant-ID when a
		// tenant is selected in the platform admin top-nav filter)
		if h := r.Header.Get("X-Tenant-ID"); h != "" {
			return h
		}
		// Legacy query-param override
		if q := r.URL.Query().Get("tenantId"); q != "" {
			return q
		}
		return ""
	}

	// Regular tenant: the tenant TenantV2 resolved from the token. The raw X-Tenant-ID header is
	// never trusted here; it was safe only because the enforced TenantV2 happens to run first
	// (audit 2026-12-02).
	return httpware.GetTenantID(ctx)
}

// resolveOwnTenantID is resolveTenantID for the endpoints that are always about one business (its
// credits, its usage): a platform owner who selected no tenant gets their own (owner, 2026-12-05:
// MarketFlow's header credits ring and usage card answered 400 "tenant_id required" for the
// platform team). Platform-wide endpoints keep using resolveTenantID, where "" means all tenants.
func resolveOwnTenantID(r *http.Request) string {
	if id := resolveTenantID(r); id != "" {
		return id
	}
	return httpware.GetTenantID(r.Context())
}
