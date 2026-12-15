package billing

import (
	"context"
	"testing"
)

func waSpec(code string) MeteredService { s, _ := LookupMeteredService(code); return s }

func (f *ledgerFixture) value(t *testing.T) string {
	t.Helper()
	bal := map[string]int64{}
	for _, c := range []string{waM, waU, waA, waS} {
		bal[c] = f.balance(t, c)
	}
	return WhatsAppTotalValueKES(bal)
}

func (f *ledgerFixture) rows(t *testing.T, action string) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow(`SELECT count(*) FROM api_token_transactions WHERE tenant_id = $1 AND action = $2`, f.tenantID, action).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func fixedPlan(moves ...WhatsAppMove) func(map[string]int64) ([]WhatsAppMove, error) {
	return func(map[string]int64) ([]WhatsAppMove, error) { return moves, nil }
}

func TestRebalanceWhatsAppPreservesValueAndWritesBothSides(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.credit(t, waM, 485)
	f.credit(t, waU, 7)
	before := f.value(t)

	res, err := f.svc.RebalanceWhatsApp(ctx, RebalanceRequest{
		TenantID: f.tenantID, Key: "spread-1", Reason: RebalanceReasonSpread,
		// 10 promotions become 40 updates; 7 updates make one promotion credit and 3 stay.
		Plan: fixedPlan(WhatsAppMove{From: waM, To: waU, FromUnits: 10}, WhatsAppMove{From: waU, To: waM, FromUnits: 7}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Moves) != 2 || res.Moves[1].FromUnits != 4 || res.Moves[1].ToUnits != 1 {
		t.Fatalf("moves %+v", res.Moves)
	}
	if got := f.balance(t, waM); got != 485-10+1 {
		t.Fatalf("marketing %d", got)
	}
	if got := f.balance(t, waU); got != 7+40-4 {
		t.Fatalf("utility %d", got)
	}
	if after := f.value(t); after != before || res.ValueKES != before {
		t.Fatalf("value %s became %s (reported %s)", before, after, res.ValueKES)
	}
	if f.rows(t, ledgerRebalanceOut) != 2 || f.rows(t, ledgerRebalanceIn) != 2 {
		t.Fatalf("rows out %d in %d", f.rows(t, ledgerRebalanceOut), f.rows(t, ledgerRebalanceIn))
	}
	var desc string
	if err := f.db.QueryRow(`SELECT description FROM api_token_transactions WHERE tenant_id = $1 AND action = 'rebalance_in' AND service_tag = $2`,
		f.tenantID, waU).Scan(&desc); err != nil || desc != "Moved 10 credits from Promotions and broadcasts (KES 40.00)" {
		t.Fatalf("description %q %v", desc, err)
	}
}

func TestRebalanceWhatsAppIsIdempotentPerKey(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.credit(t, waM, 100)
	req := RebalanceRequest{TenantID: f.tenantID, Key: "spread_once", Plan: fixedPlan(WhatsAppMove{From: waM, To: waS, FromUnits: 5})}
	if _, err := f.svc.RebalanceWhatsApp(ctx, req); err != nil {
		t.Fatal(err)
	}
	res, err := f.svc.RebalanceWhatsApp(ctx, req)
	if err != nil || !res.Replayed || len(res.Moves) != 0 {
		t.Fatalf("replay %+v %v", res, err)
	}
	if f.balance(t, waM) != 95 || f.balance(t, waS) != 20 {
		t.Fatalf("moved twice: marketing %d service %d", f.balance(t, waM), f.balance(t, waS))
	}
	// A move larger than the wallet is refused and writes nothing.
	if _, err := f.svc.RebalanceWhatsApp(ctx, RebalanceRequest{TenantID: f.tenantID, Key: "too-much",
		Plan: fixedPlan(WhatsAppMove{From: waS, To: waU, FromUnits: 21})}); err == nil {
		t.Fatal("overdraw must fail")
	}
	if f.balance(t, waS) != 20 || f.balance(t, waU) != 0 {
		t.Fatal("a failed rebalance must write nothing")
	}
}

func TestConsumeAutoConvertsMinimalFromFullestKind(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.credit(t, waU, 10) // KES 10, the fullest
	f.credit(t, waS, 3)  // KES 3
	before := f.value(t)

	req := ConsumeRequest{TenantID: f.tenantID, Service: waSpec(waM), Units: 2, Key: "promo-1", AutoConvert: true}
	res, err := f.svc.Consume(ctx, req)
	if err != nil || !res.Allowed || res.FromBundle != 2 {
		t.Fatalf("consume %+v %v", res, err)
	}
	if len(res.Converted) != 1 || res.Converted[0].From != waU || res.Converted[0].FromUnits != 8 || res.Converted[0].ToUnits != 2 {
		t.Fatalf("converted %+v", res.Converted)
	}
	if f.balance(t, waU) != 2 || f.balance(t, waS) != 3 || f.balance(t, waM) != 0 {
		t.Fatalf("balances utility %d service %d marketing %d", f.balance(t, waU), f.balance(t, waS), f.balance(t, waM))
	}
	// Value before, less the two promotions spent (KES 8), is what remains.
	if before != "13.00" || f.value(t) != "5.00" {
		t.Fatalf("value %s then %s", before, f.value(t))
	}
	var desc string
	if err := f.db.QueryRow(`SELECT description FROM api_token_transactions WHERE tenant_id = $1 AND action = 'rebalance_in'`,
		f.tenantID).Scan(&desc); err != nil || desc != "Moved 8 credits from Order, payment and account updates (KES 8.00)" {
		t.Fatalf("activity row %q %v", desc, err)
	}

	// A replay converts nothing more.
	again, err := f.svc.Consume(ctx, req)
	if err != nil || !again.Replayed || f.balance(t, waU) != 2 || f.rows(t, ledgerRebalanceOut) != 1 {
		t.Fatalf("replay %+v %v utility %d", again, err, f.balance(t, waU))
	}
}

func TestConsumeAutoConvertBlocksWhenNoSourceCovers(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.credit(t, waU, 3) // three updates are worth less than one promotion

	res, err := f.svc.Consume(ctx, ConsumeRequest{TenantID: f.tenantID, Service: waSpec(waM), Units: 1, Key: "promo-x", AutoConvert: true})
	if err != nil || res.Allowed || res.Reason != ReasonInsufficient {
		t.Fatalf("must be refused: %+v %v", res, err)
	}
	if f.balance(t, waU) != 3 || f.rows(t, ledgerRebalanceOut) != 0 || f.rows(t, ledgerRebalanceIn) != 0 {
		t.Fatal("a refused spend must move nothing")
	}
}

func TestConsumeWithoutAutoConvertKeepsCategoriesApart(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.credit(t, waU, 100)

	res, err := f.svc.Consume(ctx, ConsumeRequest{TenantID: f.tenantID, Service: waSpec(waM), Units: 1, Key: "promo-off"})
	if err != nil || res.Allowed || res.Reason != ReasonInsufficient {
		t.Fatalf("switched off must refuse: %+v %v", res, err)
	}
	if f.balance(t, waU) != 100 || f.rows(t, ledgerRebalanceOut) != 0 {
		t.Fatal("switched off must move nothing")
	}
}
