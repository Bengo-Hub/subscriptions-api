package subscriptions

import (
	"testing"
	"time"

	"github.com/bengobox/subscription-service/internal/ent"
)

func TestProratedEmailUpgradeCharge(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC) // period 16 Nov to 16 Dec, 30 days, 15 left
	cases := []struct {
		name       string
		from, to   float64
		expires    *time.Time
		billedNext bool
		want       float64
	}{
		{"half the month left", 100, 300, &end, false, 100},
		{"next month already billed at the old price", 100, 300, &end, true, 300},
		{"downgrade is free, no refund", 300, 100, &end, false, 0},
		{"same price is free", 200, 200, &end, true, 0},
		{"no expiry charges a whole month", 100, 300, nil, false, 200},
		{"past expiry, renewal not billed: nothing for this month", 100, 300, ptrTime(now.Add(-time.Hour)), false, 0},
		{"rounded up to whole KES", 100, 101, &end, false, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ProratedEmailUpgradeCharge(c.from, c.to, c.expires, c.billedNext, now, EmailBillingMonthly)
			if got != c.want {
				t.Fatalf("charge %v, want %v", got, c.want)
			}
		})
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestEmailLicensePolicyFromDays(t *testing.T) {
	d := DefaultEmailLicensePolicy()
	p := EmailLicensePolicyFromDays(0, -1, -1) // unset or invalid keeps the defaults
	if p.RenewLead != d.RenewLead || p.Grace != d.Grace || p.Suspension != d.Suspension {
		t.Fatalf("invalid values should keep defaults, got %+v", p)
	}
	p = EmailLicensePolicyFromDays(5, 0, 14)
	if p.RenewLead != 5*24*time.Hour || p.Grace != 0 || p.Suspension != 14*24*time.Hour {
		t.Fatalf("configured values not applied: %+v", p)
	}
	if p.MaxTenantFailures <= 0 || p.TenantTimeout <= 0 {
		t.Fatalf("give-up bounds must always be set: %+v", p)
	}
}

func TestEmailRenewalPlanLinesGroupsSeatsByPlan(t *testing.T) {
	lite := &ent.EmailPlan{Code: "EMAIL_LITE", Name: "Lite", PricePerUserMonthly: 100}
	pro := &ent.EmailPlan{Code: "EMAIL_PRO", Name: "Pro", PricePerUserMonthly: 300}
	seat := func(p *ent.EmailPlan) *ent.EmailLicense {
		return &ent.EmailLicense{Edges: ent.EmailLicenseEdges{EmailPlan: p}}
	}
	lines := emailRenewalPlanLines([]*ent.EmailLicense{seat(lite), seat(pro), seat(lite), seat(nil)})
	if len(lines) != 2 {
		t.Fatalf("lines %v", lines)
	}
	first, second := lines[0].(map[string]any), lines[1].(map[string]any)
	if first["plan_name"] != "Lite" || first["seats"] != 2 || second["plan_name"] != "Pro" || second["seats"] != 1 {
		t.Fatalf("lines %v", lines)
	}
}

func TestParseEmailRenewalItemsRejectsBadPayloads(t *testing.T) {
	if _, err := parseEmailRenewalItems(map[string]any{}); err == nil {
		t.Fatal("no licences should fail")
	}
	if _, err := parseEmailRenewalItems(map[string]any{"licenses": []any{map[string]any{"license_id": "x", "expires_at": "2026-12-01T00:00:00Z"}}}); err == nil {
		t.Fatal("a bad licence id should fail")
	}
	items, err := parseEmailRenewalItems(map[string]any{"licenses": []any{map[string]any{
		"license_id": "6f1d7c1e-2b44-4f0e-9c8a-3e5d2a9b7c10", "expires_at": "2026-12-01T00:00:00Z"}}})
	if err != nil || len(items) != 1 || !items[0].PaidFrom.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("items %v err %v", items, err)
	}
}
