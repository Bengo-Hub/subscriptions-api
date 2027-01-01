package handlers

import (
	"net/http"

	authclient "github.com/Bengo-Hub/shared-auth-client"
)

// A token says which business somebody belongs to, and everybody the business knows carries one:
// its cashiers, its students, the customers of its online shop. So belonging to a business is
// enough to read its subscription, and never enough to change what it has or owes. The gates below
// decide who may. Buying credits stays open to everybody signed in, because the person who
// asks for it pays it on the spot.

// planManagerRoles may change the plan, the add-ons, the billing period and the settings of their
// own business, and agree to charges beyond the plan.
var planManagerRoles = append([]string{"owner"}, tenantAdminRoles...)

// billingManagerRoles may also decide how the business pays: the saved card, the M-Pesa standing
// order, automatic top-ups and coupons.
var billingManagerRoles = append([]string{"finance_admin", "finance_manager", "accountant"}, planManagerRoles...)

// Permissions that give a role outside the lists above the same right.
const (
	SubscriptionsManagePermission = "subscriptions.subscriptions.manage"
	BillingManagePermission       = "subscriptions.billing.manage"
)

// PlanManagersOnly lets through an admin or owner of the business, the platform owner and our own
// services.
func PlanManagersOnly(next http.Handler) http.Handler {
	return onlyRoles(next, planManagerRoles, SubscriptionsManagePermission,
		"Only an admin of the business can change its subscription. Ask an admin to sign in and do it.")
}

// BillingManagersOnly lets through the same people and those who look after the money.
func BillingManagersOnly(next http.Handler) http.Handler {
	return onlyRoles(next, billingManagerRoles, BillingManagePermission,
		"Only an admin or the finance lead of the business can change how it pays. Ask one of them to sign in and do it.")
}

// ServicesOnly lets through our own services and the platform owner: a token is spent or given back
// by the service that used it, never by somebody of the business.
func ServicesOnly(next http.Handler) http.Handler {
	return onlyRoles(next, nil, "", "Only a Codevertex service can do this.")
}

func onlyRoles(next http.Handler, roles []string, permission, refusal string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, ok := authclient.ClaimsFromContext(r.Context())
		if !ok || !mayManage(claims, roles, permission) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": refusal, "code": "not_admin"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// mayManage decides on the token alone. A business's own App key is a service caller too, but it
// belongs to a website or a till, so it never changes the subscription.
func mayManage(claims *authclient.Claims, roles []string, permission string) bool {
	if claims == nil {
		return false
	}
	if claims.IsPlatformOwner || trustedService(claims) {
		return true
	}
	if claims.IsService {
		return false
	}
	return (len(roles) > 0 && claims.HasAnyRole(roles...)) || (permission != "" && claims.HasPermission(permission))
}
