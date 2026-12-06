package billing

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
)

// The short balance rule (owner, decision 267, 2026-12-05). Finished paid work whose final charge
// is more than the tenant has left (a cost floor top-up after a backup provider or a redo clip)
// is still delivered: the balance is taken down to 0 and the rest is recorded as owed. The next
// purchase or grant pays the owed units first, and only what is left of it is spendable.
//
// No new table or column holds the owed amount. It lives in the existing ledger rows as the
// metadata key owed_delta, summed per tenant and service:
//   - the owed part of a spend is an "overage" row on the bundle wallet, tokens -n (so the month's
//     use counts it), owed_delta +n, key "<spend key>|owed";
//   - a settlement is an "adjustment" row, tokens -n, owed_delta -n, ref_type owed_settled,
//     key "<credit key>|owed", written in the same transaction as the purchase or grant;
//   - refunding a spend with an owed part forgives what is still owed (owed_delta -n on the refund
//     row) and gives back any part a purchase had already settled.

// ledgerOwedDelta is the metadata key that carries owed units on a ledger row.
const ledgerOwedDelta = "owed_delta"

// refTypeOwedSettled marks the row that pays owed units out of a purchase or grant.
const refTypeOwedSettled = "owed_settled"

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// owedOutstanding is the tenant's unpaid owed units on the service's wallets.
func owedOutstanding(ctx context.Context, q rowQuerier, tenantID uuid.UUID, spec MeteredService) (int64, error) {
	var n int64
	err := q.QueryRowContext(ctx, `
		SELECT COALESCE(SUM((metadata->>'`+ledgerOwedDelta+`')::bigint), 0) FROM api_token_transactions
		WHERE tenant_id = $1 AND service_tag IN ($2, $3) AND metadata->>'`+ledgerOwedDelta+`' IS NOT NULL`,
		tenantID, spec.BundleTag, nonEmpty(spec.QuotaTag, spec.BundleTag)).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("read owed units: %w", err)
	}
	if n < 0 {
		n = 0
	}
	return n, nil
}

// OwedUnits is what the tenant still owes on an owable service (0 for the others), for the
// credits snapshot the billing page and the profile credits card read.
func (s *TokenWalletService) OwedUnits(ctx context.Context, tenantID uuid.UUID, spec MeteredService) (int64, error) {
	if !spec.Owable {
		return 0, nil
	}
	if err := s.requireDB(); err != nil {
		return 0, err
	}
	return owedOutstanding(ctx, s.db, tenantID, spec)
}

// owableLockTags is the wallets to lock when crediting tag: both wallets of an owable service
// (lockWallets sorts them, so the order matches Consume's), else tag alone.
func owableLockTags(tag string) []string {
	if spec, ok := owableServiceByTag(tag); ok && spec.QuotaTag != "" {
		return []string{spec.BundleTag, spec.QuotaTag}
	}
	return []string{tag}
}

// settleOwed pays owed units from the wallet w that was just credited, inside the crediting
// transaction (w is locked). It returns the units taken. key is the credit's own key; the
// settlement row is keyed "<key>|owed" so a replayed credit never settles twice.
func settleOwed(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, w *walletRow, key string) (int64, error) {
	spec, ok := owableServiceByTag(w.tag)
	if !ok || w.balance <= 0 {
		return 0, nil
	}
	owed, err := owedOutstanding(ctx, tx, tenantID, spec)
	if err != nil || owed <= 0 {
		return 0, err
	}
	settle := min64(owed, w.balance)
	if err := applyBalance(ctx, tx, w, -settle, false); err != nil {
		return 0, err
	}
	if _, err := insertLedger(ctx, tx, ledgerRow{
		tenantID: tenantID, wallet: w, action: ledgerAdjustment, tokens: -settle, newBalance: w.balance,
		refType: refTypeOwedSettled, description: "Owed credits paid from this top-up", key: legKeyIf(key, "owed"),
		metadata: map[string]any{ledgerOwedDelta: -settle},
	}); err != nil {
		return 0, err
	}
	return settle, nil
}
