package main

// PowerSuite Lite (owner, 2026-12-09; Codevertex Pricing Guide of 2026-12-07): the entry tier
// below Basic at KES 1,500 a month, for kiosks, small salons, barbers and small traders
// ("wakulima"). Hospitality and retail families only; Dawa was removed the same day.
//
// Lite has strict caps but never blocks the daily routine of a shop: selling (cash, M-Pesa),
// receipts, KRA eTIMS, shifts and the daily report, stock receive, adjust and count, and customer
// records. Selling is never refused over the monthly transaction cap; the excess is billed as
// overage and the owner is asked to upgrade. Treasury carries only what those flows post (payments,
// eTIMS invoices, tax), and CRM carries customer records only: no leads, campaigns, Vera or
// loyalty. Everything Lite grants is also in Basic (TestPowerSuiteTiersAreSupersets).
//
// In the builders Lite is logical tier 0 (Basic 1, Pro 2, Gold 3), so every existing "tier >= 2"
// rule keeps its meaning. The stored tier_order is the logical tier + 1 (useCaseTierOrder):
// the column must be positive, and plan-change direction and tier-aware unlocks compare it.

// liteTier is the logical builder tier of PowerSuite Lite.
const liteTier = 0

// psLiteCore is what every Lite family grants: the till, the stock routine, the books entries a
// sale posts and customer records.
func psLiteCore() []string {
	return []string{
		// POS: the whole till routine, including shifts and the daily report (the UI locks Shifts
		// and Reports without shift_reports).
		"pos_terminal", "order_management", "receipt_printing", "daily_reports",
		"shift_reports", "mpesa_pos", "offline_sync",
		// Inventory: items and stock, receiving (inventory-api gates receive on purchase_orders),
		// adjustments, stock counts and the basic stock report. One branch, so no transfers.
		"stock_tracking", "purchase_orders", "basic_reports", "stock_take", "purchase_price_guard",
		// Treasury: what a sale and its payment post. eTIMS is a legal requirement and never gated.
		"wallet_management", "payment_collection", "payment_fallback_ladder", "transaction_reports",
		"customer_management", "tax_codes", "etims_integration", "invoice_generation", "mpesa_integration",
		// Cross-cutting notifications and analytics (no one service).
		"sms_notifications", "push_notifications", "basic_analytics",
		// CRM: customer records only, so the business can manage its customers.
		"contact_management", "crm_birthdays",
	}
}

// liteSuiteFeatures is the Lite feature list of a family.
func liteSuiteFeatures(family string) []string {
	f := psLiteCore()
	switch family {
	case "hosp":
		f = append(f, "table_management")
	case "duka":
		f = append(f, "barcode_scanning")
	}
	return unionFeatures(f)
}

// liteSuiteLimits is the Lite tier_limits of a family. Every key is catalogued and none of them
// refuses a sale: the monthly transaction cap only starts overage billing.
func liteSuiteLimits(family string) map[string]any {
	limits := map[string]any{
		"max_orders_per_month":          300,
		"max_admins":                    1,
		"max_staff":                     3,
		"max_outlets":                   1,
		"api_calls_per_month":           30000,
		"email_notifications_per_month": 100,
		// Overage rates are the same on every tier.
		"overage_orders_price_per_100_month":       375.0,
		"overage_transactions_price_per_100_month": 200.0,
		// POS
		"max_devices":  1,
		"max_cashiers": 1,
		// Inventory
		"inventory_max_sku":             500,
		"inventory_max_warehouses":      1,
		"inventory_max_images_per_item": 1,
		"max_suppliers":                 5,
		// Treasury
		"max_transactions_per_month": 3000,
		"max_wallets":                1,
		"max_currencies":             1,
		// CRM: customer records only
		"max_contacts": 100,
	}
	if family == "hosp" {
		limits["max_cashiers"] = 2
		limits["max_tables"] = 10
	}
	return limits
}
