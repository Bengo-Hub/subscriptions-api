package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/modules/tenant"
)

// Moving a tenant to another plan and setting its agreed price in one request used to answer 500:
// the plan change cleared custom_price_reason and the price set it in the same UPDATE (Hadia,
// 2026-12-19). Skipped unless TEST_DATABASE_URL is set.
func TestUpdateSubscriptionPlanAndCustomPriceTogether(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	schemaName := "pu_" + uuid.NewString()[:8]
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
	for i, code := range []string{"OLD", "NEW", "THIRD"} {
		orm.SubscriptionPlan.Create().SetPlanCode(code).SetName(code).SetDescription("t").SetBillingCycle("MONTHLY").
			SetBasePrice(float64(10000 * (i + 1))).SetCurrency("KES").SetTierOrder(i + 1).SetTierLimitsJSON(map[string]any{}).SaveX(ctx)
	}

	tid := uuid.New()
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": tid.String(), "slug": "client", "name": "Client", "status": "active"})
	}))
	t.Cleanup(auth.Close)

	h := NewPlatformHandler(zap.NewNop(), orm, nil)
	h.WithTenantSyncer(tenant.NewSyncer(orm, auth.URL))
	router := chi.NewRouter()
	router.Post("/admin/tenants/{tenant_id}/subscription", h.AssignPlanToTenant)
	router.Put("/admin/subscriptions/{id}", h.UpdateSubscription)
	call := func(method, path, body string) int {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec.Code
	}

	if code := call(http.MethodPost, "/admin/tenants/"+tid.String()+"/subscription", `{"planCode":"OLD"}`); code != http.StatusOK {
		t.Fatalf("assign = %d", code)
	}
	sub := orm.TenantSubscription.Query().Where(tenantsubscription.TenantID(tid)).OnlyX(ctx)
	path := "/admin/subscriptions/" + sub.ID.String()

	if code := call(http.MethodPut, path, `{"custom_base_price":9000,"custom_price_reason":"old deal"}`); code != http.StatusOK {
		t.Fatalf("set price = %d", code)
	}
	if code := call(http.MethodPut, path, `{"plan_code":"NEW","custom_base_price":8000,"custom_price_reason":"contract"}`); code != http.StatusOK {
		t.Fatalf("plan and price together = %d; want 200", code)
	}
	got := orm.TenantSubscription.GetX(ctx, sub.ID)
	if got.CustomBasePrice == nil || *got.CustomBasePrice != 8000 || got.CustomPriceReason == nil || *got.CustomPriceReason != "contract" {
		t.Fatalf("after move: price %v reason %v; want 8000 / contract", got.CustomBasePrice, got.CustomPriceReason)
	}

	// A new price without a reason on another plan must not keep the old plan's reason.
	if code := call(http.MethodPut, path, `{"plan_code":"THIRD","custom_base_price":7000}`); code != http.StatusOK {
		t.Fatalf("plan and price without reason = %d", code)
	}
	got = orm.TenantSubscription.GetX(ctx, sub.ID)
	if got.CustomBasePrice == nil || *got.CustomBasePrice != 7000 || got.CustomPriceReason != nil {
		t.Fatalf("after second move: price %v reason %v; want 7000 / none", got.CustomBasePrice, got.CustomPriceReason)
	}

	// A plan change alone still drops the agreed price.
	if code := call(http.MethodPut, path, `{"plan_code":"OLD"}`); code != http.StatusOK {
		t.Fatalf("plan alone = %d", code)
	}
	if got = orm.TenantSubscription.GetX(ctx, sub.ID); got.CustomBasePrice != nil {
		t.Fatalf("plan change kept price %v", *got.CustomBasePrice)
	}
}
