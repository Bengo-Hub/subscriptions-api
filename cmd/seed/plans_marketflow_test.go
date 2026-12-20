package main

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// Five standalone MarketFlow tiers (owner, 2026-11-11): every feature and limit is in the catalog,
// the AI Studio outputs widen by tier, paid tiers include rising AI credits, and the free chat
// turns rise.
func TestMarketflowPlans(t *testing.T) {
	wantPrices := map[string]float64{"MARKETFLOW_STARTER": 0, "MARKETFLOW_LITE": 1500, "MARKETFLOW_GROWTH": 3500, "MARKETFLOW_PRO": 8500, "MARKETFLOW_BUSINESS": 15000}
	if len(marketflowTiers) != len(wantPrices) {
		t.Fatalf("want %d tiers, got %d", len(wantPrices), len(marketflowTiers))
	}
	prevChat, prevCredits := -1, 0
	for _, tier := range marketflowTiers {
		if p, ok := wantPrices[tier.code]; !ok || tier.monthly != p {
			t.Fatalf("%s: price %.0f, want %.0f", tier.code, tier.monthly, p)
		}
		feats := marketflowPlanFeatures(tier.tier)
		for _, f := range feats {
			if !isInCatalog(f) {
				t.Fatalf("%s: feature %q is not in the catalog", tier.code, f)
			}
		}
		limits := marketflowPlanLimits(tier.tier)
		for k := range limits {
			if _, ok := limitServiceTag(k); !ok {
				t.Fatalf("%s: limit %q is not in the catalog", tier.code, k)
			}
		}
		// Paid tiers include AI credits that rise with the tier; the free tier includes none
		// (owner, 2026-11-14, replacing 2026-11-11).
		credits, has := limits["ai_credits_monthly"]
		if tier.monthly == 0 {
			if has {
				t.Fatalf("%s: the free tier includes no AI credits, got %v", tier.code, credits)
			}
		} else {
			n, _ := credits.(int)
			if !has || n <= prevCredits {
				t.Fatalf("%s: ai_credits_monthly = %v, want a positive amount above the tier below (%d)", tier.code, credits, prevCredits)
			}
			// A plan is never a cheaper way to buy credits than the dearest bundle (KES 12.5).
			if tier.monthly/float64(n) < 12.5 {
				t.Fatalf("%s: KES %.2f a credit is below the bundle price", tier.code, tier.monthly/float64(n))
			}
			// Worst case about KES 5 provider cost a credit: at most 35% of the price net of 3% fees.
			if float64(n)*5 > 0.35*0.97*tier.monthly {
				t.Fatalf("%s: %d credits cost more than 35%% of the net price", tier.code, n)
			}
			prevCredits = n
		}
		chat := limits["chat_turns_daily"].(int)
		if chat <= prevChat {
			t.Fatalf("%s: free chat turns %d must rise with the tier", tier.code, chat)
		}
		prevChat = chat
		for k, v := range limits {
			if v.(int) == 0 {
				t.Fatalf("%s: limit %s is 0, which several services read as unlimited", tier.code, k)
			}
		}
		if got, want := slices.Contains(feats, "marketflow_custom_domain"), tier.tier >= 4; got != want {
			t.Fatalf("%s: custom domain included=%v, want %v", tier.code, got, want)
		}
		if !slices.Contains(feats, "ai_static_ads") || !slices.Contains(feats, "profile_pages") || (tier.tier == 1 && slices.Contains(feats, "basic_campaigns")) {
			t.Fatalf("%s: posters and the profile page are in every tier", tier.code)
		}
		if got, want := slices.Contains(feats, "ai_video_presenter"), tier.tier >= 2; got != want {
			t.Fatalf("%s: presenter videos included=%v, want %v", tier.code, got, want)
		}
		if got, want := slices.Contains(feats, "ai_video_presenter_premium"), tier.tier >= 4; got != want {
			t.Fatalf("%s: premium presenter included=%v, want %v", tier.code, got, want)
		}
	}
}

