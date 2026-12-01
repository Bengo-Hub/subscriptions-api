package subscriptions

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent/emaillicense"
)

// Postgres-backed (skipped unless TEST_DATABASE_URL is set). The sending-limits list that
// email-provisioner turns into Stalwart throttle rules.

func TestEmailSendingLimitsListUsesSeatThenPlanFeatures(t *testing.T) {
	f := newEmailFixture(t)
	ctx := context.Background()
	tenant := f.tenant(t, nil)
	expires := time.Now().UTC().AddDate(0, 1, 0)
	suffix := uuid.NewString()[:8]

	seats := f.seats(t, tenant, "EMAIL_LITE", 4, expires)
	own := f.assign(t, seats[0], "own-"+suffix+"@codevertexafrica.com")
	f.client.EmailLicense.UpdateOneID(own.ID).SetFeaturesJSON(map[string]any{
		FeatureMaxPerMinuteSends: float64(5), FeatureMaxHourlySends: float64(30), FeatureMaxDailySends: float64(200),
		FeatureMaxRecipientsPerDay: float64(500),
	}).ExecX(ctx)

	// A seat whose copy has no limit keys falls back to the plan's current features.
	fallback := f.assign(t, seats[1], "plan-"+suffix+"@codevertexafrica.com")
	f.client.EmailLicense.UpdateOneID(fallback.ID).SetFeaturesJSON(map[string]any{"calendar": true}).ExecX(ctx)
	f.client.EmailPlan.UpdateOneID(fallback.EmailPlanID).SetFeaturesJSON(map[string]any{
		FeatureMaxDailySends: float64(250), "max_daily_sends_per_seat": 300,
	}).ExecX(ctx)

	suspended := f.assign(t, seats[2], "susp-"+suffix+"@codevertexafrica.com")
	f.client.EmailLicense.UpdateOneID(suspended.ID).SetStatus(emaillicense.StatusSUSPENDED).ExecX(ctx)
	expired := f.assign(t, seats[3], "gone-"+suffix+"@codevertexafrica.com")
	f.client.EmailLicense.UpdateOneID(expired.ID).SetStatus(emaillicense.StatusEXPIRED).ExecX(ctx)
	f.seats(t, tenant, "EMAIL_LITE", 1, expires) // unassigned: no address, not listed

	list, err := f.svc.EmailSendingLimitsList(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]EmailMailboxSendingLimits{}
	for _, m := range list {
		if strings.Contains(m.Email, suffix) {
			got[m.Email] = m
		}
	}
	if len(got) != 3 {
		t.Fatalf("want own, plan and susp listed, got %+v", got)
	}
	if m := got["own-"+suffix+"@codevertexafrica.com"]; m.PlanCode != "EMAIL_LITE" ||
		m.Limits != (EmailSendingLimits{PerMinute: 5, PerHour: 30, PerDay: 200, RecipientsPerDay: 500}) {
		t.Fatalf("seat's own limits: %+v", m)
	}
	if m := got["plan-"+suffix+"@codevertexafrica.com"]; m.Limits != (EmailSendingLimits{PerDay: 250}) {
		t.Fatalf("plan fallback: %+v", m)
	}
	if m := got["susp-"+suffix+"@codevertexafrica.com"]; m.Status != string(emaillicense.StatusSUSPENDED) {
		t.Fatalf("suspended seat keeps its tier: %+v", m)
	}
}
