package subscriptions

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Postgres-backed (skipped unless TEST_DATABASE_URL is set). A renewal's saved-card charge that is
// accepted as pending and later fails must still send the pay link and email.billing.renewal_due.

// pendingCardRenewal bills n due seats of a carded tenant with the card answering "pending" and
// returns the tenant and the failed card intent Treasury would report later.
func pendingCardRenewal(t *testing.T, f *emailFixture, n int) (uuid.UUID, uuid.UUID) {
	t.Helper()
	tenantID := f.tenant(t, map[string]any{"paystack_auth_code": "AUTH_test"})
	f.seats(t, tenantID, "EMAIL_LITE", n, time.Now().UTC().Add(24*time.Hour).Truncate(time.Second))
	f.treasury.card = SavedCardCharge{Status: "pending"}
	if _, err := f.svc.BillDueEmailLicenseRenewals(context.Background(), zap.NewNop(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if len(f.treasury.cards) != 1 || len(f.treasury.intents) != 0 || len(f.events(t, "billing.renewal_due")) != 0 {
		t.Fatalf("pending card: cards %d intents %d, want the card only and no notice", len(f.treasury.cards), len(f.treasury.intents))
	}
	card := f.treasury.cards[0]
	intentID := uuid.New()
	f.treasury.stored = map[uuid.UUID]PaymentIntentInfo{intentID: {
		ReferenceID:   card["reference_id"].(string),
		ReferenceType: EmailLicenseRefType,
		Status:        "failed",
		Metadata:      card["metadata"].(map[string]any),
	}}
	return tenantID, intentID
}

func TestEmailRenewalCardFailedAfterPendingSendsOnePayLink(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantID, intentID := pendingCardRenewal(t, f, 2)

	sent, err := f.svc.HandleEmailLicensePaymentFailed(ctx, tenantID, intentID)
	if err != nil || !sent {
		t.Fatalf("sent %v err %v, want the pay link sent", sent, err)
	}
	if len(f.treasury.intents) != 1 {
		t.Fatalf("%d pay-link intents, want 1", len(f.treasury.intents))
	}
	req := f.treasury.intents[0]
	cardRef := f.treasury.cards[0]["reference_id"].(string)
	if req["reference_id"] != strings.TrimSuffix(cardRef, emailRenewalCardSuffix) || req["amount"] != 200.0 {
		t.Fatalf("pay-link intent %v, want the renewal reference of the same period (card %s)", req, cardRef)
	}
	due := f.events(t, "billing.renewal_due")
	if len(due) != 1 {
		t.Fatalf("%d renewal_due events, want 1", len(due))
	}
	if data, _ := due[0].Payload["payload"].(map[string]any); data["card_declined"] != true || data["pay_url"] != "https://pay.example/i" {
		t.Fatalf("renewal_due payload %v", data)
	}
	lics := f.client.EmailLicense.Query().AllX(ctx)
	for _, l := range lics {
		if l.Metadata[metaRenewalPayURL] != "https://pay.example/i" || l.Metadata[metaRenewalAmount] != 200.0 ||
			l.Metadata[metaRenewalCollection] != "pay_link" {
			t.Fatalf("seat metadata %v, want the pay link saved", l.Metadata)
		}
	}

	// A redelivered failure (or the webhook as well) creates no second intent and no second notice.
	sent, err = f.svc.HandleEmailLicensePaymentFailed(ctx, tenantID, intentID)
	if err != nil || sent || len(f.treasury.intents) != 1 || len(f.events(t, "billing.renewal_due")) != 1 {
		t.Fatalf("redelivery: sent %v err %v intents %d", sent, err, len(f.treasury.intents))
	}
	// The daily sweep does not bill the period again either.
	if n, err := f.svc.BillDueEmailLicenseRenewals(ctx, zap.NewNop(), time.Now().UTC()); err != nil || n != 0 {
		t.Fatalf("sweep billed %d err %v after the pay link", n, err)
	}
}

func TestEmailRenewalCardFailureIgnoredWhenThePeriodIsPaid(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantID, intentID := pendingCardRenewal(t, f, 1)

	// The period was paid another way before the failure arrived.
	items, err := parseEmailRenewalItems(f.treasury.stored[intentID].Metadata)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.svc.applyEmailLicenseRenewal(ctx, tenantID, "paid-elsewhere", items); err != nil || n != 1 {
		t.Fatalf("renewed %d err %v", n, err)
	}
	sent, err := f.svc.HandleEmailLicensePaymentFailed(ctx, tenantID, intentID)
	if err != nil || sent || len(f.treasury.intents) != 0 || len(f.events(t, "billing.renewal_due")) != 0 {
		t.Fatalf("paid period: sent %v err %v intents %d", sent, err, len(f.treasury.intents))
	}
}

func TestEmailUpgradeAndPayLinkFailuresAreIgnored(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantID, cardIntent := pendingCardRenewal(t, f, 1)
	card := f.treasury.stored[cardIntent]
	lic := f.client.EmailLicense.Query().FirstX(ctx)

	upgrade, payLink, stillPending := uuid.New(), uuid.New(), uuid.New()
	f.treasury.stored[upgrade] = PaymentIntentInfo{
		ReferenceID: "EMAILUPG-x", ReferenceType: EmailLicenseRefType, Status: "failed",
		Metadata: map[string]any{"kind": EmailPaymentKindUpgrade, "license_id": lic.ID.String(), "to_plan_code": "EMAIL_PRO"},
	}
	// A failed attempt on the pay link itself leaves the link open: no second notice.
	f.treasury.stored[payLink] = PaymentIntentInfo{
		ReferenceID: strings.TrimSuffix(card.ReferenceID, emailRenewalCardSuffix), ReferenceType: EmailLicenseRefType,
		Status: "failed", Metadata: card.Metadata,
	}
	// A failure event for an intent Treasury now reports settled (or pending) changes nothing.
	f.treasury.stored[stillPending] = PaymentIntentInfo{
		ReferenceID: card.ReferenceID, ReferenceType: EmailLicenseRefType, Status: "succeeded", Metadata: card.Metadata,
	}
	for name, id := range map[string]uuid.UUID{"upgrade": upgrade, "pay link": payLink, "settled": stillPending} {
		sent, err := f.svc.HandleEmailLicensePaymentFailed(ctx, tenantID, id)
		if err != nil || sent {
			t.Fatalf("%s failure: sent %v err %v", name, sent, err)
		}
	}
	if len(f.treasury.intents) != 0 || len(f.events(t, "billing.renewal_due")) != 0 {
		t.Fatalf("ignored failures created %d intents", len(f.treasury.intents))
	}
	if got := f.reload(t, lic.ID).Metadata[metaRenewalCollection]; got != "saved_card" {
		t.Fatalf("collection %v, want saved_card untouched", got)
	}
}
