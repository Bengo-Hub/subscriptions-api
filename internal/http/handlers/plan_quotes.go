package handlers

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// GetPlanQuotes godoc
// @Summary Price every plan for the current business
// @Description What taking each public plan would do to the subscription (upgrade, add-on, already
// @Description included, sold by quote), the monthly bill after it and the amount due now. The list is
// @Description empty for a business without a subscription. Amounts are before VAT.
// @Tags Subscriptions
// @Produce json
// @Security BearerAuth
// @Success 200 {object} subscriptions.PlanQuotes
// @Failure 400 {object} map[string]string
// @Router /subscription/plan-quotes [get]
func (h *SubscriptionHandler) GetPlanQuotes(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := callerTenantID(r)
	if !ok {
		h.respondWithError(w, http.StatusBadRequest, "tenant_id required")
		return
	}
	h.respondPlanQuotes(w, r, tenantID)
}

// AdminGetPlanQuotes is GetPlanQuotes for the business the platform owner opened.
func (h *SubscriptionHandler) AdminGetPlanQuotes(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := pathTenantID(r)
	if !ok {
		h.respondWithError(w, http.StatusBadRequest, "invalid tenant_id")
		return
	}
	h.respondPlanQuotes(w, r, tenantID)
}

func (h *SubscriptionHandler) respondPlanQuotes(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	quotes, err := h.service.QuotePlans(r.Context(), tenantID)
	if err != nil {
		h.log.Error("plan quotes failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		h.respondWithError(w, http.StatusInternalServerError, "The plan prices cannot be shown now. Try again in a moment.")
		return
	}
	h.respondWithJSON(w, http.StatusOK, quotes)
}

// AdminTakePlan godoc
// @Summary Take a plan for a business (platform owner)
// @Description The same request a company admin makes on the plans page, with the same rules and
// @Description prices: the plan becomes the main plan or goes on top as an add-on. bill_now false bills
// @Description nothing for the rest of the current period; the coming renewal bills it as usual.
// @Tags Platform
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 409 {object} map[string]string
// @Router /admin/tenants/{tenant_id}/plans [post]
func (h *SubscriptionHandler) AdminTakePlan(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := pathTenantID(r)
	if !ok {
		h.respondWithError(w, http.StatusBadRequest, "invalid tenant_id")
		return
	}
	var body struct {
		PlanCode string `json:"plan_code"`
		BillNow  *bool  `json:"bill_now"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PlanCode == "" {
		h.respondWithError(w, http.StatusBadRequest, "plan_code is required")
		return
	}
	// ByPlatform stays off: it would move the main plan at once with no charge. This request follows
	// the rules a company admin gets.
	h.takePlan(w, r, subscriptions.AddOnInput{
		TenantID:         tenantID,
		PlanCode:         body.PlanCode,
		RequestedBy:      actingUserID(r),
		FreeUntilRenewal: body.BillNow != nil && !*body.BillNow,
	})
}

// AdminRemoveAddOn ends an add-on of a business at the coming renewal (platform owner).
func (h *SubscriptionHandler) AdminRemoveAddOn(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := pathTenantID(r)
	if !ok {
		h.respondWithError(w, http.StatusBadRequest, "invalid tenant_id")
		return
	}
	h.removeAddOn(w, r, tenantID, chi.URLParam(r, "product_code"))
}
