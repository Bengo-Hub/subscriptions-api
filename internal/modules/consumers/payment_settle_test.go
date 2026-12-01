package consumers

import (
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type fakePaymentMsg struct {
	delivered uint64
	acks      int
	naks      []time.Duration
}

func (m *fakePaymentMsg) Ack(...nats.AckOpt) error { m.acks++; return nil }
func (m *fakePaymentMsg) NakWithDelay(d time.Duration, _ ...nats.AckOpt) error {
	m.naks = append(m.naks, d)
	return nil
}
func (m *fakePaymentMsg) Metadata() (*nats.MsgMetadata, error) {
	return &nats.MsgMetadata{NumDelivered: m.delivered}, nil
}

func TestSettleAcksSuccess(t *testing.T) {
	c := &TreasuryPaymentConsumer{log: zap.NewNop()}
	m := &fakePaymentMsg{delivered: 1}
	c.settle(m, "ev-1", nil)
	if m.acks != 1 || len(m.naks) != 0 {
		t.Fatalf("acks %d naks %d", m.acks, len(m.naks))
	}
}

func TestSettleNaksWithGrowingCappedDelay(t *testing.T) {
	c := &TreasuryPaymentConsumer{log: zap.NewNop()}
	var prev time.Duration
	for attempt := uint64(1); attempt <= treasuryPaymentMaxDeliver; attempt++ {
		m := &fakePaymentMsg{delivered: attempt}
		c.settle(m, "ev-1", errors.New("db down"))
		if m.acks != 0 || len(m.naks) != 1 {
			t.Fatalf("attempt %d: acks %d naks %d, want one delayed nak", attempt, m.acks, len(m.naks))
		}
		d := m.naks[0]
		if d <= 0 || d > treasuryPaymentRetryCap {
			t.Fatalf("attempt %d: delay %v outside (0, %v]", attempt, d, treasuryPaymentRetryCap)
		}
		if d < prev/2 {
			t.Fatalf("attempt %d: delay %v shrank from %v", attempt, d, prev)
		}
		prev = d
	}
}

func TestSettleLastAttemptLogsGiveUp(t *testing.T) {
	core, logs := observer.New(zapcore.ErrorLevel)
	c := &TreasuryPaymentConsumer{log: zap.New(core)}
	m := &fakePaymentMsg{delivered: treasuryPaymentMaxDeliver}
	c.settle(m, "ev-42", errors.New("db down"))

	if m.acks != 0 {
		t.Fatal("a failed payment must never be acked as handled")
	}
	entries := logs.FilterMessageSnippet("last attempt").All()
	if len(entries) != 1 {
		t.Fatalf("want one give-up error log, got %d", len(entries))
	}
	if entries[0].ContextMap()["event_id"] != "ev-42" {
		t.Fatalf("give-up log misses the event id: %v", entries[0].ContextMap())
	}
}
