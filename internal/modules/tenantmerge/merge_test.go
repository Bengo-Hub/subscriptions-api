package tenantmerge

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/outboxevent"
	"github.com/bengobox/subscription-service/internal/ent/subscriptioncredit"
	"github.com/bengobox/subscription-service/internal/ent/supportagreement"
	"github.com/bengobox/subscription-service/internal/ent/supportfeecycle"
	"github.com/bengobox/subscription-service/internal/ent/tenantemaildomain"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// mergeFixture is the 24 Dec 2026 production shape: the-nook on a TREASURY_LITE trial merging
// into urban-loft on an active plan. Postgres-backed, skipped unless TEST_DATABASE_URL is set.
type mergeFixture struct {
	client     *ent.Client
	wallets    *billing.TokenWalletService
	svc        *Service
	nook, loft *ent.Tenant
	nookSub    *ent.TenantSubscription
	loftSub    *ent.TenantSubscription
	req        Request
}

func newMergeFixture(t *testing.T) *mergeFixture {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	schemaName := "m_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	admin, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schemaName+" CASCADE")
		_ = admin.Close()
	})
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	db, err := sql.Open("pgx", url+sep+"search_path="+schemaName)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(6)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Schema.Create(ctx); err != nil {
		t.Fatal(err)
	}
	f := &mergeFixture{client: client, wallets: billing.NewTokenWalletService(zap.NewNop(), client, db)}
	f.svc = New(db, subscriptions.New(client, zap.NewNop(), nil, "", uuid.Nil), f.wallets,
		billing.NewCreditService(zap.NewNop(), client), zap.NewNop())
	plan := func(code string) *ent.SubscriptionPlan {
		return client.SubscriptionPlan.Create().SetPlanCode(code).SetName(code).SetDescription(code).
			SetBillingCycle("MONTHLY").SetBasePrice(1000).SetCurrency("KES").SetTierOrder(1).
			SetTierLimitsJSON(map[string]any{}).SaveX(ctx)
	}
	lite, pro := plan("TREASURY_LITE"), plan("POWERSUITE_HOSP_PRO")
	f.nook = client.Tenant.Create().SetID(uuid.New()).SetName("The Nook Busia BnB").SetSlug("the-nook").SaveX(ctx)
	f.loft = client.Tenant.Create().SetID(uuid.New()).SetName("Urban Loft").SetSlug("urban-loft").SaveX(ctx)
	now := time.Now().UTC().Truncate(time.Second)
	f.nookSub = client.TenantSubscription.Create().SetTenantID(f.nook.ID).SetPlanID(lite.ID).SetStatus("TRIAL").
		SetTrialEndsAt(now.AddDate(0, 0, 26)).SetCurrentPeriodStart(now.AddDate(0, 0, -4)).
		SetCurrentPeriodEnd(now.AddDate(0, 0, 26)).SaveX(ctx)
	f.loftSub = client.TenantSubscription.Create().SetTenantID(f.loft.ID).SetPlanID(pro.ID).SetStatus("ACTIVE").
		SetCurrentPeriodStart(now.AddDate(0, 0, -10)).SetCurrentPeriodEnd(now.AddDate(0, 0, 20)).SaveX(ctx)
	f.req = Request{MergeID: uuid.New(), SourceID: f.nook.ID, SourceSlug: "the-nook", TargetID: f.loft.ID,
		TargetSlug: "urban-loft", HQOutletID: uuid.New(),
		Steps: []Step{{Service: "subscriptions"}, {Service: "treasury", History: true}}}
	return f
}

func (f *mergeFixture) answers(t *testing.T, event string) []*ent.OutboxEvent {
	t.Helper()
	return f.client.OutboxEvent.Query().Where(outboxevent.AggregateTypeEQ(answerAggregate),
		outboxevent.EventTypeEQ(event), outboxevent.AggregateIDEQ(f.req.MergeID)).AllX(context.Background())
}

