package subscriptions

import (
	"testing"

	"github.com/bengobox/subscription-service/internal/ent"
)

func pricingPlan(price float64, limits map[string]any, features ...string) *ent.SubscriptionPlan {
	p := &ent.SubscriptionPlan{BasePrice: price, TierLimitsJSON: limits, Metadata: map[string]any{}}
	for _, f := range features {
		p.Edges.Features = append(p.Edges.Features, &ent.PlanFeature{FeatureCode: f, IsIncluded: true})
	}
	return p
}

var defaultPolicy = AddOnPricingPolicy{Mode: AddOnPricingUniqueShare}

// Nothing in common: the full add-on price is added.
func TestAddOnShareZeroOverlapIsFullPrice(t *testing.T) {
	main := pricingPlan(8000, map[string]any{"max_users": 10}, "escrow_management", "payment_collection")
	addOn := pricingPlan(1500, map[string]any{"max_books": 1000}, "catalog_opac", "circulation")
	s := computeAddOnShare(addOn, NewCoverage(main), nil, defaultPolicy)
	if s.ChargedShare != 1 || s.ChargedPrice != 1500 || s.Overlaps() {
		t.Fatalf("zero overlap: %+v", s)
	}
}

// One feature in common: the full price is not added, only the unique share.
func TestAddOnShareOneSharedFeatureIsNotSummed(t *testing.T) {
	main := pricingPlan(8000, nil, "escrow_management", "contact_management")
	addOn := pricingPlan(1000, nil, "contact_management", "lead_management", "landing_pages", "funnel_builder")
	s := computeAddOnShare(addOn, NewCoverage(main), nil, defaultPolicy)
	if s.ChargedShare != 0.75 || s.ChargedPrice != 750 || s.CoveredShare != 0.25 {
		t.Fatalf("one shared feature: %+v", s)
	}
}

// The same features with a higher limit: the higher limit is the unique part and is charged.
func TestAddOnShareHigherLimitIsCharged(t *testing.T) {
	main := pricingPlan(8000, map[string]any{"max_users": 10}, "escrow_management", "payment_collection")
	addOn := pricingPlan(3000, map[string]any{"max_users": 25}, "escrow_management", "payment_collection")
	s := computeAddOnShare(addOn, NewCoverage(main), nil, defaultPolicy)
	if s.FullyCovered() || s.UniqueLimits != 1 || s.UniqueFeatures != 0 {
		t.Fatalf("higher limit must be unique: %+v", s)
	}
	if s.ChargedShare != round4(1.0/3) || s.ChargedPrice != 1000 {
		t.Fatalf("limit share: %+v", s)
	}
	// Unlimited beats any number; a number never beats unlimited.
	unlimited := pricingPlan(3000, map[string]any{"max_users": -1}, "escrow_management")
	if computeAddOnShare(unlimited, NewCoverage(main), nil, defaultPolicy).UniqueLimits != 1 {
		t.Fatal("an unlimited add-on limit over a capped one is new")
	}
	mainUnlimited := pricingPlan(8000, map[string]any{"max_users": -1}, "escrow_management")
	if s := computeAddOnShare(addOn, NewCoverage(mainUnlimited), nil, defaultPolicy); s.UniqueLimits != 0 || s.CoveredLimits != 1 {
		t.Fatalf("a capped add-on limit under an unlimited one is covered: %+v", s)
	}
}

// Everything already there: covered, refused by PurchaseAddOn.
func TestAddOnShareSubsetIsFullyCovered(t *testing.T) {
	main := pricingPlan(8000, map[string]any{"max_contacts": 200}, "contact_management", "lead_management", "escrow_management")
	addOn := pricingPlan(0, map[string]any{"max_contacts": 200}, "contact_management")
	if s := computeAddOnShare(addOn, NewCoverage(main), nil, defaultPolicy); !s.FullyCovered() || s.ChargedPrice != 0 {
		t.Fatalf("subset: %+v", s)
	}
}

