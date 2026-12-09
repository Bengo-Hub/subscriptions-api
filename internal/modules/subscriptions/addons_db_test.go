package subscriptions

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/productsubscription"
	"github.com/bengobox/subscription-service/internal/ent/subscriptioncredit"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// Postgres-backed (skipped unless TEST_DATABASE_URL is set). Covers the add-on purchase path, the
// overlap pricing, the co-terminous lifecycle and the renewal lines (owner, 27 November 2026).

type addOnFixture struct {
	svc    *Service
	client *ent.Client
	tenant uuid.UUID
	plans  map[string]*ent.SubscriptionPlan
	bills  []AddOnBill
	start  time.Time
	end    time.Time
}

func newAddOnFixture(t *testing.T, status tenantsubscription.Status) *addOnFixture {
	t.Helper()
	svc, client := newSupportTestService(t)
	ctx := context.Background()
	for _, code := range []string{"auth", "subscription", "notifications", "treasury", "marketflow", "library", "erp"} {
		if _, err := client.Product.Create().SetCode(code).SetName(code).SetCategory("product").Save(ctx); err != nil {
			t.Fatal(err)
		}
	}
	f := &addOnFixture{svc: svc, client: client, plans: map[string]*ent.SubscriptionPlan{}}
	mk := func(code, tag string, tier int, price float64, limits map[string]any, features ...string) {
		p, err := client.SubscriptionPlan.Create().
			SetPlanCode(code).SetName(code).SetDescription(code).SetBillingCycle("MONTHLY").
			SetBasePrice(price).SetCurrency("KES").SetTierOrder(tier).SetIsPublic(true).
			SetServiceTag(tag).SetMetadata(map[string]any{"product": tag}).SetTierLimitsJSON(limits).
			Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, fc := range features {
			if _, err := client.PlanFeature.Create().SetPlanID(p.ID).SetFeatureCode(fc).SetIsIncluded(true).Save(ctx); err != nil {
				t.Fatal(err)
			}
		}
		f.plans[code] = p
	}
	mk("TREASURY_GROWTH", "treasury", 2, 8000, map[string]any{"max_users": 10, "max_contacts": 200},
		"escrow_management", "payment_collection", "contact_management")
	mk("TREASURY_PROFESSIONAL", "treasury", 3, 15000, map[string]any{"max_users": 25, "max_contacts": 200},
		"escrow_management", "payment_collection", "contact_management", "lead_management", "bulk_payouts")
	// Lite overlaps on contact_management: 5 items (4 features + max_contacts), 4 new, 80% charged.
	mk("MARKETFLOW_LITE", "marketflow", 2, 1500, map[string]any{"max_contacts": 2000},
		"contact_management", "lead_management", "landing_pages", "funnel_builder")
	mk("MARKETFLOW_STARTER", "marketflow", 1, 0, map[string]any{"max_contacts": 200}, "contact_management")
	mk("MARKETFLOW_FREEBIE", "marketflow", 1, 0, nil, "lead_management")
	mk("LIBRARY_STARTER", "library", 1, 1500, map[string]any{"max_books": 1000}, "catalog_opac", "circulation")
	mk("ERP_PROFESSIONAL", "erp", 3, 35000, map[string]any{"max_users": 25, "max_contacts": 2000},
		"escrow_management", "payment_collection", "contact_management", "lead_management", "landing_pages",
		"funnel_builder", "hr_management")

	tn, err := client.Tenant.Create().SetID(uuid.New()).SetName("Add-on Co").SetSlug("addon-" + uuid.NewString()[:6]).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.tenant = tn.ID
	now := time.Now().UTC().Truncate(time.Second)
	f.start, f.end = now.AddDate(0, 0, -10), now.AddDate(0, 0, 20)
	create := client.TenantSubscription.Create().
		SetTenantID(tn.ID).SetPlanID(f.plans["TREASURY_GROWTH"].ID).SetStatus(status).SetBillingCycle("MONTHLY").
		SetCurrentPeriodStart(f.start).SetCurrentPeriodEnd(f.end)
	if status == tenantsubscription.StatusTRIAL {
		create.SetTrialEndsAt(f.end)
	}
	if _, err := create.Save(ctx); err != nil {
		t.Fatal(err)
	}
	svc.SetAddOnInvoicer(func(_ context.Context, _ *ent.TenantSubscription, bill AddOnBill) (*AddOnPayment, error) {
		f.bills = append(f.bills, bill)
		// Like billing.InvoiceService.InvoiceAddOn: nothing to charge now (no renewal invoice is out in
		// these fixtures) means no invoice and no payment.
		if bill.Proration.NetAmount <= 0 {
			return nil, nil
		}
		return &AddOnPayment{InvoiceID: "inv-addon", AmountDue: bill.Proration.NetAmount, IntentID: "intent-addon"}, nil
	})
	return f
}