func TestParseRequest(t *testing.T) {
	id, s, tgt, hq := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	r, err := ParseRequest([]byte(`{"payload":{"merge_id":"` + id.String() + `","source_tenant_id":"` + s.String() +
		`","source_slug":"the-nook","target_tenant_id":"` + tgt.String() + `","target_slug":"urban-loft","hq_outlet_id":"` +
		hq.String() + `","steps":[{"service":"subscriptions","history":false},{"service":"treasury","history":true}]}}`))
	if err != nil || r.MergeID != id || r.SourceID != s || r.TargetID != tgt || r.HQOutletID != hq || !r.Ours() || len(r.Steps) != 2 {
		t.Fatalf("request = %+v, %v", r, err)
	}
	for name, data := range map[string]string{
		"bad json":    `{`,
		"no merge id": `{"payload":{"source_tenant_id":"` + s.String() + `","target_tenant_id":"` + tgt.String() + `"}}`,
		"no target":   `{"payload":{"merge_id":"` + id.String() + `","source_tenant_id":"` + s.String() + `"}}`,
		"same tenant": `{"payload":{"merge_id":"` + id.String() + `","source_tenant_id":"` + s.String() + `","target_tenant_id":"` + s.String() + `"}}`,
	} {
		if _, err := ParseRequest([]byte(data)); err == nil {
			t.Fatalf("%s must be rejected", name)
		}
	}
}

func TestHandleIgnoresOtherSteps(t *testing.T) {
	svc := New(nil, nil, nil, nil, zap.NewNop())
	res, err := svc.Handle(context.Background(), Request{MergeID: uuid.New(), Steps: []Step{{Service: "treasury"}}})
	if err != nil || !res.Skipped {
		t.Fatalf("res = %+v, %v", res, err)
	}
}

