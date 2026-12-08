package main

import (
	"slices"
	"testing"
)

// Meta dynamic creative (owner, 2026-12-08): Growth (tier 3) and up, and the code is in the
// catalogue.
func TestMarketflowDynamicCreativeFeature(t *testing.T) {
	const code = "marketflow_dynamic_creative"
	for tier := 1; tier <= 5; tier++ {
		if got := slices.Contains(marketflowPlanFeatures(tier), code); got != (tier >= 3) {
			t.Errorf("tier %d %s = %v", tier, code, got)
		}
	}
	if !catalogCodes()[code] {
		t.Errorf("%s is not in the feature catalogue", code)
	}
}
