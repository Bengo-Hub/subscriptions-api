package subscriptions

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// auth-api's sign-up trial needs no terms acceptance and records none; any other subscribe
// without the terms is still refused (every new tenant was left without a plan, 2026-06-20 to
// 2026-11-25).
func TestSignupTrialNeedsNoTerms(t *testing.T) {
	svc, client := newSupportTestService(t)
	ctx := context.Background()
	plan, err := client.SubscriptionPlan.Create().SetPlanCode("MARKETFLOW_STARTER_T" + uuid.NewString()[:4]).SetName("Starter").
		SetDescription("free").SetBillingCycle("MONTHLY").SetBasePrice(0).SetCurrency("KES").SetTierOrder(1).SetIsPublic(true).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	newTenant := func() uuid.UUID {
		id := uuid.New()
		if _, err := client.Tenant.Create().SetID(id).SetName("New").SetSlug("new-" + id.String()[:8]).Save(ctx); err != nil {
			t.Fatal(err)
		}
		return id
	}
	in := CreateInput{TenantID: newTenant(), PlanCode: plan.PlanCode, TrialDays: 14}
	if _, err := svc.CreateSubscription(ctx, in); !errors.Is(err, ErrTermsNotAccepted) {
		t.Fatalf("a subscribe without the terms: %v", err)
	}
	in.SignupTrial = true
	res, err := svc.CreateSubscription(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := svc.getSubscription(ctx, in.TenantID)
	if err != nil || res == nil {
		t.Fatal(err)
	}
	// A business that subscribes itself asks for a year and gets the 7 days of the plan; on a plan
	// without a trial it gets none.
	for planDays, want := range map[int]int{7: 7, 0: 0} {
		if _, err := client.SubscriptionPlan.UpdateOneID(plan.ID).SetFreeTrialDays(planDays).Save(ctx); err != nil {
			t.Fatal(err)
		}
		own := CreateInput{TenantID: newTenant(), PlanCode: plan.PlanCode, TrialDays: 365, PlanTrialOnly: true, TermsAccepted: true, TermsVersion: "2026-01"}
		if _, err := svc.CreateSubscription(ctx, own); err != nil {
			t.Fatal(err)
		}
		got, err := svc.getSubscription(ctx, own.TenantID)
		if err != nil {
			t.Fatal(err)
		}
		if want == 0 && got.TrialEndsAt != nil {
			t.Fatalf("a plan without a trial gave one until %v", got.TrialEndsAt)
		}
		if want > 0 && (got.TrialEndsAt == nil || got.TrialEndsAt.Sub(got.CurrentPeriodStart).Hours() != float64(want*24)) {
			t.Fatalf("trial until %v, want %d days from %v", got.TrialEndsAt, want, got.CurrentPeriodStart)
		}
	}
	if sub.Status != "TRIAL" || sub.TermsVersion != nil || sub.TermsAcceptedAt != nil {
		t.Fatalf("sign-up trial %s, terms %v %v", sub.Status, sub.TermsVersion, sub.TermsAcceptedAt)
	}
}
