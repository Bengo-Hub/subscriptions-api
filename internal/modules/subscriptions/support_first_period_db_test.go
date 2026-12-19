package subscriptions

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent/supportagreement"
)

// A website is sold as a one-time build with its first year of hosting in the price: the first
// charge is for the second year and falls due on the first anniversary.
func TestStandardAgreementWithFirstPeriodIncluded(t *testing.T) {
	svc, client := newSupportTestService(t)
	ctx := context.Background()
	onboarded := time.Now().UTC().Truncate(time.Microsecond)
	tn, err := client.Tenant.Create().SetID(uuid.New()).SetName("Acme BnB").SetSlug("bnb-" + uuid.NewString()[:6]).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	license := mustPlan(t, client, "WEBSITE_ONE_TIME", "ONE_TIME", 45000) // test fixture only; no such plan is seeded
	support := mustPlan(t, client, "SUPPORT_WEBSITE", "ANNUAL", 7000)
	if err := client.SubscriptionPlan.UpdateOneID(support.ID).
		SetMetadata(map[string]any{"support_plan": true, MetaFirstPeriodIncluded: true}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.TenantSubscription.Create().
		SetTenantID(tn.ID).SetPlanID(license.ID).
		SetCurrentPeriodStart(onboarded).SetCurrentPeriodEnd(onboarded.AddDate(100, 0, 0)).
		SetBillingCycle("ONE_TIME").SetStatus("ACTIVE").SetCreatedAt(onboarded).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.EnsureStandardSupportAgreements(ctx, onboarded); err != nil {
		t.Fatal(err)
	}
	a, err := client.SupportAgreement.Query().Where(supportagreement.TenantIDEQ(tn.ID)).Only(ctx)
	if err != nil {
		t.Fatal(err)
	}
	renewal := addMonthsClamped(onboarded, 12)
	if a.BillingTiming != supportagreement.BillingTimingADVANCE || a.CycleCount != 1 || !a.NextPeriodStart.Equal(renewal) {
		t.Fatalf("agreement timing=%s cycles=%d next=%s, want ADVANCE 1 %s", a.BillingTiming, a.CycleCount, a.NextPeriodStart, renewal)
	}

	// Nothing to pay during the first year.
	if _, err := svc.GenerateDueSupportCycles(ctx, renewal.AddDate(0, 0, -SupportFeeInvoiceLeadDays-1)); err != nil {
		t.Fatal(err)
	}
	if cs := cyclesOf(t, client, a.ID); len(cs) != 0 {
		t.Fatalf("%d charges inside the paid year", len(cs))
	}

	// The renewal appears one invoice lead before the anniversary and covers the year ahead.
	if _, err := svc.GenerateDueSupportCycles(ctx, renewal.AddDate(0, 0, -SupportFeeInvoiceLeadDays)); err != nil {
		t.Fatal(err)
	}
	cs := cyclesOf(t, client, a.ID)
	if len(cs) != 1 || cs[0].BasePrice != 7000 || !cs[0].DueDate.Equal(renewal) || !cs[0].PeriodStart.Equal(renewal) || !cs[0].PeriodEnd.Equal(addMonthsClamped(onboarded, 24)) {
		t.Fatalf("cycles %+v", cs)
	}
}
