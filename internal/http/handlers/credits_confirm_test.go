package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// The page that took the payment confirms it: an open payment answers 202 pending so the page asks
// again, and an intent that will never grant answers 409 so the page stops asking.
func TestConfirmPurchaseAnswers(t *testing.T) {
	rec := httptest.NewRecorder()
	writeConfirmError(rec, fmt.Errorf("%w: payment intent x is %q", subscriptions.ErrIntentNotSettled, "pending"))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("open payment: status %d, want 202", rec.Code)
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["status"] != "pending" {
		t.Fatalf("open payment: body %v", body)
	}

	rec = httptest.NewRecorder()
	writeConfirmError(rec, errors.New(`payment intent x is "failed", not paid`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("failed payment: status %d, want 409", rec.Code)
	}
}
