package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// The s2s usage routes take only the internal service key, and a report needs its key fields.
func TestS2SUsageNeedsServiceKeyAndFields(t *testing.T) {
	h := NewUsageHandler(zap.NewNop(), nil, nil, nil, nil)
	w := httptest.NewRecorder()
	h.S2SReport(w, httptest.NewRequest(http.MethodPost, "/s2s/usage/report", strings.NewReader(`{}`)))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no key configured: %d, want 401", w.Code)
	}
	h.WithServiceKey("k")
	w = httptest.NewRecorder()
	h.S2SSummary(w, httptest.NewRequest(http.MethodGet, "/s2s/usage/summary", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no key sent: %d, want 401", w.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/s2s/usage/report", strings.NewReader(`{"tenant_id":"not-a-uuid","metric_type":"ai_cost_usd"}`))
	req.Header.Set("X-API-Key", "k")
	w = httptest.NewRecorder()
	h.S2SReport(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad body: %d, want 400", w.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/s2s/usage/summary?metric=ai_cost_usd&service=marketflow&from=bad", nil)
	req.Header.Set("X-API-Key", "k")
	w = httptest.NewRecorder()
	h.S2SSummary(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad range: %d, want 400", w.Code)
	}
}
