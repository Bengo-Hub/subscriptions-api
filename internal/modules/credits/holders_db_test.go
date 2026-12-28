package credits

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/modules/billing"
)

// Credits of any WhatsApp category count for each of them, and a tenant is listed once.
func TestHoldersListsTenantsWithCreditsLeft(t *testing.T) {
	f := newFixture(t, map[string]any{})
	ctx := context.Background()
	holders := func(service string) []uuid.UUID {
		t.Helper()
		ids, err := f.svc.Holders(ctx, service)
		if err != nil || ids == nil {
			t.Fatalf("%s: %v %v", service, ids, err)
		}
		return ids
	}
	if got := holders(billing.ServiceWhatsAppService); len(got) != 0 {
		t.Fatalf("nothing bought yet: %v", got)
	}
	f.grant(t, billing.ServiceWhatsAppUtility, KindBundle, "bundle_100", "u1", 1)
	f.grant(t, billing.ServiceWhatsAppMarketing, KindBundle, "bundle_100", "m1", 1)
	if got := holders(billing.ServiceWhatsAppService); len(got) != 1 || got[0] != f.tenantID {
		t.Fatalf("holders = %v, want %v once", got, f.tenantID)
	}
	if got := holders(billing.ServiceSMS); len(got) != 0 {
		t.Fatalf("WhatsApp credits are not SMS credits: %v", got)
	}
	if _, err := f.svc.Holders(ctx, "carrier_pigeon"); !errors.Is(err, ErrUnknownService) {
		t.Fatalf("unknown service: %v", err)
	}
}
