package main

import (
	"strings"
	"testing"
)

// Lite must keep every daily workflow of a shop open (owner, 2026-12-09): the till routine, the
// stock routine, the books entries a sale posts and customer records.
func TestPowerSuiteLiteGrantsDailyWork(t *testing.T) {
	core := []string{
		"pos_terminal", "order_management", "receipt_printing", "daily_reports", "shift_reports",
		"mpesa_pos", "offline_sync",
		"stock_tracking", "purchase_orders", "stock_take", "basic_reports",
		"payment_collection", "etims_integration", "tax_codes", "invoice_generation", "mpesa_integration",
		"contact_management",
	}
	for _, fam := range useCaseFamilies {
		feats := fam.features(liteTier)
		for _, code := range core {
			if !contains(feats, code) {
				t.Errorf("%s Lite must include %s", fam.key, code)
			}
		}
	}
}

// Lite has no paid add-ons: no loyalty, campaigns, leads, Vera or AI, no online ordering or
// delivery, no full accounts, transfers, bulk import or alerts, and no invoices-and-quotes ledger.
func TestPowerSuiteLiteExcludesPaidModules(t *testing.T) {
	paid := []string{
		"loyalty_program", "layaway", "commissions", "kds", "online_ordering", "rider_management",
		"lead_management", "basic_campaigns", "ai_chat_agent", "ai_static_ads", "shortlinks",
		"ledger_posting", "reconciliation", "credit_notes", "quotations", "ar_tracking", "ap_tracking",
		"payment_links", "stock_transfers", "bulk_import", "stock_alerts", "low_stock_alerts",
		"lots_batches", "receipt_auto_settle", "paystack_integration",
	}
	for _, fam := range useCaseFamilies {
		feats := fam.features(liteTier)
		for _, code := range paid {
			if contains(feats, code) {
				t.Errorf("%s Lite must not include %s", fam.key, code)
			}
		}
	}
}

func TestPowerSuiteLiteFeaturesAreCatalogued(t *testing.T) {
	codes := catalogCodes()
	for _, fam := range useCaseFamilies {
		for _, code := range fam.features(liteTier) {
			if !codes[canonicalFeatureCode(code)] {
				t.Errorf("%s Lite grants %q, which is not in the feature catalog", fam.key, code)
			}
		}
	}
}

// The pricing guide's Lite caps, with the sale cap only starting overage billing.
func TestPowerSuiteLiteLimits(t *testing.T) {
	want := map[string]map[string]any{
		"duka": {"max_devices": 1, "max_cashiers": 1, "max_admins": 1, "inventory_max_sku": 500, "max_outlets": 1, "max_contacts": 100},
		"hosp": {"max_devices": 1, "max_cashiers": 2, "max_admins": 1, "inventory_max_sku": 500, "max_outlets": 1, "max_contacts": 100, "max_tables": 10},
	}
	for fam, keys := range want {
		limits := useCaseSuiteLimits(fam, liteTier)
		for k, v := range keys {
			if limits[k] != v {
				t.Errorf("%s Lite %s = %v, want %v", fam, k, limits[k], v)
			}
		}
		if _, ok := limits["overage_transactions_price_per_100_month"]; !ok {
			t.Errorf("%s Lite has a sale cap without an overage price", fam)
		}
		for _, k := range []string{"max_leads", "max_campaigns", "chat_turns_daily", "ai_credits_monthly"} {
			if _, ok := limits[k]; ok {
				t.Errorf("%s Lite must not carry %s", fam, k)
			}
		}
	}
}

// Every capped tier prices the overage on sales, so a sale over the cap is billed, never refused.
func TestPowerSuiteSaleCapAlwaysHasOverage(t *testing.T) {
	for _, fam := range useCaseFamilies {
		for tier := liteTier; tier <= 3; tier++ {
			limits := useCaseSuiteLimits(fam.key, tier)
			if limits["max_transactions_per_month"] == -1 {
				continue
			}
			if _, ok := limits["overage_transactions_price_per_100_month"]; !ok {
				t.Errorf("%s tier %d caps sales without an overage price", fam.key, tier)
			}
		}
	}
}

// Prices decided on 2026-12-09, Enterprise added the same day.
func TestPowerSuitePricing(t *testing.T) {
	for _, fam := range useCaseFamilies {
		if fam.monthly != [useCaseTierCount]float64{1500, 2500, 4000, 6500, 8500} {
			t.Errorf("%s monthly = %v", fam.key, fam.monthly)
		}
		if fam.setupFees != [useCaseTierCount]float64{2500, 5000, 10000, 20000, 20000} {
			t.Errorf("%s onboarding = %v", fam.key, fam.setupFees)
		}
		// Maintenance is 20% of the licence for Lite, Basic and Pro; Gold is 30,000 on a
		// 250,000 licence and Enterprise 45,000 on a 285,000 licence (owner, 2026-12-09).
		if fam.oneTime != [useCaseTierCount]float64{27000, 45000, 90000, 250000, 285000} {
			t.Errorf("%s one-time = %v", fam.key, fam.oneTime)
		}
		if fam.support != [useCaseTierCount]float64{5400, 9000, 18000, 30000, 45000} {
			t.Errorf("%s maintenance = %v", fam.key, fam.support)
		}
		if fam.oneTime[liteTier] != 27000 {
			t.Errorf("%s Lite licence = %v, want 27000", fam.key, fam.oneTime[liteTier])
		}
		if strings.Contains(fam.code, "DAWA") {
			t.Error("the Dawa family was deleted on 2026-12-09")
		}
	}
	if useCaseTierOrder(liteTier) != 1 || useCaseTierOrder(basicTier) != 2 || useCaseTierOrder(2) != 4 || useCaseTierOrder(goldTier) != 5 {
		t.Error("tier_order must run Lite 1, Basic 2, (Plus 3), Pro 4, Gold 5 (the column must be positive)")
	}
	if useCasePlanMetadata(liteTier)["setup_fee_waiver_min_months"] != liteSetupFeeWaiverMonths {
		t.Error("Lite must waive its onboarding fee on 3 months")
	}
	if _, ok := useCasePlanMetadata(1)["setup_fee_waiver_min_months"]; ok {
		t.Error("Basic keeps the default 6-month waiver")
	}
	if outlets := useCaseSuiteLimits("duka", 2)["max_outlets"]; outlets != 5 {
		t.Errorf("Pro branches = %v, want 5", outlets)
	}
}