// Autopilot (owner, 2026-11-14): the agents from Lite up with max_autopilot_agents 1, 3, 10 and
// unlimited; auto-publish (the veto window) on Pro and Business only.
func TestMarketflowAutopilotTiers(t *testing.T) {
	type want struct {
		autopilot, autoPublish bool
		agents                 any // nil means no key
	}
	wants := map[string]want{
		"MARKETFLOW_STARTER":  {false, false, nil},
		"MARKETFLOW_LITE":     {true, false, 1},
		"MARKETFLOW_GROWTH":   {true, false, 3},
		"MARKETFLOW_PRO":      {true, true, 10},
		"MARKETFLOW_BUSINESS": {true, true, -1},
	}
	for _, tier := range marketflowTiers {
		w, ok := wants[tier.code]
		if !ok {
			t.Fatalf("%s: no Autopilot expectation", tier.code)
		}
		feats := marketflowPlanFeatures(tier.tier)
		if got := slices.Contains(feats, "marketflow_autopilot"); got != w.autopilot {
			t.Errorf("%s: marketflow_autopilot=%v, want %v", tier.code, got, w.autopilot)
		}
		if got := slices.Contains(feats, "autopilot_auto_publish"); got != w.autoPublish {
			t.Errorf("%s: autopilot_auto_publish=%v, want %v", tier.code, got, w.autoPublish)
		}
		if got := marketflowPlanLimits(tier.tier)["max_autopilot_agents"]; got != w.agents {
			t.Errorf("%s: max_autopilot_agents=%v, want %v", tier.code, got, w.agents)
		}
	}
	for _, code := range []string{"marketflow_autopilot", "autopilot_auto_publish"} {
		if !isInCatalog(code) {
			t.Errorf("%s is not in the catalog", code)
		}
	}
	if tag, ok := limitServiceTag("max_autopilot_agents"); !ok || tag != "marketflow" {
		t.Errorf("max_autopilot_agents: tag %q in catalog=%v, want a marketflow limit", tag, ok)
	}
}

func TestMarketflowPlansSurviveTheRetirementMigration(t *testing.T) {
	src, err := os.ReadFile("migrate_usecase_powersuite.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), `strings.HasPrefix(code, "MARKETFLOW_")`) {
		t.Fatal("migrateUseCasePowerSuite still deletes every MARKETFLOW_* plan")
	}
	for _, tier := range marketflowTiers {
		if retiredMarketflowCodes[tier.code] {
			t.Fatalf("%s is seeded and retired at once", tier.code)
		}
	}
}

// A MarketFlow-only plan must not carry another product's feature: every feature's service tag
// goes into the token's active_service_tags, so one POS code would open POS.
func TestMarketflowPlansCarryNoOtherProduct(t *testing.T) {
	tags := map[string]map[string]bool{}
	for _, e := range featureCatalog {
		if tags[e.code] == nil {
			tags[e.code] = map[string]bool{}
		}
		tags[e.code][e.service] = true
	}
	for _, tier := range marketflowTiers {
		for _, f := range marketflowPlanFeatures(tier.tier) {
			owners := tags[canonicalFeatureCode(f)]
			if !owners["marketflow"] && !owners["platform"] && !owners[sharedServiceTag] {
				t.Errorf("%s: %q belongs to %v, not marketflow or the platform", tier.code, f, owners)
			}
		}
	}
}

// Owner, 2026-12-02: a plan claims unlimited campaigns only when its max_campaigns is -1. GROWTH
// keeps max_campaigns 10, so it gets basic_campaigns and not unlimited_campaigns.
func TestUnlimitedCampaignsOnlyWithoutACampaignLimit(t *testing.T) {
	for tier := 1; tier <= 5; tier++ {
		feats := marketflowPlanFeatures(tier)
		unlimited := marketflowPlanLimits(tier)["max_campaigns"] == -1
		if got := slices.Contains(feats, "unlimited_campaigns"); got != unlimited {
			t.Errorf("tier %d: unlimited_campaigns %v, max_campaigns %v", tier, got, marketflowPlanLimits(tier)["max_campaigns"])
		}
		if tier >= 2 && !slices.Contains(feats, "basic_campaigns") {
			t.Errorf("tier %d lost basic_campaigns", tier)
		}
	}
}
