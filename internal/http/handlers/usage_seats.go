package handlers

import (
	"encoding/json"
	"net/http"

	"github.com/Bengo-Hub/httpware"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// WithSeats lets S2SReportSeats record seat counts for seat overage (C35).
func (h *UsageHandler) WithSeats(svc *subscriptions.Service) *UsageHandler {
	h.seats = svc
	return h
}

type s2sSeatRequest struct {
	TenantID string `json:"tenant_id"`
	Metric   string `json:"metric"`
	Count    int    `json:"count"`
}

// S2SReportSeats godoc
// @Summary Report a seat count (S2S, service key)
// @Description The service that owns a seat type (erp-api for employees) reports its current count. Subscriptions keeps the peak since the last invoice and bills the seats above the plan limit at the plan's per-seat price. It never refuses: payroll and hiring are never blocked. Repeating a report is safe.
// @Tags Usage
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request body s2sSeatRequest true "Seat count"
// @Success 200 {object} subscriptions.SeatCount
// @Router /s2s/usage/seats [post]
func (h *UsageHandler) S2SReportSeats(w http.ResponseWriter, r *http.Request) {
	if h.serviceKey == "" || !httpware.ValidServiceKey(r, h.serviceKey) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "service key required"})
		return
	}
	if h.seats == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "seat reporting unavailable"})
		return
	}
	var req s2sSeatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	tenantID, err := uuid.Parse(req.TenantID)
	if err != nil || req.Count < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id and a count of zero or more are required"})
		return
	}
	if _, ok := subscriptions.SeatMetricByName(req.Metric); !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown seat metric"})
		return
	}
	c, err := h.seats.ReportSeatCount(r.Context(), tenantID, req.Metric, req.Count)
	if err != nil {
		h.log.Warn("seat count not saved", zap.String("tenant_id", tenantID.String()), zap.String("metric", req.Metric), zap.Error(err))
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "seat count not saved"})
		return
	}
	writeJSON(w, http.StatusOK, c)
}
