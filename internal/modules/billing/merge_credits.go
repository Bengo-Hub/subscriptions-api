package billing

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/subscriptioncredit"
	"github.com/bengobox/subscription-service/internal/ent/subscriptioncredittransaction"
)

// A tenant merge (auth-api docs/superpowers/specs/2026-12-19-tenant-merge-design.md) moves what
// the merged business (S) bought to the business it joined (T): the bought credits on every
// service's bundle wallet, the units it still owes, and its loyalty credit. The plan allowance
// wallets stay with S, because they belong to S's plan, which closes in the same transaction.
// Nothing is charged or refunded.

const (
	refTypeMergeOut = "tenant_merge_out"
	refTypeMergeIn  = "tenant_merge_in"
	refTypeMerge    = "tenant_merge"
)

// MergeMove names a merge for the moves below.
type MergeMove struct {
	From, To, MergeID uuid.UUID
	FromSlug, ToSlug  string
}

func mergeLedgerKey(mergeID uuid.UUID, leg, tag string) string {
	return "merge:" + mergeID.String() + "|" + leg + "|" + tag
}

// MoveForMergeTx moves S's bought credits and owed units on every metered service to the same
// wallets of T, inside the merge's transaction. It returns the ledger rows written. Every row is
// keyed by the merge, so a replay writes none.
func (s *TokenWalletService) MoveForMergeTx(ctx context.Context, tx *sql.Tx, m MergeMove) (int, error) {
	rows := 0
	for _, code := range MeteredServiceCodes() {
		spec, ok := LookupMeteredService(code)
		if !ok || spec.BundleTag == "" {
			continue
		}
		n, err := s.moveServiceForMerge(ctx, tx, spec, m)
		if err != nil {
			return rows, fmt.Errorf("move %s credits: %w", code, err)
		}
		rows += n
	}
	return rows, nil
}

func (s *TokenWalletService) moveServiceForMerge(ctx context.Context, tx *sql.Tx, spec MeteredService, m MergeMove) (int, error) {
	tag := spec.BundleTag
	// Look before locking, so T gets no empty wallet for a service S never used.
	var peek int64
	err := tx.QueryRowContext(ctx, `SELECT balance FROM api_token_wallets WHERE tenant_id = $1 AND service_tag = $2`,
		m.From, tag).Scan(&peek)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read wallet: %w", err)
	}
	owed := int64(0)
	if spec.Owable {
		if owed, err = owedOutstanding(ctx, tx, m.From, spec); err != nil {
			return 0, err
		}
	}
	if peek <= 0 && owed <= 0 {
		return 0, nil
	}

	// Lock both tenants' wallets in tenant id order, each tenant's in lockWalletsOpt's tag order.
	var src, dst *walletRow
	lockSrc := func() error {
		w, err := s.lockWalletsOpt(ctx, tx, m.From, nil, []string{tag})
		src = w[tag]
		return err
	}
	lockDst := func() error {
		w, err := s.lockWallets(ctx, tx, m.To, []string{tag})
		dst = w[tag]
		return err
	}
	first, second := lockSrc, lockDst
	if bytes.Compare(m.To[:], m.From[:]) < 0 {
		first, second = lockDst, lockSrc
	}
	if err := first(); err != nil {
		return 0, err
	}
	if err := second(); err != nil {
		return 0, err
	}
	if src == nil || dst == nil {
		return 0, fmt.Errorf("wallet %s went missing during the merge", tag)
	}
	if spec.Owable {
		if owed, err = owedOutstanding(ctx, tx, m.From, spec); err != nil {
			return 0, err
		}
	}

	rows := 0
	if n := src.balance; n > 0 {
		out, err := insertLedger(ctx, tx, ledgerRow{
			tenantID: m.From, wallet: src, action: ledgerAdjustment, tokens: -n, newBalance: 0,
			refID: m.MergeID, refType: refTypeMergeOut, description: "Moved to " + m.ToSlug + " in a business merge",
			key: mergeLedgerKey(m.MergeID, "out", tag),
		})
		if err != nil {
			return rows, err
		}
		if out {
			if err := applyBalance(ctx, tx, src, -n, false); err != nil {
				return rows, err
			}
			in, err := insertLedger(ctx, tx, ledgerRow{
				tenantID: m.To, wallet: dst, action: ledgerAdjustment, tokens: n, newBalance: dst.balance + n,
				refID: m.MergeID, refType: refTypeMergeIn, description: "Moved from " + m.FromSlug + " in a business merge",
				key: mergeLedgerKey(m.MergeID, "in", tag),
			})
			if err != nil {
				return rows, err
			}
			if !in {
				return rows, fmt.Errorf("merge %s already credited %s on the target but not debited the source", m.MergeID, tag)
			}
			// lifetime_granted on T stays: the credits were bought by S, not granted to T.
			if err := applyBalance(ctx, tx, dst, n, false); err != nil {
				return rows, err
			}
			rows += 2
		}
	}
	if owed > 0 {
		out, err := insertLedger(ctx, tx, ledgerRow{
			tenantID: m.From, wallet: src, action: ledgerAdjustment, tokens: 0, newBalance: src.balance,
			refID: m.MergeID, refType: refTypeMergeOut, description: "Owed credits moved to " + m.ToSlug + " in a business merge",
			key: mergeLedgerKey(m.MergeID, "owed_out", tag), metadata: map[string]any{ledgerOwedDelta: -owed},
		})
		if err != nil {
			return rows, err
		}
		if out {
			if _, err := insertLedger(ctx, tx, ledgerRow{
				tenantID: m.To, wallet: dst, action: ledgerAdjustment, tokens: 0, newBalance: dst.balance,
				refID: m.MergeID, refType: refTypeMergeIn, description: "Owed credits moved from " + m.FromSlug + " in a business merge",
				key: mergeLedgerKey(m.MergeID, "owed_in", tag), metadata: map[string]any{ledgerOwedDelta: owed},
			}); err != nil {
				return rows, err
			}
			rows += 2
		}
	}
	// What T now holds pays what it owes first, as after any other credit.
	settled, err := settleOwed(ctx, tx, m.To, dst, mergeLedgerKey(m.MergeID, "in", tag))
	if err != nil {
		return rows, err
	}
	if settled > 0 {
		rows++
	}
	return rows, nil
}

