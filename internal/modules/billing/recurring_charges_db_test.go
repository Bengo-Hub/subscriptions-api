package billing

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// What an agreement says a renewal costs is what the invoice bills: the agreed price of the plan,
// the add-on and the extras.
func TestRecurringChargesEqualTheInvoice(t *testing.T) {
	orm, _, tenantID := newUsageFixture(t, 3)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	inv := NewInvoiceService(zap.NewNop(), orm, subscriptions.New(orm, zap.NewNop(), nil, "", uuid.Nil), nil, nil, "", uuid.NewString(), "", "", 0)

	prod, err := orm.Product.Create().SetCode("library").SetName("library").SetCategory("product").Save(ctx)
	must(err)
	lib, err := orm.SubscriptionPlan.Create().SetPlanCode("LIBRARY_STARTER").SetName("Library Starter").SetDescription("t").
		SetBillingCycle("MONTHLY").SetBasePrice(1500).SetCurrency("KES").SetTierOrder(1).SetServiceTag("library").Save(ctx)
	must(err)
	must(orm.PlanFeature.Create().SetPlanID(lib.ID).SetFeatureCode("catalog_opac").SetIsIncluded(true).Exec(ctx))
	sub := orm.TenantSubscription.Query().OnlyX(ctx)
	must(orm.ProductSubscription.Create().SetTenantSubscriptionID(sub.ID).SetProductID(prod.ID).SetProductCode("library").
		SetStatus("active").SetOverridePlanID(lib.ID).SetMetadata(map[string]any{subscriptions.MetaAddOn: true}).Exec(ctx))
	must(orm.CustomAddon.Create().SetTenantID(tenantID).SetName("Extra till").SetUnitPriceKes(300).SetQuantity(2).SetStatus("active").
		SetCreatedByUserID(uuid.New()).Exec(ctx))
	must(orm.TenantSubscription.UpdateOne(sub).SetCustomBasePrice(2100).SetBillingCycle("SEMI_ANNUAL").Exec(ctx))
	sub = orm.TenantSubscription.GetX(ctx, sub.ID)
	plan := orm.SubscriptionPlan.GetX(ctx, sub.PlanID)

	charges, err := RecurringCharges(ctx, orm, sub, plan)
	must(err)
	_, total, _, _, err := inv.buildLines(ctx, sub)
	must(err)
	sum := 0.0
	for _, c := range charges {
		sum += c.Total
	}
	if len(charges) != 3 || charges[0].UnitPrice != 2100 || charges[0].Quantity != 6 || charges[1].Plan == nil || charges[2].Total != 600 {
		t.Fatalf("charges %+v", charges)
	}
	if math.Abs(sum-total) > 0.005 {
		t.Fatalf("the agreement says %.2f and the invoice %.2f", sum, total)
	}
}

func TestOpenRenewalInvoice(t *testing.T) {
	orm, _, _ := newUsageFixture(t, 3)
	ctx := context.Background()
	sub := orm.TenantSubscription.Query().OnlyX(ctx)
	if _, ok := OpenRenewalInvoice(sub); ok {
		t.Fatal("no invoice was raised")
	}
	meta := map[string]any{"last_invoice_number": "INV-1", "last_invoice_total": 1800.0,
		"last_invoice_period_end": sub.CurrentPeriodEnd.UTC().Format(time.RFC3339)}
	sub = orm.TenantSubscription.UpdateOne(sub).SetMetadata(meta).SaveX(ctx)
	if got, ok := OpenRenewalInvoice(sub); !ok || got != (OpenInvoice{Number: "INV-1", Total: 1800, Currency: "KES"}) {
		t.Fatalf("open invoice %+v %v", got, ok)
	}
	// A payment moves the period end on: the invoice is settled.
	sub = orm.TenantSubscription.UpdateOne(sub).SetCurrentPeriodEnd(sub.CurrentPeriodEnd.AddDate(0, 1, 0)).SaveX(ctx)
	if _, ok := OpenRenewalInvoice(sub); ok {
		t.Fatal("a paid invoice is still shown as open")
	}
}
