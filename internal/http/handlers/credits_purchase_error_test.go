package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bengobox/subscription-service/internal/modules/credits"
)

// A purchase of a channel switched off answers 409 service_unavailable, so a page can tell it
// from a bad request (owner, 2026-12-04: SMS cannot be bought until it is active).
func TestPurchaseOfASwitchedOffChannelIsAConflict(t *testing.T) {
	rec := httptest.NewRecorder()
	writePurchaseError(rec, fmt.Errorf("%w: SMS", credits.ErrServiceUnavailable))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	writePurchaseError(rec, errors.New("this bundle is no longer sold"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d", rec.Code)
	}
}
