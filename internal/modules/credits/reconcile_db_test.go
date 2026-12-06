package credits

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	serviceclient "github.com/Bengo-Hub/shared-service-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	entmigrate "github.com/bengobox/subscription-service/internal/ent/migrate"
	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// withTreasury points the fixture at a Treasury holding a paid 100 SMS purchase for every intent.
// While unpaid is true the intent is not paid, so a grant fails without HTTP retries.
func (f *fixture) withTreasury(t *testing.T) *atomic.Bool {
	t.Helper()
	unpaid := &atomic.Bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/s2s/"+f.tenantID.String()+"/payments/intents/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		status := "succeeded"
		if unpaid.Load() {
			status = "pending"
		}
		_, _ = w.Write([]byte(`{"reference_type":"credit_purchase","status":"` + status + `","amount":"100",
			"metadata":{"credit_service":"sms","purchase_kind":"bundle","purchase_code":"bundle_100"}}`))
	}))
	t.Cleanup(srv.Close)
	log := zap.NewNop()
	client := serviceclient.New(serviceclient.DefaultConfig(srv.URL, "treasury-api", log))
	f.svc = New(log, f.orm, billing.NewTokenWalletService(log, f.orm, f.db), subscriptions.New(f.orm, log, client, "key", uuid.Nil))
	return unpaid
}

func (f *fixture) issues(t *testing.T) []PurchaseIssue {
	t.Helper()
	out, err := f.svc.PurchaseIssues(context.Background(), f.tenantID)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *fixture) queue(t *testing.T, intent uuid.UUID, next time.Time) {
	t.Helper()
	if err := f.svc.reconcile().add(context.Background(), f.tenantID, intent, next, "first"); err != nil {
		t.Fatal(err)
	}
}

// Queueing waits the base delay, and queueing again keeps the first row and its attempts.
func TestQueueKeepsTheFirstRowInPostgres(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx, intent, start := context.Background(), uuid.New(), time.Now().UTC()
	if err := f.svc.QueueFulfilRetry(ctx, f.tenantID, intent, errors.New("first")); err != nil {
		t.Fatal(err)
	}
	later := start.Add(time.Hour)
	if _, ok, err := f.svc.reconcile().claim(ctx, start, later, 8); err != nil || ok {
		t.Fatalf("claimed before it was due: %v %v", ok, err)
	}
	if is, ok, err := f.svc.reconcile().claim(ctx, later, later.Add(time.Hour), 8); err != nil || !ok || is.IntentID != intent || is.Attempts != 1 {
		t.Fatalf("due claim: %+v %v %v", is, ok, err)
	}
	if err := f.svc.QueueFulfilRetry(ctx, f.tenantID, intent, errors.New("second")); err != nil {
		t.Fatal(err)
	}
	if got := f.issues(t); len(got) != 1 || got[0].Attempts != 1 || got[0].LastError != "first" {
		t.Fatalf("re-queue changed the row: %+v", got)
	}
}

// Many claimers at once never take the same purchase, and a held claim is not due until its lease ends.
func TestClaimIsExclusiveInPostgres(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx, now := context.Background(), time.Now().UTC()
	const n = 8
	for i := 0; i < n; i++ {
		f.queue(t, uuid.New(), now.Add(-time.Minute))
	}
	lease := now.Add(10 * time.Minute)
	var mu sync.Mutex
	seen := map[uuid.UUID]int{}
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				is, ok, err := f.svc.reconcile().claim(ctx, now, lease, 8)
				if err != nil {
					t.Errorf("claim: %v", err)
				}
				if err != nil || !ok {
					return
				}
				mu.Lock()
				seen[is.IntentID]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(seen) != n {
		t.Fatalf("claimed %d purchases, want %d", len(seen), n)
	}
	for id, c := range seen {
		if c != 1 {
			t.Fatalf("%s claimed %d times", id, c)
		}
	}
	if is, ok, err := f.svc.reconcile().claim(ctx, lease, lease.Add(time.Minute), 8); err != nil || !ok || is.Attempts != 2 {
		t.Fatalf("a claim whose process died must be taken again: %+v %v %v", is, ok, err)
	}
}

