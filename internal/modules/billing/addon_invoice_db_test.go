package billing

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// The renewal invoice carries one line per billed add-on, at its unique share for every month of
// the main cycle, next to the main plan line; a complimentary admin overlay adds no line.
func TestRenewalInvoiceIncludesAddOnLine(t *testing.T) {
	orm, _, tenantID := newUsageFixture(t, 3)
	ctx := context.Background()
	log := zap.NewNop()
	subSvc := subscriptions.New(orm, log, nil, "", uuid.Nil)
	inv := NewInvoiceService(log, orm, subSvc, nil, nil, "", uuid.NewString(), "", "", 16)

	sub, err := orm.TenantSubscription.Query().Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prod, err := orm.Product.Create().SetCode("library").SetName("library").SetCategory("product").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lib, err := orm.SubscriptionPlan.Create().SetPlanCode("LIBRARY_STARTER").SetName("Library Starter").SetDescription("t").
		SetBillingCycle("MONTHLY").SetBasePrice(1500).SetCurrency("KES").SetTierOrder(1).SetServiceTag("library").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orm.PlanFeature.Create().SetPlanID(lib.ID).SetFeatureCode("catalog_opac").SetIsIncluded(true).Save(ctx); err != nil {
		t.Fatal(err)
	}
	row, err := orm.ProductSubscription.Create().SetTenantSubscriptionID(sub.ID).SetProductID(prod.ID).SetProductCode("library").
		SetStatus("active").SetOverridePlanID(lib.ID).SetMetadata(map[string]any{subscriptions.MetaAddOn: true}).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}

	lines, _, _, _, err := inv.buildLines(ctx, sub)
	if err != nil {
		t.Fatal(err)
	}
	var found map[string]any
	for _, l := range lines {
		if d, _ := l["description"].(string); strings.Contains(d, "Library Starter add-on") {
			found = l
		}
	}
	if found == nil {
		t.Fatalf("no add-on line in %v", lines)
	}
	if found["unit_price"].(float64) != 1500 || found["quantity"].(int) != 1 {
		t.Fatalf("add-on line %v (nothing overlaps: the full price)", found)
	}
	_ = tenantID

	// The same row assigned by a platform admin (no add-on marker) is complimentary.
	if _, err := orm.ProductSubscription.UpdateOneID(row.ID).SetMetadata(map[string]any{}).Save(ctx); err != nil {
		t.Fatal(err)
	}
	lines, _, _, _, err = inv.buildLines(ctx, sub)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		if d, _ := l["description"].(string); strings.Contains(d, "add-on") {
			t.Fatalf("an admin overlay was billed: %v", l)
		}
	}
}