// MoveForMergeTx moves S's loyalty credit to T inside the merge's transaction and returns the
// ledger rows written (0 or 2). S is left at 0, so a replay finds nothing to move.
func (s *CreditService) MoveForMergeTx(ctx context.Context, tx *ent.Tx, m MergeMove) (int, error) {
	src, err := tx.SubscriptionCredit.Query().Where(subscriptioncredit.TenantIDEQ(m.From)).Only(ctx)
	if ent.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read loyalty credit: %w", err)
	}
	n := src.BalanceKes
	if n <= 0 {
		return 0, nil
	}
	now := time.Now()
	// Only while the balance is still n: an earn landing meanwhile fails the step, which retries.
	moved, err := tx.SubscriptionCredit.Update().
		Where(subscriptioncredit.ID(src.ID), subscriptioncredit.BalanceKesEQ(n)).
		SetBalanceKes(0).SetUpdatedAt(now).Save(ctx)
	if err != nil {
		return 0, fmt.Errorf("debit loyalty credit: %w", err)
	}
	if moved != 1 {
		return 0, fmt.Errorf("loyalty credit of %s changed during the merge", m.FromSlug)
	}
	dst, err := s.ensureWalletOn(ctx, tx.Client(), m.To)
	if err != nil {
		return 0, err
	}
	// lifetime_earned_kes on T stays: S earned it.
	if err := tx.SubscriptionCredit.UpdateOneID(dst.ID).AddBalanceKes(n).SetUpdatedAt(now).Exec(ctx); err != nil {
		return 0, fmt.Errorf("credit loyalty credit: %w", err)
	}
	refType := refTypeMerge
	for _, row := range []struct {
		tenant, wallet uuid.UUID
		amount         int
		desc           string
	}{
		{m.From, src.ID, -n, "Moved to " + m.ToSlug + " in a business merge"},
		{m.To, dst.ID, n, "Moved from " + m.FromSlug + " in a business merge"},
	} {
		desc := row.desc
		if err := tx.SubscriptionCreditTransaction.Create().SetTenantID(row.tenant).SetCreditID(row.wallet).
			SetType(subscriptioncredittransaction.TypeManualAdjusted).SetAmountKes(row.amount).
			SetNillableRefID(&m.MergeID).SetNillableRefType(&refType).SetNillableDescription(&desc).
			Exec(ctx); err != nil {
			return 0, fmt.Errorf("record loyalty move: %w", err)
		}
	}
	return 2, nil
}
