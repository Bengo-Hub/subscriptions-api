package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bengobox/subscription-service/internal/modules/billing"
)

// The credit price list states its currency, so callers (MarketFlow's deal pricing) never assume it.
func TestCreditCatalogStatesCurrency(t *testing.T) {
	rec := httptest.NewRecorder()
	(&CreditsHandler{}).Catalog(rec, httptest.NewRequest(http.MethodGet, "/credits/catalog", nil))
	var body struct {
		Currency string `json:"currency"`
		Services []any  `json:"services"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Currency != billing.CreditCurrency || len(body.Services) == 0 {
		t.Fatalf("catalog: %+v", body)
	}
}
