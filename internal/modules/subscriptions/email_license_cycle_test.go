package subscriptions

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
)

func cycleSeat(p *ent.EmailPlan, cycle string, expires time.Time) *ent.EmailLicense {
	l := &ent.EmailLicense{ID: uuid.New(), ExpiresAt: &expires, Edges: ent.EmailLicenseEdges{EmailPlan: p}}
	if cycle != "" {
		l.Metadata = map[string]any{"billing_cycle": cycle}
	}
	return l
}

func TestParseEmailBillingCycle(t *testing.T) {
	for in, want := range map[string]string{"": "monthly", "monthly": "monthly", "Yearly": "yearly", " yearly ": "yearly"} {
		if got, err := ParseEmailBillingCycle(in); err != nil || got != want {
			t.Fatalf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParseEmailBillingCycle("weekly"); !errors.Is(err, ErrEmailBillingCycle) {
		t.Fatalf("weekly should be refused, got %v", err)
	}
}

func TestEmailLicensePeriodEnd(t *testing.T) {
	from := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	if got := EmailLicensePeriodEnd(from, EmailBillingMonthly); !got.Equal(time.Date(2027, 1, 15, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("monthly end %v", got)
	}
	if got := EmailLicensePeriodEnd(from, EmailBillingYearly); !got.Equal(time.Date(2027, 12, 15, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("yearly end %v", got)
	}
}

func TestEmailPurchasePrice(t *testing.T) {
	yearly := 864.0
	lite := &ent.EmailPlan{PricePerUserMonthly: 90, PricePerUserYearly: &yearly}
	if p, err := emailPurchasePrice(lite, EmailBillingMonthly); err != nil || p != 90 {
		t.Fatalf("monthly %v %v", p, err)
	}
	if p, err := emailPurchasePrice(lite, EmailBillingYearly); err != nil || p != 864 {
		t.Fatalf("yearly %v %v", p, err)
	}
	noYearly := &ent.EmailPlan{PricePerUserMonthly: 90}
	if _, err := emailPurchasePrice(noYearly, EmailBillingYearly); !errors.Is(err, ErrEmailNoYearly) {
		t.Fatalf("a plan without a yearly price must not sell yearly, got %v", err)
	}
	// A seat already on yearly that moved to such a plan is billed twelve months, never zero.
	if p := emailPlanPrice(noYearly, EmailBillingYearly); p != 1080 {
		t.Fatalf("fallback %v, want 1080", p)
	}
}

func TestEmailRenewalBillUsesEachSeatsCycle(t *testing.T) {
	yearlyPrice := 864.0
	plan := &ent.EmailPlan{Code: "EMAIL_LITE", Name: "Lite", PricePerUserMonthly: 90, PricePerUserYearly: &yearlyPrice}
	exp := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	lics := []*ent.EmailLicense{cycleSeat(plan, "", exp), cycleSeat(plan, "yearly", exp), cycleSeat(plan, "yearly", exp)}
	bill := newEmailRenewalBill(&ent.TenantSubscription{TenantID: uuid.New()}, lics)
	if bill.amount != 90+864+864 {
		t.Fatalf("amount %v", bill.amount)
	}
	if got := bill.req["description"]; got != "Email hosting renewal: 3 seats (1 for one month, 2 for one year)" {
		t.Fatalf("description %q", got)
	}
	items, err := parseEmailRenewalItems(map[string]any{"licenses": bill.items})
	if err != nil || len(items) != 3 {
		t.Fatalf("items %v %v", items, err)
	}
	if items[0].Cycle != EmailBillingMonthly || items[1].Cycle != EmailBillingYearly {
		t.Fatalf("cycles %q %q", items[0].Cycle, items[1].Cycle)
	}
	lines := emailRenewalPlanLines(lics)
	if len(lines) != 2 {
		t.Fatalf("one line per plan and cycle, got %v", lines)
	}
	monthly, yearly := lines[0].(map[string]any), lines[1].(map[string]any)
	if monthly["seats"] != 1 || monthly["price_per_seat"] != 90.0 || yearly["seats"] != 2 || yearly["price_per_seat"] != 864.0 || yearly["billing_cycle"] != "yearly" {
		t.Fatalf("lines %v", lines)
	}
}

func TestProratedEmailUpgradeChargeYearly(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	fresh := now.AddDate(1, 0, 0)
	if got := ProratedEmailUpgradeCharge(864, 1440, &fresh, false, now, EmailBillingYearly); got != 576 {
		t.Fatalf("a whole year left should cost the whole difference, got %v", got)
	}
	// 73 of 365 days left is a fifth of the year.
	late := now.AddDate(0, 0, 73)
	if got := ProratedEmailUpgradeCharge(1000, 2000, &late, false, now, EmailBillingYearly); got != 200 {
		t.Fatalf("a fifth of the year left, got %v want 200", got)
	}
}
