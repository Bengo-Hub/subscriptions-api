package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	httpware "github.com/Bengo-Hub/httpware"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

type upgradeLicenseInput struct {
	PlanCode  string `json:"plan_code"`
	ReturnURL string `json:"return_url"`
}

// UpgradeEmailLicense handles PUT /api/v1/email/licenses/{id}/upgrade.
// A move that costs nothing (a downgrade, same price) applies at once and
// returns the licence. A dearer plan returns 200 with status
// "payment_required", the prorated amount and the Treasury intent; the plan
// changes and license.upgraded is published only once that payment settles.
func (h *EmailLicenseHandler) UpgradeEmailLicense(w http.ResponseWriter, r *http.Request) {
	if !h.requireEmailAdmin(w, r) {
		return
	}
	licenseID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid license id"})
		return
	}
	tenantID, ok := h.tenantID(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "tenant context required"})
		return
	}
	var in upgradeLicenseInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.PlanCode == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "plan_code is required"})
		return
	}

	res, err := h.subSvc.UpgradeEmailLicense(r.Context(), tenantID, licenseID, in.PlanCode, in.ReturnURL, time.Now().UTC())
	if err != nil {
		h.writeLicenseError(w, "upgrade email license failed", err)
		return
	}
	if res.PaymentRequired {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":    "payment_required",
			"plan_code": in.PlanCode,
			"amount":    res.Amount,
			"currency":  "KES",
			"intent":    res.Intent,
		})
		return
	}
	writeJSON(w, http.StatusOK, res.License)
}

// UnsuspendEmailLicense handles PUT /api/v1/email/licenses/{id}/unsuspend and
// publishes license.reactivated. A tenant admin may lift a manual suspension;
// an abuse suspension needs the platform owner; a billing suspension is lifted
// by paying the renewal.
func (h *EmailLicenseHandler) UnsuspendEmailLicense(w http.ResponseWriter, r *http.Request) {
	if !h.requireEmailAdmin(w, r) {
		return
	}
	licenseID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid license id"})
		return
	}
	tenantID, ok := h.tenantID(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "tenant context required"})
		return
	}
	updated, err := h.subSvc.UnsuspendEmailLicense(r.Context(), tenantID, licenseID, httpware.IsPlatformOwner(r.Context()), time.Now().UTC())
	if err != nil {
		h.writeLicenseError(w, "unsuspend email license failed", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// QuoteEmailLicenseUpgrade handles GET /api/v1/email/licenses/{id}/upgrade-quote?plan_code=X: the
// prorated charge UpgradeEmailLicense would ask for, so the plan picker can show it before the
// tenant commits. Nothing is created.
func (h *EmailLicenseHandler) QuoteEmailLicenseUpgrade(w http.ResponseWriter, r *http.Request) {
	if !h.requireEmailAdmin(w, r) {
		return
	}
	licenseID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid license id"})
		return
	}
	planCode := r.URL.Query().Get("plan_code")
	if planCode == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "plan_code is required"})
		return
	}
	tenantID, ok := h.tenantID(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "tenant context required"})
		return
	}
	quote, err := h.subSvc.QuoteEmailLicenseUpgrade(r.Context(), tenantID, licenseID, planCode, time.Now().UTC())
	if err != nil {
		h.writeLicenseError(w, "quote email license upgrade failed", err)
		return
	}
	writeJSON(w, http.StatusOK, quote)
}

type licenseAutoRenewInput struct {
	AutoRenew *bool `json:"auto_renew"`
}

// SetEmailLicenseAutoRenew handles PUT /api/v1/email/licenses/{id}/auto-renew with
// {"auto_renew": bool}. Off stops the seat being billed again; it keeps working to its paid-through
// date and then follows the usual grace and suspension.
func (h *EmailLicenseHandler) SetEmailLicenseAutoRenew(w http.ResponseWriter, r *http.Request) {
	if !h.requireEmailAdmin(w, r) {
		return
	}
	licenseID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid license id"})
		return
	}
	var in licenseAutoRenewInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.AutoRenew == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "auto_renew (true or false) is required"})
		return
	}
	tenantID, ok := h.tenantID(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "tenant context required"})
		return
	}
	updated, err := h.subSvc.SetEmailLicenseAutoRenew(r.Context(), tenantID, licenseID, *in.AutoRenew)
	if err != nil {
		h.writeLicenseError(w, "set email license auto-renew failed", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// writeLicenseError maps the licence lifecycle errors to HTTP answers.
func (h *EmailLicenseHandler) writeLicenseError(w http.ResponseWriter, logMsg string, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, subscriptions.ErrEmailLicenseNotFound):
		status = http.StatusNotFound
	case errors.Is(err, subscriptions.ErrUnknownEmailPlan),
		errors.Is(err, subscriptions.ErrEmailAssignInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, subscriptions.ErrEmailAssignConflict):
		status = http.StatusConflict
	case errors.Is(err, subscriptions.ErrEmailMailServerUnavailable):
		// The cause stays in the log; the caller gets the plain message.
		h.log.Warn(logMsg, zap.Error(err))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": subscriptions.ErrEmailMailServerUnavailable.Error()})
		return
	case errors.Is(err, subscriptions.ErrEmailUnassignForbidden):
		status = http.StatusForbidden
	case errors.Is(err, subscriptions.ErrEmailLicenseEnded),
		errors.Is(err, subscriptions.ErrEmailLicenseNotSuspended),
		errors.Is(err, subscriptions.ErrEmailLicenseUnpaid),
		errors.Is(err, subscriptions.ErrEmailLicenseNotActive):
		status = http.StatusConflict
	case errors.Is(err, subscriptions.ErrEmailUnsuspendForbidden),
		errors.Is(err, subscriptions.ErrEmailSuspendReasonForbidden):
		status = http.StatusForbidden
	}
	if status == http.StatusInternalServerError {
		h.log.Error(logMsg, zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error, try again shortly"})
		return
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}
