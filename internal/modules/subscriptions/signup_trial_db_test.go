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
	if sub.Status != "TRIAL" || sub.TermsVersion != nil || sub.TermsAcceptedAt != nil {
		t.Fatalf("sign-up trial %s, terms %v %v", sub.Status, sub.TermsVersion, sub.TermsAcceptedAt)
	}
}
