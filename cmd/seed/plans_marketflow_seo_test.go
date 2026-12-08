package main

import (
	"slices"
	"testing"
)

// Search Console and Business Profile per tier (owner, 2026-12-07): results and posts on every
// tier, the automatic parts from Growth (tier 3), and every code is in the catalogue.
func TestMarketflowSEOFeatures(t *testing.T) {
	every := []string{"marketflow_search_insights", "marketflow_gbp_posts"}
	growth := []string{"marketflow_review_autoreply", "marketflow_profile_autosync", "marketflow_search_terms_ads"}
	for tier := 1; tier <= 5; tier++ {
		feats := marketflowPlanFeatures(tier)
		for _, c := range every {
			if !slices.Contains(feats, c) {
				t.Errorf("tier %d lacks %s", tier, c)
			}
		}
		for _, c := range growth {
			if got := slices.Contains(feats, c); got != (tier >= 3) {
				t.Errorf("tier %d %s = %v", tier, c, got)
			}
		}
	}
	src := catalogCodes()
	for _, c := range append(every, growth...) {
		if !src[c] {
			t.Errorf("%s is not in the feature catalogue", c)
		}
	}
}

