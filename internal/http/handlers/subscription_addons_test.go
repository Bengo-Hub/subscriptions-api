package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// A plan request that conflicts with the subscription is a 409 with a clear message, never a 500
// (Hadia's "tenant already has a subscription" 500, 27 November 2026).
func TestAddOnErrorsMapToHTTP(t *testing.T) {
	h := &SubscriptionHandler{log: zap.NewNop()}
	cases := []struct {
		name    string
		err     error
		code    int
		outcome string
	}{
		{"covered", &subscriptions.ConflictError{Reason: subscriptions.ConflictReasonCovered, Message: "Everything in X is already covered by your plan."}, http.StatusConflict, "covered"},
		{"already subscribed", &subscriptions.ConflictError{Reason: "already_subscribed", Message: "You are already on X."}, http.StatusConflict, ""},
		{"subscription exists", fmt.Errorf("wrapped: %w", &subscriptions.ConflictError{Reason: "subscription_exists", Message: "exists"}), http.StatusConflict, ""},
		{"unknown plan", fmt.Errorf("%w: NOPE", subscriptions.ErrPlanNotFound), http.StatusNotFound, ""},
		{"plan change rule", errors.New("cannot change plan in EXPIRED status"), http.StatusBadRequest, ""},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		h.respondAddOnError(w, uuid.New(), c.err)
		if w.Code != c.code {
			t.Errorf("%s: HTTP %d, want %d", c.name, w.Code, c.code)
			continue
		}
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if body["error"] == nil || body["error"] == "" {
			t.Errorf("%s: no error text in %v", c.name, body)
		}
		if got, _ := body["outcome"].(string); got != c.outcome {
			t.Errorf("%s: outcome %q, want %q", c.name, got, c.outcome)
		}
	}
}
