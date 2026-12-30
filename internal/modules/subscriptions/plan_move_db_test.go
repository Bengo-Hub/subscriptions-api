package subscriptions

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/productsubscription"
	"github.com/bengobox/subscription-service/internal/ent/subscriptionplan"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// Postgres-backed (skipped unless TEST_DATABASE_URL is set). Covers what a plan request does, the
// price shown before it and the invoice after it. The fixture's main plan is TREASURY_GROWTH at
// 8,000 a month with 20 of 30 days left.

// addERPGrowth creates a dearer plan of another service that does not cover all of TREASURY_GROWTH,
// so the anchor rule applies. Treasury Growth keeps 3 of its 5 items: 4,800 a month.
func (f *addOnFixture) addERPGrowth(t *testing.T) {
	t.Helper()
	f.addPlan(t, "ERP_GROWTH_X", "erp", 2, 20000, map[string]any{"max_users": 30}, "hr_management", "payment_collection")
}

// addQuotePlan creates a plan sold at an agreed price only.
func (f *addOnFixture) addQuotePlan(t *testing.T, code string) {
	t.Helper()
	p := f.addPlan(t, code, "erp", 4, 0, map[string]any{"max_users": -1}, "hr_management", "advanced_payroll")
	if err := f.client.SubscriptionPlan.UpdateOneID(p.ID).
		SetMetadata(map[string]any{"product": "erp", PlanMetaCustomQuote: true}).Exec(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// billUpgrades records the bills of main plan changes and answers with a payment to make.
func (f *addOnFixture) billUpgrades() *[]UpgradeBill {
	bills := &[]UpgradeBill{}
	f.svc.SetUpgradeInvoicer(func(_ context.Context, _ *ent.TenantSubscription, b UpgradeBill) (*AddOnPayment, error) {
		*bills = append(*bills, b)
		return &AddOnPayment{InvoiceID: "inv-upgrade", IntentID: "intent-upgrade", AmountDue: b.Charge.NetAmount}, nil
	})
	return bills
}

func (f *addOnFixture) quote(t *testing.T, code string) (PlanQuote, *PlanQuotes) {
	t.Helper()
	all, err := f.svc.QuotePlans(context.Background(), f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range all.Quotes {
		if q.PlanCode == code {
			return q, all
		}
	}
	t.Fatalf("no quote for %s", code)
	return PlanQuote{}, nil
}

// monthly is what the coming renewal bills a month: the main plan and every add-on line.
func (f *addOnFixture) monthly(t *testing.T) float64 {
	t.Helper()
	ctx := context.Background()
	sub := f.sub(t)
	plan, err := BillingPlanFor(ctx, f.client, sub)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := AddOnRenewalLines(ctx, f.client, sub)
	if err != nil {
		t.Fatal(err)
	}
	total := EffectivePrice(sub, plan)
	for _, l := range lines {
		total += l.Share.ChargedPrice
	}
	return total
}

// The price a company reads before it takes a plan is the price it is billed: the same amount now
// and the same monthly bill from the renewal on.
func TestQuoteIsWhatIsBilled(t *testing.T) {
	cases := []struct {
		name    string
		before  []string // plans taken first
		plan    string
		action  string
		reason  string
		dueNow  float64
		monthly float64
		later   bool // starts at the renewal
	}{
		{name: "add-on with overlap", plan: "MARKETFLOW_LITE", action: QuoteActionAddOn, dueNow: 800, monthly: 9200},
		{name: "add-on without overlap", plan: "LIBRARY_STARTER", action: QuoteActionAddOn, dueNow: 1000, monthly: 9500},
		{name: "dearer tier of an add-on", before: []string{"LIBRARY_STARTER"}, plan: "LIBRARY_PRO", action: QuoteActionAddOn, dueNow: 1000, monthly: 11000},
		{name: "cheaper tier of an add-on", before: []string{"LIBRARY_PRO"}, plan: "LIBRARY_STARTER", action: QuoteActionAddOn, monthly: 9500, later: true},
		{name: "higher tier of the main plan", plan: "TREASURY_PROFESSIONAL", action: QuoteActionUpgrade, reason: AddOnReasonSameService, dueNow: 4666.67, monthly: 15000},
		{name: "plan that covers the main plan", plan: "ERP_PROFESSIONAL", action: QuoteActionUpgrade, reason: AddOnReasonSuperset, dueNow: 18000, monthly: 35000},
		{name: "covers the main plan and an add-on", before: []string{"MARKETFLOW_LITE"}, plan: "ERP_PROFESSIONAL", action: QuoteActionUpgrade, reason: AddOnReasonSuperset, dueNow: 18000, monthly: 35000},
		// (20000 - 8000) x 20/30 for the new main plan and 4800 x 20/30 for the plan that stays.
		{name: "dearer plan of another service", plan: "ERP_GROWTH_X", action: QuoteActionUpgrade, reason: AddOnReasonAnchor, dueNow: 11200, monthly: 24800},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
			f.addERPGrowth(t)
			f.addPlan(t, "LIBRARY_PRO", "library", 2, 3000, map[string]any{"max_books": 5000}, "catalog_opac", "circulation", "library_fines")
			upgrades := f.billUpgrades()
			for _, code := range c.before {
				if _, err := f.buy(t, code); err != nil {
					t.Fatal(err)
				}
			}
			f.bills = nil

			q, _ := f.quote(t, c.plan)
			if q.Action != c.action || q.Reason != c.reason || !near(q.DueNow, c.dueNow) || q.MonthlyAfter != c.monthly || (q.StartsAt != nil) != c.later {
				t.Fatalf("quote %+v", q)
			}
			var lines float64
			for _, l := range q.Lines {
				lines += l.Price
			}
			if lines != q.MonthlyAfter || !q.Lines[0].IsMain {
				t.Fatalf("the lines do not add up to the monthly bill: %+v", q)
			}

			if _, err := f.buy(t, c.plan); err != nil {
				t.Fatal(err)
			}
			var billed float64
			for _, b := range f.bills {
				billed += b.Proration.NetAmount
			}
			for _, b := range *upgrades {
				billed += b.Charge.NetAmount
				if b.Kept != nil {
					billed += b.Kept.Proration.NetAmount
				}
			}
			if !near(billed, q.DueNow) {
				t.Fatalf("billed %.2f, the quote said %.2f", billed, q.DueNow)
			}
			if got := f.monthly(t); got != q.MonthlyAfter {
				t.Fatalf("the renewal bills %.2f a month, the quote said %.2f", got, q.MonthlyAfter)
			}
		})
	}
}

// The renewal invoice is already out: the rise for the coming period is billed now for an add-on,
// and on its own invoice for a new main plan.
func TestQuoteWithTheRenewalInvoiceOut(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	sub := f.sub(t)
	if err := f.client.TenantSubscription.UpdateOneID(sub.ID).SetMetadata(map[string]any{
		metaLastInvoiceID: uuid.NewString(), metaLastInvoiceStart: sub.CurrentPeriodStart.UTC().Format(time.RFC3339),
	}).Exec(context.Background()); err != nil {
		t.Fatal(err)
	}
	q, all := f.quote(t, "MARKETFLOW_LITE")
	if !all.RenewalInvoiceOut || !near(q.DueNow, 800+1200) || q.DueAtRenewal != 0 {
		t.Fatalf("add-on quote %+v (renewal invoice out %v)", q, all.RenewalInvoiceOut)
	}
	if q, _ = f.quote(t, "ERP_PROFESSIONAL"); !near(q.DueNow, 18000) || q.DueAtRenewal != 27000 {
		t.Fatalf("main plan quote %+v", q)
	}
}

// What the plans page says about plans that need no purchase, and what a plan adds.
func TestQuoteActions(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	f.addQuotePlan(t, "ERP_ENTERPRISE_X")
	if _, err := f.buy(t, "LIBRARY_STARTER"); err != nil {
		t.Fatal(err)
	}
	for code, want := range map[string]string{
		"TREASURY_GROWTH":    QuoteActionCurrent,
		"LIBRARY_STARTER":    QuoteActionAdded,
		"MARKETFLOW_STARTER": QuoteActionCovered,
		"ERP_ENTERPRISE_X":   QuoteActionContactSales,
	} {
		if q, _ := f.quote(t, code); q.Action != want || q.DueNow != 0 || q.Message == "" {
			t.Errorf("%s: %+v, want %s with a message and nothing due", code, q, want)
		}
	}
	q, all := f.quote(t, "MARKETFLOW_LITE")
	if all.MonthlyNow != 9500 || all.PlanCode != "TREASURY_GROWTH" || all.Currency != "KES" {
		t.Errorf("header %+v", all)
	}
	if q.TotalItems != 5 || q.IncludedItems != 1 || len(q.NewFeatures) != 3 || containsString(q.NewFeatures, "contact_management") {
		t.Errorf("what Lite adds: %+v", q)
	}
	if len(q.NewLimits) != 1 || q.NewLimits[0].Key != "max_contacts" || q.NewLimits[0].To != 2000 ||
		q.NewLimits[0].From == nil || *q.NewLimits[0].From != 200 {
		t.Errorf("limits Lite raises: %+v", q.NewLimits)
	}

	// A lapsed subscription is renewed first.
	if err := f.client.TenantSubscription.UpdateOneID(f.sub(t).ID).SetStatus(tenantsubscription.StatusEXPIRED).Exec(context.Background()); err != nil {
		t.Fatal(err)
	}
	if q, _ := f.quote(t, "MARKETFLOW_LITE"); q.Action != QuoteActionUnavailable || q.Reason != "subscription_inactive" {
		t.Errorf("quote on a lapsed subscription: %+v", q)
	}
}

// A cheaper tier is a downgrade: at the renewal on a paid plan, at once on a trial.
func TestQuoteForACheaperTier(t *testing.T) {
	for _, status := range []tenantsubscription.Status{tenantsubscription.StatusACTIVE, tenantsubscription.StatusTRIAL} {
		f := newAddOnFixture(t, status)
		f.addPlan(t, "TREASURY_STARTER_X", "treasury", 1, 3000, map[string]any{"max_users": 3}, "payment_collection")
		q, _ := f.quote(t, "TREASURY_STARTER_X")
		waits := status == tenantsubscription.StatusACTIVE
		if q.Action != QuoteActionDowngrade || (q.StartsAt != nil) != waits || q.DueNow != 0 || q.MonthlyAfter != 3000 {
			t.Errorf("%s: %+v", status, q)
		}
	}
}

func TestQuotePlansWithoutSubscription(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	res, err := f.svc.QuotePlans(context.Background(), uuid.New())
	if err != nil || len(res.Quotes) != 0 || res.PlanCode != "" {
		t.Fatalf("quotes without a subscription: %+v %v", res, err)
	}
}

// The move under the anchor rule is one step for the company: the old main plan is on as an add-on
// at once, its apps stay on, and there is one payment for both.
func TestAnchorMoveKeepsTheOldPlanWithOnePayment(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	f.addERPGrowth(t)
	upgrades := f.billUpgrades()
	res, err := f.buy(t, "ERP_GROWTH_X")
	if err != nil {
		t.Fatal(err)
	}
	if res.AddOnPayment == nil || res.InvoiceID != "inv-upgrade" || res.IntentID != "intent-upgrade" {
		t.Fatalf("no payment to make in the answer: %+v", res.AddOnPayment)
	}
	if len(f.bills) != 0 || len(*upgrades) != 1 {
		t.Fatalf("want one invoice, got %d for the change and %d for the add-on", len(*upgrades), len(f.bills))
	}
	b := (*upgrades)[0]
	if b.From.PlanCode != "TREASURY_GROWTH" || b.To.PlanCode != "ERP_GROWTH_X" || !near(b.Charge.NetAmount, 8000) {
		t.Fatalf("charge for the new main plan: %+v", b)
	}
	if b.Kept == nil || b.Kept.ProductCode != "treasury" || !near(b.Kept.Proration.NetAmount, 3200) || b.Kept.NextPeriodMonthly != 4800 {
		t.Fatalf("charge for the plan that stays: %+v", b.Kept)
	}
	for _, code := range []string{"treasury", "erp"} {
		if r := f.row(t, code); r.Status != productsubscription.StatusActive {
			t.Errorf("%s is %s after the move", code, r.Status)
		}
	}
	if r := f.row(t, "treasury"); !IsBilledAddOn(r) || r.OverridePlanID == nil || *r.OverridePlanID != f.plans["TREASURY_GROWTH"].ID {
		t.Fatalf("the old main plan is not an add-on: %+v", r)
	}
	if !containsString(res.Subscription.Features, "escrow_management") || !containsString(res.Subscription.Features, "hr_management") {
		t.Fatalf("features of both plans expected: %v", res.Subscription.Features)
	}
	if res.Subscription.Limits["max_users"] != 30 || res.Subscription.Limits["max_contacts"] != 200 {
		t.Fatalf("the higher of the two limits expected: %v", res.Subscription.Limits)
	}
}

// On trial the move is free, and both plans are billed with the first invoice.
func TestAnchorMoveDuringTheTrial(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusTRIAL)
	f.addERPGrowth(t)
	upgrades := f.billUpgrades()
	if q, _ := f.quote(t, "ERP_GROWTH_X"); q.DueNow != 0 || q.MonthlyAfter != 24800 {
		t.Fatalf("quote on trial: %+v", q)
	}
	if _, err := f.buy(t, "ERP_GROWTH_X"); err != nil {
		t.Fatal(err)
	}
	for _, b := range *upgrades {
		if b.Charge.NetAmount != 0 || (b.Kept != nil && b.Kept.Proration.NetAmount != 0) {
			t.Fatalf("billed during the trial: %+v", b)
		}
	}
	if r := f.row(t, "treasury"); r.Status != productsubscription.StatusTrial || !IsBilledAddOn(r) {
		t.Fatalf("the plan that stays: %s billed %v", r.Status, IsBilledAddOn(r))
	}
	if got := f.monthly(t); got != 24800 {
		t.Fatalf("the first invoice bills %.2f a month", got)
	}
}

