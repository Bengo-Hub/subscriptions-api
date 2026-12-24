package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"
)

// 25 December 2026: every App key is a service caller, so The Nook's site key could name any
// tenant in a body or path. A tenant's own App key acts for its own tenant only.
func TestTenantAppKeyStaysInItsTenant(t *testing.T) {
	own, other := uuid.New(), uuid.New()
	allowed := func(c *authclient.Claims, body uuid.UUID) bool {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r = r.WithContext(authclient.ContextWithClaims(r.Context(), c))
		return bodyTenantAllowed(r, body)
	}
	tenantApp := &authclient.Claims{TenantID: own.String(), IsService: true, ServiceName: "tenant", Roles: []string{"service"}}
	if allowed(tenantApp, other) {
		t.Fatal("a tenant's App key must not name another tenant")
	}
	if !allowed(tenantApp, own) {
		t.Fatal("a tenant's App key acts for its own tenant")
	}
	internal := &authclient.Claims{IsService: true, ServiceName: "auth-api"}
	if !allowed(internal, other) {
		t.Fatal("an internal service names the tenant it acts for")
	}
	platform := &authclient.Claims{TenantID: uuid.NewString(), IsService: true, ServiceName: "platform", IsPlatformOwner: true}
	if !allowed(platform, other) {
		t.Fatal("a platform key names the tenant it acts for")
	}
	if trustedService(nil) || trustedService(tenantApp) || !trustedService(internal) {
		t.Fatal("trustedService")
	}
}

// Every tenant's expiring plans are for notifications' expiry warnings and platform owners only.
func TestListExpiringIsNotForTenants(t *testing.T) {
	h := &SubscriptionHandler{}
	status := func(c *authclient.Claims) int {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/subscriptions/expiring?days=7", nil)
		if c != nil {
			r = r.WithContext(authclient.ContextWithClaims(r.Context(), c))
		}
		w := httptest.NewRecorder()
		h.ListExpiring(w, r)
		return w.Code
	}
	for name, c := range map[string]*authclient.Claims{
		"no claims":        nil,
		"tenant user":      {TenantID: uuid.NewString(), Roles: []string{"admin"}},
		"tenant App key":   {TenantID: uuid.NewString(), IsService: true, ServiceName: "tenant", Roles: []string{"service"}},
		"tenant superuser": {TenantID: uuid.NewString(), Roles: []string{"superuser"}},
	} {
		if got := status(c); got != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, got)
		}
	}
}
