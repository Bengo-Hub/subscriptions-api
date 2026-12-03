package main

import (
	"slices"
	"testing"
)

// catalogCodes is every code in featureCatalog, after alias normalisation.
func catalogCodes() map[string]bool {
	out := make(map[string]bool, len(featureCatalog))
	for _, e := range featureCatalog {
		out[canonicalFeatureCode(e.code)] = true
	}
	return out
}

// TestPlanFeaturesAreCatalogued checks that every feature a plan grants is in the catalog, so a
// new code can never reach a plan (and a token) without a label, description and service tag.
func TestPlanFeaturesAreCatalogued(t *testing.T) {
	codes := catalogCodes()
	plans := map[string]func(int) []string{
		"powersuite":  powerSuiteFeatures,
		"hospitality": hospSuiteFeatures,
		"duka":        dukaSuiteFeatures,
		"dawa":        dawaSuiteFeatures,
		"erp":         erpSuiteFeatures,
		"afya":        afyaTierFeatures,
		"treasury":    treasuryPlanFeatures,
		"maskani":     maskaniTierFeatures,
		"marketflow":  marketflowPlanFeatures,
	}
	for name, fn := range plans {
		for tier := 1; tier <= 3; tier++ {
			for _, code := range fn(tier) {
				if !codes[canonicalFeatureCode(code)] {
					t.Errorf("%s tier %d grants %q, which is not in the feature catalog", name, tier, code)
				}
			}
		}
	}
}

// TestNewWorkflowCodes covers the codes added for paying suppliers on receipt, the purchase price
// guard and the payment fallback ladder: catalogued with a description, and granted where the
// features they extend are.
func TestNewWorkflowCodes(t *testing.T) {
	for _, code := range []string{"receipt_auto_settle", "purchase_price_guard", "payment_fallback_ladder"} {
		found := false
		for _, e := range featureCatalog {
			if e.code == code {
				found = true
				if e.description == "" {
					t.Errorf("%s has no description", code)
				}
			}
		}
		if !found {
			t.Errorf("%s is not in the feature catalog", code)
		}
	}

	families := map[string]func(int) []string{
		"hospitality": hospSuiteFeatures,
		"duka":        dukaSuiteFeatures,
		"dawa":        dawaSuiteFeatures,
	}
	for name, fn := range families {
		for tier := 1; tier <= 3; tier++ {
			f := fn(tier)
			for _, code := range []string{"purchase_price_guard", "receipt_auto_settle", "payment_fallback_ladder"} {
				if !slices.Contains(f, code) {
					t.Errorf("%s tier %d is missing %s", name, tier, code)
				}
			}
		}
	}

	// Paying on receipt settles a supplier bill, so it only comes with purchase orders and AP or
	// supplier bills; the ladder only comes with online payment collection.
	all := map[string]func(int) []string{
		"powersuite": powerSuiteFeatures, "hospitality": hospSuiteFeatures, "duka": dukaSuiteFeatures,
		"dawa": dawaSuiteFeatures, "erp": erpSuiteFeatures, "afya": afyaTierFeatures, "treasury": treasuryPlanFeatures,
	}
	for name, fn := range all {
		for tier := 1; tier <= 3; tier++ {
			f := fn(tier)
			if slices.Contains(f, "receipt_auto_settle") && (!slices.Contains(f, "purchase_orders") ||
				!(slices.Contains(f, "ap_tracking") || slices.Contains(f, "vendor_management"))) {
				t.Errorf("%s tier %d grants receipt_auto_settle without purchase orders and supplier bills", name, tier)
			}
			if slices.Contains(f, "payment_fallback_ladder") && !slices.Contains(f, "payment_collection") {
				t.Errorf("%s tier %d grants payment_fallback_ladder without payment_collection", name, tier)
			}
		}
	}
}
