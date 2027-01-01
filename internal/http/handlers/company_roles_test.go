package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"
)

// Who may change the plan of a business, and who may change how it pays.
func TestCompanyRoleGates(t *testing.T) {
	tenant := uuid.NewString()
	person := func(roles ...string) *authclient.Claims { return &authclient.Claims{TenantID: tenant, Roles: roles} }
	cases := []struct {
		name          string
		claims        *authclient.Claims
		plan, billing int
	}{
		{"nobody signed in", nil, http.StatusForbidden, http.StatusForbidden},
		{"no role", person(), http.StatusForbidden, http.StatusForbidden},
		{"customer of the online shop", person("customer"), http.StatusForbidden, http.StatusForbidden},
		{"cashier", person("cashier"), http.StatusForbidden, http.StatusForbidden},
		{"manager of an outlet", person("manager"), http.StatusForbidden, http.StatusForbidden},
		{"accountant", person("accountant"), http.StatusForbidden, http.StatusOK},
		{"finance manager", person("cashier", "finance_manager"), http.StatusForbidden, http.StatusOK},
		{"admin", person("admin"), http.StatusOK, http.StatusOK},
		{"superuser", person("superuser"), http.StatusOK, http.StatusOK},
		{"owner", person("owner"), http.StatusOK, http.StatusOK},
		{"given the permission for plans", &authclient.Claims{TenantID: tenant, Permissions: []string{SubscriptionsManagePermission}}, http.StatusOK, http.StatusForbidden},
		{"given the permission for billing", &authclient.Claims{TenantID: tenant, Permissions: []string{BillingManagePermission}}, http.StatusForbidden, http.StatusOK},
		{"platform owner", &authclient.Claims{TenantID: uuid.NewString(), IsPlatformOwner: true}, http.StatusOK, http.StatusOK},
		{"our own service", &authclient.Claims{IsService: true}, http.StatusOK, http.StatusOK},
		// The site key of a business carries an admin role when somebody typed one on it.
		{"App key of the business", &authclient.Claims{TenantID: tenant, IsService: true, ServiceName: tenantAppService, Roles: []string{"admin"}}, http.StatusForbidden, http.StatusForbidden},
	}
	gates := map[string]func(http.Handler) http.Handler{"plan": PlanManagersOnly, "billing": BillingManagersOnly, "services": ServicesOnly}
	done := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			services := http.StatusForbidden
			if c.claims != nil && (c.claims.IsPlatformOwner || trustedService(c.claims)) {
				services = http.StatusOK
			}
			for gate, want := range map[string]int{"plan": c.plan, "billing": c.billing, "services": services} {
				h := gates[gate](done)
				req := httptest.NewRequest(http.MethodPost, "/", nil)
				if c.claims != nil {
					req = req.WithContext(authclient.ContextWithClaims(req.Context(), c.claims))
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Code != want {
					t.Errorf("%s: got %d, want %d", gate, w.Code, want)
				}
			}
		})
	}
}
