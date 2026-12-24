package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// Only a service, a platform owner or an admin of the tenant in the path may manage its RBAC.
func TestRequireTenantRBACAdmin(t *testing.T) {
	tenant := uuid.New()
	other := uuid.New()
	cases := []struct {
		name   string
		claims *authclient.Claims
		want   int
	}{
		{"no claims", nil, http.StatusForbidden},
		{"member of another tenant with admin", &authclient.Claims{TenantID: other.String(), Roles: []string{"admin"}}, http.StatusForbidden},
		{"same tenant, not an admin", &authclient.Claims{TenantID: tenant.String(), Roles: []string{"cashier"}}, http.StatusForbidden},
		{"same tenant admin", &authclient.Claims{TenantID: tenant.String(), Roles: []string{"admin"}}, http.StatusOK},
		{"platform owner", &authclient.Claims{TenantID: other.String(), IsPlatformOwner: true}, http.StatusOK},
		{"service account", &authclient.Claims{IsService: true}, http.StatusOK},
		// A tenant's own App key (auth-api service "tenant") is a service caller too, but not a
		// trusted one: it never manages RBAC, its own tenant's or another's (25 December 2026).
		{"tenant App key of another tenant", &authclient.Claims{TenantID: other.String(), IsService: true, ServiceName: "tenant", Roles: []string{"service"}}, http.StatusForbidden},
		{"tenant App key of this tenant", &authclient.Claims{TenantID: tenant.String(), IsService: true, ServiceName: "tenant", Roles: []string{"service"}}, http.StatusForbidden},
		{"platform App key", &authclient.Claims{TenantID: other.String(), IsService: true, ServiceName: "platform", IsPlatformOwner: true}, http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := chi.NewRouter()
			r.Route("/tenants/{tenant}/rbac", func(r chi.Router) {
				r.Use(requireTenantRBACAdmin)
				r.Get("/assignments", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			})
			req := httptest.NewRequest(http.MethodGet, "/tenants/"+tenant.String()+"/rbac/assignments", nil)
			if c.claims != nil {
				req = req.WithContext(authclient.ContextWithClaims(context.Background(), c.claims))
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != c.want {
				t.Fatalf("got %d, want %d", w.Code, c.want)
			}
		})
	}
}