// The platform owner can take a plan for a company with nothing billed until the renewal.
func TestTakePlanFreeUntilTheRenewal(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	f.addERPGrowth(t)
	upgrades := f.billUpgrades()
	take := func(code string) {
		t.Helper()
		if _, err := f.svc.PurchaseAddOn(context.Background(), AddOnInput{TenantID: f.tenant, PlanCode: code, FreeUntilRenewal: true}); err != nil {
			t.Fatal(err)
		}
	}
	take("LIBRARY_STARTER")
	take("ERP_GROWTH_X")
	for _, b := range f.bills {
		if b.Proration.NetAmount != 0 {
			t.Fatalf("add-on billed for this period: %+v", b)
		}
	}
	for _, b := range *upgrades {
		if b.Charge.NetAmount != 0 || (b.Kept != nil && b.Kept.Proration.NetAmount != 0) {
			t.Fatalf("plan change billed for this period: %+v", b)
		}
	}
	if got := f.monthly(t); got != 20000+4800+1500 {
		t.Fatalf("the renewal bills %.2f a month", got)
	}
}

// Everything is there already, so a dearer plan is refused and the main plan stays.
func TestCoveredPlanIsRefusedBeforeTheAnchorRule(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	f.addPlan(t, "MARKETFLOW_BIG", "marketflow", 3, 9000, nil, "lead_management", "landing_pages")
	if err := f.svc.AssignProductPlan(context.Background(), f.tenant, "erp", "ERP_PROFESSIONAL"); err != nil {
		t.Fatal(err)
	}
	_, err := f.buy(t, "MARKETFLOW_BIG")
	if ce, ok := AsConflictError(err); !ok || ce.Reason != ConflictReasonCovered {
		t.Fatalf("want covered, got %v", err)
	}
	if f.sub(t).PlanID != f.plans["TREASURY_GROWTH"].ID {
		t.Fatal("the main plan moved")
	}
}

