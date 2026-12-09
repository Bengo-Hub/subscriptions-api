package handlers

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/licences"
)

// LicenceHandler issues the offline edition's signed licence.
type LicenceHandler struct {
	log *zap.Logger
	svc *licences.Service
}

// NewLicenceHandler returns nil when licences are not configured, so the routes stay off.
func NewLicenceHandler(log *zap.Logger, svc *licences.Service) *LicenceHandler {
	if svc == nil {
		return nil
	}
	return &LicenceHandler{log: log.Named("licence.handler"), svc: svc}
}

type licenceActivateRequest struct {
	MachineFP string `json:"machine_fp"`
}

type licenceRefreshRequest struct {
	Licence string `json:"licence"`
}

// Activate godoc
// @Summary Activate the offline edition on a machine
// @Description Issues a signed licence for the caller's tenant bound to machine_fp. Activating on another machine moves the binding; the old machine's licence stops refreshing.
// @Tags Licences
// @Accept json
// @Produce json
// @Param request body licenceActivateRequest true "Machine fingerprint"
// @Success 200 {object} licences.Issued
// @Router /licences/activate [post]
func (h *LicenceHandler) Activate(w http.ResponseWriter, r *http.Request) {
	tenantID, err := uuid.Parse(resolveOwnTenantID(r))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id required"})
		return
	}
	var req licenceActivateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	res, err := h.svc.Activate(r.Context(), tenantID, req.MachineFP)
	h.reply(w, res, err)
}

// Refresh godoc
// @Summary Refresh an offline licence
// @Description Reissues the licence the machine holds with current entitlements. Refused when the binding has moved to another machine.
// @Tags Licences
// @Accept json
// @Produce json
// @Param request body licenceRefreshRequest true "Current licence"
// @Success 200 {object} licences.Issued
// @Router /licences/refresh [post]
func (h *LicenceHandler) Refresh(w http.ResponseWriter, r *http.Request) {
	tenantID, err := uuid.Parse(resolveOwnTenantID(r))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id required"})
		return
	}
	var req licenceRefreshRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	res, err := h.svc.Refresh(r.Context(), tenantID, req.Licence)
	h.reply(w, res, err)
}

// AdminIssue godoc
// @Summary Issue a licence file for a machine that is never online (platform owner)
// @Tags Licences
// @Accept json
// @Produce json
// @Param tenant_id path string true "Tenant ID"
// @Param request body licenceActivateRequest true "Machine fingerprint"
// @Success 200 {object} licences.Issued
// @Router /admin/tenants/{tenant_id}/licences [post]
func (h *LicenceHandler) AdminIssue(w http.ResponseWriter, r *http.Request) {
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenant_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}
	var req licenceActivateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	res, err := h.svc.Activate(r.Context(), tenantID, req.MachineFP)
	h.reply(w, res, err)
}

// PublicKey godoc
// @Summary Licence verification key
// @Description The Ed25519 public key edge builds embed to verify licences offline.
// @Tags Licences
// @Produce json
// @Success 200 {object} map[string]string
// @Router /licences/public-key [get]
func (h *LicenceHandler) PublicKey(w http.ResponseWriter, _ *http.Request) {
	kid, pub := h.svc.PublicKey()
	writeJSON(w, http.StatusOK, map[string]string{"kid": kid, "alg": "EdDSA", "public_key": base64.StdEncoding.EncodeToString(pub)})
}

func (h *LicenceHandler) reply(w http.ResponseWriter, res *licences.Issued, err error) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, res)
	case errors.Is(err, licences.ErrMachineRequired):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	case errors.Is(err, licences.ErrInvalidLicence):
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
	case errors.Is(err, licences.ErrNotEntitled):
		writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": err.Error()})
	case errors.Is(err, licences.ErrOtherMachine):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	default:
		h.log.Error("licence issue failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "licence issue failed"})
	}
}