func TestHandleTwiceAnswersOnce(t *testing.T) {
	ctx := context.Background()
	f := newMergeFixture(t)
	first, err := f.svc.Handle(ctx, f.req)
	if err != nil || first.Already {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if n := len(f.answers(t, answerCompleted)); n != 1 {
		t.Fatalf("completed answers = %d, want 1", n)
	}
	before := f.client.TenantSubscription.GetX(ctx, f.nookSub.ID)
	second, err := f.svc.Handle(ctx, f.req)
	if err != nil || !second.Already || second.Rows != first.Rows {
		t.Fatalf("second = %+v, %v", second, err)
	}
	if n := len(f.answers(t, answerCompleted)); n != 2 {
		t.Fatalf("a redelivery answers again: completed answers = %d, want 2", n)
	}
	after := f.client.TenantSubscription.GetX(ctx, f.nookSub.ID)
	if after.Status != before.Status || after.Metadata[metaMerge] == nil {
		t.Fatalf("a redelivery changed the subscription: %s %v", after.Status, after.Metadata)
	}
	ans := f.answers(t, answerCompleted)[0]
	payload, _ := ans.Payload["payload"].(map[string]any)
	if ans.TenantID != f.loft.ID || payload["merge_id"] != f.req.MergeID.String() || payload["service"] != StepName {
		t.Fatalf("answer = %v", ans.Payload)
	}
}

// TestHandleMovesCredits: the bought SMS credits and the loyalty credit move to T in the merge's
// one transaction, the answer counts their ledger rows, and a redelivery moves nothing again.
func TestHandleMovesCredits(t *testing.T) {
	ctx := context.Background()
	f := newMergeFixture(t)
	if _, err := f.wallets.TopUpTokens(ctx, f.nook.ID, billing.ServiceSMS, 40, 1, uuid.New()); err != nil {
		t.Fatal(err)
	}
	f.client.SubscriptionCredit.Create().SetTenantID(f.nook.ID).SetBalanceKes(300).SetLifetimeEarnedKes(300).
		SetLoyaltyRate(0.02).SetUpdatedAt(time.Now()).ExecX(ctx)
	check := func(when string) {
		t.Helper()
		src, _ := f.wallets.GetBalance(ctx, f.nook.ID, billing.ServiceSMS)
		dst, _ := f.wallets.GetBalance(ctx, f.loft.ID, billing.ServiceSMS)
		loyalty := f.client.SubscriptionCredit.Query().Where(subscriptioncredit.TenantIDEQ(f.loft.ID)).OnlyX(ctx)
		if src.Balance != 0 || dst.Balance != 40 || loyalty.BalanceKes != 300 {
			t.Fatalf("%s: SMS S=%d T=%d, loyalty T=%d", when, src.Balance, dst.Balance, loyalty.BalanceKes)
		}
	}
	res, err := f.svc.Handle(ctx, f.req)
	if err != nil || res.Rows != 5 {
		t.Fatalf("res = %+v, %v; want 5 rows (SMS out and in, loyalty out and in, the closed subscription)", res, err)
	}
	check("after the merge")
	payload, _ := f.answers(t, answerCompleted)[0].Payload["payload"].(map[string]any)
	if payload["rows"] != float64(5) {
		t.Fatalf("answer rows = %v", payload["rows"])
	}
	again, err := f.svc.Handle(ctx, f.req)
	if err != nil || !again.Already || again.Rows != 5 {
		t.Fatalf("again = %+v, %v", again, err)
	}
	check("after a redelivery")
}

func (f *mergeFixture) agreement(t *testing.T, sub *ent.TenantSubscription, kind supportagreement.Kind) *ent.SupportAgreement {
	t.Helper()
	now := time.Now().UTC()
	return f.client.SupportAgreement.Create().SetTenantID(sub.TenantID).SetTenantSubscriptionID(sub.ID).
		SetKind(kind).SetName(string(kind)).SetBillingCycle(supportagreement.BillingCycleANNUAL).SetIntervalCount(12).
		SetIntervalUnit(supportagreement.IntervalUnitMONTH).SetCurrency("KES").SetBillingTiming(supportagreement.BillingTimingADVANCE).
		SetStartsAt(now.AddDate(0, -1, 0)).SetNextPeriodStart(now.AddDate(0, 11, 0)).SetCycleCount(1).SaveX(context.Background())
}

func (f *mergeFixture) cycle(t *testing.T, a *ent.SupportAgreement, n int, status supportfeecycle.Status) *ent.SupportFeeCycle {
	t.Helper()
	return f.client.SupportFeeCycle.Create().SetTenantID(a.TenantID).SetTenantSubscriptionID(a.TenantSubscriptionID).
		SetAgreementID(a.ID).SetAnchorDate(a.StartsAt).SetCycleNumber(n).SetPeriodStart(a.StartsAt).
		SetDueDate(a.StartsAt.AddDate(0, 0, 14)).SetBasePrice(24000).SetStatus(status).SaveX(context.Background())
}

// TestHandleClosesSource on the Nook shape: S's STANDARD agreement ends and its cycle not yet
// invoiced is waived, T's own is untouched, S's SPECIAL agreement moves to T with its unpaid cycle
// (its paid one stays), S's email domain joins T's subscription serving S's outlet, and S's
// subscription closes without the cancellation email.
func TestHandleClosesSource(t *testing.T) {
	ctx := context.Background()
	f := newMergeFixture(t)
	nookStd := f.agreement(t, f.nookSub, supportagreement.KindSTANDARD)
	waived := f.cycle(t, nookStd, 1, supportfeecycle.StatusPENDING)
	loftStd := f.agreement(t, f.loftSub, supportagreement.KindSTANDARD)
	special := f.agreement(t, f.nookSub, supportagreement.KindSPECIAL)
	unpaid := f.cycle(t, special, 1, supportfeecycle.StatusPENDING)
	paid := f.cycle(t, special, 2, supportfeecycle.StatusPAID)
	domain := f.client.TenantEmailDomain.Create().SetTenantSubscriptionID(f.nookSub.ID).SetDomain("thenook.example").
		SetStatus(tenantemaildomain.StatusVERIFIED).SaveX(ctx)

	res, err := f.svc.Handle(ctx, f.req)
	// 3 agreement rows (S's standard ended, its cycle waived, the special moved) + 1 cycle moved
	// + 1 domain + the closed subscription.
	if err != nil || res.Rows != 6 {
		t.Fatalf("res = %+v, %v; want 6 rows", res, err)
	}
	sub := f.client.TenantSubscription.GetX(ctx, f.nookSub.ID)
	if sub.Status != tenantsubscription.StatusCANCELLED || sub.CancelReason == nil || *sub.CancelReason != "Merged into urban-loft" {
		t.Fatalf("S's subscription = %s %v", sub.Status, sub.CancelReason)
	}
	if got := f.client.SupportAgreement.GetX(ctx, nookStd.ID); got.Status != supportagreement.StatusENDED || got.Metadata[metaEndedByMerge] == nil {
		t.Fatalf("S's standard agreement = %s %v", got.Status, got.Metadata)
	}
	if got := f.client.SupportFeeCycle.GetX(ctx, waived.ID); got.Status != supportfeecycle.StatusWAIVED {
		t.Fatalf("S's standard cycle = %s, want WAIVED", got.Status)
	}
	if got := f.client.SupportAgreement.GetX(ctx, loftStd.ID); got.Status != supportagreement.StatusACTIVE || got.TenantSubscriptionID != f.loftSub.ID {
		t.Fatalf("T's standard agreement changed: %+v", got)
	}
	if got := f.client.SupportAgreement.GetX(ctx, special.ID); got.TenantID != f.loft.ID || got.TenantSubscriptionID != f.loftSub.ID || got.Status != supportagreement.StatusACTIVE {
		t.Fatalf("the special agreement did not move: %+v", got)
	}
	if got := f.client.SupportFeeCycle.GetX(ctx, unpaid.ID); got.TenantID != f.loft.ID || got.TenantSubscriptionID != f.loftSub.ID {
		t.Fatalf("the unpaid cycle did not move: %+v", got)
	}
	if got := f.client.SupportFeeCycle.GetX(ctx, paid.ID); got.TenantID != f.nook.ID {
		t.Fatalf("the paid cycle must stay with S: %+v", got)
	}
	if got := f.client.TenantEmailDomain.GetX(ctx, domain.ID); got.TenantSubscriptionID != f.loftSub.ID || got.Metadata[metaOutletID] != f.req.HQOutletID.String() {
		t.Fatalf("the email domain = %+v", got)
	}
	if n := f.client.OutboxEvent.Query().Where(outboxevent.AggregateTypeEQ("subscription"), outboxevent.EventTypeEQ("cancelled")).CountX(ctx); n != 0 {
		t.Fatalf("a merge must not send the cancellation email (%d events)", n)
	}
	updated := f.client.OutboxEvent.Query().Where(outboxevent.AggregateTypeEQ("tenant"), outboxevent.EventTypeEQ("subscription.updated"),
		outboxevent.TenantIDEQ(f.nook.ID)).AllX(ctx)
	if len(updated) != 1 {
		t.Fatalf("tenant.subscription.updated for S = %d, want 1", len(updated))
	}
	again, err := f.svc.Handle(ctx, f.req)
	if err != nil || !again.Already || again.Rows != 6 {
		t.Fatalf("again = %+v, %v", again, err)
	}
}

// TestHandleNeedsTargetSubscription: a target with no subscription is a reason for the owner, not
// a retry, and nothing moves.
func TestHandleNeedsTargetSubscription(t *testing.T) {
	ctx := context.Background()
	f := newMergeFixture(t)
	f.client.TenantSubscription.DeleteOneID(f.loftSub.ID).ExecX(ctx)
	if _, err := f.svc.Handle(ctx, f.req); !errors.Is(err, ErrCannotMerge) {
		t.Fatalf("err = %v, want ErrCannotMerge", err)
	}
	if got := f.client.TenantSubscription.GetX(ctx, f.nookSub.ID); got.Status != tenantsubscription.StatusTRIAL {
		t.Fatalf("S's subscription changed: %s", got.Status)
	}
}

func TestFailAnswers(t *testing.T) {
	ctx := context.Background()
	f := newMergeFixture(t)
	if err := f.svc.Fail(ctx, f.req, "no subscription for urban-loft"); err != nil {
		t.Fatal(err)
	}
	got := f.answers(t, answerFailed)
	if len(got) != 1 {
		t.Fatalf("failed answers = %d", len(got))
	}
	if payload, _ := got[0].Payload["payload"].(map[string]any); payload["reason"] != "no subscription for urban-loft" {
		t.Fatalf("answer = %v", got[0].Payload)
	}
}
