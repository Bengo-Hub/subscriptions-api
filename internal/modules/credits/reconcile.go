package credits

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	entmigrate "github.com/bengobox/subscription-service/internal/ent/migrate"
	"github.com/bengobox/subscription-service/internal/ent/serviceconfig"
	"github.com/bengobox/subscription-service/internal/platform/backoff"
)

// Purchase reconcile (owner, 2026-12-05 open item). A paid credit purchase is granted by the
// treasury.payment.succeeded consumer, or at once by the confirm route the paying page calls. A
// grant that fails in the consumer is queued in credit_purchase_retries and retried by one job run
// per interval, with exponential backoff and jitter, a bounded number of attempts and a visible
// failed state. The grant is keyed intent:<id>, so a retry never grants twice, and any grant that
// succeeds (the job, the confirm route or a redelivery) clears the row.

// Purchase issue states.
const (
	PurchaseRetrying = "retrying"
	PurchaseFailed   = "failed"
)

// reconcileLease holds a claimed purchase while its attempt runs. It is longer than a whole job run
// (jobs.purchaseReconcileTimeout), so only a purchase whose process died is claimed again.
const reconcileLease = 10 * time.Minute

// PurchaseIssue is a paid credit purchase whose grant has not gone through. The billing page shows
// it: retrying (the job is on it) or failed (it gave up; support grants it by hand).
type PurchaseIssue struct {
	TenantID      uuid.UUID  `json:"-"`
	IntentID      uuid.UUID  `json:"intent_id"`
	Status        string     `json:"status"`
	Attempts      int        `json:"attempts"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	// LastError is for support only: it can name internal services.
	LastError   string    `json:"-"`
	FirstSeenAt time.Time `json:"first_seen_at"`
	// SupportAlerted is true only once the alert to the platform admins was recorded as sent, so
	// the billing page never claims support knows when no alert went out.
	SupportAlerted bool `json:"support_alerted"`
}

// ReconcileSettings pace the job. They come from platform service_configs rows
// (credits.purchase_reconcile.*), with the defaults below when a row is missing or invalid.
type ReconcileSettings struct {
	MaxAttempts int
	RetryBase   time.Duration
	RetryCap    time.Duration
	// Batch bounds how many purchases one run retries, so a broken Treasury never means a flood.
	Batch int
	// AttemptTimeout bounds one grant (a Treasury read and a ledger write).
	AttemptTimeout time.Duration
}

// DefaultReconcileSettings: 8 attempts, from 5 minutes doubling to a 6 hour cap.
var DefaultReconcileSettings = ReconcileSettings{
	MaxAttempts: 8, RetryBase: 5 * time.Minute, RetryCap: 6 * time.Hour, Batch: 50, AttemptTimeout: 30 * time.Second,
}

// Service config keys of the reconcile settings (platform level).
const (
	ReconcileMaxAttemptsKey = "credits.purchase_reconcile.max_attempts"
	ReconcileRetryBaseKey   = "credits.purchase_reconcile.retry_base_minutes"
	ReconcileRetryCapKey    = "credits.purchase_reconcile.retry_cap_minutes"
)

// FulfilIntent grants what a settled intent bought and clears it from the reconcile queue. Safe to
// call twice for the same intent. Only a paid credit_purchase intent for at least the offer's price
// grants anything.
func (s *Service) FulfilIntent(ctx context.Context, tenantID, intentID uuid.UUID) error {
	if err := s.grantSettledIntent(ctx, tenantID, intentID); err != nil {
		return err
	}
	// The credits are in, so nothing below fails the purchase. The invite reward goes before the
	// clearing: a process that dies in between leaves the row, and the next run pays it.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	s.RewardReferral(cctx, tenantID)
	// A row that could not be cleared is cleared by the next reconcile run.
	if err := s.reconcile().remove(cctx, tenantID, intentID); err != nil {
		s.log.Warn("granted credit purchase not cleared from the reconcile queue",
			zap.String("tenant_id", tenantID.String()), zap.String("intent_id", intentID.String()), zap.Error(err))
	}
	return nil
}

// QueueFulfilRetry queues a paid purchase whose grant failed, for the reconcile job. The first
// retry waits the base delay, so the consumer's own redeliveries go first. Queueing it again keeps
// the first row and its attempts.
func (s *Service) QueueFulfilRetry(ctx context.Context, tenantID, intentID uuid.UUID, cause error) error {
	set := s.reconcileSettings(ctx)
	return s.reconcile().add(ctx, tenantID, intentID, time.Now().UTC().Add(backoff.Delay(1, set.RetryBase, set.RetryCap)), errText(cause))
}

// PurchaseIssues are the tenant's queued purchases, oldest first, for GET /credits.
func (s *Service) PurchaseIssues(ctx context.Context, tenantID uuid.UUID) ([]PurchaseIssue, error) {
	return s.reconcile().forTenant(ctx, tenantID)
}

// ReconcileResult counts one run.
type ReconcileResult struct {
	Tried, Granted, Retrying, Failed int
}

// RunPurchaseReconcile retries the due purchases, at most Batch of them, each claimed on its own,
// then tells the platform admins about the ones that gave up.
func (s *Service) RunPurchaseReconcile(ctx context.Context, now time.Time) (ReconcileResult, error) {
	// A pod of the version that queued in metadata can still do so during a rolling deploy, after
	// the migrator's move, so each run moves what it finds. A failure never holds back the queue.
	if err := entmigrate.MovePurchaseRetriesToTable(ctx, s.wallets.DB()); err != nil {
		s.log.Error("purchases queued in subscription metadata not moved", zap.Error(err))
	}
	set := s.reconcileSettings(ctx)
	res, err := s.runReconcile(ctx, now, set)
	return res, errors.Join(err, s.sendPurchaseAlerts(ctx, now, set))
}

func (s *Service) runReconcile(ctx context.Context, now time.Time, set ReconcileSettings) (ReconcileResult, error) {
	var res ReconcileResult
	store := s.reconcile()
	// A purchase whose process died during its last attempt has no attempts left and no result.
	dead, err := store.failExhausted(ctx, now, set.MaxAttempts)
	if err != nil {
		return res, err
	}
	for _, is := range dead {
		res.Failed++
		s.logGaveUp(is, set, errors.New("the last attempt did not finish"))
	}
	for res.Tried < set.Batch {
		is, ok, err := store.claim(ctx, now, now.Add(reconcileLease), set.MaxAttempts)
		if err != nil || !ok {
			return res, err
		}
		res.Tried++
		actx, cancel := context.WithTimeout(ctx, set.AttemptTimeout)
		ferr := s.FulfilIntent(actx, is.TenantID, is.IntentID)
		cancel()
		if ferr == nil {
			res.Granted++
			s.log.Info("credit purchase granted by the reconcile job", issueFields(is, set)...)
			continue
		}
		is = afterFailure(is, ferr, now, set)
		if is.Status == PurchaseFailed {
			res.Failed++
			s.logGaveUp(is, set, ferr)
		} else {
			res.Retrying++
			s.log.Warn("credit purchase grant failed, retrying later",
				append(issueFields(is, set), zap.Timep("next_attempt_at", is.NextAttemptAt), zap.Error(ferr))...)
		}
		// Saved even when the run was cancelled during the attempt.
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = store.save(sctx, is, now)
		cancel()
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

func issueFields(is PurchaseIssue, set ReconcileSettings) []zap.Field {
	return []zap.Field{zap.String("tenant_id", is.TenantID.String()), zap.String("intent_id", is.IntentID.String()),
		zap.Int("attempt", is.Attempts), zap.Int("max_attempts", set.MaxAttempts)}
}

func (s *Service) logGaveUp(is PurchaseIssue, set ReconcileSettings, err error) {
	s.log.Error("credit purchase grant gave up after its last attempt; a platform admin must grant it", append(issueFields(is, set), zap.Error(err))...)
}

// afterFailure is a claimed purchase after its attempt failed: retrying after an exponential,
// jittered delay, or failed once every attempt is used. The claim already counted the attempt.
func afterFailure(is PurchaseIssue, err error, now time.Time, set ReconcileSettings) PurchaseIssue {
	is.LastError = errText(err)
	if is.Attempts >= set.MaxAttempts {
		is.Status, is.NextAttemptAt = PurchaseFailed, nil
		return is
	}
	next := now.Add(backoff.Delay(is.Attempts+1, set.RetryBase, set.RetryCap))
	is.Status, is.NextAttemptAt = PurchaseRetrying, &next
	return is
}

// errText is err as Postgres text: at most 300 bytes, valid UTF-8 and no NUL.
func errText(err error) string {
	if err == nil {
		return ""
	}
	t := err.Error()
	if len(t) > 300 {
		t = t[:300]
	}
	return strings.ReplaceAll(strings.ToValidUTF8(t, ""), "\x00", "")
}

// reconcileSettings reads the platform settings, falling back to the defaults per value.
func (s *Service) reconcileSettings(ctx context.Context) ReconcileSettings {
	set := DefaultReconcileSettings
	read := func(key string) (int, bool) {
		cfg, err := s.orm.ServiceConfig.Query().
			Where(serviceconfig.ConfigKeyEQ(key), serviceconfig.TenantIDIsNil()).Only(ctx)
		if err != nil {
			return 0, false
		}
		n, err := strconv.Atoi(cfg.ConfigValue)
		return n, err == nil && n > 0
	}
	if n, ok := read(ReconcileMaxAttemptsKey); ok && n <= 50 {
		set.MaxAttempts = n
	}
	if n, ok := read(ReconcileRetryBaseKey); ok {
		set.RetryBase = time.Duration(n) * time.Minute
	}
	if n, ok := read(ReconcileRetryCapKey); ok {
		set.RetryCap = time.Duration(n) * time.Minute
	}
	if set.RetryCap < set.RetryBase {
		set.RetryCap = set.RetryBase
	}
	return set
}

func (s *Service) reconcile() reconcileStore { return reconcileStore{db: s.wallets.DB()} }

// reconcileStore is the queue in credit_purchase_retries. Each change is one statement.
type reconcileStore struct{ db *sql.DB }

var errNoLedgerDB = errors.New("credit ledger database not configured")

const issueColumns = `r.tenant_id, r.intent_id, r.status, r.attempts, r.next_attempt_at, r.last_error, r.created_at, r.alerted_at IS NOT NULL`

func (st reconcileStore) add(ctx context.Context, tenantID, intentID uuid.UUID, next time.Time, lastError string) error {
	if st.db == nil {
		return errNoLedgerDB
	}
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO credit_purchase_retries
			(id, tenant_id, intent_id, status, attempts, next_attempt_at, last_error, alert_attempts, created_at, updated_at)
		VALUES ($1, $2, $3, 'retrying', 0, $4, $5, 0, now(), now())
		ON CONFLICT (tenant_id, intent_id) DO NOTHING`, uuid.New(), tenantID, intentID, next, lastError); err != nil {
		return fmt.Errorf("queue credit purchase retry: %w", err)
	}
	return nil
}

