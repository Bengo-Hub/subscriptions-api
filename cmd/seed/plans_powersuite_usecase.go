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

// ── Use-Case PowerSuite Plans (Hospitality / Duka / Dawa) ─────────────────────
//
// Authoritative spec: docs/subscription-plans/{Hospitality,Retail,Pharmacy}-Power-suite-plans.txt
// (+ the derived matrix in docs/subscription-plans/plan-feature-matrix.md).
//
// Three per-use-case PowerSuite families, each bundling POS + Inventory + Treasury +
// Ordering + Logistics + CRM + ERP across three tiers (Basic / Professional / Gold).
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
	base := []string{"contact_management", "lead_management", "basic_campaigns", "shortlinks", "profile_pages"}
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
var psMarketflowTier = map[int]int{2: 3, 3: 5}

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
func psSuiteERPBlock(tier int) []string {
	if tier < 3 {
		return nil
	}
	return psERPBlock(tier)
}

func psSuiteProjectsBlock(tier int) []string {
	if tier < 3 {
		return nil
	}
	return psProjectsBlock(tier)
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
		base = append(base, "vouchers", "reconciliation", "basic_reconciliation", "audit_trail",
			"financial_planning", "bi_reports", "escrow_management")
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

// dawaSuiteFeatures — Pharmacy family (chemists, pharmacies, dispensaries, agrovets).
// Lots & batches + expiry tracking + expiry alerts are core at EVERY tier (dispensing safety).
// Pharmacy clinical modules (prescriptions, patients, claims) unlock at tier 2 per the spec
// (tier 1 "Pharmacy → no access"); stock alerts unlock at tier 3. Stock take comes from
// psInventoryCore at every tier.
func dawaSuiteFeatures(tier int) []string {
	f := unionFeatures(psPOSCore(), psInventoryCore(), psSuiteOrderingBlock(tier), psSuiteLogisticsBlock(tier), psSuiteCRMBlock(tier), psSuiteERPBlock(tier), psSuiteProjectsBlock(tier), psTreasuryBlock(tier, true))
	f = append(f, "lots_batches", "batch_expiry_tracking", "expiry_alerts")
	if tier >= 2 {
		f = append(f,
			"prescription_management", "patient_history", "insurance_claims",
			"multi_cashier", "barcode_scanning", "storefront_banner",
			"bulk_import", "requisitions", "multi_warehouse", "inventory_multiple_images",
		)
	}
	if tier >= 3 {
		f = append(f,
			"label_printing",
			"rfqs", "procurement_contracts", "manufacturing", "fixed_assets",
			"low_stock_alerts", "stock_alerts", "report_stock_reconciliation",
		)
	}
	return withMarketflowStarter(unionFeatures(f))
}

// suiteServicesText names the services a tier opens, for the plan description.
func suiteServicesText(tier int) string {
	switch {
	case tier < 2:
		return "POS, inventory, basic books and MarketFlow Starter"
	case tier < 3:
		return "POS, inventory, books, online ordering, logistics and CRM"
	}
	return "POS, inventory, books, online ordering, logistics, CRM, ERP and projects"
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
	default: // duka, dawa — no tables/rooms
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
	useCase   string
	features  func(tier int) []string
	monthly   [3]float64 // tier 1..3 monthly price
	setupFees [3]float64 // tier 1..3 setup/installation fee (shared by recurring + one-time)
	oneTime   [3]float64 // tier 1..3 buy-outright price
	support   [3]float64 // tier 1..3 annual support price
}

var useCaseFamilies = []useCaseFamily{
	{
		key: "hosp", code: "HOSP", label: "Hospitality", useCase: "hospitality",
		features:  hospSuiteFeatures,
		monthly:   [3]float64{2500, 4000, 6500},
		setupFees: [3]float64{5000, 10000, 20000},
		oneTime:   [3]float64{45000, 90000, 150000},
		// Support re-priced 2026-09-11: capped at 25k/yr across every PowerSuite family
		// (was 9000/19000/30000) per platform-wide support-fee schedule revision.
		support: [3]float64{12000, 18000, 25000},
	},
	{
		key: "duka", code: "DUKA", label: "Retail (Duka)", useCase: "retail",
		features:  dukaSuiteFeatures,
		monthly:   [3]float64{2500, 4000, 8500},
		setupFees: [3]float64{5000, 10000, 20000},
		oneTime:   [3]float64{45000, 90000, 150000},
		support:   [3]float64{12000, 18000, 25000},
	},
	{
		key: "dawa", code: "DAWA", label: "Pharmacy (Dawa)", useCase: "pharmacy",
		features:  dawaSuiteFeatures,
		monthly:   [3]float64{1500, 3000, 6000},
		setupFees: [3]float64{5000, 10000, 20000},
		oneTime:   [3]float64{45000, 90000, 150000},
		support:   [3]float64{12000, 18000, 25000},
	},
}

var useCaseTierNames = [3]string{"Basic", "Professional", "Gold"}
var useCaseTierCodes = [3]string{"BASIC", "PRO", "GOLD"}

// legacy POS-line id namespaces — tier index → historical namespace segment. Keeping these
// preserves the plan UUIDs of the POS_HOSP_/POS_DUKA_/POS_DAWA_ rows being evolved in place.
var legacyTierNamespace = [3]string{"STARTER", "PRO", "ENTERPRISE"}

// seedUseCasePowerSuitePlans upserts the recurring MONTHLY rows for all three families.
func seedUseCasePowerSuitePlans(ctx context.Context, tx *ent.Tx) error {
	now := time.Now()
	for _, fam := range useCaseFamilies {
		for t := 0; t < 3; t++ {
			tier := t + 1
			id := uuid.NewSHA1(uuid.NameSpaceOID, []byte(fmt.Sprintf("pos:%s:%s", fam.key, legacyTierNamespace[t])))
			planCode := fmt.Sprintf("POWERSUITE_%s_%s", fam.code, useCaseTierCodes[t])
			name := fmt.Sprintf("PowerSuite %s %s", fam.label, useCaseTierNames[t])
			desc := fmt.Sprintf("PowerSuite %s tier %d: %s for %s businesses.", fam.label, tier, suiteServicesText(tier), fam.label)
			feats := fam.features(tier)
			limits := useCaseSuiteLimits(fam.key, tier)

			existing, err := tx.SubscriptionPlan.Get(ctx, id)
			if err != nil && !ent.IsNotFound(err) {
				return fmt.Errorf("lookup use-case powersuite plan %s: %w", planCode, err)
			}
			if existing != nil {
				_, err = tx.SubscriptionPlan.UpdateOneID(id).
					SetPlanCode(planCode).SetName(name).SetDescription(desc).
					SetBillingCycle("MONTHLY").SetPlanType(subscriptionplan.PlanTypeTIERED).
					SetBasePrice(fam.monthly[t]).SetSetupFee(fam.setupFees[t]).SetCurrency("KES").
					SetIsActive(true).SetIsPublic(true).
					SetTierOrder(tier).SetFreeTrialDays(14).
					SetTierLimitsJSON(limits).SetServiceTag("pos").SetUseCase(fam.useCase).SetUpdatedAt(now).Save(ctx)
			} else {
				_, err = tx.SubscriptionPlan.Create().
					SetID(id).SetPlanCode(planCode).SetName(name).SetDescription(desc).
					SetBillingCycle("MONTHLY").SetPlanType(subscriptionplan.PlanTypeTIERED).
					SetBasePrice(fam.monthly[t]).SetSetupFee(fam.setupFees[t]).SetCurrency("KES").
					SetIsActive(true).SetIsPublic(true).
					SetTierOrder(tier).SetFreeTrialDays(14).
					SetTierLimitsJSON(limits).SetServiceTag("pos").SetUseCase(fam.useCase).
					SetCreatedAt(now).SetUpdatedAt(now).Save(ctx)
			}
			if err != nil {
				return fmt.Errorf("upsert use-case powersuite plan %s: %w", planCode, err)
			}
			if err := seedPlanFeatures(ctx, tx, id, feats); err != nil {
				return fmt.Errorf("seed features for %s: %w", planCode, err)
			}
			log.Printf("  use-case powersuite plan: %s (MONTHLY, KES %.0f + %.0f setup)", name, fam.monthly[t], fam.setupFees[t])
		}
	}
	return nil
}