func (f *addOnFixture) buy(t *testing.T, code string) (*AddOnPurchaseResult, error) {
	t.Helper()
	return f.svc.PurchaseAddOn(context.Background(), AddOnInput{TenantID: f.tenant, PlanCode: code, RequestedBy: "u1"})
}

func (f *addOnFixture) sub(t *testing.T) *ent.TenantSubscription {
	t.Helper()
	s, err := f.svc.getSubscription(context.Background(), f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *addOnFixture) row(t *testing.T, product string) *ent.ProductSubscription {
	t.Helper()
	r, err := f.client.ProductSubscription.Query().
		Where(productsubscription.TenantSubscriptionIDEQ(f.sub(t).ID), productsubscription.ProductCodeEQ(product)).
		Only(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func near(a, b float64) bool { return math.Abs(a-b) < 0.05 }

// During the main trial: no charge now, trial ends with the main trial, billed on the first invoice.
func TestAddOnDuringMainTrial(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusTRIAL)
	res, err := f.buy(t, "MARKETFLOW_LITE")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != AddOnOutcomeAddOn || res.Breakdown == nil || res.Breakdown.ChargedAmount != 0 || res.AddOnPayment != nil {
		t.Fatalf("trial add-on must not charge now: %+v", res)
	}
	r := f.row(t, "marketflow")
	if r.Status != productsubscription.StatusTrial || r.TrialEndsAt == nil || !r.TrialEndsAt.Equal(f.end) {
		t.Fatalf("trial add-on row: status %s trial_ends_at %v, want trial to %v", r.Status, r.TrialEndsAt, f.end)
	}
	if len(f.bills) != 1 || f.bills[0].Proration.NetAmount != 0 {
		t.Fatalf("only a next-period bill may be considered during the trial: %+v", f.bills)
	}
	lines, err := AddOnRenewalLines(context.Background(), f.client, f.sub(t))
	if err != nil || len(lines) != 1 || !near(lines[0].Total, 1200) {
		t.Fatalf("first invoice must bill the add-on at its 80%% share: %v %+v", err, lines)
	}
	// Trial converts: the add-on converts with it.
	if _, err := f.svc.RenewSubscription(context.Background(), RenewInput{TenantID: f.tenant}); err != nil {
		t.Fatal(err)
	}
	if r := f.row(t, "marketflow"); r.Status != productsubscription.StatusActive || r.TrialEndsAt != nil {
		t.Fatalf("add-on did not convert with the main plan: %s %v", r.Status, r.TrialEndsAt)
	}
}

// On an ACTIVE paid main plan: active at once, charged the unique share pro rata to the main
// renewal date, co-terminous, and in GET /subscription's add_ons.
func TestAddOnOnActiveMainIsProratedAndCoTerminous(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	res, err := f.buy(t, "MARKETFLOW_LITE")
	if err != nil {
		t.Fatal(err)
	}
	// 1500 x 80% = 1200 a month, x 20 of 30 days left = 800.
	if !near(res.Breakdown.ChargedAmount, 800) || res.Breakdown.FullPrice != 1500 || res.Breakdown.CoveredShare != 0.2 ||
		res.Breakdown.ChargedPerCycle != 1200 || res.Breakdown.CoveredAmount != 300 {
		t.Fatalf("breakdown %+v", res.Breakdown)
	}
	if res.Breakdown.ProratedTo == nil || !res.Breakdown.ProratedTo.Equal(f.end) {
		t.Fatalf("prorated to %v, want the main renewal %v", res.Breakdown.ProratedTo, f.end)
	}
	if res.AddOnPayment == nil || res.InvoiceID != "inv-addon" || res.IntentID != "intent-addon" {
		t.Fatalf("payment to collect missing: %+v", res.AddOnPayment)
	}
	if len(f.bills) != 1 || !near(f.bills[0].Proration.NetAmount, 800) || f.bills[0].NextPeriodMonthly != 1200 {
		t.Fatalf("bill %+v", f.bills)
	}
	if r := f.row(t, "marketflow"); r.Status != productsubscription.StatusActive || r.ActivatedAt == nil {
		t.Fatalf("add-on not active: %s", r.Status)
	}
	full, err := f.svc.GetSubscriptionResult(context.Background(), f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(full.AddOns) != 1 {
		t.Fatalf("add_ons %+v", full.AddOns)
	}
	a := full.AddOns[0]
	if a.ProductCode != "marketflow" || a.PlanCode != "MARKETFLOW_LITE" || a.ServiceTag != "marketflow" || a.Status != "active" ||
		a.Price != 1200 || a.Currency != "KES" || a.BillingCycle != "MONTHLY" || !a.CurrentPeriodEnd.Equal(f.end) || !a.Billed {
		t.Fatalf("add_on %+v", a)
	}
	if !containsString(full.Features, "landing_pages") {
		t.Fatalf("composite entitlements miss the add-on: %+v", full.Features)
	}
	if full.Limits["max_contacts"] != 2000 {
		t.Fatalf("composite limit is the higher one: %v", full.Limits["max_contacts"])
	}
}

// Zero overlap sums the full price; a KES 0 add-on activates at once with no invoice.
func TestAddOnZeroOverlapAndFree(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	res, err := f.buy(t, "LIBRARY_STARTER")
	if err != nil {
		t.Fatal(err)
	}
	if res.Breakdown.CoveredShare != 0 || res.Breakdown.ChargedPerCycle != 1500 || !near(res.Breakdown.ChargedAmount, 1000) {
		t.Fatalf("zero overlap must bill the full price: %+v", res.Breakdown)
	}
	free, err := f.buy(t, "MARKETFLOW_FREEBIE")
	if err != nil {
		t.Fatal(err)
	}
	if free.AddOnPayment != nil || free.Breakdown.ChargedAmount != 0 || len(f.bills) != 1 {
		t.Fatalf("KES 0 add-on must not be invoiced: %+v bills %d", free, len(f.bills))
	}
	if r := f.row(t, "marketflow"); r.Status != productsubscription.StatusActive {
		t.Fatalf("KES 0 add-on status %s", r.Status)
	}
}

// Same service: the plan change flow. Already on it, or everything already there: 409.
func TestAddOnRoutingAndConflicts(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	res, err := f.buy(t, "TREASURY_PROFESSIONAL")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != AddOnOutcomeMainPlan || !res.BecameMainPlan || res.Reason != AddOnReasonSameService ||
		res.Subscription.PlanCode != "TREASURY_PROFESSIONAL" {
		t.Fatalf("same service must change the main plan: %+v", res)
	}
	if _, err := f.buy(t, "TREASURY_PROFESSIONAL"); err == nil {
		t.Fatal("asking for the plan in force must be refused")
	} else if ce, ok := AsConflictError(err); !ok || ce.Reason != "already_subscribed" {
		t.Fatalf("want already_subscribed, got %v", err)
	}
	_, err = f.buy(t, "MARKETFLOW_STARTER")
	if ce, ok := AsConflictError(err); !ok || ce.Reason != ConflictReasonCovered {
		t.Fatalf("a plan the tenant already has in full must be refused as covered, got %v", err)
	}
	if _, err := f.buy(t, "NO_SUCH_PLAN"); !errors.Is(err, ErrPlanNotFound) {
		t.Fatalf("unknown plan: %v", err)
	}
}

// A superset by features and limits becomes the main plan (upgrade proration, ACTIVE), and the
// add-on it now covers is retired with a credit for the unused days.
func TestAddOnSupersetBecomesMainPlanActive(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	var upgrade ProratedCharge
	f.svc.SetUpgradeInvoicer(func(_ context.Context, _ *ent.TenantSubscription, _, _ *ent.SubscriptionPlan, c ProratedCharge) {
		upgrade = c
	})
	if _, err := f.buy(t, "MARKETFLOW_LITE"); err != nil {
		t.Fatal(err)
	}
	res, err := f.buy(t, "ERP_PROFESSIONAL")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != AddOnOutcomeMainPlan || res.Reason != AddOnReasonSuperset || res.Subscription.PlanCode != "ERP_PROFESSIONAL" {
		t.Fatalf("superset must become the main plan: %+v", res)
	}
	// (35000 - 8000) x 1 month x 20/30 of the period left = 18000.
	if !near(upgrade.NetAmount, 18000) {
		t.Fatalf("upgrade proration %+v", upgrade)
	}
	r := f.row(t, "marketflow")
	if r.OverridePlanID != nil || IsBilledAddOn(r) {
		t.Fatalf("covered add-on not retired: %+v", r)
	}
	w, err := f.client.SubscriptionCredit.Query().Where(subscriptioncredit.TenantIDEQ(f.tenant)).Only(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// floor(1200 a month x 20/30 left) = 799 or 800.
	if w.BalanceKes < 799 || w.BalanceKes > 800 {
		t.Fatalf("credit for the unused add-on days = %d", w.BalanceKes)
	}
	if res.Subscription.AddOns == nil || len(res.Subscription.AddOns) != 0 {
		t.Fatalf("no add-on should be left: %+v", res.Subscription.AddOns)
	}
}

// During the main trial a superset switches at once with no charge, as a trial plan change does.
func TestAddOnSupersetBecomesMainPlanTrial(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusTRIAL)
	called := false
	f.svc.SetUpgradeInvoicer(func(context.Context, *ent.TenantSubscription, *ent.SubscriptionPlan, *ent.SubscriptionPlan, ProratedCharge) {
		called = true
	})
	res, err := f.buy(t, "ERP_PROFESSIONAL")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != AddOnOutcomeMainPlan || res.Subscription.PlanCode != "ERP_PROFESSIONAL" || res.Subscription.Status != "TRIAL" || called {
		t.Fatalf("trial superset: %+v (invoiced %v)", res, called)
	}
}

// The renewal bills the add-on line; a main plan change reprices it against the new main plan.
func TestAddOnRenewalLinesFollowMainPlan(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	if _, err := f.buy(t, "MARKETFLOW_LITE"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	lines, err := AddOnRenewalLines(ctx, f.client, f.sub(t))
	if err != nil || len(lines) != 1 || lines[0].Total != 1200 || lines[0].Months != 1 {
		t.Fatalf("renewal line %v %+v", err, lines)
	}
	// TREASURY_PROFESSIONAL also has lead_management: Lite now adds 3 of 5 items, 60%.
	if _, err := f.svc.ChangePlan(ctx, ChangePlanInput{TenantID: f.tenant, NewPlanCode: "TREASURY_PROFESSIONAL", ByPlatform: true}); err != nil {
		t.Fatal(err)
	}
	lines, err = AddOnRenewalLines(ctx, f.client, f.sub(t))
	if err != nil || len(lines) != 1 || lines[0].Total != 900 {
		t.Fatalf("add-on not repriced after the main change: %v %+v", err, lines)
	}
	// Removed at period end: left off the renewal, switched off when the renewal is paid.
	if _, err := f.svc.CancelAddOnAtPeriodEnd(ctx, f.tenant, "marketflow", "u1"); err != nil {
		t.Fatal(err)
	}
	if lines, _ := AddOnRenewalLines(ctx, f.client, f.sub(t)); len(lines) != 0 {
		t.Fatalf("a cancelled add-on is still billed: %+v", lines)
	}
	if _, err := f.svc.RenewSubscription(ctx, RenewInput{TenantID: f.tenant}); err != nil {
		t.Fatal(err)
	}
	if r := f.row(t, "marketflow"); r.Status != productsubscription.StatusInactive {
		t.Fatalf("cancelled add-on survived the renewal: %s", r.Status)
	}
}

// The main plan expires: add-ons go with it; it is renewed: they come back.
func TestAddOnsFollowMainExpiry(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	if _, err := f.buy(t, "MARKETFLOW_LITE"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	expired, err := f.client.TenantSubscription.UpdateOneID(f.sub(t).ID).SetStatus(tenantsubscription.StatusEXPIRED).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SyncAddOnsWithMainNow(ctx, expired); err != nil {
		t.Fatal(err)
	}
	r := f.row(t, "marketflow")
	if r.Status != productsubscription.StatusSuspended || r.DeactivatedAt == nil {
		t.Fatalf("add-on still on after expiry: %s %v", r.Status, r.DeactivatedAt)
	}
	if res, _ := f.svc.GetSubscriptionResult(ctx, f.tenant); res != nil && containsString(res.Features, "landing_pages") {
		t.Fatal("a suspended add-on still grants its features")
	}
	if _, err := f.svc.RenewSubscription(ctx, RenewInput{TenantID: f.tenant}); err != nil {
		t.Fatal(err)
	}
	if r := f.row(t, "marketflow"); r.Status != productsubscription.StatusActive || r.DeactivatedAt != nil {
		t.Fatalf("add-on did not come back with the renewal: %s", r.Status)
	}
}

// Anchor rule (owner, 9 December 2026): a plan dearer than the main plan that is not a superset
// becomes the main plan, and the old main plan stays as an add-on paying only its unique share.
func TestAddOnDearerPlanBecomesMainAndOldMainStaysAsAddOn(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	ctx := context.Background()
	p, err := f.client.SubscriptionPlan.Create().
		SetPlanCode("ERP_GROWTH_X").SetName("ERP Growth X").SetDescription("x").SetBillingCycle("MONTHLY").
		SetBasePrice(20000).SetCurrency("KES").SetTierOrder(2).SetIsPublic(true).SetServiceTag("erp").
		SetMetadata(map[string]any{"product": "erp"}).SetTierLimitsJSON(map[string]any{"max_users": 30}).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, fc := range []string{"hr_management", "payment_collection"} {
		if _, err := f.client.PlanFeature.Create().SetPlanID(p.ID).SetFeatureCode(fc).SetIsIncluded(true).Save(ctx); err != nil {
			t.Fatal(err)
		}
	}
	res, err := f.buy(t, "ERP_GROWTH_X")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != AddOnOutcomeMainPlan || res.Reason != AddOnReasonAnchor || res.Subscription.PlanCode != "ERP_GROWTH_X" {
		t.Fatalf("the dearer plan must become the main plan: %+v", res)
	}
	var kept *AddOnInfo
	for i := range res.Subscription.AddOns {
		if res.Subscription.AddOns[i].PlanCode == "TREASURY_GROWTH" {
			kept = &res.Subscription.AddOns[i]
		}
	}
	// Treasury Growth: escrow, payment_collection (covered), contact_management, max_users 10
	// (covered by 30), max_contacts 200: 3 of 5 items new, 8000 x 0.6 = 4800 a month.
	if kept == nil || !kept.Billed || kept.Price != 4800 {
		t.Fatalf("old main must stay as an add-on at its unique share: %+v", res.Subscription.AddOns)
	}
}
