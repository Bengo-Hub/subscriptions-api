package billing

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// The old main plan that stays as an add-on goes on the same invoice as the new main plan: the rest
// of this period for both and, with the renewal invoice already out, the coming period for the
// add-on. There is one payment, and asking twice never bills twice.
func TestUpgradeInvoiceCarriesThePlanThatStays(t *testing.T) {
	orm, _, tenantID := newUsageFixture(t, 3)
	ctx := context.Background()
	ft := &fakeTreasury{amountPaid: "0"}
	inv, subSvc := newFakeTreasuryInvoicer(t, orm, ft)
	sub, err := orm.TenantSubscription.Query().Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	basic, err := orm.SubscriptionPlan.Get(ctx, sub.PlanID)
	if err != nil {
		t.Fatal(err)
	}
	erp, err := orm.SubscriptionPlan.Create().SetPlanCode("ERP_STARTER").SetName("ERP Starter").SetDescription("t").
		SetBillingCycle("MONTHLY").SetBasePrice(12000).SetCurrency("KES").SetTierOrder(1).SetServiceTag("erp").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := orm.TenantSubscription.UpdateOneID(sub.ID).SetPlanID(erp.ID).SetMetadata(map[string]any{
		"last_invoice_id":           uuid.NewString(),
		"last_invoice_period_start": sub.CurrentPeriodStart.UTC().Format(time.RFC3339),
	}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	charge := func(net, monthly float64) subscriptions.ProratedCharge {
		return subscriptions.ProratedCharge{NetAmount: net, MonthlyDiff: monthly, Months: 1, Fraction: 2.0 / 3,
			PeriodStart: sub.CurrentPeriodStart, PeriodEnd: sub.CurrentPeriodEnd, From: now}
	}
	bill := subscriptions.UpgradeBill{From: basic, To: erp, Charge: charge(6000, 9000), Kept: &subscriptions.AddOnBill{
		ProductCode: "pos", Plan: basic, Share: subscriptions.AddOnShare{FullPrice: 2500, CoveredShare: 0.6, ChargedPrice: 1000},
		Proration: charge(600, 900), NextPeriodMonthly: 1000,
	}}
	pay, err := inv.InvoiceProratedUpgrade(ctx, tenantID, bill)
	if err != nil {
		t.Fatal(err)
	}
	if pay == nil || pay.IntentID != "intent-pc-1" || math.Abs(pay.AmountDue-(6000+600+1000)*1.16) > 0.01 {
		t.Fatalf("payment %+v", pay)
	}
	if len(ft.created) != 1 {
		t.Fatalf("invoices raised: %d", len(ft.created))
	}
	lines := ft.created[0]["lines"].([]any)
	want := []struct {
		text  string
		price float64
	}{{"Upgrade from Duka Basic to ERP Starter", 6000}, {"Duka Basic add-on, prorated", 600}, {"Duka Basic add-on, next period", 1000}}
	if len(lines) != len(want) {
		t.Fatalf("lines %v", lines)
	}
	for i, w := range want {
		l := lines[i].(map[string]any)
		if d, _ := l["description"].(string); !strings.Contains(d, w.text) || l["unit_price"].(float64) != w.price {
			t.Errorf("line %d = %v, want %s at %.0f", i, l, w.text, w.price)
		}
	}
	if !subSvc.IsPlanChangePayment(ctx, tenantID, "intent-pc-1") {
		t.Error("paying the change would renew the subscription")
	}
	if again, err := inv.InvoiceProratedUpgrade(ctx, tenantID, bill); err != nil || again != nil || len(ft.created) != 1 {
		t.Fatalf("second call: %+v %v, invoices %d", again, err, len(ft.created))
	}
}

// The renewal invoice billed an agreed price below the list price. A plan change after it bills the
// coming period at the difference from the invoiced price.
func TestPlanChangeInvoiceStartsFromTheInvoicedPrice(t *testing.T) {
	orm, _, tenantID := newUsageFixture(t, 3)
	ctx := context.Background()
	ft := &fakeTreasury{amountPaid: "0"}
	inv, _ := newFakeTreasuryInvoicer(t, orm, ft)
	sub, err := orm.TenantSubscription.Query().Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pro, err := orm.SubscriptionPlan.Create().SetPlanCode("POWERSUITE_DUKA_PRO").SetName("Duka Pro").SetDescription("t").
		SetBillingCycle("MONTHLY").SetBasePrice(6000).SetCurrency("KES").SetTierOrder(2).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := orm.TenantSubscription.UpdateOneID(sub.ID).SetPlanID(pro.ID).SetMetadata(map[string]any{
		"last_invoice_id":                      uuid.NewString(),
		"last_invoice_period_start":            sub.CurrentPeriodStart.UTC().Format(time.RFC3339),
		"last_invoice_period_end":              sub.CurrentPeriodEnd.UTC().Format(time.RFC3339),
		MetaLastInvoicePlanID:                  sub.PlanID.String(),
		subscriptions.MetaLastInvoicePlanPrice: 2000,
	}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := inv.ReconcileOpenRenewalInvoice(ctx, tenantID); err != nil {
		t.Fatal(err)
	}
	if len(ft.created) != 1 {
		t.Fatalf("invoices raised: %d", len(ft.created))
	}
	// 6,000 less the 2,000 invoiced, not less the list price of 2,500.
	if line := ft.created[0]["lines"].([]any)[0].(map[string]any); line["unit_price"].(float64) != 4000 {
		t.Fatalf("difference line %v", line)
	}
}
