package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	httpware "github.com/Bengo-Hub/httpware"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// Service-to-service email routes for the webmail admin console (mail-ui /admin, Phase 3 of the
// 2026-11-30 mail plan). mail-ui signs its admins in with Codevertex SSO, decides who is a tenant
// admin and who is the platform owner, and passes the tenant here with INTERNAL_SERVICE_KEY. These
// routes sit outside RequireAuth (which checks auth-api client keys, not the internal key), so the
// key is checked in each handler.

func (h *EmailLicenseHandler) requireServiceKey(w http.ResponseWriter, r *http.Request) bool {
	if httpware.ValidServiceKey(r, h.internalAPIKey) {
		return true
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid or missing service key"})
	return false
}

// GetEmailMailScope handles GET /api/v1/s2s/email/tenants/{tenantID}/mail-scope: the tenant's
// verified domains and the addresses its licences hold.
func (h *EmailLicenseHandler) GetEmailMailScope(w http.ResponseWriter, r *http.Request) {
	if !h.requireServiceKey(w, r) {
		return
	}
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenantID"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant id"})
		return
	}
	scope, err := h.subSvc.EmailMailScope(r.Context(), tenantID)
	if err != nil {
		h.log.Error("email mail scope failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error, try again shortly"})
		return
	}
	writeJSON(w, http.StatusOK, scope)
}

type s2sLicenceByEmailInput struct {
	TenantID   string `json:"tenant_id"`
	Email      string `json:"email"`
	Reason     string `json:"reason"`
	Privileged bool   `json:"privileged"`
}

func (h *EmailLicenseHandler) readS2SLicenceInput(w http.ResponseWriter, r *http.Request) (s2sLicenceByEmailInput, uuid.UUID, bool) {
	var in s2sLicenceByEmailInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
		return in, uuid.Nil, false
	}
	tenantID, err := uuid.Parse(strings.TrimSpace(in.TenantID))
	if err != nil || strings.TrimSpace(in.Email) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id and email are required"})
		return in, uuid.Nil, false
	}
	return in, tenantID, true
}

// GetEmailLicenceOwnerByEmail handles GET /api/v1/s2s/email/licenses/owner-by-email?email=: the
// tenant and seat holding the address, or 404. Used by mail-ui for platform-owner actions.
func (h *EmailLicenseHandler) GetEmailLicenceOwnerByEmail(w http.ResponseWriter, r *http.Request) {
	if !h.requireServiceKey(w, r) {
		return
	}
	email := strings.TrimSpace(r.URL.Query().Get("email"))
	if email == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "email is required"})
		return
	}
	owner, err := h.subSvc.EmailLicenceOwnerByEmail(r.Context(), email)
	if err != nil {
		h.writeLicenseError(w, "s2s email licence owner lookup failed", err)
		return
	}
	writeJSON(w, http.StatusOK, owner)
}

// SuspendEmailLicenseByEmail handles POST /api/v1/s2s/email/licenses/suspend-by-email with
// {tenant_id, email, reason, privileged}. privileged is true only when mail-ui verified the
// platform owner; it allows reasons other than manual.
func (h *EmailLicenseHandler) SuspendEmailLicenseByEmail(w http.ResponseWriter, r *http.Request) {
	if !h.requireServiceKey(w, r) {
		return
	}
	in, tenantID, ok := h.readS2SLicenceInput(w, r)
	if !ok {
		return
	}
	updated, err := h.subSvc.SuspendEmailLicenseByEmail(r.Context(), tenantID, in.Email, in.Reason, in.Privileged)
	if err != nil {
		h.writeLicenseError(w, "s2s suspend email license failed", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// UnsuspendEmailLicenseByEmail handles POST /api/v1/s2s/email/licenses/unsuspend-by-email with
// {tenant_id, email, privileged}, under the same rules as the tenant unsuspend route.
func (h *EmailLicenseHandler) UnsuspendEmailLicenseByEmail(w http.ResponseWriter, r *http.Request) {
	if !h.requireServiceKey(w, r) {
		return
	}
	in, tenantID, ok := h.readS2SLicenceInput(w, r)
	if !ok {
		return
	}
	updated, err := h.subSvc.UnsuspendEmailLicenseByEmail(r.Context(), tenantID, in.Email, in.Privileged, time.Now().UTC())
	if err != nil {
		h.writeLicenseError(w, "s2s unsuspend email license failed", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// ListEmailSeatsS2S handles GET /api/v1/s2s/email/licenses?tenant_id=<uuid> (one tenant's seats)
// or ?all=1 (every tenant's, for the platform owner's console). Deleted seats are left out.
func (h *EmailLicenseHandler) ListEmailSeatsS2S(w http.ResponseWriter, r *http.Request) {
	if !h.requireServiceKey(w, r) {
		return
	}
	q := r.URL.Query()
	var tenant *uuid.UUID
	if q.Get("all") != "1" {
		id, err := uuid.Parse(strings.TrimSpace(q.Get("tenant_id")))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id (or all=1) is required"})
			return
		}
		tenant = &id
	}
	seats, err := h.subSvc.ListEmailSeats(r.Context(), tenant)
	if err != nil {
		h.writeLicenseError(w, "s2s list email seats failed", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"seats": seats})
}

type s2sAssignInput struct {
	TenantID    string `json:"tenant_id"`
	LicenseID   string `json:"license_id"`
	Email       string `json:"email"`
	NotifyEmail string `json:"notify_email"`
}

// AssignEmailLicenseS2S handles POST /api/v1/s2s/email/licenses/assign with {tenant_id,
// license_id, email, notify_email}: the same rules as the tenant's own assign route.
func (h *EmailLicenseHandler) AssignEmailLicenseS2S(w http.ResponseWriter, r *http.Request) {
	if !h.requireServiceKey(w, r) {
		return
	}
	var in s2sAssignInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
		return
	}
	tenantID, err1 := uuid.Parse(strings.TrimSpace(in.TenantID))
	licenseID, err2 := uuid.Parse(strings.TrimSpace(in.LicenseID))
	if err1 != nil || err2 != nil || strings.TrimSpace(in.Email) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id, license_id and email are required"})
		return
	}
	updated, err := h.subSvc.AssignEmailLicense(r.Context(), subscriptions.EmailLicenseAssignInput{
		TenantID:    tenantID,
		LicenseID:   licenseID,
		Email:       in.Email,
		NotifyEmail: in.NotifyEmail,
	}, h.mailboxExists)
	if err != nil {
		h.writeLicenseError(w, "s2s assign email license failed", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// UnassignEmailLicenseByEmailS2S handles POST /api/v1/s2s/email/licenses/unassign-by-email with
// {tenant_id, email, privileged}. privileged is true only when mail-ui verified the platform owner
// (it may unassign a seat suspended for abuse).
func (h *EmailLicenseHandler) UnassignEmailLicenseByEmailS2S(w http.ResponseWriter, r *http.Request) {
	if !h.requireServiceKey(w, r) {
		return
	}
	in, tenantID, ok := h.readS2SLicenceInput(w, r)
	if !ok {
		return
	}
	updated, err := h.subSvc.UnassignEmailLicenseByEmail(r.Context(), tenantID, in.Email, in.Privileged)
	if err != nil {
		h.writeLicenseError(w, "s2s unassign email license failed", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}