// claim takes the longest waiting due purchase, counts the attempt and holds it until lease. A row
// another replica is claiming is skipped, so no purchase is tried by two at once.
func (st reconcileStore) claim(ctx context.Context, now, lease time.Time, maxAttempts int) (PurchaseIssue, bool, error) {
	out, err := st.query(ctx, `
		WITH due AS (
			SELECT id FROM credit_purchase_retries
			WHERE status = 'retrying' AND attempts < $3 AND next_attempt_at <= $1
			ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED
		)
		UPDATE credit_purchase_retries r SET attempts = r.attempts + 1, next_attempt_at = $2, updated_at = now()
		FROM due WHERE r.id = due.id
		RETURNING `+issueColumns, now, lease, maxAttempts)
	if err != nil || len(out) == 0 {
		return PurchaseIssue{}, false, err
	}
	return out[0], true, nil
}

// failExhausted marks failed the purchases with no attempts left whose last claim ran out.
func (st reconcileStore) failExhausted(ctx context.Context, now time.Time, maxAttempts int) ([]PurchaseIssue, error) {
	return st.query(ctx, `
		UPDATE credit_purchase_retries r SET status = 'failed', next_attempt_at = NULL, next_alert_at = $1, updated_at = now()
		WHERE r.status = 'retrying' AND r.attempts >= $2 AND r.next_attempt_at <= $1
		RETURNING `+issueColumns, now, maxAttempts)
}