// A plan sold by quote has a list price of 0. Nobody can take it on their own.
func TestQuotePlanCannotBeTakenForFree(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	f.addQuotePlan(t, "ERP_ENTERPRISE_X")
	ctx := context.Background()
	other := uuid.New()
	for name, try := range map[string]func() error{
		"plans page": func() error { _, err := f.buy(t, "ERP_ENTERPRISE_X"); return err },
		"plan change": func() error {
			_, err := f.svc.ChangePlan(ctx, ChangePlanInput{TenantID: f.tenant, NewPlanCode: "ERP_ENTERPRISE_X"})
			return err
		},
		"checkout": func() error {
			_, err := f.svc.InitiateSubscription(ctx, InitiateSubscriptionInput{TenantID: f.tenant, PlanCode: "ERP_ENTERPRISE_X"})
			return err
		},
		"first subscription": func() error {
			_, err := f.svc.CreateSubscription(ctx, CreateInput{TenantID: other, TenantSlug: "other-co", TenantName: "Other",
				PlanCode: "ERP_ENTERPRISE_X", TermsAccepted: true, TermsVersion: "v1"})
			return err
		},
	} {
		if ce, ok := AsConflictError(try()); !ok || ce.Reason != ConflictReasonContactSales {
			t.Errorf("%s: a plan sold by quote was not refused", name)
		}
	}
	// The platform owner can still put a company on it.
	if _, err := f.svc.ChangePlan(ctx, ChangePlanInput{TenantID: f.tenant, NewPlanCode: "ERP_ENTERPRISE_X", ByPlatform: true}); err != nil {
		t.Fatalf("platform owner: %v", err)
	}
}

