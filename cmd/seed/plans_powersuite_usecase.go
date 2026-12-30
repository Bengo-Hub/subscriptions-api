package main

import (
	"context"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/subscriptionplan"
)

// ── Use-Case PowerSuite Plans (Hospitality / Duka) ─────────────────────────────
//
// Authoritative spec: docs/subscription-plans/{Hospitality,Retail}-Power-suite-plans.txt
// (+ the derived matrix in docs/subscription-plans/plan-feature-matrix.md) and the Codevertex
// Pricing Guide of 2026-12-07 (owner decisions of 2026-12-09).
//
// Two per-use-case PowerSuite families, each bundling POS + Inventory + Treasury +
// Ordering + Logistics + CRM + ERP across four tiers (Lite / Basic / Professional / Gold; Lite is
// in plans_powersuite_lite.go). The Dawa (pharmacy) family was deleted on 2026-12-09: pharmacy
// workflows live in Codevertex Afya Chemist (plans_hospital.go).
// These rows EVOLVED IN PLACE from the POS product lines (POS_HOSP_/POS_DUKA_/POS_DAWA_):
// the deterministic seed ids keep their historical "pos:{family}:{TIER}" namespace strings
// so plan UUIDs — and every FK that references them (plan features, tenant subscriptions) —
// stay stable across the rename (same pattern as the COMPLETE_→POWERSUITE_ rename).
//
// Feature sets are built from single-source per-service blocks below. INVARIANT: within a
// family every tier is a strict superset of the tier below — that is the primary correctness
// contract for shared-ui-lib's tier-aware isFeatureUnlocked. basic_inventory_access /
// basic_treasury_access are auto-injected by injectIntegrationFeatures (service_tag=pos);
// basic_logistics_access is included explicitly since these bundles cover logistics.

// psOrderingBlock — Ordering service coverage per tier (basic / standard / all).
func psOrderingBlock(tier int) []string {
	base := []string{
		"online_ordering", "rider_app", "admin_dashboard", "paystack_integration",
		"sms_notifications", "push_notifications", "basic_analytics",
		"custom_domain", "loyalty_program", "wallet", "delivery_zones",
	}
	if tier >= 2 {
		base = append(base,
			"mpesa_integration", "advanced_analytics", "multi_outlet", "promo_codes",
			"group_ordering", "scheduled_delivery", "pos_integration",
		)
	}
	if tier >= 3 {
		base = append(base,
			"route_optimization", "api_webhooks", "white_labeling",
			"priority_support", "premium_support",
		)
	}
	return base
}

// psLogisticsBlock is logistics coverage per tier. Tier 1 runs deliveries day to day (riders,
// assignment, dispatch, delivery areas and quotes, proof of delivery). Tier 2 adds what a
// medium delivery business (e.g. food delivery) needs to manage its fleet: auto-assign to the
// nearest rider, shift scheduling, rider earnings statements and payouts, driver analytics and
// performance reports. Tier 3 adds the high-bandwidth and compute-heavy features: live GPS
// tracking (fleet map and WebSocket streams), route optimisation, and API access.
func psLogisticsBlock(tier int) []string {
	base := []string{"rider_management", "delivery_assignment", "basic_dispatch", "basic_logistics_access"}
	if tier >= 2 {
		base = append(base, "driver_analytics", "performance_reports", "auto_dispatch", "rider_shifts", "rider_payouts")
	}
	if tier >= 3 {
		base = append(base, "live_tracking", "route_optimisation", "api_access", "webhooks", "custom_integrations")
	}
	return base
}

