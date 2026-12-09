package subscriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/serviceconfig"
)

// Onboarding extras (owner, 9 December 2026; backlog C23 and C31). The plan's setup fee covers
// HQ setup, data import and the first site. A tenant with more sites, or with first training on
// site, also pays for each further site and for training (in person per town plus travel, or
// online per session). The extras are billed once, as their own invoice line, on the next
// invoice after the platform records the tenant's onboarding profile. The setup fee waiver for
// long billing periods waives the base fee only, never the extras.
const (
	// OnboardingProfileConfigKey holds a tenant's profile (tenant row only) as JSON.
	OnboardingProfileConfigKey = "subscriptions.onboarding_profile"
	// OnboardingRatesConfigKey holds the platform rates as JSON; missing fields use the defaults.
	OnboardingRatesConfigKey = "subscriptions.onboarding_rates"
	// MetaOnboardingExtrasChargedAt marks the subscription once the extras were invoiced.
	MetaOnboardingExtrasChargedAt = "onboarding_extras_charged_at"
	// MetaOnboardingExtrasAmount records what was invoiced.
	MetaOnboardingExtrasAmount = "onboarding_extras_amount"

	TrainingOnSite = "onsite"
	TrainingOnline = "online"
)

// OnboardingRates are the platform's per-item prices in KES.
type OnboardingRates struct {
	PerSite         float64 `json:"per_site"`
	TrainingPerTown float64 `json:"training_per_town"`
	TravelPerTown   float64 `json:"travel_per_town"`
	OnlineSession   float64 `json:"online_session"`
}

// Kenyan benchmarks (December 2026): about KES 4,500 a site visit and 8,000 a training session.
var defaultOnboardingRates = OnboardingRates{PerSite: 4500, TrainingPerTown: 8000, TravelPerTown: 6000, OnlineSession: 4000}

// OnboardingProfile describes a tenant's rollout.
type OnboardingProfile struct {
	Sites          int    `json:"sites"`
	Training       string `json:"training,omitempty"`
	Towns          int    `json:"towns,omitempty"`
	OnlineSessions int    `json:"online_sessions,omitempty"`
}

// OnboardingExtras is the priced profile.
type OnboardingExtras struct {
	Profile  OnboardingProfile `json:"profile"`
	Rates    OnboardingRates   `json:"rates"`
	Sites    float64           `json:"sites"`
	Training float64           `json:"training"`
	Travel   float64           `json:"travel"`
	Total    float64           `json:"total"`
	Charged  bool              `json:"charged"`
}

func computeOnboardingExtras(p OnboardingProfile, r OnboardingRates) OnboardingExtras {
	e := OnboardingExtras{Profile: p, Rates: r}
	if p.Sites > 1 {
		e.Sites = float64(p.Sites-1) * r.PerSite
	}
	switch p.Training {
	case TrainingOnSite:
		e.Training = float64(p.Towns) * r.TrainingPerTown
		e.Travel = float64(p.Towns) * r.TravelPerTown
	case TrainingOnline:
		e.Training = float64(p.OnlineSessions) * r.OnlineSession
	}
	e.Total = math.Round(e.Sites + e.Training + e.Travel)
	return e
}

func (s *Service) onboardingConfig(ctx context.Context, tenantID uuid.UUID) (*OnboardingProfile, OnboardingRates, error) {
	rates := defaultOnboardingRates
	rows, err := s.client.ServiceConfig.Query().
		Where(serviceconfig.Or(
			serviceconfig.And(serviceconfig.ConfigKeyEQ(OnboardingRatesConfigKey), serviceconfig.TenantIDIsNil()),
			serviceconfig.And(serviceconfig.ConfigKeyEQ(OnboardingProfileConfigKey), serviceconfig.TenantIDEQ(tenantID)),
		)).
		Order(ent.Asc(serviceconfig.FieldUpdatedAt)).
		All(ctx)
	if err != nil {
		return nil, rates, fmt.Errorf("read onboarding config: %w", err)
	}
	var profile *OnboardingProfile
	for _, r := range rows {
		switch r.ConfigKey {
		case OnboardingRatesConfigKey:
			_ = json.Unmarshal([]byte(r.ConfigValue), &rates) // fields not given keep the defaults
		case OnboardingProfileConfigKey:
			var p OnboardingProfile
			if json.Unmarshal([]byte(r.ConfigValue), &p) == nil {
				profile = &p
			}
		}
	}
	return profile, rates, nil
}

// OnboardingExtrasFor prices the tenant's profile; nil when no profile was recorded.
func (s *Service) OnboardingExtrasFor(ctx context.Context, tenantID uuid.UUID, sub *ent.TenantSubscription) (*OnboardingExtras, error) {
	profile, rates, err := s.onboardingConfig(ctx, tenantID)
	if err != nil || profile == nil {
		return nil, err
	}
	e := computeOnboardingExtras(*profile, rates)
	if sub != nil {
		_, e.Charged = sub.Metadata[MetaOnboardingExtrasChargedAt]
	}
	return &e, nil
}

// SetOnboardingProfile records (or with nil removes) a tenant's onboarding profile.
func (s *Service) SetOnboardingProfile(ctx context.Context, tenantID uuid.UUID, p *OnboardingProfile) (*OnboardingExtras, error) {
	if tenantID == uuid.Nil {
		return nil, fmt.Errorf("tenant_id is required")
	}
	if p == nil {
		return nil, s.deleteConfig(ctx, tenantID, OnboardingProfileConfigKey)
	}
	if p.Sites < 0 || p.Towns < 0 || p.OnlineSessions < 0 {
		return nil, fmt.Errorf("sites, towns and online_sessions cannot be negative")
	}
	if p.Training != "" && p.Training != TrainingOnSite && p.Training != TrainingOnline {
		return nil, fmt.Errorf("training must be %q, %q or empty", TrainingOnSite, TrainingOnline)
	}
	raw, _ := json.Marshal(p)
	tid := tenantID
	if err := s.putConfig(ctx, &tid, OnboardingProfileConfigKey, string(raw), "json",
		"Tenant onboarding profile: sites and first training, priced as one-time onboarding extras"); err != nil {
		return nil, err
	}
	return s.OnboardingExtrasFor(ctx, tenantID, nil)
}

// OnboardingExtrasDue returns the extras the next invoice must bill, or nil.
func (s *Service) OnboardingExtrasDue(ctx context.Context, sub *ent.TenantSubscription) *OnboardingExtras {
	e, err := s.OnboardingExtrasFor(ctx, sub.TenantID, sub)
	if err != nil || e == nil || e.Charged || e.Total <= 0 {
		return nil
	}
	return e
}

// MarkOnboardingExtrasCharged records that the extras were invoiced, so they are never billed again.
func (s *Service) MarkOnboardingExtrasCharged(ctx context.Context, sub *ent.TenantSubscription, amount float64, at time.Time) error {
	meta := map[string]any{}
	for k, v := range sub.Metadata {
		meta[k] = v
	}
	meta[MetaOnboardingExtrasChargedAt] = at.UTC().Format(time.RFC3339)
	meta[MetaOnboardingExtrasAmount] = amount
	if _, err := s.client.TenantSubscription.UpdateOneID(sub.ID).SetMetadata(meta).Save(ctx); err != nil {
		return fmt.Errorf("mark onboarding extras charged: %w", err)
	}
	sub.Metadata = meta
	return nil
}