// A company on a free plan that takes a paid plan of another service pays for the rest of the
// period, as it would for an add-on. The free plan stays on top at no charge.
func TestPaidPlanFromAFreeMainPlan(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	upgrades := f.billUpgrades()
	if err := f.client.TenantSubscription.UpdateOneID(f.sub(t).ID).SetPlanID(f.plans["MARKETFLOW_STARTER"].ID).Exec(context.Background()); err != nil {
		t.Fatal(err)
	}
	q, _ := f.quote(t, "LIBRARY_STARTER")
	if !near(q.DueNow, 1000) || q.MonthlyAfter != 1500 {
		t.Fatalf("quote %+v", q)
	}
	res, err := f.buy(t, "LIBRARY_STARTER")
	if err != nil {
		t.Fatal(err)
	}
	if res.Subscription.PlanCode != "LIBRARY_STARTER" || len(*upgrades) != 1 || !near((*upgrades)[0].Charge.NetAmount, 1000) {
		t.Fatalf("plan %s, bills %+v", res.Subscription.PlanCode, *upgrades)
	}
	if !containsString(res.Subscription.Features, "contact_management") {
		t.Fatalf("the free plan is gone: %v", res.Subscription.Features)
	}
	if got := f.monthly(t); got != 1500 {
		t.Fatalf("the renewal bills %.2f a month", got)
	}
}