// psCRMBlock — MarketFlow CRM coverage per tier (contacts + basic access at tier 1).
// profile_pages/webhooks/deal_pipeline/whatsapp_integration added 2026-09-11 when the
// standalone MARKETFLOW_* plans (plans_marketflow.go, now retired) were folded in — these were
// the only 4 feature codes the standalone family granted that PowerSuite didn't already cover.
// webhooks is also granted by psLogisticsBlock at tier>=3; granting it here from tier 2 is
// strictly more generous (a feature appearing a tier earlier via a second path never breaks the
// "every tier is a strict superset" invariant — only a feature disappearing at a higher tier
// would).
func psCRMBlock(tier int) []string {
	base := []string{"contact_management", "crm_birthdays", "lead_management", "basic_campaigns", "shortlinks", "profile_pages"}
	if tier >= 2 {
		base = append(base,
			"unlimited_campaigns", "landing_pages", "email_sequences", "ai_chat_agent",
			"lead_scoring", "funnel_builder", "automation_workflows",
			"ticketing", "helpdesk", "sla_policies", "knowledge_base", "testimonials",
			"webhooks", "deal_pipeline", "whatsapp_integration", "paid_ads_launch",
		)
	}
	if tier >= 3 {
		base = append(base, "white_label", "dedicated_account_manager")
	}
	// AI Studio outputs (2026-11-11): PowerSuite tenants were refused every AI ad quote because no
	// plan carried these codes. Basic: posters and template videos; Pro: presenter and cinematic;
	// Gold: the premium tiers too (the same ladder as the standalone MarketFlow plans).
	base = append(base, "ai_static_ads", "ai_video_template")
	if tier >= 2 {
		base = append(base, "ai_video_presenter", "ai_video_cinematic")
	}
	if tier >= 3 {
		base = append(base, "ai_video_presenter_premium", "ai_video_cinematic_premium")
	}
	return base
}

// psERPBlock — ERP coverage per tier. Tier 1 = NO erp access (the ERP link in pos/
// inventory/treasury UIs shows locked). Tier 2 = basic HR (attendance + employee sync from
// pos/treasury/inventory) WITHOUT payroll, appraisals, recruitment or training. Tier 3 = all.
func psERPBlock(tier int) []string {
	if tier < 2 {
		return nil
	}
	base := []string{"hr_management", "leave_management", "attendance", "basic_reports"}
	if tier >= 3 {
		base = append(base,
			"payroll", "appraisals", "recruitment", "training",
			"basic_procurement", "asset_management", "budgeting", "advanced_reports",
			"multi_department", "approval_workflows", "custom_workflows", "staff_fund_from_salary",
			"document_sharing",
		)
	}
	return base
}

// psProjectsBlock — Projects & Invoicing coverage, folded in from the retired standalone
// PROJECTS_* family 2026-09-11 (zero overlap existed with anything in PowerSuite/ERP before
// this). Folded into ERP's remit rather than given its own top-level block: project/task
// tracking is an ERP-adjacent back-office capability, and gating it identically to psERPBlock
// (nil below tier 2) keeps a Basic-tier PowerSuite tenant's "no ERP access" invariant intact —
// Projects unlocks alongside ERP at tier 2, never before it.
// Feature codes match the catalog's existing service_tag=projects entries (feature_catalog.go)
// — NOT the generic "invoicing" code, which is already claimed by TruLoad's Weighbridge
// Invoicing feature; basic_invoicing/advanced_invoicing are the Projects-specific codes.
func psProjectsBlock(tier int) []string {
	if tier < 2 {
		return nil
	}
	base := []string{
		"project_management", "task_tracking", "time_tracking", "basic_invoicing",
		"expense_tracking", "advanced_invoicing", "client_portal", "recurring_invoices",
		"team_collaboration",
	}
	if tier >= 3 {
		base = append(base, "milestone_billing", "gantt_chart", "budget_tracking", "white_label_portal",
			"workload_planning", "project_automation")
	}
	return base
}

// psSuiteOrderingBlock, psSuiteLogisticsBlock and psSuiteCRMBlock are what the PowerSuite plans
// grant of those services: nothing at tier 1, which is POS, Inventory and basic Books only (decision
// 2026-11-05). Their tags come from these blocks, so leaving them out is what locks the services, and
// every service gate and event consumer then refuses the tenant until it upgrades. Tier 1 keeps only
// the cross-cutting analytics and notification codes that belong to no one service.
func psSuiteOrderingBlock(tier int) []string {
	if tier < 2 {
		return []string{"sms_notifications", "push_notifications", "basic_analytics"}
	}
	return psOrderingBlock(tier)
}

func psSuiteLogisticsBlock(tier int) []string {
	if tier < 2 {
		return nil
	}
	return psLogisticsBlock(tier)
}

func psSuiteCRMBlock(tier int) []string {
	if tier < 2 {
		return nil
	}
	return unionFeatures(psCRMBlock(tier), psAutopilotFeatures(tier))
}

