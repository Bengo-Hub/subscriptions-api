package subscriptions

import "testing"

// Only a status that can still become "succeeded" is worth asking about again.
func TestIntentStillOpen(t *testing.T) {
	for _, s := range []string{"pending", "processing", "requires_action", ""} {
		if !IntentStillOpen(s) {
			t.Errorf("%q should still be open", s)
		}
	}
	for _, s := range []string{"failed", "cancelled", "Canceled", "expired", "refunded", "partially_refunded", "refund_pending"} {
		if IntentStillOpen(s) {
			t.Errorf("%q should be final", s)
		}
	}
}
