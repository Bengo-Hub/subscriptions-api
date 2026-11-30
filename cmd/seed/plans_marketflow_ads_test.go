package main

import (
	"slices"
	"testing"
)

// The ad optimisation ladder and kept-file limits per MarketFlow tier (owner, 2026-12-01).
func TestMarketflowAdsLadderAndLibraryLimits(t *testing.T) {
	want := map[int][]string{
		1: nil,
		2: {"ads_auto_optimise"},
		3: {"ads_auto_optimise", "ads_google_images", "ads_asset_uploads"},
		4: {"ads_auto_optimise", "ads_google_images", "ads_asset_uploads", "ads_cross_share", "ads_crm_signals", "ads_check_now"},
		5: {"ads_auto_optimise", "ads_google_images", "ads_asset_uploads", "ads_cross_share", "ads_crm_signals", "ads_check_now"},
	}
	all := []string{"ads_auto_optimise", "ads_google_images", "ads_asset_uploads", "ads_cross_share", "ads_crm_signals", "ads_check_now"}
	for tier, codes := range want {
		feats := marketflowPlanFeatures(tier)
		for _, c := range all {
			if got, exp := slices.Contains(feats, c), slices.Contains(codes, c); got != exp {
				t.Errorf("tier %d feature %s = %v, want %v", tier, c, got, exp)
			}
		}
	}
	limits := map[int][3]int{1: {50, 500, 20}, 2: {150, 2048, 50}, 3: {400, 5120, 100}, 4: {1000, 15360, 250}, 5: {3000, 51200, 600}}
	for tier, l := range limits {
		got := marketflowPlanLimits(tier)
		if got["max_library_files"] != l[0] || got["max_library_mb"] != l[1] || got["uploads_daily"] != l[2] {
			t.Errorf("tier %d library limits = %v %v %v", tier, got["max_library_files"], got["max_library_mb"], got["uploads_daily"])
		}
	}
	// Every code is in the feature catalog, so the plan seed can link it.
	for _, c := range append(all, "max_library_files", "max_library_mb", "uploads_daily") {
		found := false
		for _, e := range featureCatalog {
			if e.code == c {
				found = true
			}
		}
		if !found {
			t.Errorf("%s is not in the feature catalog", c)
		}
	}
	// PowerSuite Professional matches MarketFlow Growth, Gold matches Business.
	if f := psAutopilotFeatures(2); !slices.Contains(f, "ads_asset_uploads") || slices.Contains(f, "ads_cross_share") {
		t.Errorf("PowerSuite tier 2 ads features = %v", f)
	}
	if l := psAutopilotLimits(3); l["max_library_files"] != 3000 {
		t.Errorf("PowerSuite tier 3 library files = %v", l["max_library_files"])
	}
}