// Removing an add-on takes the company back to what its main plan includes. An app the main plan
// has stays on at that level.
func TestRemovedAddOnKeepsTheAppOfTheMainPlan(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	ctx := context.Background()
	if _, err := f.client.FeatureDefinition.Create().SetFeatureCode("library_basic").SetServiceTag("library").SetLabel("Library").Save(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.PlanFeature.Create().SetPlanID(f.plans["TREASURY_GROWTH"].ID).SetFeatureCode("library_basic").SetIsIncluded(true).Save(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.buy(t, "LIBRARY_STARTER"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CancelAddOnAtPeriodEnd(ctx, f.tenant, "library", "u1"); err != nil {
		t.Fatal(err)
	}
	if q, all := f.quote(t, "LIBRARY_STARTER"); q.Action != QuoteActionAddOn || q.Reason != "resume" || q.DueNow != 0 || all.MonthlyNow != 8000 {
		t.Fatalf("quote for an add-on due to end: %+v, bill now %.2f", q, all.MonthlyNow)
	}
	if _, err := f.svc.RenewSubscription(ctx, RenewInput{TenantID: f.tenant}); err != nil {
		t.Fatal(err)
	}
	r := f.row(t, "library")
	if r.Status != productsubscription.StatusActive || r.OverridePlanID != nil || IsBilledAddOn(r) || r.DeactivatedAt != nil {
		t.Fatalf("library after the add-on ended: %s plan %v billed %v", r.Status, r.OverridePlanID, IsBilledAddOn(r))
	}
	res, err := f.svc.GetSubscriptionResult(ctx, f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	if !containsString(res.Features, "library_basic") || containsString(res.Features, "circulation") {
		t.Fatalf("features after the add-on ended: %v", res.Features)
	}
}

// An agreed price ends when the plan changes. The price on an open renewal invoice is kept, so the
// coming period is billed at the difference from what was invoiced, not from the list price.
func TestAgreedPriceOnAnOpenRenewalInvoiceIsKept(t *testing.T) {
	f := newAddOnFixture(t, tenantsubscription.StatusACTIVE)
	ctx := context.Background()
	sub, old := f.sub(t), f.plans["TREASURY_GROWTH"]
	if err := f.client.TenantSubscription.UpdateOneID(sub.ID).SetCustomBasePrice(5000).SetMetadata(map[string]any{
		metaLastInvoiceID: uuid.NewString(), metaLastInvoiceStart: sub.CurrentPeriodStart.UTC().Format(time.RFC3339),
		MetaLastInvoicePlanID: old.ID.String(),
	}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	q, _ := f.quote(t, "TREASURY_PROFESSIONAL")
	if q.DueAtRenewal != 10000 || !near(q.DueNow, 6666.67) {
		t.Fatalf("quote from an agreed price: %+v", q)
	}
	if _, err := f.buy(t, "TREASURY_PROFESSIONAL"); err != nil {
		t.Fatal(err)
	}
	if got := InvoicedPlanPrice(f.sub(t), old); got != 5000 {
		t.Fatalf("invoiced price after the change = %.2f, want the agreed 5000", got)
	}
	n, err := f.client.SubscriptionPlan.Query().Where(subscriptionplan.PlanCodeEQ("TREASURY_PROFESSIONAL"), subscriptionplan.IDEQ(f.sub(t).PlanID)).Count(ctx)
	if err != nil || n != 1 {
		t.Fatalf("plan not changed: %v", err)
	}
}
