package credits

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

var testReconcileSettings = ReconcileSettings{MaxAttempts: 4, RetryBase: time.Minute, RetryCap: 3 * time.Minute, Batch: 10, AttemptTimeout: 2 * time.Second}

// Each failure waits longer, within jitter and the cap, and the last attempt gives up. The Postgres
// run of the same path is TestReconcileGivesUpInPostgres.
func TestAfterFailureBacksOffThenGivesUp(t *testing.T) {
	now := time.Now().UTC()
	steps := map[int]time.Duration{1: 2 * time.Minute, 2: 3 * time.Minute, 3: 3 * time.Minute}
	for attempt := 1; attempt < testReconcileSettings.MaxAttempts; attempt++ {
		is := afterFailure(PurchaseIssue{Attempts: attempt}, errors.New("treasury 503"), now, testReconcileSettings)
		if is.Status != PurchaseRetrying || is.NextAttemptAt == nil {
			t.Fatalf("attempt %d: %+v", attempt, is)
		}
		if d, step := is.NextAttemptAt.Sub(now), steps[attempt]; d < step/2 || d > step {
			t.Fatalf("attempt %d: delay %v outside [%v, %v]", attempt, d, step/2, step)
		}
	}
	is := afterFailure(PurchaseIssue{Attempts: testReconcileSettings.MaxAttempts}, errors.New("treasury 503"), now, testReconcileSettings)
	if is.Status != PurchaseFailed || is.NextAttemptAt != nil || is.LastError != "treasury 503" {
		t.Fatalf("last attempt: %+v", is)
	}
}

func TestErrTextIsSafeForPostgres(t *testing.T) {
	got := errText(errors.New(strings.Repeat("a", 299) + "é\x00"))
	if !utf8.ValidString(got) || len(got) != 299 || strings.Contains(errText(errors.New("a\x00b")), "\x00") {
		t.Fatalf("unsafe text %q", got)
	}
}

// A tenant sees that a purchase is stuck, never the internal error.
func TestPurchaseIssueHidesTheInternalError(t *testing.T) {
	b, _ := json.Marshal(PurchaseIssue{TenantID: uuid.New(), IntentID: uuid.New(), Status: PurchaseFailed, LastError: "http://treasury-api"})
	if strings.Contains(string(b), "treasury-api") || !strings.Contains(string(b), `"status":"failed"`) {
		t.Fatalf("body %s", b)
	}
}
