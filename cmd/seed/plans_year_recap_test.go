package main

import (
	"slices"
	"testing"
)

// TestYearRecapCodes checks the Year in Review codes (owner, 2026-12-24): catalogued with a
// description, year_recap on every plan, and customer_year_recap exactly where contact_management is.
func TestYearRecapCodes(t *testing.T) {
	for _, code := range []string{"year_recap", "customer_year_recap"} {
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

	plans := map[string]func(int) []string{
		"powersuite":  powerSuiteFeatures,
		"hospitality": hospSuiteFeatures,
		"duka":        dukaSuiteFeatures,
		"erp":         erpSuiteFeatures,
		"afya":        afyaTierFeatures,
		"treasury":    treasuryPlanFeatures,
		"maskani":     maskaniTierFeatures,
		"marketflow":  marketflowPlanFeatures,
	}
	sawWith, sawWithout := false, false
	for name, fn := range plans {
		for tier := 1; tier <= 3; tier++ {
			codes := planFeatureCodes(fn(tier))
			if !slices.Contains(codes, "year_recap") {
				t.Errorf("%s tier %d has no year_recap", name, tier)
			}
			contacts := slices.Contains(codes, "contact_management")
			if slices.Contains(codes, "customer_year_recap") != contacts {
				t.Errorf("%s tier %d: customer_year_recap must come with contact_management (has contacts %v)", name, tier, contacts)
			}
			sawWith = sawWith || contacts
			sawWithout = sawWithout || !contacts
		}
	}
	if !sawWith || !sawWithout {
		t.Fatalf("the plans tested must include some with contact_management and some without (with %v, without %v)", sawWith, sawWithout)
	}
}
