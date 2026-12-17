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

// A platform admin assigns a plan to a tenant this service has never seen. The insert used to
// fail the foreign key to tenants and answer 500. Skipped unless TEST_DATABASE_URL is set.
func TestAssignPlanSyncsUnseenTenant(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	schemaName := "pa_" + uuid.NewString()[:8]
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
	orm.SubscriptionPlan.Create().SetPlanCode("FREE").SetName("Free").SetDescription("t").SetBillingCycle("MONTHLY").
		SetBasePrice(0).SetCurrency("KES").SetTierOrder(1).SetTierLimitsJSON(map[string]any{}).SaveX(ctx)

	known, unknown, broken := uuid.New(), uuid.New(), uuid.New()
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tenants/by-id/" + known.String(), "/api/v1/tenants/by-slug/new-co":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": known.String(), "slug": "new-co", "name": "New Co", "status": "active"})
		case "/api/v1/tenants/by-id/" + broken.String():
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(auth.Close)

	h := NewPlatformHandler(zap.NewNop(), orm, nil)
	h.WithTenantSyncer(tenant.NewSyncer(orm, auth.URL))
	router := chi.NewRouter()
	router.Post("/admin/tenants/{tenant_id}/subscription", h.AssignPlanToTenant)
	assign := func(id uuid.UUID) int {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/tenants/"+id.String()+"/subscription",
			strings.NewReader(`{"planCode":"FREE"}`)))
		return rec.Code
	}

	for i := 0; i < 2; i++ { // the second call updates the same subscription
		if code := assign(known); code != http.StatusOK {
			t.Fatalf("assign %d to an unseen tenant = %d; want 200", i+1, code)
		}
	}
	if row := orm.Tenant.GetX(ctx, known); row.Slug != "new-co" || row.Name != "New Co" {
		t.Fatalf("tenant row = %q %q; want new-co / New Co", row.Slug, row.Name)
	}
	if n := orm.TenantSubscription.Query().Where(tenantsubscription.TenantID(known)).CountX(ctx); n != 1 {
		t.Fatalf("subscriptions = %d; want 1", n)
	}
	if code := assign(unknown); code != http.StatusNotFound {
		t.Fatalf("assign to a tenant auth does not know = %d; want 404", code)
	}
	if code := assign(broken); code != http.StatusBadGateway {
		t.Fatalf("assign while auth is failing = %d; want 502", code)
	}
}
