package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// fakeSleeper records every wait and ends the loop after a fixed number of them.
type fakeSleeper struct {
	waits []time.Duration
	limit int
}

func (s *fakeSleeper) sleep(_ context.Context, d time.Duration) bool {
	s.waits = append(s.waits, d)
	return len(s.waits) <= s.limit
}

var testSchedule = expirySchedule{
	period:       24 * time.Hour,
	startupDelay: time.Minute,
	retryBase:    15 * time.Minute,
	retryCap:     2 * time.Hour,
	maxRetries:   3,
}

func TestExpiryLoopGivesUpAfterBoundedRetriesAndWaitsForNextDay(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	calls := 0
	attempt := func(context.Context) error { calls++; return errors.New("db unavailable") }
	// startup wait + 3 retry waits + the wait for the next day, then stop.
	s := &fakeSleeper{limit: 1 + testSchedule.maxRetries}
	runExpiryLoop(context.Background(), zap.New(core), testSchedule, attempt, s.sleep)

	if calls != 1+testSchedule.maxRetries {
		t.Fatalf("attempts %d, want %d (first run plus bounded retries)", calls, 1+testSchedule.maxRetries)
	}
	retries := s.waits[1 : 1+testSchedule.maxRetries]
	for i, d := range retries {
		if d <= 0 || d > testSchedule.retryCap {
			t.Fatalf("retry %d wait %v outside (0, %v]", i+1, d, testSchedule.retryCap)
		}
	}
	var total time.Duration
	for _, d := range retries {
		total += d
	}
	if total >= 12*time.Hour {
		t.Fatalf("retries span %v, they should finish the same day", total)
	}
	next := s.waits[len(s.waits)-1]
	if next < testSchedule.period || next > testSchedule.period+testSchedule.period/10 {
		t.Fatalf("next run in %v, want one period plus at most 10%% jitter", next)
	}
	if n := len(logs.FilterLevelExact(zapcore.ErrorLevel).FilterMessageSnippet("after all retries").All()); n != 1 {
		t.Fatalf("want one give-up error log, got %d", n)
	}
}

func TestExpiryLoopRecoversWithinTheDay(t *testing.T) {
	calls := 0
	attempt := func(context.Context) error {
		calls++
		if calls < 3 {
			return errors.New("redis unavailable")
		}
		return nil
	}
	s := &fakeSleeper{limit: 3} // startup, two retries, then the next-day wait stops it
	runExpiryLoop(context.Background(), zap.NewNop(), testSchedule, attempt, s.sleep)

	if calls != 3 {
		t.Fatalf("attempts %d, want 3", calls)
	}
	if next := s.waits[3]; next < testSchedule.period {
		t.Fatalf("after a success the next run should be a period away, got %v", next)
	}
}

func TestExpiryLoopStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	runExpiryLoop(ctx, zap.NewNop(), testSchedule, func(context.Context) error { calls++; return nil }, sleepCtx)
	if calls != 0 {
		t.Fatalf("a cancelled loop must not run, ran %d times", calls)
	}
}
