package handlers

import authclient "github.com/Bengo-Hub/shared-auth-client"

// tenantAppService is the service auth-api's key validation returns for a tenant's own App key
// (its App type). A platform App returns "platform" and carries the superuser role.
const tenantAppService = "tenant"

// trustedService reports an internal service caller, the only kind that may act for any tenant or
// skip the tenant RBAC check. Every App key auth-api validates is a service caller, a tenant's own
// included, and that one acts for its own tenant only: before 25 December 2026 The Nook's site key
// could read and change other tenants' subscriptions here. Same rule as auth-client v0.22
// Claims.TrustedService; switch to it when this service moves past auth-client v0.15.1.
func trustedService(c *authclient.Claims) bool {
	return c != nil && c.IsService && c.ServiceName != tenantAppService
}