// psMarketflowTier maps a PowerSuite tier that carries the CRM block to the standalone MarketFlow
// tier it matches (owner, 2026-11-14), for the Autopilot features and limit. Professional (tier 2)
// gets psCRMBlock(2) with presenter and cinematic videos but no premium videos or custom domain,
// which is MarketFlow Growth. Gold (tier 3) gets psCRMBlock(3) with white label, the premium videos
// and unlimited CRM limits, which is MarketFlow Business. Basic (tier 1) has no CRM, so no Autopilot.
// It lives here and not in psCRMBlock because the standalone MarketFlow plans build on psCRMBlock
// with their own Autopilot ladder.
var psMarketflowTier = map[int]int{2: 3, 3: 5, 4: 5}

// psAutopilotFeatures is what a PowerSuite tier gets of Autopilot: the features of its matching
// MarketFlow tier (marketflow_autopilot, and autopilot_auto_publish from MarketFlow Pro up).
// No AI credits come with it: PowerSuite plans never include AI credits (owner, 2026-11-14).
func psAutopilotFeatures(tier int) []string {
	mf, ok := psMarketflowTier[tier]
	if !ok {
		return nil
	}
	var f []string
	for _, code := range []string{"marketflow_autopilot", "autopilot_auto_publish"} {
		if slices.Contains(marketflowPlanFeatures(mf), code) {
			f = append(f, code)
		}
	}
	// The ad optimisations of the matching MarketFlow tier come along (owner, 2026-12-01), and so
	// do its Studio tools (owner, 2026-12-03).
	f = append(f, marketflowStudioFeatures(mf)...)
	f = append(f, marketflowSEOFeatures(mf)...)
	return append(f, marketflowAdsFeatures(mf)...)
}

// psAutopilotLimits is max_autopilot_agents of the matching MarketFlow tier (none below tier 2).
func psAutopilotLimits(tier int) map[string]any {
	mf, ok := psMarketflowTier[tier]
	if !ok {
		return nil
	}
	out := marketflowLibraryLimits(mf) // the kept-file limits of the matching MarketFlow tier
	if n, ok := marketflowAutopilotAgents[mf]; ok {
		out["max_autopilot_agents"] = n
	}
	out["ad_remix_monthly"] = marketflowAdRemixLimit(mf)
	if n := marketflowStoryEpisodesLimit(mf); n != 0 {
		out["story_episodes_monthly"] = n
	}
	return out
}

// psSuiteERPBlock and psSuiteProjectsBlock are what the PowerSuite plans (hospitality, retail,
// pharmacy) grant: ERP and Projects open only at tier 3 (decision 2026-10-20). Tier 1 and 2 are
// the shop floor and the books; HR, payroll and project modules start at tier 3, so a tier 2
// tenant gets no erp or projects service access at all. The standalone ERP family keeps its own
// tiers through erpFeatures, which uses psProjectsBlock directly.
// Owner, 9 December 2026: no plan with ERP may cost under 8,000, so ERP and Projects moved from
// Gold to the new Enterprise tier (8,500). Gold keeps the shop floor, the books, bank
// reconciliation and budgets.
func psSuiteERPBlock(tier int) []string {
	if tier < enterpriseTier {
		return nil
	}
	return psERPBlock(goldTier)
}

func psSuiteProjectsBlock(tier int) []string {
	if tier < enterpriseTier {
		return nil
	}
	return psProjectsBlock(goldTier)
}

// psTreasuryBlock — Treasury coverage per tier.
//
// Tier 1: Transactions + Customers + Quotations + Purchases & Bills + core Tax & Compliance
// (tax codes/periods/rates) + eTIMS (KRA compliance is a legal requirement — never tier-gated)
// + invoices (invoice_generation) + the PayHero platform M-Pesa rail (mpesa_integration), both
// granted at tier 1 by owner decision 2026-11-12 because Basic could not invoice or take M-Pesa
// through the books. NO Accounting module (ledger/vouchers/reconciliation), NO credit notes,
// NO approvals, NO recurring invoices, NO smart tax & compliance card. vendorAtT1 grants
// Suppliers & Vendors from tier 1 (retail + pharmacy specs list it; hospitality gets it at
// tier 2 with "All").
func psTreasuryBlock(tier int, vendorAtT1 bool) []string {
	base := []string{
		"wallet_management", "payment_collection", "payment_links", "transaction_reports",
		"customer_management", "quotations", "ar_tracking", "ap_tracking",
		"tax_codes", "etims_integration", "invoice_generation", "mpesa_integration",
		// Goes with payment_collection: every tier collects online, so every tier sets its ladder.
		"payment_fallback_ladder",
	}
	if vendorAtT1 {
		base = append(base, "vendor_management")
	}
	if tier >= 2 {
		base = append(base,
			"credit_notes", "vendor_management",
			"ledger_posting", "treasury_approvals", "smart_tax_compliance",
		)
	}
	if tier >= 3 {
		// escrow_management: holding customers' money for beneficiaries is a tier 3 (Gold)
		// treasury feature in every family (2026-10-07), as on the ERP suite.
		// treasury_budgets keeps budgets on Gold now that the ERP block (budgeting) is Enterprise only.
		base = append(base, "vouchers", "reconciliation", "basic_reconciliation", "audit_trail",
			"financial_planning", "bi_reports", "escrow_management", "treasury_budgets")
	}
	return base
}

