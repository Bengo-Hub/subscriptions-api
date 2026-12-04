package main

import "testing"

// "Made for you today" prompts a day per tier (owner, 2026-12-04, plan item 55).
func TestMarketflowTodayPromptsLimit(t *testing.T) {
	want := map[int]int{1: 1, 2: 3, 3: 3, 4: 5, 5: 5, 6: 5}
	for tier, n := range want {
		if got := marketflowPlanLimits(tier)["today_prompts_daily"]; got != n {
			t.Errorf("tier %d today_prompts_daily = %v, want %d", tier, got, n)
		}
	}
	if !isInCatalog("today_prompts_daily") {
		t.Error("today_prompts_daily is not in the feature catalog")
	}
	if s, ok := limitServiceTag("today_prompts_daily"); !ok || s != "marketflow" {
		t.Errorf("today_prompts_daily limit tag = %q %v", s, ok)
	}
}
