package consumers

import (
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestSettleMsgAcksSuccess(t *testing.T) {
	m := &fakePaymentMsg{delivered: 1}
	settleMsg(zap.NewNop(), m, AuthTenantCreatedSubject, "ev-1", nil)
	if m.acks != 1 || len(m.naks) != 0 {
		t.Fatalf("acks %d naks %d", m.acks, len(m.naks))
	}
}

func TestSettleMsgNaksWithGrowingCappedDelay(t *testing.T) {
	for _, subject := range []string{AuthAppPromotedSubject, AuthOutletCreatedSubject, AuthTenantCreatedSubject, "pos.sale.finalized"} {
		var prev time.Duration
		for attempt := uint64(1); attempt <= consumerMaxDeliver; attempt++ {
			m := &fakePaymentMsg{delivered: attempt}
			settleMsg(zap.NewNop(), m, subject, "ev-1", errors.New("db down"))
			if m.acks != 0 || len(m.naks) != 1 {
				t.Fatalf("%s attempt %d: acks %d naks %d, want one delayed nak", subject, attempt, m.acks, len(m.naks))
			}
			d := m.naks[0]
			if d <= 0 || d > consumerRetryCap {
				t.Fatalf("%s attempt %d: delay %v outside (0, %v]", subject, attempt, d, consumerRetryCap)
			}
			if d < prev/2 {
				t.Fatalf("%s attempt %d: delay %v shrank from %v", subject, attempt, d, prev)
			}
			prev = d
		}
	}
}

func TestSettleMsgLastAttemptLogsGiveUp(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	m := &fakePaymentMsg{delivered: consumerMaxDeliver}
	settleMsg(zap.New(core), m, AuthOutletCreatedSubject, "ev-42", errors.New("db down"))

	if m.acks != 0 || len(m.naks) != 1 {
		t.Fatalf("a failed event must be nacked, never acked: acks %d naks %d", m.acks, len(m.naks))
	}
	entries := logs.FilterMessageSnippet("last attempt").All()
	if len(entries) != 1 {
		t.Fatalf("want one give-up error log, got %d", len(entries))
	}
	ctx := entries[0].ContextMap()
	if ctx["event_id"] != "ev-42" || ctx["subject"] != AuthOutletCreatedSubject {
		t.Fatalf("give-up log misses the event id or subject: %v", ctx)
	}
}

func TestSettleMsgEarlierAttemptIsNotGiveUp(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	m := &fakePaymentMsg{delivered: consumerMaxDeliver - 1}
	settleMsg(zap.New(core), m, AuthTenantCreatedSubject, "ev-7", errors.New("db down"))
	if n := len(logs.FilterMessageSnippet("last attempt").All()); n != 0 {
		t.Fatalf("attempt %d logged a give-up", consumerMaxDeliver-1)
	}
	if n := len(logs.FilterMessageSnippet("retrying later").All()); n != 1 {
		t.Fatalf("want one retry log, got %d", n)
	}
}
