package credits

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/modules/billing"
)

func TestAdminListParamsNormalise(t *testing.T) {
	tests := []struct {
		name       string
		in         AdminListParams
		wantLimit  int
		wantOffset int
		wantStatus string
		wantErr    bool
	}{
		{"defaults", AdminListParams{}, 25, 0, "", false},
		{"limit clamped", AdminListParams{Limit: 5000}, 100, 0, "", false},
		{"negative offset", AdminListParams{Limit: 10, Offset: -4}, 10, 0, "", false},
		{"status folded", AdminListParams{Status: " Capped "}, 25, 0, "capped", false},
		{"unknown status", AdminListParams{Status: "paused"}, 0, 0, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.in.normalise()
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidAdminQuery) {
					t.Fatalf("want ErrInvalidAdminQuery, got %v", err)
				}
				return
			}
			if err != nil || got.Limit != tt.wantLimit || got.Offset != tt.wantOffset || got.Status != tt.wantStatus {
				t.Fatalf("got %+v err=%v", got, err)
			}
		})
	}
}

func TestAdminSpecOnlyAcceptsTenantServices(t *testing.T) {
	for _, code := range []string{"sms", "whatsapp", "ai_credits"} {
		if _, err := adminSpec(code); err != nil {
			t.Errorf("%s should be accepted: %v", code, err)
		}
	}
	for _, code := range []string{"", "etims_api", "email"} {
		if _, err := adminSpec(code); !errors.Is(err, ErrInvalidAdminQuery) {
			t.Errorf("%q should be rejected, got %v", code, err)
		}
	}
}

