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
	serviceclient "github.com/Bengo-Hub/shared-service-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/credits"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// creditsFixture is a tenant with an active plan and the credits routes, on Postgres (skipped unless
// TEST_DATABASE_URL is set). Treasury answers every intent with the status in paid.
type creditsFixture struct {
	db     *sql.DB
	svc    *credits.Service
	tenant uuid.UUID
	router http.Handler
	status string
}

func newCreditsFixture(t *testing.T) *creditsFixture {
	t.Helper()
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

	f := &creditsFixture{db: db, tenant: tn.ID, status: "succeeded"}
	treasury := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/s2s/"+tn.ID.String()+"/payments/intents/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"reference_type":"credit_purchase","status":"` + f.status + `","amount":"750",
			"metadata":{"credit_service":"ai_credits","purchase_kind":"bundle","purchase_code":"bundle_60"}}`))
	}))
	t.Cleanup(treasury.Close)
	log := zap.NewNop()
	client := serviceclient.New(serviceclient.DefaultConfig(treasury.URL, "treasury-api", log))
	f.svc = credits.New(log, orm, billing.NewTokenWalletService(log, orm, db), subscriptions.New(orm, log, client, "key", uuid.Nil))
	h := NewCreditsHandler(log, f.svc, "")
	r := chi.NewRouter()
	r.Get("/credits", h.List)
	r.Post("/credits/purchases/{intent_id}/confirm", h.ConfirmPurchase)
	r.Get("/admin/tenants/{tenant_id}/credits/purchases", h.AdminPurchaseIssues)
	r.Post("/admin/tenants/{tenant_id}/credits/purchases/{intent_id}/grant", h.AdminGrantPurchase)
	f.router = r
	return f
}

func (f *creditsFixture) call(method, path string) (int, string) {
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req.WithContext(httpware.WithTenantID(context.Background(), f.tenant.String())))
	return rec.Code, rec.Body.String()
}

// issues is the tenant's purchase_issues as GET /credits returns them, with the whole body.
func (f *creditsFixture) issues(t *testing.T) ([]map[string]any, string) {
	t.Helper()
	code, body := f.call(http.MethodGet, "/credits")
	var got struct {
		Issues []map[string]any `json:"purchase_issues"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil || code != http.StatusOK {
		t.Fatalf("GET /credits: %d %v %s", code, err, body)
	}
	return got.Issues, body
}

// GET /credits tells a tenant that a paid purchase is stuck, never the internal error behind it.
func TestCreditsListHidesThePurchaseError(t *testing.T) {
	f := newCreditsFixture(t)
	intent := uuid.New()
	if err := f.svc.QueueFulfilRetry(context.Background(), f.tenant, intent, errors.New("dial http://treasury-api.internal: secret detail")); err != nil {
		t.Fatal(err)
	}
	issues, body := f.issues(t)
	if len(issues) != 1 || issues[0]["intent_id"] != intent.String() {
		t.Fatalf("issues %v", issues)
	}
	for _, leak := range []string{"last_error", "treasury-api", "secret detail"} {
		if strings.Contains(body, leak) {
			t.Errorf("response contains %q", leak)
		}
	}
}

// A platform admin grants a purchase that gave up: an unpaid one is refused and stays, a paid one is
// granted and cleared, and a second click or the payment page's later confirm adds nothing.
func TestAdminGrantsAFailedPurchaseOnce(t *testing.T) {
	f := newCreditsFixture(t)
	ctx, intent := context.Background(), uuid.New()
	if err := f.svc.QueueFulfilRetry(ctx, f.tenant, intent, errors.New("down")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE credit_purchase_retries SET status = 'failed', attempts = 8, next_attempt_at = NULL`); err != nil {
		t.Fatal(err)
	}
	balance := func() (n int64) {
		t.Helper()
		if err := f.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(balance), 0) FROM api_token_wallets WHERE tenant_id = $1 AND service_tag = 'ai_credits'`, f.tenant).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	grant := "/admin/tenants/" + f.tenant.String() + "/credits/purchases/" + intent.String() + "/grant"

	f.status = "failed"
	if code, body := f.call(http.MethodPost, grant); code != http.StatusConflict {
		t.Fatalf("unpaid: %d %s", code, body)
	}
	if issues, _ := f.issues(t); len(issues) != 1 || issues[0]["status"] != "failed" || balance() != 0 {
		t.Fatalf("an unpaid purchase changed: %v balance %d", issues, balance())
	}

	f.status = "succeeded"
	for _, path := range []string{grant, grant, "/credits/purchases/" + intent.String() + "/confirm"} {
		if code, body := f.call(http.MethodPost, path); code != http.StatusOK || !strings.Contains(body, `"granted"`) {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		if issues, _ := f.issues(t); len(issues) != 0 || balance() != 60 {
			t.Fatalf("after %s: issues %v balance %d, want none and 60", path, issues, balance())
		}
	}
}

// The platform admin's list of a tenant's stuck purchases carries the last error the tenant's own
// list hides, and a granted purchase leaves it.
func TestAdminListsAStuckPurchaseWithItsError(t *testing.T) {
	f := newCreditsFixture(t)
	ctx, intent := context.Background(), uuid.New()
	list := "/admin/tenants/" + f.tenant.String() + "/credits/purchases"
	read := func() []map[string]any {
		t.Helper()
		code, body := f.call(http.MethodGet, list)
		var got struct {
			Purchases []map[string]any `json:"purchases"`
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil || code != http.StatusOK || got.Purchases == nil {
			t.Fatalf("GET %s: %d %v %s", list, code, err, body)
		}
		return got.Purchases
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("before any: %v", got)
	}
	if err := f.svc.QueueFulfilRetry(ctx, f.tenant, intent, errors.New("treasury-api timed out")); err != nil {
		t.Fatal(err)
	}
	got := read()
	if len(got) != 1 || got[0]["intent_id"] != intent.String() || got[0]["last_error"] != "treasury-api timed out" || got[0]["status"] != "retrying" {
		t.Fatalf("stuck purchase: %v", got)
	}
	f.status = "succeeded"
	if code, body := f.call(http.MethodPost, list+"/"+intent.String()+"/grant"); code != http.StatusOK {
		t.Fatalf("grant: %d %s", code, body)
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("after the grant: %v", got)
	}
	if code, _ := f.call(http.MethodGet, "/admin/tenants/not-a-uuid/credits/purchases"); code != http.StatusBadRequest {
		t.Fatalf("bad tenant id: %d", code)
	}
}
