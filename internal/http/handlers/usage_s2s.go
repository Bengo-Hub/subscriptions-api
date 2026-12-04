package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// WithServiceKey lets S2SReport accept the internal service key (the key the s2s credit routes
// check). Without it S2SReport answers 401.
func (h *UsageHandler) WithServiceKey(key string) *UsageHandler {
	h.serviceKey = key
	return h
}

type s2sUsageRequest struct {
	TenantID    string         `json:"tenant_id"`
	MetricType  string         `json:"metric_type"`
	ServiceName string         `json:"service_name"`
	Value       float64        `json:"value"`
	PeriodStart *time.Time     `json:"period_start,omitempty"`
	PeriodEnd   *time.Time     `json:"period_end,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	// IdempotencyKey makes a resend after a lost reply a no-op: an event with the same tenant,
	// metric and key is kept once (stored in metadata, no schema change).
	IdempotencyKey string `json:"idempotency_key"`
}

// S2SReport godoc
// @Summary Record a usage event (S2S, service key)
// @Description Records a measured usage event, such as a service's daily AI cost (metric ai_cost_usd), for platform cost and margin reports. It checks no plan limit. Idempotent per tenant, metric and idempotency_key.
// @Tags Usage
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request body s2sUsageRequest true "Usage event"
// @Success 201 {object} map[string]any
// @Success 200 {object} map[string]any "already recorded"
// @Router /s2s/usage/report [post]
func (h *UsageHandler) S2SReport(w http.ResponseWriter, r *http.Request) {
	if h.serviceKey == "" || !httpware.ValidServiceKey(r, h.serviceKey) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "service key required"})
		return
	}
	var req s2sUsageRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	tenantID, err := uuid.Parse(req.TenantID)
	req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	if err != nil || req.MetricType == "" || req.ServiceName == "" || req.IdempotencyKey == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id, metric_type, service_name and idempotency_key are required"})
		return
	}
	if req.Metadata == nil {
		req.Metadata = map[string]any{}
	}
	req.Metadata["idempotency_key"] = req.IdempotencyKey
	meta, _ := json.Marshal(req.Metadata)
	tag, err := h.db.Exec(r.Context(), `
		INSERT INTO usage_events (id, tenant_id, metric_type, service_name, value, period_start, period_end, metadata, created_at)
		SELECT $1, $2, $3, $4, $5, $6, $7, $8, now()
		WHERE NOT EXISTS (
			SELECT 1 FROM usage_events
			WHERE tenant_id = $2 AND metric_type = $3 AND metadata->>'idempotency_key' = $9)
	`, uuid.New(), tenantID, req.MetricType, req.ServiceName, req.Value, req.PeriodStart, req.PeriodEnd, meta, req.IdempotencyKey)
	if err != nil {
		h.log.Error("s2s usage event not saved", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to record usage"})
		return
	}
	if tag.RowsAffected() == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"recorded": false, "duplicate": true})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"recorded": true})
}

// s2sUsageKindRow is one tenant's month of a measured metric for one kind of use.
type s2sUsageKindRow struct {
	TenantID string  `json:"tenant_id"`
	Kind     string  `json:"kind"`
	Value    float64 `json:"value"`
	Count    float64 `json:"count"`
}

// S2SSummary godoc
// @Summary Measured usage by tenant and kind (S2S, service key)
// @Description Sums a measured metric reported with S2SReport (such as ai_cost_usd) between from and to (period_start, RFC 3339), per tenant and per kind of use (metadata by_kind, with the counts in metadata counts), for platform cost and margin reports.
// @Tags Usage
// @Produce json
// @Security ApiKeyAuth
// @Param metric query string true "Metric type, e.g. ai_cost_usd"
// @Param service query string true "Service name, e.g. marketflow"
// @Param from query string true "Start, RFC 3339 (inclusive)"
// @Param to query string true "End, RFC 3339 (exclusive)"
// @Success 200 {object} map[string]any
// @Router /s2s/usage/summary [get]
func (h *UsageHandler) S2SSummary(w http.ResponseWriter, r *http.Request) {
	if h.serviceKey == "" || !httpware.ValidServiceKey(r, h.serviceKey) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "service key required"})
		return
	}
	q := r.URL.Query()
	from, ferr := time.Parse(time.RFC3339, q.Get("from"))
	to, terr := time.Parse(time.RFC3339, q.Get("to"))
	metric, service := q.Get("metric"), q.Get("service")
	if ferr != nil || terr != nil || !to.After(from) || metric == "" || service == "" || to.Sub(from) > 400*24*time.Hour {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "metric, service and an RFC 3339 from and to (at most 400 days apart) are required"})
		return
	}
	rows, err := h.db.Query(r.Context(), `
		WITH ev AS (
			SELECT tenant_id, metadata FROM usage_events
			WHERE metric_type = $1 AND service_name = $2 AND period_start >= $3 AND period_start < $4
		), v AS (
			SELECT ev.tenant_id, k.key, SUM(CASE WHEN jsonb_typeof(k.value) = 'number' THEN (k.value)::text::numeric ELSE 0 END) AS value
			FROM ev, LATERAL jsonb_each(CASE WHEN jsonb_typeof(ev.metadata->'by_kind') = 'object' THEN ev.metadata->'by_kind' ELSE '{}'::jsonb END) k
			GROUP BY 1, 2
		), c AS (
			SELECT ev.tenant_id, k.key, SUM(CASE WHEN jsonb_typeof(k.value) = 'number' THEN (k.value)::text::numeric ELSE 0 END) AS n
			FROM ev, LATERAL jsonb_each(CASE WHEN jsonb_typeof(ev.metadata->'counts') = 'object' THEN ev.metadata->'counts' ELSE '{}'::jsonb END) k
			GROUP BY 1, 2
		)
		SELECT COALESCE(v.tenant_id, c.tenant_id)::text, COALESCE(v.key, c.key), COALESCE(v.value, 0)::float8, COALESCE(c.n, 0)::float8
		FROM v FULL JOIN c ON c.tenant_id = v.tenant_id AND c.key = v.key
		ORDER BY 1, 2
		LIMIT 20000
	`, metric, service, from, to)
	if err != nil {
		h.log.Error("s2s usage summary failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read usage"})
		return
	}
	defer rows.Close()
	out := []s2sUsageKindRow{}
	for rows.Next() {
		var row s2sUsageKindRow
		if err := rows.Scan(&row.TenantID, &row.Kind, &row.Value, &row.Count); err != nil {
			h.log.Error("s2s usage summary scan failed", zap.Error(err))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read usage"})
			return
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read usage"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": out})
}