// psPOSCore — till essentials present in every family at every tier.
func psPOSCore() []string {
	return []string{
		"pos_terminal", "order_management", "receipt_printing", "daily_reports",
		"shift_reports", "mpesa_pos", "offline_sync",
	}
}

// psInventoryCore — inventory essentials at tier 1 for every family: catalog + stock +
// procurement basics (PO/GRN + suppliers) + basic reports + transfers + stock take (granted at
// tier 1 in every family by owner decision 2026-11-12; it was tier 2, tier 3 for pharmacy).
// Tier 1 still has NO bulk import and NO stock alerts. The price guard and paying suppliers on
// receipt go with purchase orders (tier 1); every family pairs this with psTreasuryBlock, whose
// tier 1 already holds ap_tracking, so the bill a receipt settles exists at every tier.
func psInventoryCore() []string {
	return []string{"stock_tracking", "purchase_orders", "supplier_portal", "basic_reports", "stock_transfers", "stock_take",
		"purchase_price_guard", "receipt_auto_settle"}
}

// hospSuiteFeatures — Hospitality family (hotels, restaurants, bars, cafes).
// Never grants lots & batches / expiry tracking / expiry alerts (excluded at every tier).
func hospSuiteFeatures(tier int) []string {
	if tier == liteTier {
		return liteSuiteFeatures("hosp")
	}
	f := unionFeatures(psPOSCore(), psInventoryCore(), psSuiteOrderingBlock(tier), psSuiteLogisticsBlock(tier), psSuiteCRMBlock(tier), psSuiteERPBlock(tier), psSuiteProjectsBlock(tier), psTreasuryBlock(tier, false))
	f = append(f, "table_management") // Floor & Service from tier 1
	if tier >= 2 {
		f = append(f,
			"multi_cashier", "facility_booking", "storefront_banner",
			"kds", "happy_hour", // Display Board / Hotel Happy Hour — moved to tier 2 2026-09-06 to match the published Professional-tier pricing copy (was granted at tier 1, contradicting the price sheet)
			"bulk_import", "requisitions", "manufacturing", "fixed_assets",
			"multi_warehouse", "inventory_multiple_images",
			"report_stock_reconciliation", "report_food_cost_variance",
			"low_stock_alerts", "stock_alerts",
		)
	}
	if tier >= 3 {
		f = append(f,
			"hotel_module", "conference_events",
			"rfqs", "procurement_contracts", "events_module", "report_menu_engineering",
		)
	}
	return withMarketflowStarter(unionFeatures(f))
}

// dukaSuiteFeatures — Retail family (shops, supermarkets, hardware, boutiques).
// Never grants lots & batches / expiry tracking / expiry alerts or the hotel stack.
// Warranties is a RETAIL-ONLY module, tier 2+.
func dukaSuiteFeatures(tier int) []string {
	if tier == liteTier {
		return liteSuiteFeatures("duka")
	}
	f := unionFeatures(psPOSCore(), psInventoryCore(), psSuiteOrderingBlock(tier), psSuiteLogisticsBlock(tier), psSuiteCRMBlock(tier), psSuiteERPBlock(tier), psSuiteProjectsBlock(tier), psTreasuryBlock(tier, true))
	f = append(f, "barcode_scanning")
	if tier >= 2 {
		f = append(f,
			"multi_cashier", "layaway", "commissions", "storefront_banner",
			"bulk_import", "requisitions", "manufacturing", "fixed_assets",
			"multi_warehouse", "inventory_multiple_images", "warranties",
			"report_stock_reconciliation", "report_food_cost_variance",
			"low_stock_alerts", "stock_alerts",
		)
	}
	if tier >= 3 {
		f = append(f, "rfqs", "procurement_contracts", "report_menu_engineering")
	}
	return withMarketflowStarter(unionFeatures(f))
}

