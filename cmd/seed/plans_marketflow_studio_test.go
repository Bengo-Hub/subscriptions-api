package main

import (
	"slices"
	"testing"
)

// The Studio tools per MarketFlow tier and the monthly remix allowance (owner, 2026-12-03).
func TestMarketflowStudioToolsAndRemixLimit(t *testing.T) {
	all := []string{"marketflow_ad_remix", "marketflow_ad_tactics", "marketflow_ai_pictures", "marketflow_teaser_series", "marketflow_upload_posting",
		"marketflow_story_series", "marketflow_story_ideas"}
	want := map[int][]string{
		1: {"marketflow_ad_remix"},
		2: {"marketflow_ad_remix", "marketflow_ad_tactics", "marketflow_ai_pictures", "marketflow_upload_posting"},
		3: all,
		4: all,
		5: all,
	}
	remix := map[int]int{1: 3, 2: 20, 3: 60, 4: -1, 5: -1}
	for tier, codes := range want {
		feats := marketflowPlanFeatures(tier)
		for _, c := range all {
			if got, exp := slices.Contains(feats, c), slices.Contains(codes, c); got != exp {
				t.Errorf("tier %d feature %s = %v, want %v", tier, c, got, exp)
			}
		}
		if got := marketflowPlanLimits(tier)["ad_remix_monthly"]; got != remix[tier] {
			t.Errorf("tier %d ad_remix_monthly = %v, want %d", tier, got, remix[tier])
		}
	}
	for _, c := range append(all, "ad_remix_monthly") {
		if !isInCatalog(c) {
			t.Errorf("%s is not in the feature catalog", c)
		}
	}
	if s, ok := limitServiceTag("ad_remix_monthly"); !ok || s != "marketflow" {
		t.Errorf("ad_remix_monthly limit tag = %q %v", s, ok)
	}
	// Commerce plans carry MarketFlow Starter: remix with 3 a month.
	if !slices.Contains(marketflowStarterFeatures(), "marketflow_ad_remix") {
		t.Error("Starter is missing marketflow_ad_remix")
	}
	// Starter pays AI credits for each platform it posts an upload to (owner, 2026-12-05).
	if slices.Contains(marketflowStarterFeatures(), "marketflow_upload_posting") {
		t.Error("Starter must not include marketflow_upload_posting")
	}
	if l := withMarketflowStarterLimits(map[string]any{}); l["ad_remix_monthly"] != 3 {
		t.Errorf("Starter remix limit in a commerce plan = %v", l["ad_remix_monthly"])
	}
	// PowerSuite Professional matches MarketFlow Growth, Gold matches Business.
	if f := psAutopilotFeatures(2); !slices.Contains(f, "marketflow_teaser_series") || !slices.Contains(f, "marketflow_ad_tactics") {
		t.Errorf("PowerSuite tier 2 studio features = %v", f)
	}
	if l := psAutopilotLimits(2); l["ad_remix_monthly"] != 60 {
		t.Errorf("PowerSuite tier 2 remix = %v", l["ad_remix_monthly"])
	}
	if l := psAutopilotLimits(3); l["ad_remix_monthly"] != -1 {
		t.Errorf("PowerSuite tier 3 remix = %v", l["ad_remix_monthly"])
	}
}

// Story series and story ideas are Growth and up, with 8, 30 and unlimited episodes a month
// (owner, 2026-12-05); tiers without them carry no episode limit.
func TestMarketflowStoryEpisodes(t *testing.T) {
	want := map[int]any{1: nil, 2: nil, 3: 8, 4: 30, 5: -1}
	for tier, n := range want {
		got, ok := marketflowPlanLimits(tier)["story_episodes_monthly"]
		if (n == nil && ok) || (n != nil && got != n) {
			t.Errorf("tier %d story_episodes_monthly = %v (set %v), want %v", tier, got, ok, n)
		}
	}
	if !isInCatalog("story_episodes_monthly") {
		t.Error("story_episodes_monthly is not in the catalog")
	}
	if s, ok := limitServiceTag("story_episodes_monthly"); !ok || s != "marketflow" {
		t.Errorf("story_episodes_monthly tag = %q %v", s, ok)
	}
	if l := psAutopilotLimits(2); l["story_episodes_monthly"] != 8 {
		t.Errorf("PowerSuite tier 2 story episodes = %v", l["story_episodes_monthly"])
	}
}
