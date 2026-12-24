package billing

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent/subscriptioncredit"
	"github.com/bengobox/subscription-service/internal/ent/subscriptioncredittransaction"
)

// TestMoveForMerge: S owes 3 AI credits and holds 40 SMS credits and a 20 credit AI allowance; T
// holds 10 AI credits. The merge moves the SMS credits and the owed units, T's credits pay what is
// owed first, the allowance stays with S, and a replay writes nothing.
func TestMoveForMerge(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.credit(t, ServiceAI, 5)
	if r, err := f.svc.Consume(ctx, ConsumeRequest{TenantID: f.tenantID, Service: ai(), Units: 8, Key: "render:1",
		AllowOwed: true, BoughtFirst: true}); err != nil || r.Owed != 3 {
		t.Fatalf("owe 3: %+v %v", r, err)
	}
	f.credit(t, ServiceSMS, 40)
	// The spend above already made the allowance wallet: give it this month's 20.
	if _, err := f.db.ExecContext(ctx, `INSERT INTO api_token_wallets
		(id, tenant_id, service_tag, balance, lifetime_granted, low_balance_threshold, created_at, updated_at)
		VALUES ($1, $2, $3, 20, 20, 50, now(), now())
		ON CONFLICT (tenant_id, service_tag) DO UPDATE SET balance = 20`, uuid.New(), f.tenantID, ai().QuotaTag); err != nil {
		t.Fatal(err)
	}
	loft := f.orm.Tenant.Create().SetID(uuid.New()).SetName("Urban Loft").SetSlug("loft-" + uuid.NewString()[:6]).SaveX(ctx)
	tgt := &ledgerFixture{svc: f.svc, orm: f.orm, db: f.db, tenantID: loft.ID}
	tgt.credit(t, ServiceAI, 10)

	m := MergeMove{From: f.tenantID, To: loft.ID, MergeID: uuid.New(), FromSlug: "the-nook", ToSlug: "urban-loft"}
	move := func() int {
		t.Helper()
		tx, err := f.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		n, err := f.svc.MoveForMergeTx(ctx, tx, m)
		if err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return n
	}
	check := func(when string) {
		t.Helper()
		if f.balance(t, ServiceSMS) != 0 || tgt.balance(t, ServiceSMS) != 40 {
			t.Fatalf("%s: SMS S=%d T=%d, want 0 and 40", when, f.balance(t, ServiceSMS), tgt.balance(t, ServiceSMS))
		}
		if f.balance(t, ai().QuotaTag) != 20 || tgt.balance(t, ai().QuotaTag) != 0 {
			t.Fatalf("%s: the allowance must stay with S", when)
		}
		if got := tgt.balance(t, ServiceAI); got != 7 {
			t.Fatalf("%s: T's AI credits = %d, want 7 (10 less the 3 S owed)", when, got)
		}
		for _, id := range []uuid.UUID{f.tenantID, loft.ID} {
			if owed, _ := f.svc.OwedUnits(ctx, id, ai()); owed != 0 {
				t.Fatalf("%s: %s still owes %d", when, id, owed)
			}
		}
	}
	if n := move(); n != 5 {
		t.Fatalf("rows = %d, want 5 (SMS out and in, owed out and in, the settlement)", n)
	}
	check("after the merge")
	if n := move(); n != 0 {
		t.Fatalf("a replay wrote %d rows", n)
	}
	check("after a replay")
	var lifetime int64
	if err := f.db.QueryRowContext(ctx, `SELECT lifetime_granted FROM api_token_wallets WHERE tenant_id = $1 AND service_tag = $2`,
		loft.ID, ServiceSMS).Scan(&lifetime); err != nil || lifetime != 0 {
		t.Fatalf("moved credits must not count as granted to T: %d %v", lifetime, err)
	}
}

func TestMoveLoyaltyForMerge(t *testing.T) {
	f := newLedgerFixture(t)
	ctx := context.Background()
	f.orm.SubscriptionCredit.Create().SetTenantID(f.tenantID).SetBalanceKes(300).SetLifetimeEarnedKes(300).
		SetLoyaltyRate(0.02).SetUpdatedAt(time.Now()).ExecX(ctx)
	loft := f.orm.Tenant.Create().SetID(uuid.New()).SetName("Urban Loft").SetSlug("loft-" + uuid.NewString()[:6]).SaveX(ctx)
	cs := NewCreditService(zap.NewNop(), f.orm)
	m := MergeMove{From: f.tenantID, To: loft.ID, MergeID: uuid.New(), FromSlug: "the-nook", ToSlug: "urban-loft"}
	move := func() int {
		t.Helper()
		tx, err := f.orm.Tx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		n, err := cs.MoveForMergeTx(ctx, tx, m)
		if err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := move(); n != 2 {
		t.Fatalf("rows = %d, want 2", n)
	}
	src := f.orm.SubscriptionCredit.Query().Where(subscriptioncredit.TenantIDEQ(f.tenantID)).OnlyX(ctx)
	dst := f.orm.SubscriptionCredit.Query().Where(subscriptioncredit.TenantIDEQ(loft.ID)).OnlyX(ctx)
	if src.BalanceKes != 0 || dst.BalanceKes != 300 || dst.LifetimeEarnedKes != 0 {
		t.Fatalf("S=%d T=%d (earned %d), want 0, 300 and 0", src.BalanceKes, dst.BalanceKes, dst.LifetimeEarnedKes)
	}
	if n := f.orm.SubscriptionCreditTransaction.Query().
		Where(subscriptioncredittransaction.RefIDEQ(m.MergeID)).CountX(ctx); n != 2 {
		t.Fatalf("ledger rows for the merge = %d, want 2", n)
	}
	if n := move(); n != 0 {
		t.Fatalf("a replay moved %d rows", n)
	}
}
