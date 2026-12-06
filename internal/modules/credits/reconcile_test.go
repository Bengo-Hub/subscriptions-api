package credits

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

type memReconcileStore struct {
	mu sync.Mutex
	m  map[uuid.UUID]map[string]PurchaseIssue
}

func newMemStore() *memReconcileStore {
	return &memReconcileStore{m: map[uuid.UUID]map[string]PurchaseIssue{}}
}

func (s *memReconcileStore) Add(_ context.Context, tid uuid.UUID, is PurchaseIssue) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m[tid] == nil {
		s.m[tid] = map[string]PurchaseIssue{}
	}
	if _, ok := s.m[tid][is.IntentID]; !ok {
		s.m[tid][is.IntentID] = is
	}
	return nil
}

func (s *memReconcileStore) Put(_ context.Context, tid uuid.UUID, is PurchaseIssue) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m[tid] == nil {
		s.m[tid] = map[string]PurchaseIssue{}
	}
	s.m[tid][is.IntentID] = is
	return nil
}

func (s *memReconcileStore) Remove(_ context.Context, tid uuid.UUID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m[tid], id)
	return nil
}

func (s *memReconcileStore) All(context.Context) (map[uuid.UUID][]PurchaseIssue, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[uuid.UUID][]PurchaseIssue{}
	for tid, m := range s.m {
		for _, is := range m {
			out[tid] = append(out[tid], is)
		}
	}
	return out, nil
}

func (s *memReconcileStore) ForTenant(_ context.Context, tid uuid.UUID) ([]PurchaseIssue, error) {
	all, _ := s.All(context.Background())
	return all[tid], nil
}

var testReconcileSettings = ReconcileSettings{MaxAttempts: 4, RetryBase: time.Minute, RetryCap: 10 * time.Minute, Batch: 10, AttemptTimeout: time.Second}

// A purchase whose grant keeps failing is retried with a growing, jittered and capped delay, is
// marked failed after MaxAttempts attempts with the last reason kept, and is never tried again.
func TestReconcileGivesUpAfterMaxAttempts(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	tid, intent := uuid.New(), uuid.New()
	now := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	if err := store.Add(ctx, tid, PurchaseIssue{IntentID: intent.String(), Status: PurchaseRetrying, NextAttemptAt: &now, FirstSeenAt: now}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	fail := func(context.Context, uuid.UUID, uuid.UUID) error { calls++; return errors.New("treasury: status 503") }

	var lastDelay time.Duration
	for run := 1; run <= 10; run++ {
		res, err := runReconcile(ctx, zap.NewNop(), store, testReconcileSettings, now, fail)
		if err != nil {
			t.Fatal(err)
		}
		is := store.m[tid][intent.String()]
		if run <= testReconcileSettings.MaxAttempts {
			if res.Tried != 1 || is.Attempts != run {
				t.Fatalf("run %d: tried %d attempts %d", run, res.Tried, is.Attempts)
			}
		} else if res.Tried != 0 {
			t.Fatalf("run %d: a failed purchase was tried again", run)
		}
		if is.Attempts < testReconcileSettings.MaxAttempts {
			if is.Status != PurchaseRetrying || is.NextAttemptAt == nil {
				t.Fatalf("run %d: %+v should be retrying with a next attempt", run, is)
			}
			d := is.NextAttemptAt.Sub(now)
			if d <= 0 || d > testReconcileSettings.RetryCap {
				t.Fatalf("run %d: delay %v outside (0, cap]", run, d)
			}
			// Equal jitter: each step's floor is the previous step, so the delay never shrinks below half of it.
			if d < lastDelay/2 {
				t.Fatalf("run %d: delay %v shrank from %v", run, d, lastDelay)
			}
			lastDelay = d
			now = *is.NextAttemptAt
		} else if is.Status != PurchaseFailed || is.NextAttemptAt != nil || is.LastError == "" {
			t.Fatalf("after the last attempt: %+v, want failed with the reason", is)
		}
	}
	if calls != testReconcileSettings.MaxAttempts {
		t.Fatalf("grant tried %d times, want %d", calls, testReconcileSettings.MaxAttempts)
	}
	// The failed state stays visible on the tenant's credits page.
	issues, _ := store.ForTenant(ctx, tid)
	if len(issues) != 1 || issues[0].Status != PurchaseFailed {
		t.Fatalf("issues = %+v", issues)
	}
}

// A grant that goes through (or was already made: FulfilIntent is keyed by intent) clears the entry,
// and an entry not yet due is left alone.
func TestReconcileGrantsDueAndSkipsLater(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	tid := uuid.New()
	now := time.Now().UTC()
	later := now.Add(time.Hour)
	due, notDue := uuid.New(), uuid.New()
	_ = store.Add(ctx, tid, PurchaseIssue{IntentID: due.String(), Status: PurchaseRetrying, NextAttemptAt: &now, FirstSeenAt: now})
	_ = store.Add(ctx, tid, PurchaseIssue{IntentID: notDue.String(), Status: PurchaseRetrying, NextAttemptAt: &later, FirstSeenAt: now})
	var granted []uuid.UUID
	ok := func(_ context.Context, _ uuid.UUID, id uuid.UUID) error { granted = append(granted, id); return nil }
	res, err := runReconcile(ctx, zap.NewNop(), store, testReconcileSettings, now, ok)
	if err != nil || res.Granted != 1 || len(granted) != 1 || granted[0] != due {
		t.Fatalf("res %+v granted %v err %v", res, granted, err)
	}
	if _, left := store.m[tid][due.String()]; left {
		t.Fatal("a granted purchase stayed queued")
	}
	if _, left := store.m[tid][notDue.String()]; !left {
		t.Fatal("a purchase not yet due was dropped")
	}
}

// One run never retries more than Batch purchases, so a Treasury outage is never a flood.
func TestReconcileRunIsBounded(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	now := time.Now().UTC()
	for i := 0; i < 25; i++ {
		_ = store.Add(ctx, uuid.New(), PurchaseIssue{IntentID: uuid.NewString(), Status: PurchaseRetrying, NextAttemptAt: &now, FirstSeenAt: now})
	}
	n := 0
	fail := func(context.Context, uuid.UUID, uuid.UUID) error { n++; return errors.New("down") }
	if _, err := runReconcile(ctx, zap.NewNop(), store, testReconcileSettings, now, fail); err != nil {
		t.Fatal(err)
	}
	if n != testReconcileSettings.Batch {
		t.Fatalf("tried %d, want the batch of %d", n, testReconcileSettings.Batch)
	}
}

// Queueing the same intent twice keeps the first entry and its attempts.
func TestQueueFulfilRetryKeepsExistingEntry(t *testing.T) {
	store := newMemStore()
	svc := &Service{reconcileStore: store}
	tid, intent := uuid.New(), uuid.New()
	ctx := context.Background()
	if err := svc.QueueFulfilRetry(ctx, tid, intent, errors.New("first")); err != nil {
		t.Fatal(err)
	}
	is := store.m[tid][intent.String()]
	is.Attempts = 3
	_ = store.Put(ctx, tid, is)
	_ = svc.QueueFulfilRetry(ctx, tid, intent, errors.New("second"))
	if got := store.m[tid][intent.String()]; got.Attempts != 3 || got.LastError != "first" {
		t.Fatalf("re-queue reset the entry: %+v", got)
	}
}
