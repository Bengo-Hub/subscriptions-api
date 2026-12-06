package billing

import (
	"context"
	"testing"
)

func ai() MeteredService { s, _ := LookupMeteredService(ServiceAI); return s }

// The short balance rule (decision 267): a finished charge larger than the balance takes it to 0
// and owes the rest, a replay owes nothing more, the next top-up pays what is owed first, and a
// spend without allow_owed is still refused.
func TestShortBalanceOwesThenTopUpSettles(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.credit(t, ServiceAI, 5)

	refused, err := f.svc.Consume(ctx, ConsumeRequest{TenantID: f.tenantID, Service: ai(), Units: 8, Key: "render:1"})
	if err != nil || refused.Allowed {
		t.Fatalf("a spend without allow_owed is refused: %+v %v", refused, err)
	}
	r, err := f.svc.Consume(ctx, ConsumeRequest{TenantID: f.tenantID, Service: ai(), Units: 8, Key: "render:1:cost", AllowOwed: true, BoughtFirst: true})
	if err != nil || !r.Allowed || r.FromBundle != 5 || r.Owed != 3 || r.BundleBalance != 0 {
		t.Fatalf("short charge: %+v %v", r, err)
	}
	again, err := f.svc.Consume(ctx, ConsumeRequest{TenantID: f.tenantID, Service: ai(), Units: 8, Key: "render:1:cost", AllowOwed: true})
	if err != nil || !again.Replayed || again.Owed != 3 {
		t.Fatalf("replay: %+v %v", again, err)
	}
	if owed, _ := f.svc.OwedUnits(ctx, f.tenantID, ai()); owed != 3 {
		t.Fatalf("owed = %d, want 3", owed)
	}
	// A 60 credit bundle pays the 3 owed first.
	if bal, applied, err := f.svc.Credit(ctx, CreditRequest{TenantID: f.tenantID, ServiceTag: ServiceAI, Units: 60, Action: ledgerTopup, Key: "intent:x"}); err != nil || !applied || bal != 57 {
		t.Fatalf("top-up after owing: bal=%d applied=%v err=%v", bal, applied, err)
	}
	if owed, _ := f.svc.OwedUnits(ctx, f.tenantID, ai()); owed != 0 {
		t.Fatalf("owed after the top-up = %d", owed)
	}
	// A replayed top-up neither adds nor settles again.
	if bal, applied, _ := f.svc.Credit(ctx, CreditRequest{TenantID: f.tenantID, ServiceTag: ServiceAI, Units: 60, Action: ledgerTopup, Key: "intent:x"}); applied || bal != 57 {
		t.Fatalf("replayed top-up: bal=%d applied=%v", bal, applied)
	}
	// Refunding the short charge after it was settled gives everything back: 5 spent and 3 settled.
	if _, err := f.svc.RefundConsume(ctx, f.tenantID, ai(), f.subID, "render:1:cost", "render:1:cost:refund"); err != nil {
		t.Fatal(err)
	}
	if got := f.balance(t, ServiceAI); got != 65 {
		t.Fatalf("balance after refund = %d, want 65", got)
	}
}

// Refunding a short charge before anything was paid forgives the owed part, and an allowance
// reset settles owed units like a purchase.
func TestShortBalanceRefundForgivesAndAllowanceSettles(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	r, err := f.svc.Consume(ctx, ConsumeRequest{TenantID: f.tenantID, Service: ai(), Units: 4, Key: "pic:1:cost", AllowOwed: true})
	if err != nil || r.Owed != 4 {
		t.Fatalf("empty balance owes all: %+v %v", r, err)
	}
	if _, err := f.svc.RefundConsume(ctx, f.tenantID, ai(), f.subID, "pic:1:cost", "pic:1:cost:refund"); err != nil {
		t.Fatal(err)
	}
	if owed, _ := f.svc.OwedUnits(ctx, f.tenantID, ai()); owed != 0 || f.balance(t, ServiceAI) != 0 {
		t.Fatalf("refund must forgive, not pay out: owed=%d bal=%d", owed, f.balance(t, ServiceAI))
	}
	if _, err := f.svc.Consume(ctx, ConsumeRequest{TenantID: f.tenantID, Service: ai(), Units: 7, Key: "clip:2:cost", AllowOwed: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SetQuota(ctx, f.tenantID, "ai_credits_quota", 20, "ai:2026-12", "December allowance"); err != nil {
		t.Fatal(err)
	}
	if q := f.balance(t, "ai_credits_quota"); q != 13 {
		t.Fatalf("allowance after settling 7 owed = %d, want 13", q)
	}
	if owed, _ := f.svc.OwedUnits(ctx, f.tenantID, ai()); owed != 0 {
		t.Fatalf("owed after the allowance = %d", owed)
	}
	// SMS is not owable: allow_owed changes nothing there.
	s, _ := LookupMeteredService(ServiceSMS)
	if res, err := f.svc.Consume(ctx, ConsumeRequest{TenantID: f.tenantID, Service: s, Units: 3, Key: "sms:1", AllowOwed: true}); err != nil || res.Allowed {
		t.Fatalf("SMS must stay refused: %+v %v", res, err)
	}
}
