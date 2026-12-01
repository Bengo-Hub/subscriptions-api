package consumers

import (
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/platform/backoff"
)

// Retry policy shared by the auth.* and usage consumers. It matches the payment consumer's: the
// consumer options (MaxDeliver 5, AckWait 30 s, DeliverNew) are unchanged, because nats.go refuses
// to bind to an existing durable whose config differs.
const (
	consumerMaxDeliver = 5
	// consumerHandleTimeout stays under the 30 s AckWait so a slow delivery is cancelled rather
	// than redelivered while it is still running.
	consumerHandleTimeout = 25 * time.Second
	consumerRetryBase     = 5 * time.Second
	consumerRetryCap      = 2 * time.Minute
)

// msgEventID returns the shared-events id of msg, or "" when it carries none.
func msgEventID(msg *nats.Msg) string {
	if id, err := eventslib.EventIDFromMsg(msg); err == nil {
		return id.String()
	}
	return ""
}

// settleMsg acks a handled event, or hands a failed one back to JetStream after an exponentially
// growing, jittered delay keyed on the delivery count, so a short outage never burns every
// delivery within seconds. On the last delivery JetStream will not redeliver it, so the failure is
// logged as an error with the event id for a person to follow up; the message is still nacked,
// which leaves it in the stream rather than marking it handled.
func settleMsg(log *zap.Logger, msg paymentMsg, subject, eventID string, err error) {
	if err == nil {
		if aerr := msg.Ack(); aerr != nil {
			log.Warn("ack failed", zap.String("subject", subject), zap.Error(aerr))
		}
		return
	}
	attempt := 1
	if md, mdErr := msg.Metadata(); mdErr == nil && md.NumDelivered > 0 {
		attempt = int(md.NumDelivered)
	}
	delay := backoff.Delay(attempt, consumerRetryBase, consumerRetryCap)
	fields := []zap.Field{zap.String("subject", subject), zap.String("event_id", eventID),
		zap.Int("attempt", attempt), zap.Int("max_attempts", consumerMaxDeliver), zap.Error(err)}
	if attempt >= consumerMaxDeliver {
		log.Error("event failed on its last attempt; JetStream will not redeliver it, follow it up by hand", fields...)
	} else {
		log.Error("failed to handle event, retrying later", append(fields, zap.Duration("retry_in", delay))...)
	}
	if nerr := msg.NakWithDelay(delay); nerr != nil {
		log.Warn("nak failed", zap.String("subject", subject), zap.Error(nerr))
	}
}
