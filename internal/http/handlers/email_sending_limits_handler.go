package handlers

import (
	"net/http"

	"go.uber.org/zap"
)

// GetEmailSendingLimits handles GET /api/v1/s2s/email/licenses/sending-limits (INTERNAL_SERVICE_KEY):
// every mailbox whose licence is assigned or suspended, with its plan's sending limits from
// features_json. email-provisioner turns this into Stalwart's per-tier throttle rules.
func (h *EmailLicenseHandler) GetEmailSendingLimits(w http.ResponseWriter, r *http.Request) {
	if !h.requireServiceKey(w, r) {
		return
	}
	list, err := h.subSvc.EmailSendingLimitsList(r.Context())
	if err != nil {
		h.log.Error("email sending limits list failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error, try again shortly"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"mailboxes": list})
}
