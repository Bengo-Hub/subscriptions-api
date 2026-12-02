package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

// The S2S email routes sit outside RequireAuth, so the in-handler key check is the only gate.
func TestEmailS2SRoutesRefuseWithoutTheServiceKey(t *testing.T) {
	h := NewEmailLicenseHandler(zap.NewNop(), nil, nil, nil, "", "", "the-key")
	r := chi.NewRouter()
	r.Get("/s2s/email/tenants/{tenantID}/mail-scope", h.GetEmailMailScope)
	r.Post("/s2s/email/licenses/suspend-by-email", h.SuspendEmailLicenseByEmail)
	r.Post("/s2s/email/licenses/unsuspend-by-email", h.UnsuspendEmailLicenseByEmail)
	r.Get("/s2s/email/licenses", h.ListEmailSeatsS2S)
	r.Post("/s2s/email/licenses/assign", h.AssignEmailLicenseS2S)
	r.Post("/s2s/email/licenses/unassign-by-email", h.UnassignEmailLicenseByEmailS2S)

	cases := []struct{ method, path, key string }{
		{"GET", "/s2s/email/tenants/7a1c2f0e-0000-4000-8000-000000000001/mail-scope", ""},
		{"GET", "/s2s/email/tenants/7a1c2f0e-0000-4000-8000-000000000001/mail-scope", "wrong"},
		{"POST", "/s2s/email/licenses/suspend-by-email", ""},
		{"POST", "/s2s/email/licenses/unsuspend-by-email", "wrong"},
		{"GET", "/s2s/email/licenses?all=1", ""},
		{"POST", "/s2s/email/licenses/assign", "wrong"},
		{"POST", "/s2s/email/licenses/unassign-by-email", ""},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(`{}`))
		if c.key != "" {
			req.Header.Set("X-API-Key", c.key)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s key=%q: got %d, want 401", c.method, c.path, c.key, rec.Code)
		}
	}

	// With the key, bad input is refused before any database access.
	for _, body := range []string{`{}`, `{"tenant_id":"nope","email":"a@b.c"}`, `not json`} {
		req := httptest.NewRequest("POST", "/s2s/email/licenses/suspend-by-email", strings.NewReader(body))
		req.Header.Set("X-API-Key", "the-key")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %q: got %d, want 400", body, rec.Code)
		}
	}
	req := httptest.NewRequest("GET", "/s2s/email/tenants/not-a-uuid/mail-scope", nil)
	req.Header.Set("X-API-Key", "the-key")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad tenant id: got %d, want 400", rec.Code)
	}
}

// Assign, unassign and the seat list refuse bad input before any database access.
func TestEmailS2SSeatRoutesValidateInput(t *testing.T) {
	h := NewEmailLicenseHandler(zap.NewNop(), nil, nil, nil, "", "", "the-key")
	r := chi.NewRouter()
	r.Get("/s2s/email/licenses", h.ListEmailSeatsS2S)
	r.Post("/s2s/email/licenses/assign", h.AssignEmailLicenseS2S)
	r.Post("/s2s/email/licenses/unassign-by-email", h.UnassignEmailLicenseByEmailS2S)

	cases := []struct{ method, path, body string }{
		{"GET", "/s2s/email/licenses", ""},
		{"GET", "/s2s/email/licenses?tenant_id=nope", ""},
		{"POST", "/s2s/email/licenses/assign", `{}`},
		{"POST", "/s2s/email/licenses/assign", `{"tenant_id":"7a1c2f0e-0000-4000-8000-000000000001","license_id":"x","email":"a@b.c"}`},
		{"POST", "/s2s/email/licenses/assign", `{"tenant_id":"7a1c2f0e-0000-4000-8000-000000000001","license_id":"7a1c2f0e-0000-4000-8000-000000000002"}`},
		{"POST", "/s2s/email/licenses/assign", `not json`},
		{"POST", "/s2s/email/licenses/unassign-by-email", `{"tenant_id":"nope","email":"a@b.c"}`},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		req.Header.Set("X-API-Key", "the-key")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s %s %q: got %d, want 400", c.method, c.path, c.body, rec.Code)
		}
	}
}
