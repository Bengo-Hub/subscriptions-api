package subscriptions

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// Owner, 2026-12-02: the demo tenant gets the Free plan. Its exempt answer is marked
// is_demo_bypass on the normal path, so each product applies its free plan (MarketFlow's
// DEMO_PLAN_CODE); the platform owner's own tenant is exempt but not marked.
func TestExemptResultMarksTheDemoTenant(t *testing.T) {
	svc, client := newSupportTestService(t)
	ctx := context.Background()
	demo := client.Tenant.Create().SetID(uuid.New()).SetName("Demo").SetSlug(demoSlug).SaveX(ctx)
	owner := client.Tenant.Create().SetID(uuid.New()).SetName("Codevertex").SetSlug(platformOwnerSlug).SaveX(ctx)

	d, err := svc.GetSubscriptionResult(ctx, demo.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Exempt || !d.IsDemoBypass {
		t.Fatalf("demo: exempt %v, demo bypass %v", d.Exempt, d.IsDemoBypass)
	}
	o, err := svc.GetSubscriptionResult(ctx, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !o.Exempt || o.IsDemoBypass {
		t.Fatalf("platform owner: exempt %v, demo bypass %v", o.Exempt, o.IsDemoBypass)
	}
}