// save writes a claimed purchase's result. It never brings back a row a grant cleared meanwhile,
// and the attempt number keeps a late result from overwriting a newer claim. A failed purchase's
// alert is due at once (now).
func (st reconcileStore) save(ctx context.Context, is PurchaseIssue, now time.Time) error {
	if st.db == nil {
		return errNoLedgerDB
	}
	var alertAt *time.Time
	if is.Status == PurchaseFailed {
		alertAt = &now
	}
	if _, err := st.db.ExecContext(ctx, `
		UPDATE credit_purchase_retries
		SET status = $4, next_attempt_at = $5, last_error = $6, next_alert_at = $7, updated_at = now()
		WHERE tenant_id = $1 AND intent_id = $2 AND attempts = $3 AND status = 'retrying'`,
		is.TenantID, is.IntentID, is.Attempts, is.Status, is.NextAttemptAt, is.LastError, alertAt); err != nil {
		return fmt.Errorf("save credit purchase retry: %w", err)
	}
	return nil
}

func (st reconcileStore) remove(ctx context.Context, tenantID, intentID uuid.UUID) error {
	if st.db == nil {
		return errNoLedgerDB
	}
	_, err := st.db.ExecContext(ctx, `DELETE FROM credit_purchase_retries WHERE tenant_id = $1 AND intent_id = $2`, tenantID, intentID)
	return err
}

func (st reconcileStore) forTenant(ctx context.Context, tenantID uuid.UUID) ([]PurchaseIssue, error) {
	return st.query(ctx, `SELECT `+issueColumns+` FROM credit_purchase_retries r WHERE r.tenant_id = $1 ORDER BY r.created_at`, tenantID)
}

func (st reconcileStore) query(ctx context.Context, q string, args ...any) ([]PurchaseIssue, error) {
	if st.db == nil {
		return nil, errNoLedgerDB
	}
	rows, err := st.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("credit purchase retries: %w", err)
	}
	defer rows.Close()
	var out []PurchaseIssue
	for rows.Next() {
		var is PurchaseIssue
		if err := rows.Scan(&is.TenantID, &is.IntentID, &is.Status, &is.Attempts, &is.NextAttemptAt, &is.LastError, &is.FirstSeenAt, &is.SupportAlerted); err != nil {
			return nil, fmt.Errorf("credit purchase retries: %w", err)
		}
		out = append(out, is)
	}
	return out, rows.Err()
}
