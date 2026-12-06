package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Bengo-Hub/httpware"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/credits"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// GET /credits tells a tenant that a paid purchase is stuck, never the internal error behind it.
// Postgres-backed (skipped unless TEST_DATABASE_URL is set).
func TestCreditsListHidesThePurchaseError(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	schemaName := "h_" + uuid.NewString()[:8]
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
	orm := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = orm.Close() })
	if err := orm.Schema.Create(ctx); err != nil {
		t.Fatal(err)
	}
	tn := orm.Tenant.Create().SetID(uuid.New()).SetName("Alpha").SetSlug("alpha").SaveX(ctx)
	plan := orm.SubscriptionPlan.Create().SetPlanCode("P").SetName("P").SetDescription("t").SetBillingCycle("MONTHLY").
		SetBasePrice(1).SetCurrency("KES").SetTierOrder(1).SetTierLimitsJSON(map[string]any{}).SaveX(ctx)
	now := time.Now().UTC()
	orm.TenantSubscription.Create().SetTenantID(tn.ID).SetPlanID(plan.ID).SetStatus("ACTIVE").
		SetCurrentPeriodStart(now).SetCurrentPeriodEnd(now.AddDate(0, 1, 0)).SaveX(ctx)

	log := zap.NewNop()
	svc := credits.New(log, orm, billing.NewTokenWalletService(log, orm, db), subscriptions.New(orm, log, nil, "", uuid.Nil))
	intent := uuid.New()
	if err := svc.QueueFulfilRetry(ctx, tn.ID, intent, errors.New("dial http://treasury-api.internal: secret detail")); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/credits", nil)
	req = req.WithContext(httpware.WithTenantID(ctx, tn.ID.String()))
	rec := httptest.NewRecorder()
	NewCreditsHandler(log, svc, "").List(rec, req)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, body)
	}
	var got struct {
		Issues []map[string]any `json:"purchase_issues"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil || len(got.Issues) != 1 || got.Issues[0]["intent_id"] != intent.String() {
		t.Fatalf("issues %v %v", got.Issues, err)
	}
	for _, leak := range []string{"last_error", "treasury-api", "secret detail"} {
		if strings.Contains(body, leak) {
			t.Errorf("response contains %q", leak)
		}
	}
}
