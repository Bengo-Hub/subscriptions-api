package credits

import (
	"testing"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

func TestTrialGetsOnlyTheStarterAICredits(t *testing.T) {
	old := TrialStarterCredits
	t.Cleanup(func() { TrialStarterCredits = old })
	TrialStarterCredits = 20
	trial := &ent.TenantSubscription{Status: tenantsubscription.StatusTRIAL}
	if got := allowanceLimit(trial, "ai_credits_monthly"); got != 20 {
		t.Fatalf("a trial gets the starter AI credits, got %d", got)
	}
	if got := allowanceLimit(trial, "sms_credits_monthly"); got != 0 {
		t.Fatalf("a trial gets no other included allowance, got %d", got)
	}
	TrialStarterCredits = 0
	if got := allowanceLimit(trial, "ai_credits_monthly"); got != 0 {
		t.Fatalf("0 turns the starter grant off, got %d", got)
	}
}
