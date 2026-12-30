package handlers

import (
	"encoding/json"
	"errors"
	"net/http"

	httpware "github.com/Bengo-Hub/httpware"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// purchaseAddOn answers POST /subscription for a tenant that already has a subscription
// (subscriptions.PurchaseAddOn):
//   - outcome "add_on" (201): the plan was added; the body carries add_on, breakdown, the full
//     subscription and, when something is due now, the payment to collect (intent_id +
//     initiate_url + amount, or authorization_url, or invoice_id + amount_due);
//   - outcome "main_plan" (200): the plan became the main plan through the plan change flow; the
//     body is the normal subscription response plus outcome, became_main_plan, reason and, when
//     something is due now, the same payment fields;
//   - outcome "covered" (409): the tenant already has everything in the plan.
//
// Any other conflict is a 409 with error and reason, never a 500.
func (h *SubscriptionHandler) purchaseAddOn(w http.ResponseWriter, r *http.Request, in subscriptions.CreateInput) {
	h.takePlan(w, r, subscriptions.AddOnInput{
		TenantID:        in.TenantID,
		PlanCode:        in.PlanCode,
		BillingCycle:    in.BillingCycle,
		RequestedBy:     actingUserID(r),
		ByPlatform:      httpware.IsPlatformOwner(r.Context()),
		TermsVersion:    in.TermsVersion,
		TermsAccepted:   in.TermsAccepted,
		TermsAcceptedBy: in.TermsAcceptedBy,
	})
}

// takePlan runs a plan request of a subscribed business and answers as purchaseAddOn describes.
func (h *SubscriptionHandler) takePlan(w http.ResponseWriter, r *http.Request, in subscriptions.AddOnInput) {
	res, err := h.service.PurchaseAddOn(r.Context(), in)
	if err != nil {
		h.respondAddOnError(w, in.TenantID, err)
		return
	}
	h.invalidate(r, in.TenantID)

	if res.Outcome == subscriptions.AddOnOutcomeMainPlan {
		body := map[string]any{}
		merge := func(part any) {
			raw, _ := json.Marshal(part)
			_ = json.Unmarshal(raw, &body)
		}
		if res.AddOnPayment != nil {
			merge(res.AddOnPayment)
		}
		merge(res.Subscription)
		body["outcome"] = res.Outcome
		body["became_main_plan"] = true
		body["reason"] = res.Reason
		h.respondWithJSON(w, http.StatusOK, body)
		return
	}
	h.respondWithJSON(w, http.StatusCreated, res)
}

func (h *SubscriptionHandler) respondAddOnError(w http.ResponseWriter, tenantID uuid.UUID, err error) {
	if ce, ok := subscriptions.AsConflictError(err); ok {
		body := map[string]any{"error": ce.Message, "reason": ce.Reason}
		if ce.Reason == subscriptions.ConflictReasonCovered {
			body["outcome"] = subscriptions.AddOnOutcomeCovered
		}
		h.respondWithJSON(w, http.StatusConflict, body)
		return
	}
	if errors.Is(err, subscriptions.ErrPlanNotFound) || errors.Is(err, subscriptions.ErrAddOnNotFound) {
		h.respondWithError(w, http.StatusNotFound, err.Error())
		return
	}
	// Plan change, trial and concurrency errors keep the mapping the change-plan endpoint uses.
	h.respondPlanScheduleError(w, tenantID, err)
}

// RemoveAddOn godoc
// @Summary Remove an add-on at the end of the period
// @Description Marks a self-service add-on to end at the main subscription's renewal: the renewal
// @Description invoice leaves it out and it switches off when that renewal is paid. Asking for the
// @Description same plan again before then keeps it.
// @Tags Subscriptions
// @Produce json
// @Security BearerAuth
// @Param product_code path string true "Product code of the add-on (e.g. marketflow)"
// @Success 200 {object} subscriptions.SubscriptionResult
// @Failure 404 {object} map[string]string
// @Failure 409 {object} map[string]string
// @Router /subscription/add-ons/{product_code} [delete]
func (h *SubscriptionHandler) RemoveAddOn(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := callerTenantID(r)
	if !ok {
		h.respondWithError(w, http.StatusBadRequest, "tenant_id required")
		return
	}
	h.removeAddOn(w, r, tenantID, chi.URLParam(r, "product_code"))
}

func (h *SubscriptionHandler) removeAddOn(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID, productCode string) {
	if productCode == "" {
		h.respondWithError(w, http.StatusBadRequest, "product_code is required")
		return
	}
	res, err := h.service.CancelAddOnAtPeriodEnd(r.Context(), tenantID, productCode, actingUserID(r))
	if err != nil {
		if subscriptions.IsExemptErr(err) {
			h.respondWithJSON(w, http.StatusOK, demoBypasResponse(tenantID.String()))
			return
		}
		h.log.Warn("remove add-on failed", zap.String("tenant_id", tenantID.String()), zap.String("product_code", productCode), zap.Error(err))
		h.respondAddOnError(w, tenantID, err)
		return
	}
	h.invalidate(r, tenantID)
	h.respondWithJSON(w, http.StatusOK, res)
}
