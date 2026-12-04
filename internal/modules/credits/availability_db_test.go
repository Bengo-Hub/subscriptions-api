package credits

import (
	"context"
	"errors"
	"testing"

	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/modules/billing"
)

// Postgres-backed (skipped unless TEST_DATABASE_URL is set). Owner, 2026-12-04: SMS stays off until
// its provider is fully configured; while off it can be neither bought nor spent, and the tenant's
// snapshot offers nothing to buy. A business's own row overrides the platform switch.
func TestASwitchedOffChannelCannotBeBoughtOrSpent(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	f.grant(t, "sms", KindBundle, "bundle_100", "g1", 1)
	if err := f.svc.SetPlatformChannels(ctx, map[string]bool{billing.ServiceSMS: false}); err != nil {
		t.Fatal(err)
	}

	if d := f.spend(t, "sms", 1, "off-1"); d.Allowed || d.Reason != ReasonServiceUnavailable {
		t.Fatalf("an SMS spend while SMS is off: %+v", d)
	}
	if f.bal(t, "sms") != 100 {
		t.Fatalf("a refused spend takes nothing: %d", f.bal(t, "sms"))
	}
	_, err := f.svc.InitiatePurchase(ctx, PurchaseInput{TenantID: f.tenantID, Service: "sms", Kind: KindBundle, Code: "bundle_100"})
	if !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("buying SMS while off: %v", err)
	}
	sms, _ := billing.LookupMeteredService(billing.ServiceSMS)
	snap, err := f.svc.Snapshot(ctx, f.tenantID, sms)
	if err != nil || snap.Available || len(snap.Bundles) != 0 || snap.Reason != ReasonServiceUnavailable {
		t.Fatalf("snapshot while off: %+v %v", snap, err)
	}
	wa, _ := billing.LookupMeteredService(billing.ServiceWhatsAppUtility)
	if snap, err := f.svc.Snapshot(ctx, f.tenantID, wa); err != nil || !snap.Available || len(snap.Bundles) == 0 {
		t.Fatalf("WhatsApp stays on: %+v %v", snap, err)
	}

	// The business's own row wins over the platform switch.
	if err := f.svc.setConfigValue(ctx, &f.tenantID, ChannelConfigPrefix+billing.ServiceSMS, "true", "bool", "t"); err != nil {
		t.Fatal(err)
	}
	f.svc.avail.clear()
	if d := f.spend(t, "sms", 1, "on-1"); !d.Allowed {
		t.Fatalf("a business switched on may spend: %+v", d)
	}
}

// Before 2026-12-04 only the base plan's allowance was read, so a paid MarketFlow add-on next to a
// Treasury plan showed "AI credits 150" but granted none. A paid add-on grants its plan's credits;
// one still on its own trial grants the starter credits only.
func TestAPaidAddonGrantsItsPlansAICredits(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	growth := f.plan(t, "MARKETFLOW_GROWTH", map[string]any{"ai_credits_monthly": float64(150)})
	prod, err := f.orm.Product.Create().SetCode("marketflow").SetName("MarketFlow").SetCategory("add_on").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := f.orm.ProductSubscription.Create().SetTenantSubscriptionID(f.subID).SetProductID(prod.ID).
		SetProductCode("marketflow").SetStatus("trial").SetOverridePlanID(growth.ID).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := f.orm.TenantSubscription.Query().Where(tenantsubscription.IDEQ(f.subID)).WithPlan().Only(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if l, trial, err := f.svc.allowance(ctx, sub, aiAllowanceKey); err != nil || l != TrialStarterCredits || !trial {
		t.Fatalf("an add-on on trial: %d %v %v", l, trial, err)
	}
	if err := f.orm.ProductSubscription.UpdateOne(ps).SetStatus("active").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if l, trial, err := f.svc.allowance(ctx, sub, aiAllowanceKey); err != nil || l != 150 || trial {
		t.Fatalf("a paid add-on: %d %v %v", l, trial, err)
	}
}

// notifications-api's provider health moves the platform SMS switch: a passing test turns it on, a
// run of failures turns it off; other channels and unknown names are ignored.
func TestChannelHealthMovesTheSMSSwitch(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	if err := f.svc.SetPlatformChannels(ctx, map[string]bool{billing.ServiceSMS: false}); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.applyChannelHealth(ctx, channelHealthPayload{Channel: "SMS", Healthy: true}); err != nil {
		t.Fatal(err)
	}
	if on, set := f.svc.channelSetting(ctx, nil, billing.ServiceSMS); !set || !on {
		t.Fatalf("a passing test send should switch SMS on: on=%v set=%v", on, set)
	}
	if err := f.svc.applyChannelHealth(ctx, channelHealthPayload{Channel: "sms", Healthy: false, Reason: "10 failed sends"}); err != nil {
		t.Fatal(err)
	}
	if on, _ := f.svc.channelSetting(ctx, nil, billing.ServiceSMS); on {
		t.Fatal("a run of failures should switch SMS off")
	}
	if err := f.svc.applyChannelHealth(ctx, channelHealthPayload{Channel: "fax", Healthy: true}); err != nil {
		t.Fatalf("an unknown channel is ignored: %v", err)
	}
}
