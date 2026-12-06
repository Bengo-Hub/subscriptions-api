package credits

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent/serviceconfig"
	"github.com/bengobox/subscription-service/internal/platform/backoff"
)

// Purchase reconcile (owner, 2026-12-05 open item). A paid credit purchase is granted by the
// treasury.payment.succeeded consumer, or at once by the confirm route the paying page calls. When
// the consumer's grant fails, JetStream retries it a few times within minutes and then gives up,
// and before this job a person had to grant the purchase by hand. Now every failed grant is queued
// here and retried by one job run per interval under a cross-replica lock, with exponential backoff
// and jitter, a bounded number of attempts and a visible failed state. FulfilIntent is idempotent
// through the grant key intent:<id>, so a retry of a purchase the confirm route or a late
// redelivery already granted changes nothing and simply clears the entry.
//
// The queue lives in the tenant subscription's metadata (key credit_purchase_reconcile, one entry
// per intent), changed only by single-statement jsonb updates, so no table or column was added.

// reconcileMetaKey is the tenant subscription metadata key holding the queue.
const reconcileMetaKey = "credit_purchase_reconcile"

// Purchase issue states.
const (
	PurchaseRetrying = "retrying"
	PurchaseFailed   = "failed"
)

// PurchaseIssue is a paid credit purchase whose grant has not gone through. The billing page shows
// it: retrying (the job is on it) or failed (it gave up; support grants it by hand).
type PurchaseIssue struct {
	IntentID      string     `json:"intent_id"`
	Status        string     `json:"status"`
	Attempts      int        `json:"attempts"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	FirstSeenAt   time.Time  `json:"first_seen_at"`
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

// DefaultReconcileSettings: 8 attempts from 5 minutes doubling to a 6 hour cap is about a day
// and a half of retries before the purchase is marked failed.
var DefaultReconcileSettings = ReconcileSettings{
	MaxAttempts: 8, RetryBase: 5 * time.Minute, RetryCap: 6 * time.Hour, Batch: 50, AttemptTimeout: 30 * time.Second,
}

// Service config keys of the reconcile settings (platform level).
const (
	ReconcileMaxAttemptsKey = "credits.purchase_reconcile.max_attempts"
	ReconcileRetryBaseKey   = "credits.purchase_reconcile.retry_base_minutes"
	ReconcileRetryCapKey    = "credits.purchase_reconcile.retry_cap_minutes"
)

// reconcileStore keeps the queue; sqlReconcileStore is the real one, tests use a map.
type reconcileStore interface {
	// Add queues the intent unless it is queued already (an existing entry keeps its attempts).
	Add(ctx context.Context, tenantID uuid.UUID, issue PurchaseIssue) error
	Put(ctx context.Context, tenantID uuid.UUID, issue PurchaseIssue) error
	Remove(ctx context.Context, tenantID uuid.UUID, intentID string) error
	All(ctx context.Context) (map[uuid.UUID][]PurchaseIssue, error)
	ForTenant(ctx context.Context, tenantID uuid.UUID) ([]PurchaseIssue, error)
}

// QueueFulfilRetry queues a paid purchase whose grant failed, for the reconcile job. The first
// retry waits the base delay, so the consumer's own redeliveries go first.
func (s *Service) QueueFulfilRetry(ctx context.Context, tenantID, intentID uuid.UUID, cause error) error {
	set := s.reconcileSettings(ctx)
	now := time.Now().UTC()
	next := now.Add(backoff.Delay(1, set.RetryBase, set.RetryCap))
	msg := ""
	if cause != nil {
		msg = clipError(cause.Error())
	}
	return s.reconcile().Add(ctx, tenantID, PurchaseIssue{
		IntentID: intentID.String(), Status: PurchaseRetrying, NextAttemptAt: &next, LastError: msg, FirstSeenAt: now,
	})
}

// PurchaseIssues are the tenant's queued purchases, oldest first, for GET /credits. The stored
// error is left out: it can name internal services and is for support only.
func (s *Service) PurchaseIssues(ctx context.Context, tenantID uuid.UUID) ([]PurchaseIssue, error) {
	out, err := s.reconcile().ForTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].LastError = ""
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FirstSeenAt.Before(out[j].FirstSeenAt) })
	return out, nil
}

// ReconcileResult counts one run.
type ReconcileResult struct {
	Tried, Granted, Retrying, Failed int
}

// RunPurchaseReconcile retries the due purchases once each, at most Batch of them. The caller
// holds the cross-replica lock (jobs.StartPurchaseReconcileJob).
func (s *Service) RunPurchaseReconcile(ctx context.Context, now time.Time) (ReconcileResult, error) {
	return runReconcile(ctx, s.log, s.reconcile(), s.reconcileSettings(ctx), now, s.FulfilIntent)
}

type fulfilFunc func(ctx context.Context, tenantID, intentID uuid.UUID) error

func runReconcile(ctx context.Context, log *zap.Logger, store reconcileStore, set ReconcileSettings, now time.Time, fulfil fulfilFunc) (ReconcileResult, error) {
	var res ReconcileResult
	all, err := store.All(ctx)
	if err != nil {
		return res, err
	}
	type due struct {
		tenant uuid.UUID
		issue  PurchaseIssue
	}
	var queue []due
	for tid, issues := range all {
		for _, is := range issues {
			if is.Status == PurchaseRetrying && (is.NextAttemptAt == nil || !is.NextAttemptAt.After(now)) {
				queue = append(queue, due{tid, is})
			}
		}
	}
	// Longest waiting first, then at most Batch.
	sort.Slice(queue, func(i, j int) bool { return queue[i].issue.FirstSeenAt.Before(queue[j].issue.FirstSeenAt) })
	if len(queue) > set.Batch {
		queue = queue[:set.Batch]
	}
	for _, d := range queue {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		intentID, perr := uuid.Parse(d.issue.IntentID)
		if perr != nil {
			_ = store.Remove(ctx, d.tenant, d.issue.IntentID)
			continue
		}
		res.Tried++
		actx, cancel := context.WithTimeout(ctx, set.AttemptTimeout)
		ferr := fulfil(actx, d.tenant, intentID)
		cancel()
		next, granted := nextIssueState(d.issue, ferr, now, set)
		fields := []zap.Field{zap.String("tenant_id", d.tenant.String()), zap.String("intent_id", d.issue.IntentID),
			zap.Int("attempt", next.Attempts), zap.Int("max_attempts", set.MaxAttempts)}
		switch {
		case granted:
			res.Granted++
			log.Info("credit purchase granted by the reconcile job", fields...)
			if err := store.Remove(ctx, d.tenant, d.issue.IntentID); err != nil {
				log.Warn("could not clear a granted purchase from the reconcile queue", append(fields, zap.Error(err))...)
			}
			continue
		case next.Status == PurchaseFailed:
			res.Failed++
			log.Error("credit purchase grant gave up after its last attempt; grant it by hand", append(fields, zap.Error(ferr))...)
		default:
			res.Retrying++
			log.Warn("credit purchase grant failed, retrying later", append(fields, zap.Timep("next_attempt_at", next.NextAttemptAt), zap.Error(ferr))...)
		}
		if err := store.Put(ctx, d.tenant, next); err != nil {
			return res, fmt.Errorf("save reconcile state: %w", err)
		}
	}
	return res, nil
}

// nextIssueState is the entry after one attempt: granted (cleared), retrying after an exponential,
// jittered delay, or failed once MaxAttempts attempts were used.
func nextIssueState(is PurchaseIssue, err error, now time.Time, set ReconcileSettings) (PurchaseIssue, bool) {
	if err == nil {
		return is, true
	}
	is.Attempts++
	is.LastError = clipError(err.Error())
	if is.Attempts >= set.MaxAttempts {
		is.Status, is.NextAttemptAt = PurchaseFailed, nil
		return is, false
	}
	next := now.Add(backoff.Delay(is.Attempts+1, set.RetryBase, set.RetryCap))
	is.Status, is.NextAttemptAt = PurchaseRetrying, &next
	return is, false
}

func clipError(s string) string {
	if len(s) > 300 {
		return s[:300]
	}
	return s
}

func (s *Service) reconcile() reconcileStore {
	if s.reconcileStore != nil {
		return s.reconcileStore
	}
	return sqlReconcileStore{db: s.wallets.DB()}
}

// reconcileSettings reads the platform settings, falling back to the defaults per value.
func (s *Service) reconcileSettings(ctx context.Context) ReconcileSettings {
	set := DefaultReconcileSettings
	if s.orm == nil {
		return set
	}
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

// sqlReconcileStore keeps the queue in tenant_subscriptions.metadata with single jsonb statements,
// so two replicas or the consumer and the job never overwrite each other's entries.
type sqlReconcileStore struct{ db *sql.DB }

var errNoLedgerDB = errors.New("credit ledger database not configured")

func (st sqlReconcileStore) Add(ctx context.Context, tenantID uuid.UUID, is PurchaseIssue) error {
	if st.db == nil {
		return errNoLedgerDB
	}
	b, err := json.Marshal(is)
	if err != nil {
		return err
	}
	_, err = st.db.ExecContext(ctx, `
		UPDATE tenant_subscriptions
		SET metadata = jsonb_set(COALESCE(metadata, '{}'::jsonb), '{`+reconcileMetaKey+`}',
			COALESCE(metadata->'`+reconcileMetaKey+`', '{}'::jsonb)
			|| jsonb_build_object($2::text, COALESCE(metadata->'`+reconcileMetaKey+`'->$2::text, $3::jsonb)), true)
		WHERE tenant_id = $1`, tenantID, is.IntentID, string(b))
	return err
}

func (st sqlReconcileStore) Put(ctx context.Context, tenantID uuid.UUID, is PurchaseIssue) error {
	if st.db == nil {
		return errNoLedgerDB
	}
	b, err := json.Marshal(is)
	if err != nil {
		return err
	}
	_, err = st.db.ExecContext(ctx, `
		UPDATE tenant_subscriptions
		SET metadata = jsonb_set(COALESCE(metadata, '{}'::jsonb), '{`+reconcileMetaKey+`}',
			COALESCE(metadata->'`+reconcileMetaKey+`', '{}'::jsonb) || jsonb_build_object($2::text, $3::jsonb), true)
		WHERE tenant_id = $1`, tenantID, is.IntentID, string(b))
	return err
}

func (st sqlReconcileStore) Remove(ctx context.Context, tenantID uuid.UUID, intentID string) error {
	if st.db == nil {
		return errNoLedgerDB
	}
	_, err := st.db.ExecContext(ctx, `
		UPDATE tenant_subscriptions SET metadata = metadata #- ARRAY['`+reconcileMetaKey+`', $2::text]
		WHERE tenant_id = $1 AND metadata->'`+reconcileMetaKey+`'->$2::text IS NOT NULL`, tenantID, intentID)
	return err
}

func (st sqlReconcileStore) All(ctx context.Context) (map[uuid.UUID][]PurchaseIssue, error) {
	if st.db == nil {
		return nil, errNoLedgerDB
	}
	rows, err := st.db.QueryContext(ctx, `
		SELECT tenant_id, metadata->'`+reconcileMetaKey+`' FROM tenant_subscriptions
		WHERE metadata->'`+reconcileMetaKey+`' IS NOT NULL AND metadata->'`+reconcileMetaKey+`' <> '{}'::jsonb`)
	if err != nil {
		return nil, fmt.Errorf("read reconcile queue: %w", err)
	}
	defer rows.Close()
	out := map[uuid.UUID][]PurchaseIssue{}
	for rows.Next() {
		var tid uuid.UUID
		var raw []byte
		if err := rows.Scan(&tid, &raw); err != nil {
			return nil, err
		}
		out[tid] = decodeIssues(raw)
	}
	return out, rows.Err()
}

func (st sqlReconcileStore) ForTenant(ctx context.Context, tenantID uuid.UUID) ([]PurchaseIssue, error) {
	if st.db == nil {
		return nil, errNoLedgerDB
	}
	var raw []byte
	err := st.db.QueryRowContext(ctx, `SELECT metadata->'`+reconcileMetaKey+`' FROM tenant_subscriptions WHERE tenant_id = $1`, tenantID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read reconcile queue: %w", err)
	}
	return decodeIssues(raw), nil
}

func decodeIssues(raw []byte) []PurchaseIssue {
	var m map[string]PurchaseIssue
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return nil
	}
	out := make([]PurchaseIssue, 0, len(m))
	for id, is := range m {
		is.IntentID = id
		out = append(out, is)
	}
	return out
}
