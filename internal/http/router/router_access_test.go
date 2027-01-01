package router

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/http/handlers"
)

// openToMembers are the routes that change something and are open to everybody signed in, each
// with the reason. A new route that is neither here nor behind a gate fails the test below.
var openToMembers = map[string]string{
	"POST /api/v1/tokens/estimate":                       "a price calculator for visitors, changes nothing",
	"POST /api/v1/usage/report":                          "the apps report what was used with the person's own token",
	"POST /api/v1/usage/check":                           "asks whether a limit is reached, changes nothing",
	"POST /api/v1/credits/purchase-mix":                  "the person who asks for the credits pays them",
	"POST /api/v1/credits/{service}/purchase":            "the person who asks for the credits pays them",
	"POST /api/v1/credits/purchases/{intent_id}/confirm": "asks Treasury whether that payment arrived",
	"POST /api/v1/tenants/{tenant_id}/tokens/topup":      "the person who asks for the tokens pays them",
	"POST /api/v1/licences/activate":                     "the offline edition on a machine of the business",
	"POST /api/v1/licences/refresh":                      "the offline edition on a machine of the business",
}

var pathParam = regexp.MustCompile(`\{[^}]+\}`)

// A cashier belongs to the business and is refused on every route that changes its subscription,
// its billing or anything of the platform. The handlers are empty here, so a route without a gate
// shows itself by any other answer than 403.
func TestCashierChangesNothing(t *testing.T) {
	r := New(zap.NewNop(),
		&handlers.HealthHandler{}, &handlers.PlanHandler{}, &handlers.SubscriptionHandler{}, &handlers.FeatureHandler{},
		&handlers.UsageHandler{}, &handlers.ServiceChargeHandler{}, &handlers.BillingHandler{}, &handlers.PlatformHandler{},
		&handlers.RBACHandler{}, &handlers.WebhookHandler{}, &handlers.CustomAddonHandler{}, &handlers.CouponHandler{},
		&handlers.UsageAdminHandler{}, &handlers.CouponAdminHandler{}, &handlers.FeatureCatalogHandler{},
		&handlers.ProductActivationHandler{}, &handlers.EmailLicenseHandler{}, &handlers.RateLimitHandler{},
		&handlers.TokenWalletHandler{}, &handlers.CreditsHandler{}, &handlers.LicenceHandler{},
		&handlers.AgreementHandler{}, "", nil, nil, nil, nil)

	tenant := uuid.NewString()
	claims := &authclient.Claims{TenantID: tenant, Roles: []string{"cashier"}}
	checked, met := 0, map[string]bool{}
	err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions {
			return nil
		}
		// These carry the key of a service, checked in their own handler and tested there.
		if strings.Contains(route, "/s2s/") || strings.Contains(route, "/webhooks/") {
			return nil
		}
		route = strings.TrimSuffix(strings.ReplaceAll(route, "/*/", "/"), "/")
		name := method + " " + route
		if _, open := openToMembers[name]; open {
			met[name] = true
			return nil
		}
		checked++
		path := pathParam.ReplaceAllStringFunc(route, func(p string) string {
			if strings.HasPrefix(p, "{tenant") {
				return tenant
			}
			return uuid.NewString()
		})
		for _, p := range []string{path, path + "/"} {
			req := httptest.NewRequest(method, p, strings.NewReader("{}"))
			req = req.WithContext(authclient.ContextWithClaims(req.Context(), claims))
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code == http.StatusNotFound || w.Code == http.StatusMethodNotAllowed {
				continue // the same route with or without the last slash
			}
			if w.Code != http.StatusForbidden {
				t.Errorf("%s as a cashier: %d, want 403", name, w.Code)
			}
			return nil
		}
		t.Errorf("%s was not reached", name)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 40 {
		t.Errorf("only %d routes checked, the walk misses some", checked)
	}
	for name := range openToMembers {
		if !met[name] {
			t.Errorf("%s is listed as open but no longer exists", name)
		}
	}
}
