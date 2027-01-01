package credits

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/modules/billing"
)

// What costs money per use (AI work, SMS, WhatsApp) is free only for the platform owner's own tenant
// (owner, 2026-11-12 for AI, 2027-01-01 for messages). The demo sandbox, whose password is public, and
// a tenant flagged exempt are refused without a subscription and credits; they keep their exemption
// for everything else.
func TestOnlyThePlatformTenantUsesPaidServicesFree(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	mk := func(slug string, flagged bool) uuid.UUID {
		t.Helper()
		tn, err := f.orm.Tenant.Create().SetID(uuid.New()).SetName(slug).SetSlug(slug).SetSubscriptionExempt(flagged).Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return tn.ID
	}
	platform, demo, flagged := mk("codevertex", false), mk("codevertex-demo", false), mk("flagged", true)

	paid := []string{billing.ServiceAI, billing.ServiceSMS, billing.ServiceWhatsApp}
	for _, c := range billing.WhatsAppCategories() {
		paid = append(paid, c.Code)
	}
	for _, service := range paid {
		d, err := f.svc.Consume(ctx, ConsumeInput{TenantID: platform, Service: service, Units: 5, Key: "platform-" + service})
		if err != nil || !d.Allowed || !d.Exempt {
			t.Errorf("platform tenant, %s: %+v %v", service, d, err)
		}
		for name, id := range map[string]uuid.UUID{"demo": demo, "flagged": flagged} {
			d, err := f.svc.Consume(ctx, ConsumeInput{TenantID: id, Service: service, Units: 5, Key: name + "-" + service})
			if err != nil || d.Allowed || d.Exempt {
				t.Errorf("%s tenant spent %s without credits: %+v %v", name, service, d, err)
			}
			if d, err := f.svc.Check(ctx, id, service, 1, false); err != nil || d.Allowed {
				t.Errorf("%s tenant may send %s: %+v %v", name, service, d, err)
			}
		}
	}

	etims, _ := billing.LookupMeteredService(billing.ServiceETIMS)
	for name, id := range map[string]uuid.UUID{"platform": platform, "demo": demo, "flagged": flagged} {
		if !f.svc.exempt(ctx, id, etims) {
			t.Errorf("%s tenant lost its exemption for %s", name, etims.Label)
		}
	}
}

// A flagged tenant that has a subscription and bought credits sends and pays like anyone.
func TestFlaggedTenantPaysForItsMessages(t *testing.T) {
	f := newFixture(t, map[string]any{})
	if _, err := f.orm.Tenant.UpdateOneID(f.tenantID).SetSubscriptionExempt(true).Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := f.spend(t, "whatsapp", 1, "before"); d.Allowed {
		t.Fatalf("sent without credits: %+v", d)
	}
	f.grant(t, "whatsapp", KindBundle, "bundle_100", "g", 1)
	if d := f.spend(t, "whatsapp", 1, "after"); !d.Allowed || d.Exempt {
		t.Fatalf("with credits: %+v", d)
	}
	if got := f.bal(t, billing.ServiceWhatsAppUtility); got != 99 {
		t.Fatalf("balance = %d, want 99", got)
	}
}