// A grant that keeps failing is tried MaxAttempts times, each later than the last, then stays failed.
func TestReconcileGivesUpInPostgres(t *testing.T) {
	f := newFixture(t, map[string]any{})
	f.withTreasury(t).Store(true)
	ctx, now := context.Background(), time.Now().UTC().Truncate(time.Microsecond)
	set := testReconcileSettings
	f.queue(t, uuid.New(), now)
	for attempt := 1; attempt <= set.MaxAttempts; attempt++ {
		res, err := f.svc.runReconcile(ctx, now, set)
		if err != nil || res.Tried != 1 {
			t.Fatalf("attempt %d: %+v %v", attempt, res, err)
		}
		is := f.issues(t)[0]
		if is.Attempts != attempt {
			t.Fatalf("attempt %d: %+v", attempt, is)
		}
		if attempt == set.MaxAttempts {
			if res.Failed != 1 || is.Status != PurchaseFailed || is.NextAttemptAt != nil || is.LastError == "" {
				t.Fatalf("give up: %+v %+v", res, is)
			}
			break
		}
		if is.Status != PurchaseRetrying || is.NextAttemptAt == nil || !is.NextAttemptAt.After(now) || is.NextAttemptAt.Sub(now) > set.RetryCap {
			t.Fatalf("attempt %d: next %v", attempt, is.NextAttemptAt)
		}
		if early, err := f.svc.runReconcile(ctx, now, set); err != nil || early.Tried != 0 {
			t.Fatalf("attempt %d retried before its delay: %+v %v", attempt, early, err)
		}
		now = is.NextAttemptAt.UTC()
	}
	if res, err := f.svc.runReconcile(ctx, now.Add(48*time.Hour), set); err != nil || res != (ReconcileResult{}) {
		t.Fatalf("a failed purchase was touched again: %+v %v", res, err)
	}
	if got := f.bal(t, "sms"); got != 0 {
		t.Fatalf("an unpaid intent granted %d SMS", got)
	}
}

// A process that dies during the last attempt leaves the purchase failed, not stuck on retrying.
func TestReconcileFailsAnUnfinishedLastAttemptInPostgres(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx, now := context.Background(), time.Now().UTC()
	f.queue(t, uuid.New(), now)
	if _, ok, err := f.svc.reconcile().claim(ctx, now, now.Add(time.Minute), 1); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	set := testReconcileSettings
	set.MaxAttempts = 1
	if res, err := f.svc.runReconcile(ctx, now.Add(2*time.Minute), set); err != nil || res.Failed != 1 || res.Tried != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if is := f.issues(t); is[0].Status != PurchaseFailed {
		t.Fatalf("%+v", is)
	}
}

// One run tries at most Batch purchases.
func TestReconcileRunIsBoundedInPostgres(t *testing.T) {
	f := newFixture(t, map[string]any{})
	f.withTreasury(t).Store(true)
	now := time.Now().UTC()
	for i := 0; i < 5; i++ {
		f.queue(t, uuid.New(), now)
	}
	set := testReconcileSettings
	set.Batch = 3
	if res, err := f.svc.runReconcile(context.Background(), now, set); err != nil || res.Tried != 3 {
		t.Fatalf("%+v %v", res, err)
	}
}

