package main

// PowerSuite Plus (owner, 2026-12-19): KES 3,000 a month, between Basic (2,500) and Professional
// (4,000), in the Hospitality and Retail families. It is for a business that has outgrown Basic's
// caps (sofain-limited hit max_staff 10) but cannot take Professional. Plus keeps Basic's services
// (POS, inventory, basic books, MarketFlow Starter) and adds stock alerts, bulk import, several
// cashiers on one till and Paystack, with roomier limits. One branch, like Basic.
//
// Plus is not a builder tier: the "tier >= 2" rules keep meaning Professional. Its features are
// Basic's plus plusExtraFeatures and its limits are Basic's overlaid with plusLimitOverrides, so
// TestPowerSuiteTiersAreSupersets holds (Basic within Plus within Professional). It is stored with
// tier_order 3 and Professional moves to 4 (useCaseTierOrder).

// basicTier is the logical builder tier of PowerSuite Basic.
const basicTier = 1

// Plus prices: onboarding 5,000 like Basic (waived on 6+ months), licence 18 months of the monthly
// price like Basic's 45,000 for 2,500, and maintenance 20% of the licence a year.
const (
	plusMonthly  = 3000
	plusSetupFee = 5000
	plusOneTime  = 54000
	plusSupport  = 10800
)

// plusExtraFeatures is what Plus adds to Basic. Each code is also in Professional.
func plusExtraFeatures() []string {
	return []string{"low_stock_alerts", "stock_alerts", "bulk_import", "multi_cashier"}
}

// plusSuiteFeatures is the Plus feature list of a family.
func plusSuiteFeatures(fam useCaseFamily) []string {
	return unionFeatures(fam.features(basicTier), plusExtraFeatures())
}

// plusLimitOverrides raises Basic's caps. Every value sits between Basic and Professional.
func plusLimitOverrides(family string) map[string]any {
	l := map[string]any{
		"max_staff":         20,
		"max_admins":        3,
		"inventory_max_sku": 3500,
		"max_suppliers":     25,
	}
	if family == "hosp" {
		l["max_cashiers"], l["max_devices"] = 5, 3
	} else {
		l["max_cashiers"], l["max_devices"] = 4, 2
	}
	return l
}

// plusSuiteLimits is the Plus tier_limits of a family.
func plusSuiteLimits(family string) map[string]any {
	l := useCaseSuiteLimits(family, basicTier)
	for k, v := range plusLimitOverrides(family) {
		l[k] = v
	}
	return l
}

// useCaseSlot is one sellable PowerSuite tier of a family: the five builder tiers plus Plus.
// The monthly, licence and support seeds all iterate useCaseSlots, so a tier is defined once.
type useCaseSlot struct {
	name        string // "Plus"
	code        string // plan-code segment, "PLUS"
	namespace   string // id namespace segment of the monthly row
	builderTier int    // tier the services text is read from
	tierOrder   int
	monthly     float64
	setupFee    float64
	oneTime     float64
	support     float64
	features    []string
	limits      map[string]any
	metadata    map[string]any
}

// useCaseSlots lists a family's tiers in price order: Lite, Basic, Plus, Pro, Gold, Enterprise.
func useCaseSlots(fam useCaseFamily) []useCaseSlot {
	slots := make([]useCaseSlot, 0, useCaseTierCount+1)
	for t := 0; t < useCaseTierCount; t++ {
		slots = append(slots, useCaseSlot{
			name: useCaseTierNames[t], code: useCaseTierCodes[t], namespace: legacyTierNamespace[t],
			builderTier: t, tierOrder: useCaseTierOrder(t),
			monthly: fam.monthly[t], setupFee: fam.setupFees[t], oneTime: fam.oneTime[t], support: fam.support[t],
			features: fam.features(t), limits: useCaseSuiteLimits(fam.key, t), metadata: useCasePlanMetadata(t),
		})
		if t == basicTier {
			slots = append(slots, useCaseSlot{
				name: "Plus", code: "PLUS", namespace: "PLUS",
				builderTier: basicTier, tierOrder: plusTierOrder,
				monthly: plusMonthly, setupFee: plusSetupFee, oneTime: plusOneTime, support: plusSupport,
				features: plusSuiteFeatures(fam), limits: plusSuiteLimits(fam.key), metadata: map[string]any{},
			})
		}
	}
	return slots
}

// plusTierOrder is Plus's stored tier_order, right after Basic's 2.
const plusTierOrder = 3