// A superset needs every feature AND every limit at least as high.
func TestIsSupersetPlanCountsLimits(t *testing.T) {
	main := pricingPlan(8000, map[string]any{"max_users": 10}, "escrow_management", "payment_collection")
	bigger := pricingPlan(35000, map[string]any{"max_users": 25}, "escrow_management", "payment_collection", "hr_management")
	if !IsSupersetPlan(bigger, main, nil) {
		t.Fatal("features and limits both covered: superset")
	}
	lowerLimit := pricingPlan(35000, map[string]any{"max_users": 5}, "escrow_management", "payment_collection", "hr_management")
	if IsSupersetPlan(lowerLimit, main, nil) {
		t.Fatal("a lower limit means not a superset")
	}
	missing := pricingPlan(35000, map[string]any{"max_users": 25}, "escrow_management", "hr_management")
	if IsSupersetPlan(missing, main, nil) {
		t.Fatal("a missing feature means not a superset")
	}
}

// Shared platform codes and overage rates are not what a plan sells.
func TestAddOnShareIgnoresSharedCodesAndRates(t *testing.T) {
	main := pricingPlan(8000, map[string]any{"overage_rider_price_per_month": 250.0}, "custom_branding", "escrow_management")
	addOn := pricingPlan(1000, map[string]any{"overage_rider_price_per_month": 100.0}, "custom_branding", "lead_management")
	shared := map[string]bool{"custom_branding": true}
	if s := computeAddOnShare(addOn, NewCoverage(main), shared, defaultPolicy); s.ChargedShare != 1 || s.Overlaps() {
		t.Fatalf("shared code and rate counted: %+v", s)
	}
}

// Weights make the share a value share; the platform can switch to full price or set a floor.
func TestAddOnShareWeightsAndPolicy(t *testing.T) {
	main := pricingPlan(8000, nil, "contact_management")
	addOn := pricingPlan(1000, nil, "contact_management", "funnel_builder")
	addOn.Metadata[PlanMetaFeatureWeights] = map[string]any{"contact_management": 1.0, "funnel_builder": 3.0}
	s := computeAddOnShare(addOn, NewCoverage(main), nil, defaultPolicy)
	if s.Method != "item_weights" || s.ChargedShare != 0.75 || s.ChargedPrice != 750 {
		t.Fatalf("weights: %+v", s)
	}
	if s := computeAddOnShare(addOn, NewCoverage(main), nil, AddOnPricingPolicy{Mode: AddOnPricingFullPrice}); s.ChargedPrice != 1000 {
		t.Fatalf("full_price mode: %+v", s)
	}
	plain := pricingPlan(1000, nil, "contact_management", "lead_management", "landing_pages", "funnel_builder", "x1", "x2", "x3", "x4", "x5", "x6")
	main2 := pricingPlan(8000, nil, "contact_management", "lead_management", "landing_pages", "funnel_builder", "x1", "x2", "x3", "x4", "x5")
	if s := computeAddOnShare(plain, NewCoverage(main2), nil, AddOnPricingPolicy{Mode: AddOnPricingUniqueShare, MinShare: 0.5}); s.ChargedShare != 0.5 {
		t.Fatalf("min share floor: %+v", s)
	}
}

// Anchor rule (owner, 9 December 2026): every add-on charge is a whole shilling.
func TestAddOnShareRoundsToWholeShillings(t *testing.T) {
	main := pricingPlan(8000, nil, "a", "b")
	addOn := pricingPlan(1000, nil, "a", "b", "c") // 1 of 3 items new: 333.33
	if s := computeAddOnShare(addOn, NewCoverage(main), nil, defaultPolicy); s.ChargedPrice != 333 {
		t.Fatalf("charge must be rounded to whole shillings: %+v", s)
	}
}

// Anchor rule: billed add-ons are priced dearest first, so the order they were bought in
// never changes the bill.
func TestAnchorOrderIsDearestFirstAndStable(t *testing.T) {
	cheap, mid, dear := pricingPlan(1500, nil), pricingPlan(8000, nil), pricingPlan(15000, nil)
	same := pricingPlan(8000, nil)
	got := anchorOrder([]*ent.SubscriptionPlan{cheap, mid, dear, same})
	want := []int{2, 1, 3, 0}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("anchor order = %v, want %v", got, want)
		}
	}
}

// The anchor rule can be switched off platform-wide; it is on by default.
func TestAnchorPolicyDefaultsOn(t *testing.T) {
	if !defaultAnchorPolicy().Anchor {
		t.Fatal("anchor rule must default on")
	}
}
