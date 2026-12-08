package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// limitAtLeast reports whether got is at least want, with -1 (unlimited) above every number.
func limitAtLeast(got, want any) bool {
	g, gok := got.(int)
	w, wok := want.(int)
	if !gok || !wok {
		return false
	}
	if g == -1 {
		return true
	}
	return w != -1 && g >= w
}

// Every tier of every commerce family includes MARKETFLOW_STARTER (owner, 27 November 2026): its
// feature codes, and its limits at least as high, so the token carries marketflow.
func TestCommerceFamiliesIncludeMarketflowStarter(t *testing.T) {
	starter := marketflowStarterFeatures()
	starterLimits := marketflowPlanLimits(marketflowStarterTier())
	if len(starter) == 0 {
		t.Fatal("MARKETFLOW_STARTER has no features")
	}
	check := func(name string, feats []string, limits map[string]any) {
		t.Helper()
		for _, code := range starter {
			if !slices.Contains(feats, code) {
				t.Errorf("%s lacks MarketFlow Starter feature %s", name, code)
			}
		}
		for k, v := range starterLimits {
			if !limitAtLeast(limits[k], v) {
				t.Errorf("%s limit %s = %v, below Starter's %v", name, k, limits[k], v)
			}
		}
	}
	for _, fam := range useCaseFamilies {
		for tier := 1; tier <= 3; tier++ {
			// The monthly and one-time PowerSuite rows share fam.features and useCaseSuiteLimits.
			check(fmt.Sprintf("%s tier %d", fam.key, tier), fam.features(tier), useCaseSuiteLimits(fam.key, tier))
		}
	}
	for _, tier := range treasuryTiers {
		check(tier.code, treasuryPlanFeatures(tier.tier), treasuryPlanLimits(tier.tier))
	}
	for tier := 1; tier <= 4; tier++ {
		// The recurring and one-time ERP rows share erpSuiteFeatures and erpSuiteLimits.
		check("ERP_"+erpTierCodes[tier-1], erpSuiteFeatures(tier), erpSuiteLimits(tier))
	}

	// resolveActiveServiceTags adds a code's catalog tag, so Starter's codes must open marketflow.
	tags := map[string]string{}
	for _, e := range featureCatalog {
		tags[e.code] = e.service
	}
	opens := false
	for _, code := range starter {
		if tags[code] == "marketflow" {
			opens = true
		}
		if tags[code] == "" {
			t.Errorf("Starter code %s is not in the catalog", code)
		}
	}
	if !opens {
		t.Error("no MarketFlow Starter code is tagged marketflow, so the token would not carry the marketflow tag")
	}
}

// What the removed standalone plans granted, taken from their last seed definitions
// (plans_inventory.go and plans_ordering.go before fc8b0f5, plans_pos.go and plans_pos_lines.go
// before bf07b47). Every code must be in some PowerSuite tier, so no tenant loses a feature with
// them gone.
var removedStandalonePlanFeatures = map[string][]string{
	"INVENTORY_*": {
		"stock_tracking", "low_stock_alerts", "purchase_orders", "basic_reports", "stock_transfers", "stock_alerts",
		"multi_warehouse", "batch_expiry_tracking", "supplier_portal", "advanced_analytics", "inventory_multiple_images",
		"expiry_alerts", "stock_take", "lots_batches", "requisitions", "manufacturing", "fixed_assets",
		"report_stock_reconciliation", "api_access", "barcode_scanning", "bulk_import", "priority_support", "rfqs",
		"procurement_contracts", "events_module", "warranties", "report_food_cost_variance", "report_menu_engineering",
	},
	"ORDERING_*": {
		"online_ordering", "rider_app", "admin_dashboard", "paystack_gateway", "paystack_integration",
		"sms_notifications", "push_notifications", "basic_analytics", "custom_domain", "loyalty_program", "wallet",
		"delivery_zones", "basic_inventory_access", "stock_tracking", "bulk_import", "basic_logistics_access",
		"basic_treasury_access", "pos_terminal", "table_management", "shift_reports", "offline_sync",
		"mpesa_integration", "advanced_analytics", "scheduled_delivery", "multi_outlet", "promo_codes",
		"group_ordering", "pos_integration", "kds", "hotel_module", "route_optimization", "api_webhooks",
		"white_labeling", "priority_support", "premium_support",
	},
	"POS_DEVICE_* / POS_LICENSE_*": {
		"pos_terminal", "order_management", "receipt_printing", "daily_reports", "mpesa_pos", "shift_reports",
		"table_management", "kds", "offline_sync", "multi_cashier", "multi_outlet", "advanced_analytics",
		"hotel_module", "conference_events", "happy_hour", "api_access",
	},
	"POS_{HOSP,DUKA,DAWA}_*": {
		"pos_terminal", "order_management", "receipt_printing", "daily_reports", "shift_reports", "mpesa_pos",
		"stock_tracking", "low_stock_alerts", "table_management", "loyalty_program", "etims_integration", "kds",
		"purchase_orders", "supplier_portal", "ledger_posting", "multi_cashier", "offline_sync", "happy_hour",
		"invoice_generation", "hotel_module", "conference_events", "multi_outlet", "advanced_analytics",
		"api_access", "priority_support", "barcode_scanning", "batch_expiry_tracking", "prescription_management",
		"patient_history", "insurance_claims", "label_printing",
	},
}

func TestRemovedStandalonePlansCoveredByPowerSuite(t *testing.T) {
	pos := "pos"
	have := map[string]bool{}
	// Granted only by the Dawa family, deleted 2026-12-09: pharmacy workflows moved to Afya
	// Chemist, and lot, batch and expiry tracking stay available as a TenantFeatureGrant add-on.
	for _, c := range []string{"prescription_management", "patient_history", "insurance_claims",
		"label_printing", "lots_batches", "batch_expiry_tracking", "expiry_alerts"} {
		have[canonicalFeatureCode(c)] = true
	}
	for _, fam := range useCaseFamilies {
		for tier := liteTier; tier < useCaseTierCount; tier++ {
			planCode := "POWERSUITE_" + fam.code + "_" + useCaseTierCodes[tier]
			for _, c := range append(fam.features(tier), planIntegrationFeatures(planCode, &pos)...) {
				have[canonicalFeatureCode(c)] = true
			}
		}
	}
	for family, codes := range removedStandalonePlanFeatures {
		for _, c := range codes {
			if !have[canonicalFeatureCode(c)] {
				t.Errorf("%s granted %s, which no PowerSuite tier includes", family, c)
			}
		}
	}
}

// The standalone ordering, inventory and single-POS plans are gone from the seed for good: no
// bundle sells them and the migration maps nobody onto them.
func TestRemovedStandalonePlansAreNotSeeded(t *testing.T) {
	for file, banned := range map[string][]string{
		"bundles.go":                    {`PlanCode: "ORDERING_`, `PlanCode: "INVENTORY_`, `PlanCode: "POS_`},
		"migrate_usecase_powersuite.go": {`"INVENTORY_ONE_TIME"`, `"POS_LICENSE_PER_DEVICE"`, `TrimPrefix(base, "POS_DEVICE_")`},
	} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range banned {
			if strings.Contains(string(src), s) {
				t.Errorf("%s still contains %s", file, s)
			}
		}
	}
	if orderingBundleID.String() != "20000000-0000-0000-0000-000000000001" {
		t.Fatal("the retired ordering bundle id changed; retireOrderingBundle would miss the old row")
	}
}
