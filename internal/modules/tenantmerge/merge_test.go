package tenantmerge

import (
	"context"
	"database/sql"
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
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// mergeFixture is the 24 Dec 2026 production shape: the-nook on a TREASURY_LITE trial merging
// into urban-loft on an active plan. Postgres-backed, skipped unless TEST_DATABASE_URL is set.
type mergeFixture struct {
	client     *ent.Client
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
	f := &mergeFixture{client: client}
	f.svc = New(client, subscriptions.New(client, zap.NewNop(), nil, "", uuid.Nil), zap.NewNop())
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
	svc := New(nil, nil, zap.NewNop())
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
