package subscriptions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/emaillicense"
	"github.com/bengobox/subscription-service/internal/ent/outboxevent"
)

// Postgres-backed (skipped unless TEST_DATABASE_URL is set). Phase 4 of the 2026-11-30 mail plan:
// expires_at on purchase, renewal billing, grace then suspension then expiry, paid upgrades,
// reactivation and unsuspend rules.

type fakeEmailTreasury struct {
	intents   []map[string]any
	cards     []map[string]any
	intentErr error
	card      SavedCardCharge
	cardErr   error
	// stored answers GetPaymentIntent; reads counts the calls.
	stored map[uuid.UUID]PaymentIntentInfo
	reads  int
}

func (f *fakeEmailTreasury) GetPaymentIntent(_ context.Context, _, intentID uuid.UUID) (PaymentIntentInfo, error) {
	f.reads++
	in, ok := f.stored[intentID]
	if !ok {
		return PaymentIntentInfo{}, errors.New("payment intent not found")
	}
	return in, nil
}

func (f *fakeEmailTreasury) CreatePaymentIntent(_ context.Context, _ uuid.UUID, req map[string]any) (map[string]any, error) {
	f.intents = append(f.intents, req)
	if f.intentErr != nil {
		return nil, f.intentErr
	}
	return map[string]any{"intent_id": uuid.NewString(), "initiate_url": "https://pay.example/i"}, nil
}

func (f *fakeEmailTreasury) ChargeSavedCard(_ context.Context, _ uuid.UUID, _ string, req map[string]any) (SavedCardCharge, error) {
	f.cards = append(f.cards, req)
	return f.card, f.cardErr
}

type emailFixture struct {
	svc      *Service
	client   *ent.Client
	treasury *fakeEmailTreasury
	plans    map[string]*ent.EmailPlan
}

func newEmailFixture(t *testing.T) *emailFixture {
	t.Helper()
	svc, client := newSupportTestService(t)
	ctx := context.Background()
	if _, err := client.Product.Create().SetCode("email-hosting").SetName("Email hosting").SetCategory("product").Save(ctx); err != nil {
		t.Fatal(err)
	}
	f := &emailFixture{svc: svc, client: client, treasury: &fakeEmailTreasury{}, plans: map[string]*ent.EmailPlan{}}
	svc.emailTreasury = f.treasury
	for code, price := range map[string]float64{"EMAIL_LITE": 100, "EMAIL_PRO": 300, "EMAIL_FREE": 0} {
		p, err := client.EmailPlan.Create().SetCode(code).SetName(code).SetPricePerUserMonthly(price).
			SetStoragePerUserGB(5).SetFeaturesJSON(map[string]any{"max_daily_sends_per_seat": 300}).Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		f.plans[code] = p
	}
	return f
}

// tenant creates a tenant with an ACTIVE subscription and returns its id.
func (f *emailFixture) tenant(t *testing.T, meta map[string]any) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	plan, err := f.client.SubscriptionPlan.Create().
		SetPlanCode("BASE_" + uuid.NewString()[:6]).SetName("Base").SetDescription("Base").SetBillingCycle("MONTHLY").
		SetBasePrice(0).SetCurrency("KES").SetTierOrder(1).SetIsPublic(true).SetServiceTag("auth").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tn, err := f.client.Tenant.Create().SetID(uuid.New()).SetName("Mail Co").SetSlug("mail-" + uuid.NewString()[:6]).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	c := f.client.TenantSubscription.Create().SetTenantID(tn.ID).SetPlanID(plan.ID).SetStatus("ACTIVE").
		SetBillingCycle("MONTHLY").SetCurrentPeriodStart(now).SetCurrentPeriodEnd(now.AddDate(0, 1, 0))
	if meta != nil {
		c.SetMetadata(meta)
	}
	if _, err := c.Save(ctx); err != nil {
		t.Fatal(err)
	}
	return tn.ID
}

