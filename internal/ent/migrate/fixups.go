package migrate

import (
	"context"
	"database/sql"
	"fmt"
)

// legacyIndexes are indexes removed from the ent schema. The online migrator
// (Schema.Create with the versioned dir) runs without WithDropIndex, so it never drops
// an index on its own; DropLegacyIndexes removes them explicitly. Idempotent.
var legacyIndexes = []string{
	// Superseded by supportfeecycle_agreement_id_cycle_number (support agreements,
	// 2026-10-04). Left in place it rejects the first cycle of a second agreement.
	"supportfeecycle_tenant_subscription_id_cycle_number",
	// Superseded by the (tenant_id, status, due_date) and (status, due_date) composites.
	"supportfeecycle_tenant_id",
	"supportfeecycle_status",
	"supportfeecycle_due_date",
}

// whatsAppCategoryMoveFile moves legacy "whatsapp" bundle balances into the per-category wallets
// (owner, 2026-11-12). Schema.Create with WithDir inspects and diffs the live schema; it never
// executes the versioned .sql files, so a data move written only as a .sql file would not reach
// production. MoveWhatsAppToCategories runs this file itself.
const whatsAppCategoryMoveFile = "migrations/20261112090000_whatsapp_category_credits.sql"

// MoveWhatsAppToCategories runs the WhatsApp category balance move in one transaction. Idempotent:
// an emptied legacy wallet is skipped and every ledger row has its own key, so running it on every
// migrate is safe. Run it after Schema.Create, under the migration advisory lock.
func MoveWhatsAppToCategories(ctx context.Context, db *sql.DB) error {
	stmt, err := migrations.ReadFile(whatsAppCategoryMoveFile)
	if err != nil {
		return fmt.Errorf("read %s: %w", whatsAppCategoryMoveFile, err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("whatsapp category move: begin: %w", err)
	}
	if _, err := tx.ExecContext(ctx, string(stmt)); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("whatsapp category move: %w", err)
	}
	return tx.Commit()
}

// MovePurchaseRetriesToTable moves credit purchases queued in tenant_subscriptions.metadata
// (credit_purchase_reconcile, 2026-12-06) into credit_purchase_retries and removes the key. The
// rows are locked first, so a pod of the old version cannot queue one between the copy and the
// removal. Idempotent. Run it after Schema.Create, under the migration advisory lock; the reconcile
// job also runs it, because an old pod can queue one after the migrator is done.
func MovePurchaseRetriesToTable(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("purchase retry move: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`SELECT id FROM tenant_subscriptions WHERE metadata->'credit_purchase_reconcile' IS NOT NULL ORDER BY id FOR UPDATE`,
		`INSERT INTO credit_purchase_retries
			(id, tenant_id, intent_id, status, attempts, next_attempt_at, last_error, alert_attempts, next_alert_at, created_at, updated_at)
		SELECT gen_random_uuid(), ts.tenant_id, e.key::uuid,
			CASE WHEN e.value->>'status' = 'failed' THEN 'failed' ELSE 'retrying' END,
			COALESCE((e.value->>'attempts')::int, 0),
			CASE WHEN e.value->>'status' = 'failed' THEN NULL ELSE COALESCE((e.value->>'next_attempt_at')::timestamptz, now()) END,
			COALESCE(e.value->>'last_error', ''), 0, CASE WHEN e.value->>'status' = 'failed' THEN now() END,
			COALESCE((e.value->>'first_seen_at')::timestamptz, now()), now()
		FROM tenant_subscriptions ts
		CROSS JOIN LATERAL jsonb_each(ts.metadata->'credit_purchase_reconcile') e
		WHERE ts.metadata->'credit_purchase_reconcile' IS NOT NULL
		ON CONFLICT (tenant_id, intent_id) DO NOTHING`,
		`UPDATE tenant_subscriptions SET metadata = metadata - 'credit_purchase_reconcile'
		WHERE metadata->'credit_purchase_reconcile' IS NOT NULL`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("purchase retry move: %w", err)
		}
	}
	return tx.Commit()
}

// planAgreementMutable are the only plan_agreements columns that may change after the insert: the
// state of sending the copy, and tenant_id when the tenant syncer moves a tenant to auth's id.
const planAgreementMutable = `ARRAY['tenant_id', 'mail_attempts', 'mail_next_at', 'mailed_at', 'mail_error']`

// KeepPlanAgreements makes the database refuse every change and deletion of an accepted plan
// agreement: the row is the evidence of the contract. The ent schema cannot express a trigger.
// Idempotent. Run it after Schema.Create, under the migration advisory lock.
func KeepPlanAgreements(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("keep plan agreements: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`CREATE OR REPLACE FUNCTION plan_agreements_keep() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF TG_OP = 'DELETE' THEN
				RAISE EXCEPTION 'an accepted plan agreement cannot be deleted';
			END IF;
			IF (to_jsonb(NEW) - ` + planAgreementMutable + `) IS DISTINCT FROM (to_jsonb(OLD) - ` + planAgreementMutable + `) THEN
				RAISE EXCEPTION 'an accepted plan agreement cannot be changed';
			END IF;
			RETURN NEW;
		END $$`,
		`DROP TRIGGER IF EXISTS plan_agreements_keep ON plan_agreements`,
		`CREATE TRIGGER plan_agreements_keep BEFORE UPDATE OR DELETE ON plan_agreements
			FOR EACH ROW EXECUTE FUNCTION plan_agreements_keep()`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("keep plan agreements: %w", err)
		}
	}
	return tx.Commit()
}

// DropLegacyIndexes drops indexes that no longer exist in the ent schema. Run it after
// Schema.Create, on the same connection that holds the migration advisory lock.
func DropLegacyIndexes(ctx context.Context, db *sql.DB) error {
	for _, name := range legacyIndexes {
		if _, err := db.ExecContext(ctx, fmt.Sprintf(`DROP INDEX IF EXISTS %q`, name)); err != nil {
			return fmt.Errorf("drop legacy index %s: %w", name, err)
		}
	}
	return nil
}