// suiteServicesText names the services a tier opens, for the plan description.
func suiteServicesText(tier int) string {
	switch {
	case tier == liteTier:
		return "POS, stock, eTIMS receipts and customer records"
	case tier < 2:
		return "POS, inventory, basic books and MarketFlow Starter"
	case tier < 3:
		return "POS, inventory, books, online ordering, logistics and CRM"
	case tier == goldTier:
		return "POS, inventory, full books with bank reconciliation and budgets, online ordering, logistics and CRM for up to 10 branches"
	}
	return "POS, inventory, books, online ordering, logistics, CRM, payroll, HR and projects for unlimited branches"
}

// useCaseSuiteLimits — powerSuiteLimits(tier) overlaid with family-specific POS caps.
// Retail/pharmacy have no tables (or rooms); hospitality Gold adds unlimited rooms +
// conference events.
// powerSuiteChatTurnsDaily is the free MarketFlow chat turns a day a PowerSuite tier includes
// (owner, 2026-11-14): Pro matches MarketFlow Growth, Gold matches MarketFlow Business, and Basic,
// which has no CRM block, gets none (0: the key is left out; marketflow-ai then gives a tenant on
// a plan no free turns). PowerSuite never includes AI credits (ai_credits_monthly): those are
// bought, like SMS and WhatsApp credits.
func powerSuiteChatTurnsDaily(tier int) int {
	switch {
	case tier <= 1:
		return 0
	case tier == 2:
		return marketflowPlanLimits(3)["chat_turns_daily"].(int)
	default:
		return marketflowPlanLimits(5)["chat_turns_daily"].(int)
	}
}

func useCaseSuiteLimits(family string, tier int) map[string]any {
	if tier == liteTier {
		return liteSuiteLimits(family)
	}
	return tierCaps(tier, familySuiteLimits(family, tier))
}

// Gold runs up to 10 branches and warehouses with no payroll; Enterprise is unlimited with payroll
// for 20 employees, then each extra employee is billed monthly (owner, 9 December 2026).
const (
	goldBranchLimit           = 10
	enterpriseEmployeesIncl   = 20
	extraEmployeePriceMonthly = 250
)

func tierCaps(tier int, l map[string]any) map[string]any {
	if tier < enterpriseTier {
		// HR and payroll start at Enterprise, so the tiers below carry no allowance for them. One
		// left here would count as something an ERP plan does not cover.
		delete(l, "max_employees")
		delete(l, "max_departments")
	}
	switch tier {
	case goldTier:
		l["max_outlets"], l["inventory_max_warehouses"] = goldBranchLimit, goldBranchLimit
	case enterpriseTier:
		l["max_employees"] = enterpriseEmployeesIncl
		l["overage_employee_price_per_month"] = extraEmployeePriceMonthly
	}
	return l
}

func familySuiteLimits(family string, tier int) map[string]any {
	base := powerSuiteLimits(tier)
	if tier == 1 {
		// Tier 1 has no logistics or CRM, so it carries no limits for them.
		for _, k := range []string{
			"max_riders", "live_tracking_requests_per_month", "routing_requests_per_month", "overage_rider_price_per_month",
			"max_contacts", "max_leads", "max_campaigns", "max_sequences", "max_funnels",
		} {
			delete(base, k)
		}
	}
	if turns := powerSuiteChatTurnsDaily(tier); turns > 0 {
		base["chat_turns_daily"] = turns
	}
	// Every tier includes MarketFlow Starter (owner, 27 November 2026), so tier 1 carries the
	// Starter CRM limits and chat turns; higher tiers keep their own, larger values.
	base = withMarketflowStarterLimits(base)
	// Autopilot agents of the matching MarketFlow tier (psMarketflowTier); no AI credits.
	base = mergeLimits(base, psAutopilotLimits(tier))
	switch family {
	case "hosp":
		switch tier {
		case 1:
			return mergeLimits(base, map[string]any{"max_devices": 2, "max_cashiers": 3, "max_tables": 20})
		case 2:
			return mergeLimits(base, map[string]any{"max_devices": 5, "max_cashiers": 10, "max_tables": 50})
		default:
			return mergeLimits(base, map[string]any{"max_devices": -1, "max_cashiers": -1, "max_tables": -1, "max_rooms": -1, "max_conference_events": -1})
		}
	default: // duka: no tables/rooms
		delete(base, "max_tables")
		switch tier {
		case 1:
			return mergeLimits(base, map[string]any{"max_devices": 1, "max_cashiers": 2})
		case 2:
			return mergeLimits(base, map[string]any{"max_devices": 5, "max_cashiers": 10})
		default:
			return mergeLimits(base, map[string]any{"max_devices": -1, "max_cashiers": -1})
		}
	}
}