func TestLikePatternEscapesWildcards(t *testing.T) {
	tests := map[string]string{
		"":        "",
		"acme":    "%acme%",
		"50%_off": `%50\%\_off%`,
		`back\sl`: `%back\\sl%`,
	}
	for in, want := range tests {
		if got := likePattern(in); got != want {
			t.Errorf("likePattern(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMonthStartIsUTCFirstOfMonth(t *testing.T) {
	nairobi := time.FixedZone("EAT", 3*3600)
	// 00:30 on 1 Nov in Nairobi is still 31 Oct in UTC.
	got := monthStart(time.Date(2026, 11, 1, 0, 30, 0, 0, nairobi))
	want := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestValidateOverageCap(t *testing.T) {
	tests := []struct {
		name    string
		v       float64
		wantErr bool
	}{
		{"zero means uncapped", 0, false},
		{"default", 500, false},
		{"two decimals", 99.95, false},
		{"upper bound", MaxOverageCapKES, false},
		{"negative", -1, true},
		{"too large", MaxOverageCapKES + 1, true},
		{"three decimals", 10.001, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateOverageCap(tt.v); (err != nil) != tt.wantErr {
				t.Fatalf("ValidateOverageCap(%v) err=%v wantErr=%v", tt.v, err, tt.wantErr)
			}
		})
	}
}

func TestFinishTenantRow(t *testing.T) {
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	wa, _ := billing.LookupMeteredService("whatsapp")
	sms, _ := billing.LookupMeteredService("sms")
	ai, _ := billing.LookupMeteredService("ai_credits")
	future := now.Add(48 * time.Hour).Format(time.RFC3339)
	past := now.Add(-48 * time.Hour).Format(time.RFC3339)

	raw := func(pending float64, quota int64, code, end, renew string) rawTenantRow {
		r := rawTenantRow{}
		r.row.OverageKES = pending
		r.row.QuotaBalance = quota
		r.tierCode = sql.NullString{String: code, Valid: code != ""}
		r.tierEnd = sql.NullString{String: end, Valid: end != ""}
		r.tierRenew = sql.NullString{String: renew, Valid: renew != ""}
		return r
	}

	tests := []struct {
		name          string
		spec          billing.MeteredService
		raw           rawTenantRow
		cap           float64
		wantCapped    bool
		wantTierOn    bool
		wantUnlimited bool
		wantQuota     int64
		wantRenew     bool
	}{
		{"live tier keeps quota", wa, raw(0, 120, "tier_1", future, "true"), 500, false, true, false, 120, true},
		{"lapsed tier drops stale quota", wa, raw(0, 120, "tier_1", past, "false"), 500, false, false, false, 0, false},
		{"pro is unlimited while live", wa, raw(0, 0, "pro", future, "true"), 500, false, true, true, 0, true},
		{"pro lapsed is not unlimited", wa, raw(0, 0, "pro", past, ""), 500, false, false, false, 0, false},
		{"unknown tier code ignored", wa, raw(0, 5, "legacy", future, ""), 500, false, false, false, 0, false},
		{"one unit short of cap still sends", wa, raw(498, 0, "", "", ""), 500, false, false, false, 0, false},
		{"at cap boundary pauses", wa, raw(500, 0, "", "", ""), 500, true, false, false, 0, false},
		{"cap zero is uncapped", wa, raw(9999, 0, "", "", ""), 0, false, false, false, 0, false},
		{"sms is credits only and never capped", sms, raw(9999, 0, "", "", ""), 500, false, false, false, 0, false},
		{"prepaid only service is never capped", ai, raw(9999, 40, "", "", ""), 500, false, false, false, 40, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := finishTenantRow(tt.spec, tt.raw, tt.cap, now)
			if got.Capped != tt.wantCapped || got.TierActive != tt.wantTierOn || got.Unlimited != tt.wantUnlimited ||
				got.QuotaBalance != tt.wantQuota || got.AutoRenew != tt.wantRenew {
				t.Fatalf("got %+v", got)
			}
			if got.OverageCapKES != tt.cap {
				t.Fatalf("cap not carried: %v", got.OverageCapKES)
			}
		})
	}
}

// Postgres-backed (skipped unless TEST_DATABASE_URL is set).
func TestAdminListOverviewAndSettings(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	f.grant(t, "sms", KindBundle, "bundle_100", "g1", 1)
	f.grant(t, "whatsapp", KindTier, "tier_1", "t1", 1)
	if d := f.spend(t, "sms", 130, "big"); d.Allowed {
		t.Fatalf("SMS is credits only: 130 on a 100 bundle is refused: %+v", d)
	}
	f.spend(t, "sms", 100, "all") // the whole bundle
	f.spend(t, "whatsapp", 50, "w1")

	// A tenant that never touched messaging must not appear.
	if _, err := f.orm.Tenant.Create().SetID(uuid.New()).SetName("Idle Co").SetSlug("idle-co").Save(ctx); err != nil {
		t.Fatal(err)
	}
	// The platform tenant holds a wallet but is exempt.
	plat, err := f.orm.Tenant.Create().SetID(uuid.New()).SetName("Platform").SetSlug("codevertex").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.wallets.Credit(ctx, billing.CreditRequest{TenantID: plat.ID, ServiceTag: "sms", Units: 10, Action: "adjustment", Key: "p1"}); err != nil {
		t.Fatal(err)
	}

	page, err := f.svc.ListTenants(ctx, AdminListParams{Service: "sms"})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || len(page.Data) != 2 {
		t.Fatalf("sms tenants: total=%d rows=%d", page.Total, len(page.Data))
	}
	var alpha, platform *AdminTenantRow
	for i := range page.Data {
		switch page.Data[i].TenantID {
		case f.tenantID:
			alpha = &page.Data[i]
		case plat.ID:
			platform = &page.Data[i]
		}
	}
	if alpha == nil || platform == nil {
		t.Fatalf("missing rows: %+v", page.Data)
	}
	if alpha.Status != AdminStatusActive || alpha.BundleBalance != 0 || alpha.OverageKES != 0 ||
		alpha.UnitsUsedMonth != 100 || alpha.PlanName != "Duka Basic" || alpha.PlanStatus != "ACTIVE" || alpha.LastActivityAt == nil {
		t.Fatalf("alpha row: %+v", alpha)
	}
	if platform.Status != AdminStatusExempt || !platform.Exempt {
		t.Fatalf("platform row: %+v", platform)
	}

	// Filters and paging.
	if p, _ := f.svc.ListTenants(ctx, AdminListParams{Service: "sms", Status: "exempt"}); p.Total != 1 || p.Data[0].TenantID != plat.ID {
		t.Fatalf("exempt filter: %+v", p)
	}
	if p, _ := f.svc.ListTenants(ctx, AdminListParams{Service: "sms", Q: "ALPH"}); p.Total != 1 || p.Data[0].TenantID != f.tenantID {
		t.Fatalf("search: %+v", p)
	}
	if p, _ := f.svc.ListTenants(ctx, AdminListParams{Service: "sms", Limit: 1}); len(p.Data) != 1 || p.Total != 2 {
		t.Fatalf("paging: %+v", p)
	}

	// WhatsApp row carries tier and quota left.
	wp, err := f.svc.ListTenants(ctx, AdminListParams{Service: "whatsapp"})
	if err != nil || wp.Total != 1 {
		t.Fatalf("whatsapp list: %+v %v", wp, err)
	}
	if r := wp.Data[0]; r.TierCode != "tier_1" || !r.TierActive || r.QuotaBalance != 350 || r.UnitsUsedMonth != 50 {
		t.Fatalf("whatsapp row: %+v", r)
	}

	// Overage now only exists while a retired WhatsApp tier runs: push alpha to the cap there.
	// 350 allowance left, then 500 KES of overage at KES 1 reaches the default 500 cap.
	if d := f.spend(t, "whatsapp", 850, "fill"); !d.Allowed || d.Overage != 500 {
		t.Fatalf("fill to the cap: %+v", d)
	}
	if p, _ := f.svc.ListTenants(ctx, AdminListParams{Service: "whatsapp", Status: "capped"}); p.Total != 1 || !p.Data[0].Capped {
		t.Fatalf("capped filter: %+v", p)
	}
	if p, _ := f.svc.ListTenants(ctx, AdminListParams{Service: "sms", Status: "capped"}); p.Total != 0 {
		t.Fatalf("SMS has no overage, nobody is capped: %+v", p)
	}

	ov, err := f.svc.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var smsOv, waOv AdminServiceOverview
	for _, s := range ov.Services {
		switch s.Service {
		case "sms":
			smsOv = s
		case billing.ServiceWhatsAppUtility:
			waOv = s
		}
	}
	if smsOv.UnitsConsumedMonth != 100 || smsOv.AllowsOverage || smsOv.OverageAccruedKES != 0 || smsOv.TenantsAtCap != 0 {
		t.Fatalf("sms overview: %+v", smsOv)
	}
	if waOv.UnitsConsumedMonth != 900 || waOv.OverageAccruedKES != 500 || waOv.OverageOutstanding != 500 || waOv.TenantsAtCap != 1 {
		t.Fatalf("whatsapp overview: %+v", waOv)
	}

	// Settings round trip busts the cache so the new cap applies at once.
	if _, err := f.svc.SetOverageCap(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	st, err := f.svc.Settings(ctx)
	if err != nil || st.OverageCapKES != 1000 || st.UpdatedAt == nil {
		t.Fatalf("settings: %+v %v", st, err)
	}
	if d := f.spend(t, "whatsapp", 1, "after-raise"); !d.Allowed {
		t.Fatalf("raised cap should allow more: %+v", d)
	}
	if _, err := f.svc.SetOverageCap(ctx, -5); err == nil {
		t.Fatal("negative cap accepted")
	}
}

// A refunded spend is not use: the month's units used is spends minus refunds (Postgres-backed,
// skipped unless TEST_DATABASE_URL is set). 2026-12-05: a charged then refunded report read as
// two credits used while the balance was whole.
func TestAdminUsageTakesRefundsOff(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	f.grant(t, "ai_credits", KindBundle, "bundle_60", "ai1", 1)
	f.spend(t, "ai_credits", 3, "kept")
	f.spend(t, "ai_credits", 2, "refunded")
	if _, err := f.svc.Refund(ctx, f.tenantID, "ai_credits", "refunded", "refunded:refund"); err != nil {
		t.Fatal(err)
	}
	page, err := f.svc.ListTenants(ctx, AdminListParams{Service: "ai_credits"})
	if err != nil || len(page.Data) != 1 {
		t.Fatalf("ai tenants: %+v %v", page, err)
	}
	if r := page.Data[0]; r.UnitsUsedMonth != 3 || r.BundleBalance != 57 {
		t.Fatalf("used %d with balance %d, want 3 used and 57 left", r.UnitsUsedMonth, r.BundleBalance)
	}
	ov, err := f.svc.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range ov.Services {
		if s.Service == "ai_credits" && s.UnitsConsumedMonth != 3 {
			t.Fatalf("overview consumed %d, want 3", s.UnitsConsumedMonth)
		}
	}
}

// The tenant list, the overview and the tenant snapshot read the month's use from one SQL
// definition, so the three can never drift apart again.
func TestPeriodUseIsOneDefinition(t *testing.T) {
	list := periodUsed("$5::timestamptz")
	if !strings.Contains(adminListSQL, list) || !strings.Contains(adminOverviewSQL, list) {
		t.Fatal("admin list and overview must use periodUsed")
	}
	if !strings.Contains(tenantPeriodSQL, periodUsed("$4::timestamptz")) || !strings.Contains(tenantPeriodSQL, periodAdded("$4::timestamptz")) {
		t.Fatal("tenant snapshot must use periodUsed and periodAdded")
	}
	if strings.Contains(periodAdded("$1"), "'refund'") {
		t.Fatal("a refund comes off the use, it is not added")
	}
}

// The tenant's AI credits snapshot carries the same month's use as the admin row, with refunds
// taken off, and what came in this month (Postgres-backed, skipped unless TEST_DATABASE_URL is set).
func TestSnapshotPeriodMatchesAdminRow(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	ai, _ := billing.LookupMeteredService("ai_credits")
	f.grant(t, "ai_credits", KindBundle, "bundle_60", "ai1", 1)
	f.spend(t, "ai_credits", 3, "kept")
	f.spend(t, "ai_credits", 2, "refunded")
	if _, err := f.svc.Refund(ctx, f.tenantID, "ai_credits", "refunded", "refunded:refund"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.AdminGrant(ctx, f.tenantID, "ai_credits", 5, "goodwill", "gw1"); err != nil {
		t.Fatal(err)
	}

	snap, err := f.svc.Snapshot(ctx, f.tenantID, ai)
	if err != nil {
		t.Fatal(err)
	}
	page, err := f.svc.ListTenants(ctx, AdminListParams{Service: "ai_credits"})
	if err != nil || len(page.Data) != 1 {
		t.Fatalf("ai tenants: %+v %v", page, err)
	}
	if snap.UsedThisPeriod != 3 || snap.UsedThisPeriod != page.Data[0].UnitsUsedMonth {
		t.Fatalf("snapshot used %d, admin used %d, want 3 for both", snap.UsedThisPeriod, page.Data[0].UnitsUsedMonth)
	}
	if snap.AddedThisPeriod != 65 {
		t.Fatalf("added %d, want 65 (a 60 bundle and a 5 credit grant)", snap.AddedThisPeriod)
	}
	if !snap.PeriodStart.Equal(monthStart(time.Now())) {
		t.Fatalf("period start %v", snap.PeriodStart)
	}

	// A new month starts from nothing.
	next, err := f.svc.TenantPeriodUse(ctx, f.tenantID, ai, time.Now().AddDate(0, 1, 0))
	if err != nil || next.Used != 0 || next.Added != 0 {
		t.Fatalf("next month: %+v %v", next, err)
	}
}

// Credit history pages with limit and offset, newest first, with no row repeated across pages
// (Postgres-backed, skipped unless TEST_DATABASE_URL is set).
func TestServiceTransactionsPaging(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	ai, _ := billing.LookupMeteredService("ai_credits")
	f.grant(t, "ai_credits", KindBundle, "bundle_60", "ai1", 1)
	for i := 0; i < 12; i++ {
		f.spend(t, "ai_credits", 1, "s"+strconv.Itoa(i))
	}
	first, total, err := f.svc.Wallets().ListServiceTransactions(ctx, f.tenantID, ai.BundleTag, ai.QuotaTag, 10, 0)
	if err != nil || len(first) != 10 || total != 13 {
		t.Fatalf("first page: %d rows total %d err %v", len(first), total, err)
	}
	second, _, err := f.svc.Wallets().ListServiceTransactions(ctx, f.tenantID, ai.BundleTag, ai.QuotaTag, 10, 10)
	if err != nil || len(second) != 3 {
		t.Fatalf("second page: %d rows err %v", len(second), err)
	}
	seen := map[string]bool{}
	for _, e := range append(first, second...) {
		if seen[e.ID] {
			t.Fatalf("row %s on two pages", e.ID)
		}
		seen[e.ID] = true
	}
	if _, _, err := f.svc.Wallets().ListServiceTransactions(ctx, f.tenantID, ai.BundleTag, ai.QuotaTag, 10, -3); err != nil {
		t.Fatalf("a negative offset reads from the start: %v", err)
	}
}