// seats buys n seats (as a paid purchase) and sets their expires_at.
func (f *emailFixture) seats(t *testing.T, tenantID uuid.UUID, plan string, n int, expires time.Time) []*ent.EmailLicense {
	t.Helper()
	lics, err := f.svc.FulfillEmailLicensePurchase(context.Background(), tenantID, uuid.New(), plan, n, EmailBillingMonthly)
	if err != nil || len(lics) != n {
		t.Fatalf("purchase: %v (%d seats)", err, len(lics))
	}
	for i, l := range lics {
		lics[i] = f.client.EmailLicense.UpdateOneID(l.ID).SetExpiresAt(expires).SaveX(context.Background())
	}
	return lics
}

func (f *emailFixture) assign(t *testing.T, lic *ent.EmailLicense, email string) *ent.EmailLicense {
	t.Helper()
	return f.client.EmailLicense.UpdateOneID(lic.ID).SetAssignedToEmail(email).SetStatus(emaillicense.StatusASSIGNED).
		SetMetadata(map[string]any{"notify_email": "admin@acme.example"}).SaveX(context.Background())
}

func (f *emailFixture) events(t *testing.T, eventType string) []*ent.OutboxEvent {
	t.Helper()
	evs, err := f.client.OutboxEvent.Query().Where(outboxevent.EventTypeEQ(eventType)).All(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func (f *emailFixture) reload(t *testing.T, id uuid.UUID) *ent.EmailLicense {
	t.Helper()
	return f.client.EmailLicense.GetX(context.Background(), id)
}

func TestEmailPurchaseSetsExpiryAndIsIdempotent(t *testing.T) {
	f := newEmailFixture(t)
	tenantID := f.tenant(t, nil)
	intent := uuid.New()
	before := time.Now().UTC()
	lics, err := f.svc.FulfillEmailLicensePurchase(context.Background(), tenantID, intent, "EMAIL_LITE", 2, EmailBillingMonthly)
	if err != nil || len(lics) != 2 {
		t.Fatalf("purchase: %v", err)
	}
	for _, l := range lics {
		if l.ExpiresAt == nil {
			t.Fatal("expires_at not set on purchase")
		}
		want := before.AddDate(0, 1, 0)
		if d := l.ExpiresAt.Sub(want); d < -time.Minute || d > time.Minute {
			t.Fatalf("expires_at %v, want about %v (one month)", l.ExpiresAt, want)
		}
	}
	again, err := f.svc.FulfillEmailLicensePurchase(context.Background(), tenantID, intent, "EMAIL_LITE", 2, EmailBillingMonthly)
	if err != nil || len(again) != 0 {
		t.Fatalf("second delivery granted %d seats, err %v", len(again), err)
	}
	if n := f.client.EmailLicense.Query().CountX(context.Background()); n != 2 {
		t.Fatalf("%d seats after a redelivery, want 2", n)
	}
}

func TestEmailYearlySeatRenewsForAYear(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	f.client.EmailPlan.UpdateOneID(f.plans["EMAIL_LITE"].ID).SetPricePerUserYearly(960).ExecX(ctx)
	tenantID := f.tenant(t, nil)
	before := time.Now().UTC()
	lics, err := f.svc.FulfillEmailLicensePurchase(ctx, tenantID, uuid.New(), "EMAIL_LITE", 1, EmailBillingYearly)
	if err != nil || len(lics) != 1 {
		t.Fatalf("purchase: %v", err)
	}
	if d := lics[0].ExpiresAt.Sub(before.AddDate(1, 0, 0)); d < -time.Minute || d > time.Minute {
		t.Fatalf("expires_at %v, want a year from now", lics[0].ExpiresAt)
	}

	paidFrom := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	f.client.EmailLicense.UpdateOneID(lics[0].ID).SetExpiresAt(paidFrom).ExecX(ctx)
	if n, err := f.svc.BillDueEmailLicenseRenewals(ctx, zap.NewNop(), time.Now().UTC()); err != nil || n != 1 {
		t.Fatalf("billed %d, %v", n, err)
	}
	req := f.treasury.intents[0]
	if req["amount"] != 960.0 {
		t.Fatalf("renewal amount %v, want the yearly price", req["amount"])
	}
	items, err := parseEmailRenewalItems(req["metadata"].(map[string]any))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.svc.applyEmailLicenseRenewal(ctx, tenantID, "pay-1", items); err != nil || n != 1 {
		t.Fatalf("renewed %d, %v", n, err)
	}
	got := f.reload(t, lics[0].ID)
	if !got.ExpiresAt.Equal(paidFrom.AddDate(1, 0, 0)) {
		t.Fatalf("expires_at %v, want %v", got.ExpiresAt, paidFrom.AddDate(1, 0, 0))
	}
	if emailBillingCycle(got.Metadata) != EmailBillingYearly {
		t.Fatal("the seat must stay yearly after a renewal")
	}
}

func TestEmailRenewalBilledOncePerPeriodWithPayLink(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantID := f.tenant(t, nil)
	lics := f.seats(t, tenantID, "EMAIL_LITE", 2, time.Now().UTC().Add(48*time.Hour))
	f.seats(t, tenantID, "EMAIL_LITE", 1, time.Now().UTC().AddDate(0, 0, 20)) // not due yet

	n, err := f.svc.BillDueEmailLicenseRenewals(ctx, zap.NewNop(), time.Now().UTC())
	if err != nil || n != 2 {
		t.Fatalf("billed %d err %v, want the 2 due seats", n, err)
	}
	if len(f.treasury.intents) != 1 {
		t.Fatalf("%d intents, want one per tenant", len(f.treasury.intents))
	}
	req := f.treasury.intents[0]
	if req["amount"] != 200.0 || req["reference_type"] != EmailLicenseRefType {
		t.Fatalf("intent %v", req)
	}
	meta := req["metadata"].(map[string]any)
	if meta["kind"] != EmailPaymentKindRenewal || len(meta["licenses"].([]any)) != 2 {
		t.Fatalf("intent metadata %v", meta)
	}
	if got := f.reload(t, lics[0].ID).Metadata[metaRenewalBilledFor]; got != lics[0].ExpiresAt.UTC().Format(time.RFC3339) {
		t.Fatalf("renewal_billed_for %v", got)
	}
	due := f.events(t, "billing.renewal_due")
	if len(due) != 1 {
		t.Fatal("want one renewal_due notification")
	}
	// The notice names the plan and its seats, and the licences page gets the pay link.
	data, _ := due[0].Payload["payload"].(map[string]any)
	plans, _ := data["plans"].([]any)
	if len(plans) != 1 || plans[0].(map[string]any)["plan_name"] != "EMAIL_LITE" || data["grace_days"] == nil {
		t.Fatalf("renewal_due payload %v", data)
	}
	if got := f.reload(t, lics[0].ID).Metadata[metaRenewalPayURL]; got != "https://pay.example/i" {
		t.Fatalf("renewal_pay_url %v", got)
	}

	// The next daily run bills nothing new for the same period.
	n, err = f.svc.BillDueEmailLicenseRenewals(ctx, zap.NewNop(), time.Now().UTC())
	if err != nil || n != 0 || len(f.treasury.intents) != 1 {
		t.Fatalf("second run billed %d (intents %d) err %v", n, len(f.treasury.intents), err)
	}
}

func TestEmailRenewalSavedCardAndDeclinedFallback(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	carded := f.tenant(t, map[string]any{"paystack_auth_code": "AUTH_test"})
	lic := f.seats(t, carded, "EMAIL_PRO", 1, time.Now().UTC().Add(24*time.Hour))[0]

	f.treasury.card = SavedCardCharge{Status: "succeeded"}
	if _, err := f.svc.BillDueEmailLicenseRenewals(ctx, zap.NewNop(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if len(f.treasury.cards) != 1 || len(f.treasury.intents) != 0 {
		t.Fatalf("cards %d intents %d, want the card only", len(f.treasury.cards), len(f.treasury.intents))
	}
	if f.reload(t, lic.ID).Metadata[metaRenewalCollection] != "saved_card" {
		t.Fatal("collection should be saved_card")
	}

	declined := f.tenant(t, map[string]any{"paystack_auth_code": "AUTH_test"})
	f.seats(t, declined, "EMAIL_PRO", 1, time.Now().UTC().Add(24*time.Hour))
	f.treasury.card = SavedCardCharge{Status: "failed", Failure: "the card was declined"}
	if _, err := f.svc.BillDueEmailLicenseRenewals(ctx, zap.NewNop(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if len(f.treasury.intents) != 1 {
		t.Fatalf("a declined card must fall back to a pay link, intents %d", len(f.treasury.intents))
	}
}

func TestEmailRenewalUnknownCardOutcomeIsRetriedWithTheSameReference(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantID := f.tenant(t, map[string]any{"paystack_auth_code": "AUTH_test"})
	lic := f.seats(t, tenantID, "EMAIL_LITE", 1, time.Now().UTC().Add(24*time.Hour))[0]

	f.treasury.cardErr = errors.New("treasury 503")
	_, err := f.svc.BillDueEmailLicenseRenewals(ctx, zap.NewNop(), time.Now().UTC())
	if !errors.Is(err, ErrEmailRenewalPartial) {
		t.Fatalf("err %v, want a partial failure for the job to retry", err)
	}
	if _, billed := f.reload(t, lic.ID).Metadata[metaRenewalBilledFor]; billed {
		t.Fatal("an unknown outcome must not be marked billed")
	}
	if len(f.treasury.intents) != 0 {
		t.Fatal("no pay link while the card outcome is unknown")
	}

	f.treasury.cardErr, f.treasury.card = nil, SavedCardCharge{Status: "pending"}
	if _, err := f.svc.BillDueEmailLicenseRenewals(ctx, zap.NewNop(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if f.treasury.cards[0]["reference_id"] != f.treasury.cards[1]["reference_id"] {
		t.Fatalf("retry used another reference (%v vs %v): Treasury could charge twice",
			f.treasury.cards[0]["reference_id"], f.treasury.cards[1]["reference_id"])
	}
}

func TestEmailRenewalGivesUpAfterConsecutiveTenantFailures(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		f.seats(t, f.tenant(t, nil), "EMAIL_LITE", 1, time.Now().UTC().Add(24*time.Hour))
	}
	p := DefaultEmailLicensePolicy()
	p.MaxTenantFailures = 2
	f.svc.SetEmailLicensePolicy(p)
	f.treasury.intentErr = errors.New("treasury down")

	n, err := f.svc.BillDueEmailLicenseRenewals(ctx, zap.NewNop(), time.Now().UTC())
	if n != 0 || !errors.Is(err, ErrEmailRenewalPartial) {
		t.Fatalf("billed %d err %v", n, err)
	}
	if len(f.treasury.intents) != 2 {
		t.Fatalf("Treasury called %d times, want the sweep to stop after 2 consecutive failures", len(f.treasury.intents))
	}
}

func TestEmailRenewalPaymentExtendsReactivatesAndIsIdempotent(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantID := f.tenant(t, nil)
	paidFrom := time.Now().UTC().Add(-10 * 24 * time.Hour).Truncate(time.Second)
	lic := f.assign(t, f.seats(t, tenantID, "EMAIL_LITE", 1, paidFrom)[0], "jane@acme.example")
	lic = f.client.EmailLicense.UpdateOneID(lic.ID).SetStatus(emaillicense.StatusSUSPENDED).
		SetSuspendReason(EmailSuspendReasonBilling).SaveX(ctx)

	items := []emailRenewalItem{{LicenseID: lic.ID, PaidFrom: paidFrom}}
	n, err := f.svc.applyEmailLicenseRenewal(ctx, tenantID, "intent-1", items)
	if err != nil || n != 1 {
		t.Fatalf("renewed %d err %v", n, err)
	}
	got := f.reload(t, lic.ID)
	if !got.ExpiresAt.Equal(paidFrom.AddDate(0, 1, 0)) {
		t.Fatalf("expires_at %v, want one month after %v", got.ExpiresAt, paidFrom)
	}
	if got.Status != emaillicense.StatusASSIGNED || got.SuspendReason != nil {
		t.Fatalf("status %s reason %v, want ASSIGNED and cleared", got.Status, got.SuspendReason)
	}
	evs := f.events(t, "license.reactivated")
	if len(evs) != 1 {
		t.Fatalf("%d license.reactivated events, want 1", len(evs))
	}
	payload := evs[0].Payload["payload"].(map[string]any)
	if payload["assigned_to_email"] != "jane@acme.example" || payload["notify_email"] != "admin@acme.example" || payload["domain"] != "acme.example" {
		t.Fatalf("reactivated payload %v", payload)
	}

	// The webhook and the payment event both deliver: the second changes nothing.
	n, err = f.svc.applyEmailLicenseRenewal(ctx, tenantID, "intent-1", items)
	if err != nil || n != 0 || len(f.events(t, "license.reactivated")) != 1 {
		t.Fatalf("redelivery renewed %d err %v", n, err)
	}
	if !f.reload(t, lic.ID).ExpiresAt.Equal(paidFrom.AddDate(0, 1, 0)) {
		t.Fatal("redelivery extended the seat twice")
	}

	// A renewal paid for another tenant's seat is refused.
	other := f.tenant(t, nil)
	if n, _ := f.svc.applyEmailLicenseRenewal(ctx, other, "intent-x", []emailRenewalItem{{LicenseID: lic.ID, PaidFrom: *got.ExpiresAt}}); n != 0 {
		t.Fatal("renewed a seat of another tenant")
	}
}

func TestEmailGraceThenSuspendThenExpire(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantID := f.tenant(t, nil)
	now := time.Now().UTC()
	inGrace := f.assign(t, f.seats(t, tenantID, "EMAIL_LITE", 1, now.Add(-3*24*time.Hour))[0], "a@acme.example")
	pastGrace := f.assign(t, f.seats(t, tenantID, "EMAIL_LITE", 1, now.Add(-8*24*time.Hour))[0], "b@acme.example")
	pastAll := f.seats(t, tenantID, "EMAIL_LITE", 1, now.Add(-40*24*time.Hour))[0]

	n, err := f.svc.SuspendOverdueEmailLicenses(ctx, zap.NewNop(), now)
	if err != nil || n != 2 {
		t.Fatalf("suspended %d err %v, want the two seats past grace", n, err)
	}
	if f.reload(t, inGrace.ID).Status != emaillicense.StatusASSIGNED {
		t.Fatal("a seat in grace must keep working")
	}
	got := f.reload(t, pastGrace.ID)
	if got.Status != emaillicense.StatusSUSPENDED || got.SuspendReason == nil || *got.SuspendReason != EmailSuspendReasonBilling {
		t.Fatalf("past grace: %s %v", got.Status, got.SuspendReason)
	}
	if evs := f.events(t, "license.suspended"); len(evs) != 1 {
		t.Fatalf("%d license.suspended events, want 1 (only the assigned seat has a mailbox)", len(evs))
	}

	expired, err := f.svc.ExpireDueLicenses(ctx, zap.NewNop())
	if err != nil || expired != 1 {
		t.Fatalf("expired %d err %v, want only the seat past grace and suspension", expired, err)
	}
	if f.reload(t, pastAll.ID).Status != emaillicense.StatusEXPIRED || f.reload(t, pastGrace.ID).Status != emaillicense.StatusSUSPENDED {
		t.Fatal("wrong seat expired")
	}
}

func TestEmailUpgradeIsChargedBeforeItApplies(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantID := f.tenant(t, nil)
	now := time.Now().UTC()
	lic := f.assign(t, f.seats(t, tenantID, "EMAIL_LITE", 1, now.Add(15*24*time.Hour))[0], "jane@acme.example")

	res, err := f.svc.UpgradeEmailLicense(ctx, tenantID, lic.ID, "EMAIL_PRO", "", now)
	if err != nil {
		t.Fatal(err)
	}
	if !res.PaymentRequired || res.Amount <= 0 || res.Amount > 200 {
		t.Fatalf("result %+v, want a prorated charge below the full 200 difference", res)
	}
	if f.reload(t, lic.ID).EmailPlanID != f.plans["EMAIL_LITE"].ID || len(f.events(t, "license.upgraded")) != 0 {
		t.Fatal("the plan changed (or license.upgraded fired) before payment")
	}
	meta := f.treasury.intents[0]["metadata"].(map[string]any)
	if meta["kind"] != EmailPaymentKindUpgrade || meta["to_plan_code"] != "EMAIL_PRO" {
		t.Fatalf("intent metadata %v", meta)
	}

	intent := uuid.New()
	for i := 0; i < 2; i++ { // webhook and payment event
		if err := f.svc.applyPaidEmailLicenseUpgrade(ctx, tenantID, intent, meta); err != nil {
			t.Fatal(err)
		}
	}
	if f.reload(t, lic.ID).EmailPlanID != f.plans["EMAIL_PRO"].ID {
		t.Fatal("paid upgrade not applied")
	}
	if n := len(f.events(t, "license.upgraded")); n != 1 {
		t.Fatalf("%d license.upgraded events, want 1", n)
	}

	// A downgrade costs nothing and applies at once.
	res, err = f.svc.UpgradeEmailLicense(ctx, tenantID, lic.ID, "EMAIL_LITE", "", now)
	if err != nil || res.PaymentRequired || f.reload(t, lic.ID).EmailPlanID != f.plans["EMAIL_LITE"].ID {
		t.Fatalf("downgrade: %+v err %v", res, err)
	}
}

func TestEmailUnsuspendRules(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantID := f.tenant(t, nil)
	now := time.Now().UTC()
	suspend := func(reason string, expires time.Time) *ent.EmailLicense {
		lic := f.assign(t, f.seats(t, tenantID, "EMAIL_LITE", 1, expires)[0], uuid.NewString()[:8]+"@acme.example")
		return f.client.EmailLicense.UpdateOneID(lic.ID).SetStatus(emaillicense.StatusSUSPENDED).SetSuspendReason(reason).SaveX(ctx)
	}

	manual := suspend("manual", now.AddDate(0, 0, 10))
	if _, err := f.svc.UnsuspendEmailLicense(ctx, tenantID, manual.ID, false, now); err != nil {
		t.Fatalf("tenant admin lifting its own manual suspension: %v", err)
	}
	if f.reload(t, manual.ID).Status != emaillicense.StatusASSIGNED || len(f.events(t, "license.reactivated")) != 1 {
		t.Fatal("manual unsuspend did not reactivate")
	}
	if _, err := f.svc.UnsuspendEmailLicense(ctx, tenantID, manual.ID, false, now); !errors.Is(err, ErrEmailLicenseNotSuspended) {
		t.Fatalf("second unsuspend err %v", err)
	}

	abuse := suspend("complaint_threshold_exceeded", now.AddDate(0, 0, 10))
	if _, err := f.svc.UnsuspendEmailLicense(ctx, tenantID, abuse.ID, false, now); !errors.Is(err, ErrEmailUnsuspendForbidden) {
		t.Fatalf("tenant lifting an abuse suspension: err %v", err)
	}
	if _, err := f.svc.UnsuspendEmailLicense(ctx, tenantID, abuse.ID, true, now); err != nil {
		t.Fatalf("platform lifting an abuse suspension: %v", err)
	}

	unpaid := suspend(EmailSuspendReasonBilling, now.AddDate(0, 0, -10))
	if _, err := f.svc.UnsuspendEmailLicense(ctx, tenantID, unpaid.ID, true, now); !errors.Is(err, ErrEmailLicenseUnpaid) {
		t.Fatalf("unsuspend of an unpaid seat: err %v", err)
	}
}

func TestEmailAutoRenewOffStopsBillingAndBackOnResumes(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantID := f.tenant(t, nil)
	lic := f.seats(t, tenantID, "EMAIL_LITE", 1, time.Now().UTC().Add(48*time.Hour))[0]

	if _, err := f.svc.SetEmailLicenseAutoRenew(ctx, tenantID, lic.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := f.reload(t, lic.ID).Metadata[metaEmailAutoRenew]; got != false {
		t.Fatalf("auto_renew %v, want false", got)
	}
	if n, err := f.svc.BillDueEmailLicenseRenewals(ctx, zap.NewNop(), time.Now().UTC()); err != nil || n != 0 || len(f.treasury.intents) != 0 {
		t.Fatalf("auto-renew off still billed %d (intents %d) err %v", n, len(f.treasury.intents), err)
	}

	if _, err := f.svc.SetEmailLicenseAutoRenew(ctx, tenantID, lic.ID, true); err != nil {
		t.Fatal(err)
	}
	if n, err := f.svc.BillDueEmailLicenseRenewals(ctx, zap.NewNop(), time.Now().UTC()); err != nil || n != 1 {
		t.Fatalf("auto-renew back on billed %d err %v", n, err)
	}

	// Another tenant's seat is not found, and an ended seat cannot be switched.
	if _, err := f.svc.SetEmailLicenseAutoRenew(ctx, f.tenant(t, nil), lic.ID, false); !errors.Is(err, ErrEmailLicenseNotFound) {
		t.Fatalf("other tenant err %v", err)
	}
	f.client.EmailLicense.UpdateOneID(lic.ID).SetStatus(emaillicense.StatusEXPIRED).ExecX(ctx)
	if _, err := f.svc.SetEmailLicenseAutoRenew(ctx, tenantID, lic.ID, true); !errors.Is(err, ErrEmailLicenseEnded) {
		t.Fatalf("ended seat err %v", err)
	}
}

func TestEmailUpgradeQuoteMatchesTheCharge(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenantID := f.tenant(t, nil)
	now := time.Now().UTC()
	lic := f.seats(t, tenantID, "EMAIL_LITE", 1, now.AddDate(0, 0, 15))[0]

	q, err := f.svc.QuoteEmailLicenseUpgrade(ctx, tenantID, lic.ID, "EMAIL_PRO", now)
	if err != nil || q.Amount <= 0 || q.FromPlanCode != "EMAIL_LITE" || q.ToPlanCode != "EMAIL_PRO" {
		t.Fatalf("quote %+v err %v", q, err)
	}
	res, err := f.svc.UpgradeEmailLicense(ctx, tenantID, lic.ID, "EMAIL_PRO", "", now)
	if err != nil || res.Amount != q.Amount {
		t.Fatalf("charged %v, quoted %v (err %v)", res.Amount, q.Amount, err)
	}
	if f.reload(t, lic.ID).EmailPlanID != f.plans["EMAIL_LITE"].ID {
		t.Fatal("a quote or an unpaid upgrade changed the plan")
	}
	if q, err := f.svc.QuoteEmailLicenseUpgrade(ctx, tenantID, lic.ID, "EMAIL_FREE", now); err != nil || q.Amount != 0 {
		t.Fatalf("downgrade quote %+v err %v", q, err)
	}
	if _, err := f.svc.QuoteEmailLicenseUpgrade(ctx, tenantID, lic.ID, "NOPE", now); !errors.Is(err, ErrUnknownEmailPlan) {
		t.Fatalf("unknown plan err %v", err)
	}
}
