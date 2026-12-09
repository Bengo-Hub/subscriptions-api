package subscriptions

import "testing"

// Winstar's proposal (9 December 2026): 6 sites, first training on site in 4 towns.
// 5 further sites x 4,500 + 4 towns x (8,000 training + 6,000 travel) = 22,500 + 56,000 = 78,500.
func TestOnboardingExtrasOnSite(t *testing.T) {
	e := computeOnboardingExtras(OnboardingProfile{Sites: 6, Training: TrainingOnSite, Towns: 4}, defaultOnboardingRates)
	if e.Sites != 22500 || e.Training != 32000 || e.Travel != 24000 || e.Total != 78500 {
		t.Fatalf("on-site extras: %+v", e)
	}
}

// Online training: sessions instead of towns, no travel.
func TestOnboardingExtrasOnline(t *testing.T) {
	e := computeOnboardingExtras(OnboardingProfile{Sites: 6, Training: TrainingOnline, OnlineSessions: 4}, defaultOnboardingRates)
	if e.Sites != 22500 || e.Training != 16000 || e.Travel != 0 || e.Total != 38500 {
		t.Fatalf("online extras: %+v", e)
	}
}

// One site and no training: nothing extra, so existing tenants see no change.
func TestOnboardingExtrasNoneForSingleSite(t *testing.T) {
	if e := computeOnboardingExtras(OnboardingProfile{Sites: 1}, defaultOnboardingRates); e.Total != 0 {
		t.Fatalf("single site must add nothing: %+v", e)
	}
	if e := computeOnboardingExtras(OnboardingProfile{}, defaultOnboardingRates); e.Total != 0 {
		t.Fatalf("empty profile must add nothing: %+v", e)
	}
}
