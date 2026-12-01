package subscriptions

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/bengobox/subscription-service/internal/ent/emaillicense"
)

// Per-plan outbound sending limits for VexMail. email-provisioner reads this list and turns it into
// Stalwart throttle rules (one rule set per plan tier), so the limits shown on the pricing page are
// the limits the mail server enforces. The numbers come only from features_json; nothing here
// hard-codes a tier.

// Feature keys in EmailPlan.features_json (and the copy on each EmailLicense) that carry limits.
const (
	FeatureMaxPerMinuteSends   = "max_per_minute_sends"
	FeatureMaxHourlySends      = "max_hourly_sends"
	FeatureMaxDailySends       = "max_daily_sends"
	FeatureMaxRecipientsPerDay = "max_recipients_per_day"
)

// EmailSendingLimits is one tier's limits. Zero means the plan sets no limit for that window.
type EmailSendingLimits struct {
	PerMinute        int `json:"max_per_minute_sends"`
	PerHour          int `json:"max_hourly_sends"`
	PerDay           int `json:"max_daily_sends"`
	RecipientsPerDay int `json:"max_recipients_per_day"`
}

// IsZero reports a tier with no limit at all.
func (l EmailSendingLimits) IsZero() bool {
	return l.PerMinute == 0 && l.PerHour == 0 && l.PerDay == 0 && l.RecipientsPerDay == 0
}

// EmailMailboxSendingLimits is one mailbox and the limits of the plan its licence holds.
type EmailMailboxSendingLimits struct {
	Email    string             `json:"email"`
	PlanCode string             `json:"plan_code"`
	Status   string             `json:"status"`
	Limits   EmailSendingLimits `json:"limits"`
}

// sendingLimitHolderStatuses are the licence states whose mailbox keeps its tier. A suspended
// mailbox cannot sign in, but keeping it in its tier means unsuspending never needs a rule change.
var sendingLimitHolderStatuses = []emaillicense.Status{emaillicense.StatusASSIGNED, emaillicense.StatusSUSPENDED}

// SendingLimitsFromFeatures reads the limit keys from a features_json map. JSON numbers arrive as
// float64; ints and numeric strings are accepted too. Negative, fractional or unreadable values
// count as "no limit" for that window rather than failing the whole list.
func SendingLimitsFromFeatures(features map[string]any) EmailSendingLimits {
	return EmailSendingLimits{
		PerMinute:        featureLimit(features, FeatureMaxPerMinuteSends),
		PerHour:          featureLimit(features, FeatureMaxHourlySends),
		PerDay:           featureLimit(features, FeatureMaxDailySends),
		RecipientsPerDay: featureLimit(features, FeatureMaxRecipientsPerDay),
	}
}

func featureLimit(features map[string]any, key string) int {
	v, ok := features[key]
	if !ok || v == nil {
		return 0
	}
	var f float64
	switch n := v.(type) {
	case float64:
		f = n
	case float32:
		f = float64(n)
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case int32:
		f = float64(n)
	case string:
		if _, err := fmt.Sscanf(strings.TrimSpace(n), "%g", &f); err != nil {
			return 0
		}
	default:
		return 0
	}
	if f <= 0 || f != math.Trunc(f) || f > 1_000_000 {
		// Stalwart's rate counter accepts 1 to 1,000,000; anything else is not a usable limit.
		return 0
	}
	return int(f)
}

// EmailSendingLimitsList returns every mailbox whose licence is assigned or suspended, with the
// limits of its plan. The licence's own features_json copy wins (it is what the seat was sold
// with); a licence whose copy carries no limit key falls back to the plan's current features.
// Sorted by email so the result is stable.
func (s *Service) EmailSendingLimitsList(ctx context.Context) ([]EmailMailboxSendingLimits, error) {
	lics, err := s.client.EmailLicense.Query().
		Where(
			emaillicense.AssignedToEmailNotNil(),
			emaillicense.StatusIn(sendingLimitHolderStatuses...),
		).
		WithEmailPlan().
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list email licences for sending limits: %w", err)
	}
	out := make([]EmailMailboxSendingLimits, 0, len(lics))
	for _, l := range lics {
		email := strings.ToLower(strings.TrimSpace(*l.AssignedToEmail))
		if email == "" {
			continue
		}
		limits := SendingLimitsFromFeatures(l.FeaturesJSON)
		code := ""
		if p := l.Edges.EmailPlan; p != nil {
			code = p.Code
			if limits.IsZero() {
				limits = SendingLimitsFromFeatures(p.FeaturesJSON)
			}
		}
		out = append(out, EmailMailboxSendingLimits{Email: email, PlanCode: code, Status: string(l.Status), Limits: limits})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Email < out[j].Email })
	return out, nil
}