// The payment page's confirm grants a queued purchase (even one that gave up) and clears it. The job
// finds nothing left, a late result cannot bring the row back, and another confirm grants nothing.
func TestConfirmSettlesAQueuedPurchaseInPostgres(t *testing.T) {
	f := newFixture(t, map[string]any{})
	f.withTreasury(t)
	ctx, now := context.Background(), time.Now().UTC()
	store := f.svc.reconcile()
	intent, gaveUp := uuid.New(), uuid.New()
	f.queue(t, gaveUp, now.Add(-time.Minute))
	failed, _, err := store.claim(ctx, now, now, 1)
	if err != nil {
		t.Fatal(err)
	}
	failed.Status, failed.NextAttemptAt = PurchaseFailed, nil
	if err := store.save(ctx, failed, now); err != nil {
		t.Fatal(err)
	}
	f.queue(t, intent, now)
	running, ok, err := store.claim(ctx, now, now.Add(time.Minute), 8)
	if err != nil || !ok || running.IntentID != intent {
		t.Fatalf("claim: %+v %v %v", running, ok, err)
	}
	for _, id := range []uuid.UUID{intent, gaveUp, intent} {
		if err := f.svc.FulfilIntent(ctx, f.tenantID, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.save(ctx, afterFailure(running, errors.New("late"), now, testReconcileSettings), now); err != nil {
		t.Fatal(err)
	}
	if got := f.issues(t); len(got) != 0 {
		t.Fatalf("confirmed purchases still queued: %+v", got)
	}
	if res, err := f.svc.runReconcile(ctx, now.Add(time.Hour), testReconcileSettings); err != nil || res.Tried != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := f.bal(t, "sms"); got != 200 {
		t.Fatalf("two purchases of 100 granted %d SMS", got)
	}
}

// Other code reads a subscription, changes its metadata and saves the whole object. A purchase
// queued in between, and while such saves keep running, survives and is granted once.
func TestQueuedPurchaseSurvivesWholeMetadataSaves(t *testing.T) {
	f := newFixture(t, map[string]any{})
	f.withTreasury(t)
	ctx, now := context.Background(), time.Now().UTC()
	stale, err := f.orm.TenantSubscription.Get(ctx, f.subID)
	if err != nil {
		t.Fatal(err)
	}
	f.queue(t, uuid.New(), now)
	meta := map[string]any{"other_writer": true}
	for k, v := range stale.Metadata {
		meta[k] = v
	}
	if err := f.orm.TenantSubscription.UpdateOneID(f.subID).SetMetadata(meta).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.issues(t); len(got) != 1 {
		t.Fatalf("a stale metadata save dropped the purchase: %+v", got)
	}

	const n = 20
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := f.orm.TenantSubscription.UpdateOneID(f.subID).SetMetadata(map[string]any{"i": i}).Exec(ctx); err != nil {
				t.Errorf("metadata save: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if err := f.svc.reconcile().add(ctx, f.tenantID, uuid.New(), now, "x"); err != nil {
				t.Errorf("queue: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := f.issues(t); len(got) != n+1 {
		t.Fatalf("%d purchases queued, want %d", len(got), n+1)
	}
	set := testReconcileSettings
	set.Batch = 100
	if res, err := f.svc.runReconcile(ctx, now, set); err != nil || res.Granted != n+1 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := f.bal(t, "sms"); got != 100*(n+1) {
		t.Fatalf("balance %d", got)
	}
}

// The migrator moves purchases the first version queued in metadata, keeps their state and the
// other metadata, and running it again changes nothing.
func TestMigratorMovesQueuedPurchasesOutOfMetadata(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	retrying, failed := uuid.New(), uuid.New()
	next := time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
	old := map[string]any{"keep": "me", "credit_purchase_reconcile": map[string]any{
		retrying.String(): map[string]any{"status": "retrying", "attempts": 3, "next_attempt_at": next.Format(time.RFC3339Nano),
			"last_error": "503", "first_seen_at": "2026-12-06T08:00:00Z"},
		failed.String(): map[string]any{"status": "failed", "attempts": 8, "first_seen_at": "2026-12-06T09:00:00Z"},
	}}
	if err := f.orm.TenantSubscription.UpdateOneID(f.subID).SetMetadata(old).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	for run := 1; run <= 2; run++ {
		if err := entmigrate.MovePurchaseRetriesToTable(ctx, f.db); err != nil {
			t.Fatal(err)
		}
		got := f.issues(t)
		if len(got) != 2 || got[0].IntentID != retrying || got[0].Attempts != 3 || got[0].LastError != "503" ||
			got[0].NextAttemptAt == nil || !got[0].NextAttemptAt.Equal(next) ||
			got[1].IntentID != failed || got[1].Status != PurchaseFailed || got[1].Attempts != 8 || got[1].NextAttemptAt != nil {
			t.Fatalf("run %d: %+v", run, got)
		}
		sub, err := f.orm.TenantSubscription.Get(ctx, f.subID)
		if err != nil || len(sub.Metadata) != 1 || sub.Metadata["keep"] != "me" {
			t.Fatalf("run %d: metadata %v %v", run, sub, err)
		}
	}
}