// useCaseFamilies drives the recurring, one-time and support seeds (single source of truth).
type useCaseFamily struct {
	key   string // deterministic-id namespace segment (hosp/duka/dawa)
	code  string // plan-code segment (HOSP/DUKA/DAWA)
	label string
	// useCase matches auth-api's tenant.use_case values (usecase.KnownUseCases) — lets
	// subscriptions-api's ListPlans/SubscriptionPlan.use_case filter a tenant down to
	// ONLY its own family, since all three families otherwise share service_tag="pos".
	useCase  string
	features func(tier int) []string
	// The price arrays are indexed by logical tier: 0 Lite, 1 Basic, 2 Professional, 3 Gold.
	monthly   [useCaseTierCount]float64 // monthly price
	setupFees [useCaseTierCount]float64 // onboarding and training fee on the monthly plan
	oneTime   [useCaseTierCount]float64 // buy-outright price, onboarding included
	support   [useCaseTierCount]float64 // yearly maintenance from year 2 of a licence
}

// useCaseTierCount is the number of tiers per family (Lite, Basic, Professional, Gold, Enterprise).
const useCaseTierCount = 5

// goldTier and enterpriseTier are the logical tiers of Gold and Enterprise.
const (
	goldTier       = 3
	enterpriseTier = 4
)

// Prices from the Codevertex Pricing Guide (2026-12-07) as decided by the owner on 2026-12-09:
// Gold is 6,500 in both families (Duka was 8,500); Lite onboarding is 2,500 (waived on 3+ months,
// liteSetupFeeWaiverMonths), Basic/Pro/Gold keep 5,000/10,000/20,000 (waived on 6+ months); a
// one-time licence includes onboarding and its yearly maintenance from year 2 is 20% of the
// licence price for Lite, Basic and Pro; Gold maintenance is 30,000 on a 250,000 licence.
var useCaseFamilies = []useCaseFamily{
	{
		key: "hosp", code: "HOSP", label: "Hospitality", useCase: "hospitality",
		features:  hospSuiteFeatures,
		monthly:   [useCaseTierCount]float64{1500, 2500, 4000, 6500, 8500},
		setupFees: [useCaseTierCount]float64{2500, 5000, 10000, 20000, 20000},
		oneTime:   [useCaseTierCount]float64{27000, 45000, 90000, 250000, 285000},
		support:   [useCaseTierCount]float64{5400, 9000, 18000, 30000, 45000},
	},
	{
		key: "duka", code: "DUKA", label: "Retail (Duka)", useCase: "retail",
		features:  dukaSuiteFeatures,
		monthly:   [useCaseTierCount]float64{1500, 2500, 4000, 6500, 8500},
		setupFees: [useCaseTierCount]float64{2500, 5000, 10000, 20000, 20000},
		oneTime:   [useCaseTierCount]float64{27000, 45000, 90000, 250000, 285000},
		support:   [useCaseTierCount]float64{5400, 9000, 18000, 30000, 45000},
	},
}

var useCaseTierNames = [useCaseTierCount]string{"Lite", "Basic", "Professional", "Gold", "Enterprise"}
var useCaseTierCodes = [useCaseTierCount]string{"LITE", "BASIC", "PRO", "GOLD", "ENTERPRISE"}

// legacy POS-line id namespaces — tier index → historical namespace segment. Keeping these
// preserves the plan UUIDs of the POS_HOSP_/POS_DUKA_ rows being evolved in place. Lite is new
// and takes its own segment. Gold keeps the historical "ENTERPRISE" segment, so the new Enterprise
// tier takes "SUITE_ENTERPRISE" and never collides with Gold's plan id.
var legacyTierNamespace = [useCaseTierCount]string{"LITE", "STARTER", "PRO", "ENTERPRISE", "SUITE_ENTERPRISE"}

// liteSetupFeeWaiverMonths is the upfront period that waives Lite's onboarding fee (pricing
// guide: "waived on 3+ months upfront"); other tiers use the default of 6.
const liteSetupFeeWaiverMonths = 3

// prepayFreeMonthsRule is the "pay 12 months, get 2 free" rule seeded on every monthly PowerSuite
// row (owner, 2026-12-09). The platform owner can change it per plan in the plan builder; a
// reseed puts this default back.
func prepayFreeMonthsRule() []map[string]any {
	return []map[string]any{{"type": "PREPAY_FREE_MONTHS", "min_months": 12, "free_months": 2}}
}

// useCaseTierOrder is the stored tier_order of a logical tier: Lite 1, Basic 2, Pro 4, Gold 5,
// Enterprise 6. Plus (plans_powersuite_plus.go) takes 3 between Basic and Pro.
func useCaseTierOrder(tier int) int {
	if tier <= basicTier {
		return tier + 1
	}
	return tier + 2
}

// useCasePlanMetadata is the metadata of a monthly PowerSuite row: Lite carries its shorter
// setup-fee waiver.
func useCasePlanMetadata(tier int) map[string]any {
	if tier == liteTier {
		return map[string]any{"setup_fee_waiver_min_months": liteSetupFeeWaiverMonths}
	}
	return map[string]any{}
}

// seedUseCasePowerSuitePlans upserts the recurring MONTHLY rows for every family.
func seedUseCasePowerSuitePlans(ctx context.Context, tx *ent.Tx) error {
	now := time.Now()
	for _, fam := range useCaseFamilies {
		for _, s := range useCaseSlots(fam) {
			id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("pos:%s:%s", fam.key, s.namespace)))
			planCode := fmt.Sprintf("POWERSUITE_%s_%s", fam.code, s.code)
			name := fmt.Sprintf("PowerSuite %s %s", fam.label, s.name)
			desc := fmt.Sprintf("PowerSuite %s %s: %s for %s businesses.", fam.label, s.name, suiteServicesText(s.builderTier), fam.label)
			feats, limits, meta := s.features, s.limits, s.metadata

			existing, err := tx.SubscriptionPlan.Get(ctx, id)
			if err != nil && !ent.IsNotFound(err) {
				return fmt.Errorf("lookup use-case powersuite plan %s: %w", planCode, err)
			}
			if existing != nil {
				_, err = tx.SubscriptionPlan.UpdateOneID(id).
					SetPlanCode(planCode).SetName(name).SetDescription(desc).
					SetBillingCycle("MONTHLY").SetPlanType(subscriptionplan.PlanTypeTIERED).
					SetBasePrice(s.monthly).SetSetupFee(s.setupFee).SetCurrency("KES").
					SetIsActive(true).SetIsPublic(true).
					SetTierOrder(s.tierOrder).SetFreeTrialDays(14).
					SetMetadata(meta).SetDiscountRules(prepayFreeMonthsRule()).
					SetTierLimitsJSON(limits).SetServiceTag("pos").SetUseCase(fam.useCase).SetUpdatedAt(now).Save(ctx)
			} else {
				_, err = tx.SubscriptionPlan.Create().
					SetID(id).SetPlanCode(planCode).SetName(name).SetDescription(desc).
					SetBillingCycle("MONTHLY").SetPlanType(subscriptionplan.PlanTypeTIERED).
					SetBasePrice(s.monthly).SetSetupFee(s.setupFee).SetCurrency("KES").
					SetIsActive(true).SetIsPublic(true).
					SetTierOrder(s.tierOrder).SetFreeTrialDays(14).
					SetMetadata(meta).SetDiscountRules(prepayFreeMonthsRule()).
					SetTierLimitsJSON(limits).SetServiceTag("pos").SetUseCase(fam.useCase).
					SetCreatedAt(now).SetUpdatedAt(now).Save(ctx)
			}
			if err != nil {
				return fmt.Errorf("upsert use-case powersuite plan %s: %w", planCode, err)
			}
			if err := seedPlanFeatures(ctx, tx, id, feats); err != nil {
				return fmt.Errorf("seed features for %s: %w", planCode, err)
			}
			log.Printf("  use-case powersuite plan: %s (MONTHLY, KES %.0f + %.0f setup)", name, s.monthly, s.setupFee)
		}
	}
	return nil
}
