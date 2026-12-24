package main

import (
	"context"
	"fmt"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/featuredefinition"
)

// catalogEntry is one row in the platform feature/limit catalog.
type catalogEntry struct {
	code       string
	service    string // service_tag
	category   string
	label      string
	kind       featuredefinition.Kind
	valueType  featuredefinition.ValueType
	metered    bool // is_rate_limited
	unit       string
	nats       string
	defaultLim *int

	// description, when set, is written to feature_definitions.description. Empty leaves the
	// stored value alone, so entries without one never wipe a description set elsewhere.
	description string
}

// described returns the entry with a description for feature_definitions.description.
func (e catalogEntry) described(d string) catalogEntry {
	e.description = d
	return e
}

func feat(code, service, category, label string) catalogEntry {
	return catalogEntry{code: code, service: service, category: category, label: label, kind: featuredefinition.KindFEATURE, valueType: featuredefinition.ValueTypeBool}
}

// lim is a capacity limit (value stored in tier_limits_json, not metered via usage events).
func lim(code, service, category, label, unit string) catalogEntry {
	return catalogEntry{code: code, service: service, category: category, label: label, kind: featuredefinition.KindLIMIT, valueType: featuredefinition.ValueTypeInt, unit: unit}
}

// meteredLim is a rate-limited quota counted via usage events on a NATS subject.
func meteredLim(code, service, category, label, unit, nats string) catalogEntry {
	e := lim(code, service, category, label, unit)
	e.metered = true
	e.nats = nats
	return e
}

// featureCatalog is the single source of truth for every feature & limit exposed
// by any service that integrates with the subscriptions-api, categorized per service.
// subscriptions-ui reads labels and descriptions from this catalog (GET feature catalog), so it
// needs no map of its own. Keep the codes in sync with the RequireFeature()/CheckLimit() keys
// used by each service gate.
var featureCatalog = mergeSharedCodes(func() []catalogEntry {
	const (
		ordering   = "ordering"
		pos        = "pos"
		inventory  = "inventory"
		treasury   = "treasury"
		logistics  = "logistics"
		erp        = "erp"
		marketflow = "marketflow"
		truload    = "truload"
		portal     = "transporter_portal"
		isp        = "isp_billing"
		projects   = "projects"
		library    = "library"
		platform   = "platform"
		hospital   = "hospital"
		etimsAPI   = "etims_api"
		maskani    = "maskani"
	)
	entries := []catalogEntry{
		// ─── Treasury / Finance ───────────────────────────────────────────────
		feat("wallet_management", treasury, "Payments & Gateways", "Digital Wallet Management"),
		feat("payment_collection", treasury, "Payments & Gateways", "Online Payment Collection"),
		feat("payment_links", treasury, "Payments & Gateways", "Shareable Payment Links"),
		// Every pay screen offers the active online gateways first, then the fallback ladder (the
		// gateway's offline paybill, then a manual M-PESA code). The platform default ladder runs
		// for everyone; this code lets a tenant change the order, the steps and the standalone code.
		feat("payment_fallback_ladder", treasury, "Payments & Gateways", "Payment Fallback Ladder").
			described("Pay screens offer your online gateways first, then fall back to the gateway's offline paybill and a manual M-PESA code. Lets the business set its own order and steps."),
		// Every plan but tier 1 PowerSuite holds this (planIntegrationFeatures), so it must not open Books.
		feat("paystack_integration", platform, "Payments & Gateways", "Paystack Gateway"),
		feat("mpesa_integration", treasury, "Payments & Gateways", "M-Pesa Integration (Daraja or PayHero)"),
		// Every plan holding mpesa_integration gets this too (sasapayCompanion in integration_features.go).
		feat("sasapay_integration", treasury, "Payments & Gateways", "SasaPay Gateway (own merchant account)"),
		feat("multi_currency", treasury, "Payments & Gateways", "Multi-Currency Support"),
		feat("bulk_payouts", treasury, "Payments & Gateways", "Bulk Payouts"),
		feat("escrow_management", treasury, "Payments & Gateways", "Escrow Management"),
		feat("payout_schedules", treasury, "Payments & Gateways", "Automated Payout Schedules"),
		feat("equity_payouts", treasury, "Payments & Gateways", "Equity & Royalty Payouts"),
		feat("invoice_generation", treasury, "Accounting", "Invoice & Quotation Generation"),
		feat("transaction_reports", treasury, "Accounting", "Transaction Reports"),
		feat("basic_reconciliation", treasury, "Accounting", "Basic Bank Reconciliation"),
		feat("reconciliation", treasury, "Accounting", "Full Bank Reconciliation"),
		feat("ar_tracking", treasury, "Accounting", "Accounts Receivable (AR) Tracking"),
		feat("ap_tracking", treasury, "Accounting", "Accounts Payable (AP) Tracking"),
		feat("ledger_posting", treasury, "Accounting", "Double-Entry Ledger Posting"),
		feat("tax_codes", treasury, "Accounting", "Tax Code Management (VAT/EAC)"),
		feat("etims_integration", treasury, "Accounting", "KRA eTIMS Integration"),
		// Planning (13-week cash forecast, rolling forecast, scenarios) and the BI decision
		// reports (budget vs actual, cost-center/project P&L, runway, trends, working capital,
		// tax calendar). Treasury budgets gate on the ERP "budgeting" code or treasury_budgets.
		feat("financial_planning", treasury, "Accounting", "Financial Planning & Cash Forecasting"),
		// Treasury budgets on a treasury-only plan. ERP plans open the same screens with the ERP
		// "budgeting" code; a treasury plan cannot carry that code, or the token would open ERP.
		feat("treasury_budgets", treasury, "Accounting", "Budgets (Treasury)"),
		feat("bi_reports", treasury, "Accounting", "Business Intelligence Reports"),
		// Standalone external eTIMS API product (ETIMS_API_BASIC/GROWTH/SCALE plans, service_tag
		// "etims_api") -- distinct from etims_integration above (bundled feature onboarded tenants
		// already get on their regular treasury/POS plan) and kept under its own catalog service
		// tag (not treasury) so plan<->catalog tier-limit validation lines up with the plan's own
		// service_tag, even though treasury-api is what actually enforces/reports it.
		feat("etims_api_access", etimsAPI, "Accounting", "eTIMS API Access (external)"),
		// Display-only legacy per-transaction framing — no longer the enforcement mechanism (see
		// included_tokens/token_price_kes below), kept only so existing UI copy referencing
		// "included transactions" still resolves against the catalog.
		lim("etims_transactions_per_month", etimsAPI, "Limits", "eTIMS API Transactions (reference)", "/ month"),
		lim("overage_etims_price_per_100_month", etimsAPI, "Overage", "eTIMS API Overage (per 100, reference)", "KES / month"),
		// Authoritative prepaid token-bucket figures (billing/token_wallet.go +
		// billing/api_token_costs.go) — included_tokens is the monthly grant credited to the
		// ApiTokenWallet each renewal (accumulates, never expires); token_price_kes is the KES
		// price per token on a self-serve top-up. NOT usage-event-metered (plain lim, not
		// meteredLim): consumption is tracked via ApiTokenTransaction, not usage_events.
		lim("included_tokens", etimsAPI, "Limits", "eTIMS API Included Tokens", "tokens / month"),
		lim("token_price_kes", etimsAPI, "Overage", "eTIMS API Token Price", "KES / token"),
		// Enforced by treasury-api's external API rate-limit middleware (resolved via
		// subscriptions-api's GET /tenants/{id}/rate-limit, see internal/http/handlers/rate_limit.go)
		// -- not metered via usage events, it's a hard per-minute ceiling, not a monthly quota.
		lim("api_requests_per_minute", etimsAPI, "Limits", "API Requests", "/ minute"),
		feat("customer_management", treasury, "Accounting", "Customer Ledger"),
		feat("vendor_management", treasury, "Accounting", "Vendor Management"),
		// Module-granular codes for the use-case PowerSuite tiers: Sales & Invoicing splits
		// (quotations tier 1, invoices/credit notes tier 2), accounting vouchers (tier 3),
		// the approvals module (tier 2+) and the smart tax & compliance dashboard card.
		feat("quotations", treasury, "Accounting", "Quotations & Estimates"),
		feat("credit_notes", treasury, "Accounting", "Credit Notes"),
		feat("vouchers", treasury, "Accounting", "Payment & Journal Vouchers"),
		feat("treasury_approvals", treasury, "Accounting", "Approval Workflows (Treasury)"),
		feat("smart_tax_compliance", treasury, "Accounting", "Smart Tax & Compliance Advisor"),
		lim("max_wallets", treasury, "Limits", "Digital Wallets", ""),
		lim("max_payment_links", treasury, "Limits", "Payment Links", ""),
		lim("max_currencies", treasury, "Limits", "Currencies", ""),
		lim("max_bulk_payout_rows", treasury, "Limits", "Bulk Payout Rows", ""),
		meteredLim("max_transactions_per_month", treasury, "Limits", "Payment Transactions", "/ month", "pos.sale.finalized"),

		// ─── Ordering ─────────────────────────────────────────────────────────
		feat("online_ordering", ordering, "Ordering", "Online Ordering Storefront"),
		feat("rider_app", ordering, "Ordering", "Rider Mobile App"),
		feat("admin_dashboard", ordering, "Ordering", "Admin Dashboard"),
		feat("delivery_zones", ordering, "Ordering", "Delivery Zone & Fee Management"),
		feat("scheduled_delivery", ordering, "Ordering", "Scheduled / Timed Deliveries"),
		feat("promo_codes", ordering, "Ordering", "Promo Codes & Discounts"),
		feat("group_ordering", ordering, "Ordering", "Group & Collaborative Orders"),
		feat("loyalty_program", ordering, "Ordering", "Loyalty Points Program"),
		feat("wallet", ordering, "Ordering", "Customer Wallet Balance"),
		feat("custom_domain", ordering, "Ordering", "Custom Domain"),
		feat("multi_outlet", ordering, "Ordering", "Multi-Outlet / Branch Management"),
		feat("pos_integration", ordering, "Ordering", "POS ↔ Online Order Integration"),
		feat("hotel_module", ordering, "Ordering", "Hotel & Hospitality Module"),
		feat("route_optimization", ordering, "Ordering", "Route Optimization"),
		feat("api_webhooks", ordering, "Ordering", "API & Outbound Webhook Events"),
		feat("white_labeling", ordering, "Ordering", "White-Label Storefront"),
		feat("basic_inventory_access", platform, "Cross-Service Access", "Basic Inventory Access"),
		feat("basic_logistics_access", platform, "Cross-Service Access", "Basic Logistics Access"),
		feat("basic_treasury_access", platform, "Cross-Service Access", "Basic Treasury Access"),
		lim("max_admins", ordering, "Limits", "Admins", ""),
		lim("max_staff", ordering, "Limits", "Staff Members", ""),
		lim("max_outlets", ordering, "Limits", "Outlets / Branches", ""),
		meteredLim("max_orders_per_month", ordering, "Limits", "Max Orders", "/ month", "ordering.order.created"),
		meteredLim("webhook_calls_per_month", ordering, "Limits", "Webhook Calls", "/ month", "ordering.webhook.dispatched"),
		meteredLim("email_notifications_per_month", ordering, "Limits", "Emails", "/ month", "notifications.email.sent"),
		lim("overage_rider_price_per_month", ordering, "Overage", "Extra Rider Overage", "KES / rider / month"),
		lim("overage_orders_price_per_100_month", ordering, "Overage", "Orders Overage (per 100)", "KES / month"),
		// Bundle (POWERSUITE_*) overage pricing — stored in tier_limits_json alongside caps.
		lim("overage_transactions_price_per_100_month", treasury, "Overage", "Transactions Overage (per 100)", "KES / month"),

		// ─── POS ──────────────────────────────────────────────────────────────
		feat("pos_terminal", pos, "POS", "POS Terminal Software"),
		feat("order_management", pos, "POS", "Order Management"),
		feat("receipt_printing", pos, "POS", "Receipt Printing"),
		feat("daily_reports", pos, "POS", "Daily Reports & Till Closure"),
		feat("shift_reports", pos, "POS", "Shift Reports"),
		feat("table_management", pos, "POS", "Table & Floor Management"),
		feat("kds", pos, "POS", "Kitchen Display System (KDS)"),
		feat("offline_sync", pos, "POS", "Offline Mode & Auto-Sync"),
		feat("multi_cashier", pos, "POS", "Multi-Cashier Support"),
		feat("mpesa_pos", pos, "POS", "M-Pesa POS Payments"),
		feat("happy_hour", pos, "POS", "Happy Hour Pricing"),
		feat("conference_events", pos, "POS", "Conference & Events Module"),
		// Bookable-space management (co-working desks, meeting/conference rooms sold from the
		// till) — lighter-weight than hotel_module; granted Pro+ on hospitality plans.
		feat("facility_booking", pos, "POS", "Facility & Space Booking"),
		// Retail till features already gated by pos-ui nav (subFeature) and pos-api — were
		// previously uncatalogued (fail-open in the tier-aware UI gate).
		feat("layaway", pos, "POS", "Layaway / Deposit Sales"),
		feat("commissions", pos, "POS", "Staff Sales Commissions"),
		// Storefront marketing banner (Discounts → "Show on storefront"): surfaces a promotion
		// as a banner on the customer-facing ordering storefront. Pro/Gold PowerSuite only —
		// see plans_powersuite_usecase.go's tier>=2 blocks.
		feat("storefront_banner", pos, "POS", "Storefront Promotions Banner"),
		// Add-on feature (2026-09-06 pricing/tiering audit, .claude/plans/
		// pricing-multibranch-batch-flashsale-audit-and-plan-2026-09-06.md): timed, countdown-driven
		// storefront markdowns (Jumia-style flash sales). Deliberately NOT included in any
		// plans_powersuite_usecase.go tier — only reachable via a platform-admin TenantFeatureGrant.
		feat("flash_sale", pos, "Pricing", "Flash-Sale Timed Discounts (add-on)"),
		// Pharmacy features served by pos-api. No plan grants them since the Dawa family was
		// deleted (2026-12-09, pharmacies use Afya Chemist); kept so existing gate codes resolve.
		feat("prescription_management", pos, "Pharmacy", "Prescription Management & Dispensing"),
		feat("patient_history", pos, "Pharmacy", "Patient History & Records"),
		feat("insurance_claims", pos, "Pharmacy", "Insurance Claims (NHIF / Private)"),
		feat("label_printing", pos, "Pharmacy", "Dispensing Label Printing"),
		lim("max_devices", pos, "Limits", "POS Devices", ""),
		lim("max_cashiers", pos, "Limits", "Cashiers", ""),
		lim("max_tables", pos, "Limits", "Tables", ""),
		lim("max_rooms", pos, "Limits", "Hotel Rooms", ""),
		lim("max_conference_events", pos, "Limits", "Conference Events", ""),

		// ─── Inventory ────────────────────────────────────────────────────────
		feat("stock_tracking", inventory, "Inventory", "Real-Time Stock Tracking"),
		feat("low_stock_alerts", inventory, "Inventory", "Low-Stock Alerts"),
		feat("purchase_orders", inventory, "Inventory", "Purchase Orders & GRN"),
		// The price guard itself always runs on PO create, PO amend and goods receipt (it protects
		// the books); this code unlocks the tenant's own warn and block factors (settings bag
		// price_guard).
		feat("purchase_price_guard", inventory, "Procurement", "Purchase Price Guard").
			described("Checks order and receipt prices against the current cost per stock unit, refuses impossible units and prices and asks for a reason on a large jump. Lets the business set its own warning and blocking thresholds."),
		// Inventory owns the switch and the receiving dialog; treasury pays the bill it raises for
		// the receipt through the normal bill payment path.
		feat("receipt_auto_settle", inventory, "Procurement", "Pay Suppliers on Receipt").
			described("Record the cash, M-PESA or bank payment made to the supplier when goods arrive, on the goods receipt. Treasury pays the supplier bill for that receipt automatically."),
		feat("basic_reports", inventory, "Inventory", "Basic Inventory Reports"),
		feat("multi_warehouse", inventory, "Inventory", "Multi-Warehouse Management"),
		feat("batch_expiry_tracking", inventory, "Inventory", "Batch & Expiry Tracking (FIFO)"),
		feat("supplier_portal", inventory, "Inventory", "Supplier Portal"),
		feat("barcode_scanning", inventory, "Inventory", "Barcode / QR Scanning"),
		feat("bulk_import", inventory, "Inventory", "Bulk CSV Import"),
		// Multi-image catalog: unlocks attaching more than one image per product (the first
		// image is always allowed). Paired with the inventory_max_images_per_item cap below.
		feat("inventory_multiple_images", inventory, "Inventory", "Multiple Product Images"),
		// Module-granular codes for the use-case PowerSuite tiers (docs/subscription-plans/*):
		// warehouse sub-modules, procurement stages, manufacturing, events, assets, warranties,
		// per-report gating and alert settings toggles.
		feat("stock_take", inventory, "Inventory", "Stock Take / Cycle Counts"),
		feat("lots_batches", inventory, "Inventory", "Lots & Batches"),
		feat("stock_transfers", inventory, "Inventory", "Inter-Warehouse Transfers"),
		feat("rfqs", inventory, "Procurement", "RFQs (Request for Quotation)"),
		feat("requisitions", inventory, "Procurement", "Purchase Requisitions"),
		feat("procurement_contracts", inventory, "Procurement", "Supplier Contracts"),
		feat("manufacturing", inventory, "Manufacturing", "Manufacturing & Production Batches"),
		feat("events_module", inventory, "Events", "Events & Banqueting"),
		feat("fixed_assets", inventory, "Assets", "Fixed Assets Register"),
		feat("warranties", inventory, "Assets", "Warranty Management (Retail)"),
		feat("report_stock_reconciliation", inventory, "Reports", "Stock Reconciliation Report"),
		feat("report_menu_engineering", inventory, "Reports", "Menu Engineering Report"),
		feat("report_food_cost_variance", inventory, "Reports", "Food Cost Variance Report"),
		feat("stock_alerts", inventory, "Alerts", "Low-Stock Alert Settings"),
		feat("expiry_alerts", inventory, "Alerts", "Expiry Alert Settings"),
		// Add-on features (2026-09-06 pricing/tiering audit, .claude/plans/
		// pricing-multibranch-batch-flashsale-audit-and-plan-2026-09-06.md): deliberately NOT
		// included in any plans_powersuite_usecase.go tier for any family. Only reachable via a
		// platform-admin TenantFeatureGrant (Phase 0 of that plan) — a tenant only sees the
		// matching TenantInventoryConfig settings toggle once granted.
		feat("multi_branch_pricing", inventory, "Pricing", "Per-Branch/Outlet Pricing (add-on)"),
		feat("batch_period_pricing", inventory, "Pricing", "Stock-Age / Batch Markdown Pricing (add-on)"),
		lim("inventory_max_images_per_item", inventory, "Limits", "Images per Product", ""),
		lim("max_warehouses", inventory, "Limits", "Warehouses", ""),
		lim("max_suppliers", inventory, "Limits", "Suppliers", ""),
		meteredLim("inventory_max_sku", inventory, "Limits", "SKUs", "", "inventory.product.created"),
		meteredLim("inventory_max_warehouses", inventory, "Limits", "Warehouses (metered)", "", "inventory.warehouse.created"),

		// ─── Logistics ────────────────────────────────────────────────────────
		feat("rider_management", logistics, "Logistics", "Rider Fleet Management"),
		feat("delivery_assignment", logistics, "Logistics", "Delivery Task Assignment"),
		feat("live_tracking", logistics, "Logistics", "Live GPS Rider Tracking"),
		feat("basic_dispatch", logistics, "Logistics", "Dispatch Management"),
		feat("route_optimisation", logistics, "Logistics", "Route Optimisation (Valhalla)"),
		feat("driver_analytics", logistics, "Logistics", "Driver Performance Analytics"),
		feat("performance_reports", logistics, "Logistics", "Fleet Performance Reports"),
		feat("auto_dispatch", logistics, "Logistics", "Auto-assign Nearest Rider"),
		feat("rider_shifts", logistics, "Logistics", "Rider Shift Scheduling"),
		feat("rider_payouts", logistics, "Logistics", "Rider Earnings Statements & Payouts"),
		// Thin reference into logistics-api's Task/PricingRule — no new dispatch engine, see
		// hospital-api/docs/integrations.md §2A. Hospital tier only (plans_hospital.go).
		feat("ambulance_dispatch", logistics, "Logistics", "Ambulance & Emergency Dispatch"),
		lim("max_riders", logistics, "Limits", "Riders", ""),
		meteredLim("live_tracking_requests_per_month", logistics, "Limits", "Live Tracking Requests", "/ month", "logistics.task.eta_updated"),
		meteredLim("routing_requests_per_month", logistics, "Limits", "Route Calculations", "/ month", ""),

		// ─── Hospital / Codevertex Afya (hospital-service) ────────────────────
		// See plans_hospital.go + CODEVERTEX AFRICA HOSPITAL MANAGEMENT SYSTEMS PRICING
		// MODEL.md. Cross-service features (insurance_claims, stock_take, lots_batches,
		// asset_management, multi_department, hr_management, payroll, etc.) are declared
		// under their owning service above and reused as-is — not duplicated here.
		feat("patient_records", hospital, "Clinical", "Patient Records (EMR)"),
		feat("reception_queuing", hospital, "Clinical", "Reception & Queuing"),
		feat("consultation", hospital, "Clinical", "Consultation"),
		feat("triage", hospital, "Clinical", "Triage"),
		feat("pharmacy_dispensing", hospital, "Clinical", "Pharmacy Dispensing & OTC Sale"),
		feat("billing", hospital, "Clinical", "Billing & Cashier"),
		feat("lab_requests_basic", hospital, "Clinical", "Basic Referred-Out Lab Requests"),
		feat("in_house_lab", hospital, "Clinical", "In-House Laboratory (Full Catalogue)"),
		feat("inpatient_module", hospital, "Clinical", "Inpatient Management (Ward/Bed/Admission)"),
		feat("controlled_substance_register", hospital, "Clinical", "Controlled-Substance Dispensing Register"),
		feat("diagnosis_lab_catalogues", hospital, "Clinical", "Diagnosis & Lab-Test Catalogues"),
		feat("discharge_summaries", hospital, "Clinical", "Discharge Summaries"),
		feat("theatre_module", hospital, "Clinical", "Theatre / Operating Room Scheduling"),
		feat("maternity_module", hospital, "Clinical", "Maternity Management"),
		feat("morgue_module", hospital, "Clinical", "Morgue Management"),
		feat("specialized_programmes", hospital, "Clinical", "Specialized Programmes (ANC/PNC/ART/TB/Immunization)"),
		feat("multi_branch", hospital, "Operations", "Multi-Branch Consolidated Reporting"),
		feat("taifa_care_dedicated_onboarding", hospital, "Compliance", "Dedicated Taifa Care HMIS Onboarding"),
		feat("khis_dhis2_reporting", hospital, "Compliance", "KHIS/DHIS2 Aggregate Reporting (ADX)"),
		lim("max_patients_per_day", hospital, "Limits", "Patients per Day", ""),
		lim("max_branches", hospital, "Limits", "Branches", ""),

		// ─── Maskani (property platform) ──────────────────────────────────────
		// See plans_maskani.go. Module switches checked by maskani-api's module gate
		// (settings.FeatureCode = "maskani_" + module). Budgets, approvals, BI, API access and
		// the rest of the tier differences reuse the ERP and treasury codes above.
		feat("maskani_properties", maskani, "Register", "Properties, Units and Parties"),
		feat("maskani_billing", maskani, "Money", "Service Charge Billing and Collections"),
		feat("maskani_utilities", maskani, "Money", "Water Meters and Utility Billing"),
		feat("maskani_sales", maskani, "Money", "Unit Sales and Instalments"),
		feat("maskani_estate", maskani, "Operations", "Estate Management"),
		feat("maskani_maintenance", maskani, "Operations", "Work Orders and Maintenance"),
		feat("maskani_providers", maskani, "Operations", "Service Providers and Vendor Documents"),
		feat("maskani_gate", maskani, "Security", "Gate, Visitor Passes and Incidents"),
		feat("maskani_staff", maskani, "Operations", "Estate Staff"),
		feat("maskani_communication", maskani, "Communication", "Notices and Owner Portal"),
		feat("maskani_leasing", maskani, "Money", "Leasing and Rent (later release)"),
		feat("maskani_commercial", maskani, "Money", "Commercial Leases (later release)"),
		feat("maskani_portfolios", maskani, "Operations", "Landlord Portfolios (later release)"),
		feat("maskani_marketplace", maskani, "Marketplace", "Marketplace Listings (later release)"),
		lim("max_units", maskani, "Limits", "Units under Management", ""),

		// ─── ERP ──────────────────────────────────────────────────────────────
		feat("hr_management", erp, "ERP", "HR Management"),
		feat("payroll", erp, "ERP", "Payroll Processing"),
		feat("basic_procurement", erp, "ERP", "Purchase Requisitions"),
		feat("leave_management", erp, "ERP", "Leave Management"),
		feat("asset_management", erp, "ERP", "Asset Management"),
		feat("budgeting", erp, "ERP", "Budget Planning"),
		feat("advanced_reports", erp, "ERP", "Advanced Reporting"),
		feat("multi_department", erp, "ERP", "Multi-Department Structure"),
		feat("approval_workflows", erp, "ERP", "Approval Workflows"),
		feat("custom_workflows", erp, "ERP", "Custom Workflows"),
		// Staff take goods on credit/layaway at POS and repay via payroll deductions
		// (POS↔ERP staff-purchase recoverable). Top-tier only.
		feat("staff_fund_from_salary", erp, "ERP", "Staff Fund-from-Salary Credit"),
		// HRM sub-module codes for the use-case PowerSuite tiers: bundle tier 2 grants
		// hr_management + attendance (employee sync) WITHOUT payroll/appraisals/recruitment/
		// training; tier 3 grants everything.
		feat("attendance", erp, "ERP", "Attendance & Time Tracking"),
		feat("appraisals", erp, "ERP", "Appraisals & Performance"),
		feat("recruitment", erp, "ERP", "Recruitment"),
		feat("training", erp, "ERP", "Training Management"),
		// Public share links (link-only access, expiring) and Word export for contracts,
		// employee documents and document templates. Templates and contracts themselves are
		// core HR and never plan-gated; only sharing and Word export are.
		feat("document_sharing", erp, "ERP", "Document Share Links & Word Export"),
		lim("max_employees", erp, "Limits", "Employees", ""),
		// Each employee above max_employees is billed monthly (owner, 9 December 2026; metering is C35).
		lim("overage_employee_price_per_month", erp, "Overage", "Extra Employee Overage", "KES / employee / month"),
		lim("max_departments", erp, "Limits", "Departments", ""),
		lim("max_payroll_runs_per_month", erp, "Limits", "Payroll Runs", "/ month"),

		// ─── MarketFlow (CRM & Marketing) ─────────────────────────────────────
		feat("contact_management", marketflow, "CRM", "CRM Contact Management"),
		// Birthdays on contacts (owner, 2026-12-15): granted with contact_management on every plan.
		feat("crm_birthdays", marketflow, "CRM", "Contact Birthdays"),
		// Year in Review (owner, 2026-12-24): the business's own recap is on every plan through
		// universalFeatures; the customer sends come with contact_management (seedPlanFeatures).
		feat("year_recap", marketflow, "Insights", "Year in Review (owner and staff)").
			described("The business and staff year in review in every app: totals, best days, top sellers. On every plan."),
		feat("customer_year_recap", marketflow, "Insights", "Customer Year in Review sends").
			described("Send each consented customer, guest, host or resident their own year in review by email, SMS or WhatsApp. Uses message credits."),
		feat("lead_management", marketflow, "CRM", "Lead Management"),
		feat("deal_pipeline", marketflow, "CRM", "Sales Deal Pipeline"),
		feat("lead_scoring", marketflow, "CRM", "AI Lead Scoring"),
		feat("basic_campaigns", marketflow, "Marketing", "Email & SMS Campaigns"),
		feat("unlimited_campaigns", marketflow, "Marketing", "Unlimited Campaigns"),
		feat("landing_pages", marketflow, "Marketing", "Landing Pages"),
		feat("email_sequences", marketflow, "Marketing", "Email Drip Sequences"),
		feat("funnel_builder", marketflow, "Marketing", "Marketing Funnel Builder"),
		// Sprint 18: boosting an approved video on the client's own Meta ad account without the
		// per-launch credit charge (ad money always goes from the client to Meta).
		feat("paid_ads_launch", marketflow, "Marketing", "Paid Ads Launch (own Meta ad account)"),
		feat("automation_workflows", marketflow, "Marketing", "Marketing Automation Workflows"),
		feat("ai_chat_agent", marketflow, "Marketing", "AI Chat Agent (RAG-powered)"),
		feat("whatsapp_integration", marketflow, "Marketing", "WhatsApp Business Integration"),
		feat("storefront", marketflow, "Marketing", "Business Storefront"),
		feat("shortlinks", marketflow, "Marketing", "Branded URL Shortlinks"),
		feat("profile_pages", marketflow, "Marketing", "Public Business Profile Pages"),
		feat("testimonials", marketflow, "Marketing", "Testimonials & Reviews"),
		feat("ticketing", marketflow, "Support", "Helpdesk Ticketing"),
		feat("helpdesk", marketflow, "Support", "Helpdesk Portal"),
		feat("sla_policies", marketflow, "Support", "SLA Policies"),
		feat("knowledge_base", marketflow, "Support", "Knowledge Base"),
		feat("white_label", marketflow, "Support", "White Label"),
		feat("dedicated_account_manager", marketflow, "Support", "Dedicated Account Manager"),
		// AI Studio outputs (2026-11-11): the codes marketflow-ai's registry checks before it
		// quotes a Creative Plan; without them a tenant on a plan could make no AI ad at all.
		feat("ai_static_ads", marketflow, "AI Studio", "AI Poster and Static Ads"),
		feat("ai_video_template", marketflow, "AI Studio", "AI Template Video Ads"),
		feat("ai_video_presenter", marketflow, "AI Studio", "AI Presenter Videos"),
		feat("ai_video_presenter_premium", marketflow, "AI Studio", "Premium AI Presenter Videos"),
		feat("ai_video_cinematic", marketflow, "AI Studio", "Cinematic AI Videos"),
		feat("ai_video_cinematic_premium", marketflow, "AI Studio", "Premium Cinematic AI Videos"),
		lim("max_contacts", marketflow, "Limits", "CRM Contacts", ""),
		lim("max_leads", marketflow, "Limits", "CRM Leads", ""),
		lim("max_campaigns", marketflow, "Limits", "Campaigns", ""),
		lim("max_sequences", marketflow, "Limits", "Email Sequences", ""),
		lim("max_funnels", marketflow, "Limits", "Marketing Funnels", ""),
		lim("max_integrations", marketflow, "Limits", "Third-Party Integrations", ""),
		lim("max_tickets", marketflow, "Limits", "Support Tickets", ""),
		lim("max_agents", marketflow, "Limits", "Support Agents", ""),
		meteredLim("ai_credits_monthly", marketflow, "Limits", "AI Chat Credits", "/ month", ""),
		// Free chat turns a day before a chat turn costs credits (marketflow-ai chatallowance).
		lim("chat_turns_daily", marketflow, "Limits", "Free Chat Turns", "/ day"),
		// Pro and up: the business's own domain for its MarketFlow page and funnels (domains are
		// managed centrally in SSO).
		feat("marketflow_custom_domain", marketflow, "Marketing", "Custom Domain for Pages and Funnels"),
		// Autopilot (owner, 2026-11-14): agents that draft ads on a schedule inside the limits the
		// owner sets. Lite and up get the agents; Pro and Business may also auto-publish after a
		// veto window (marketflow-api custom_agents.AutoPublishFeature, read strictly).
		feat("marketflow_autopilot", marketflow, "AI Studio", "Autopilot Agents").
			described("Agents that draft ads on a schedule for the offerings you choose, inside the budget and credit limits you set. Each draft waits for your approval."),
		feat("autopilot_auto_publish", marketflow, "AI Studio", "Autopilot Auto-Publish").
			described("Autopilot publishes a draft on its own after a veto window (4 hours by default) unless you stop it. Needs the Autopilot terms accepted."),
		lim("max_autopilot_agents", marketflow, "Limits", "Autopilot Agents", "").
			described("How many Autopilot agents the business can run at once. -1 is unlimited."),
		// Ad optimisations by tier (owner, 2026-12-01; marketflow-api internal/platform/adtier).
		feat("ads_auto_optimise", marketflow, "Ads", "Automatic Ad Improvements").
			described("Google, Meta and TikTok make extra versions of your ads (enhanced videos and images, Advantage+ creative, Smart Creative), MarketFlow fills your Google asset groups with headlines, descriptions and search themes and applies Google's free suggestions."),
		feat("ads_google_images", marketflow, "Ads", "Google-made Images in Brand Images").
			described("Pictures Google makes for your campaigns are copied into your Brand images, tagged Made by Google."),
		feat("ads_asset_uploads", marketflow, "Ads", "Video Uploads for Google Ads").
			described("One Approve uploads your approved Studio videos to your YouTube channel (unlisted) and adds them to your asset groups, up to 15 per group."),
		feat("ads_cross_share", marketflow, "Ads", "Share Google-made Images with Meta and TikTok").
			described("Pictures Google made for your campaigns are used in your next Meta and TikTok ads and posts."),
		feat("ads_crm_signals", marketflow, "Ads", "Audience Signals from Your CRM").
			described("Your leads' interests and your won deals become an audience signal on your Google campaigns."),
		feat("ads_check_now", marketflow, "Ads", "Check Now").
			described("Run the ad checks and retry refused changes at any time instead of waiting for the daily run."),
		// Meta dynamic creative (owner, 2026-12-08): Growth and up; marketflow-api adsmanager.
		feat("marketflow_dynamic_creative", marketflow, "Ads", "Test My Hooks and Videos").
			described("One Meta website ad mixes your hooks and videos, Meta shows the best mix to each person, and MarketFlow reads back which hook and video won so your next ads start from it. Needs your Meta pixel."),
		lim("max_library_files", marketflow, "Limits", "Kept Files", "").
			described("How many files you can keep: Brand images plus approved Studio videos and posters."),
		lim("max_library_mb", marketflow, "Limits", "Kept Storage", "MB").
			described("How much space your kept files may take, in megabytes."),
		lim("uploads_daily", marketflow, "Limits", "Uploads a Day", "/ day").
			described("How many files you can add to your library each day."),
		// Studio tools by tier (owner, 2026-12-03; marketflow-api creative studio gates).
		feat("marketflow_ad_remix", marketflow, "AI Studio", "Remix an Ad").
			described("Make your own version of an ad you liked: the Studio keeps the idea and uses your brand, product and words. How many a month is ad_remix_monthly."),
		lim("ad_remix_monthly", marketflow, "Limits", "Ad Remixes", "/ month").
			described("How many ads you can remix each month. -1 is unlimited."),
		// "Made for you today" prompts (owner, 2026-12-04, plan item 55; no feature code).
		lim("today_prompts_daily", marketflow, "Limits", "Prompts Made for You", "/ day").
			described("How many video or poster ideas the team writes for you each day."),
		feat("marketflow_ad_tactics", marketflow, "AI Studio", "Ad Tactics").
			described("Pick a proven ad tactic (problem and fix, before and after, a customer's story and more) for a video or poster."),
		feat("marketflow_teaser_series", marketflow, "AI Studio", "Teaser Series").
			described("Plan a short series of teaser posts that build up to a launch or offer, each one ready to make in the Studio."),
		// Story series (owner, 2026-12-05): episodic mini-drama ads with recurring characters, Growth and up.
		feat("marketflow_story_series", marketflow, "AI Studio", "Story Series").
			described("Make a short series of drama-style video ads with the same characters in every episode, each one ending on a cliffhanger. How many episodes a month is story_episodes_monthly."),
		lim("story_episodes_monthly", marketflow, "Limits", "Story Episodes", "/ month").
			described("How many story series episodes you can make each month. -1 is unlimited."),
		feat("marketflow_story_ideas", marketflow, "AI Studio", "Story Ideas Made for You").
			described("Ready-made story series ideas for your business, written by your marketing team from your brand and market; one tap fills in the whole series."),
		feat("marketflow_ai_pictures", marketflow, "AI Studio", "Make Pictures with AI").
			described("Make new pictures of your product or service with AI for your posts and posters."),
		feat("marketflow_upload_posting", marketflow, "AI Studio", "Post Your Own Uploads").
			described("Post a video or poster you made yourself with the same captions, hashtags and best times as a Studio ad, at no AI credit cost. Without it each platform costs AI credits."),

		// Search Console and Google Business Profile (owner, 2026-12-07, marketflow decision 272).
		feat("marketflow_search_insights", marketflow, "Search", "Google Search Results").
			described("See the searches that bring people to your page and funnels, from Google Search Console."),
		feat("marketflow_gbp_posts", marketflow, "Search", "Google Business Profile Posts").
			described("Post your approved updates, offers and events to your Google Business Profile with your booking or shop link."),
		feat("marketflow_review_autoreply", marketflow, "Search", "Automatic Google Review Replies").
			described("Your assistant answers 4 and 5 star Google reviews for you; lower ratings wait for you and open a follow-up."),
		feat("marketflow_profile_autosync", marketflow, "Search", "Business Profile Auto Sync").
			described("Keep your Google Business Profile hours, phone, website and services in step with MarketFlow without approving each change."),
		feat("marketflow_search_terms_ads", marketflow, "Search", "Search Terms in Your Ads").
			described("The searches people already use to find you become search themes, page ideas and ad text."),

		// ─── TruLoad (Weighbridge) ────────────────────────────────────────────
		feat("commercial_weighing", truload, "Weighbridge", "Commercial Weighing"),
		feat("enforcement_weighing", truload, "Weighbridge", "Enforcement Weighing"),
		feat("cargo_types", truload, "Weighbridge", "Cargo Type Management"),
		feat("tare_management", truload, "Weighbridge", "Tare Weight Management"),
		feat("tolerance_settings", truload, "Weighbridge", "Tolerance Settings"),
		feat("prosecution", truload, "Weighbridge", "Overload Prosecution"),
		feat("case_management", truload, "Weighbridge", "Case Management"),
		feat("invoicing", truload, "Weighbridge", "Weighbridge Invoicing"),
		feat("reporting", truload, "Weighbridge", "Weighbridge Reporting"),
		feat("transporter_portal", truload, "Weighbridge", "Transporter Portal Access"),
		lim("max_stations", truload, "Limits", "Weighbridge Stations", ""),
		lim("max_sites", truload, "Limits", "Weighbridge Sites", ""),
		meteredLim("max_weighings_month", truload, "Limits", "Weighings", "/ month", "truload.weighing.created"),

		// ─── Transporter Portal ───────────────────────────────────────────────
		feat("portal_access", portal, "Transporter Portal", "Transporter Portal Access"),
		feat("ticket_download", portal, "Transporter Portal", "Weight Ticket Downloads (PDF)"),
		feat("email_notifications", portal, "Transporter Portal", "Email Notifications"),
		feat("multi_site_access", portal, "Transporter Portal", "Cross-Site (Multi-Tenant) History"),
		feat("data_export", portal, "Transporter Portal", "CSV / Bulk Data Export"),
		feat("driver_reports", portal, "Transporter Portal", "Driver Trip Reports"),
		feat("vehicle_trends", portal, "Transporter Portal", "Vehicle Utilisation Trends"),
		feat("consignment_tracking", portal, "Transporter Portal", "Consignment Tracking"),
		feat("analytics", portal, "Transporter Portal", "Advanced Fleet Analytics"),
		lim("history_days", portal, "Limits", "Ticket History", "days"),

		// ─── ISP Billing (hotspot + PPPoE; modeled on Centipid) ───────────────
		feat("hotspot_management", isp, "ISP", "Hotspot Management"),
		feat("pppoe_management", isp, "ISP", "PPPoE Management"),
		feat("captive_portal", isp, "ISP", "Captive Portal"),
		feat("radius_auth", isp, "ISP", "RADIUS Authentication"),
		feat("voucher_system", isp, "ISP", "Voucher Management"),
		feat("bandwidth_limiting", isp, "ISP", "Bandwidth Limiting"),
		feat("fup_management", isp, "ISP", "Fair Usage Policy (FUP)"),
		feat("customer_management", isp, "ISP", "Customer Management"),
		feat("multi_router", isp, "ISP", "Multi-Router (Unlimited MikroTiks)"),
		feat("remote_winbox", isp, "ISP", "Remote WinBox Management"),
		feat("mpesa_integration", isp, "ISP", "M-Pesa Integration"),
		feat("invoice_generation", isp, "ISP", "Automated Invoicing"),
		feat("realtime_notifications", isp, "ISP", "Real-time Notifications"),
		feat("basic_analytics", isp, "ISP", "Basic Analytics"),
		feat("advanced_analytics", isp, "ISP", "Advanced Analytics"),
		feat("performance_reports", isp, "ISP", "Performance Reports"),
		feat("expense_tracking", isp, "ISP", "Expense Tracking"),
		feat("custom_domain", isp, "ISP", "Custom Domain"),
		feat("white_label", isp, "ISP", "White-Label Captive Portal"),
		feat("white_label_portal", projects, "Projects", "White-Label Customer Portal"),
		feat("api_access", isp, "ISP", "API Access"),
		feat("custom_integrations", isp, "ISP", "Custom Integrations"),
		feat("priority_support", isp, "ISP", "Priority Support"),
		feat("audit_trail", isp, "ISP", "Audit Trail"),
		lim("max_routers", isp, "Limits", "Routers", ""),
		lim("max_customers", isp, "Limits", "Customers / Subscribers", ""),
		lim("max_users", isp, "Limits", "Staff Users", ""),
		// PPPoE active subscribers — drives the per-subscriber/month fee
		// (Centipid $0.25 ≈ KES 35), metered via the isp.subscriber.created event.
		meteredLim("max_pppoe_subscribers", isp, "Limits", "PPPoE Subscribers", "/ month", "isp.subscriber.created"),
		meteredLim("max_vouchers_per_month", isp, "Limits", "Vouchers", "/ month", ""),
		// ISP billing-engine inputs read from tier_limits (see plans_isp_billing.go): the per-subscriber
		// PPPoE fee + the service-charge percentage/threshold. Catalogued as limits so the strict
		// linkage check passes; they are pricing inputs, not enforced capacity caps.
		lim("pppoe_per_subscriber_fee", isp, "Billing", "PPPoE Per-Subscriber Fee", "KES / subscriber"),
		lim("service_charge_percentage", isp, "Billing", "Service Charge", "%"),
		lim("service_charge_threshold", isp, "Billing", "Service Charge Threshold", "KES"),

		// ─── Projects & Invoicing ─────────────────────────────────────────────
		feat("project_management", projects, "Projects", "Project Management"),
		feat("gantt_chart", projects, "Projects", "Gantt Charts"),
		feat("milestone_billing", projects, "Projects", "Milestone Billing"),
		feat("task_tracking", projects, "Projects", "Task Tracking"),
		feat("time_tracking", projects, "Projects", "Time Tracking"),
		feat("team_collaboration", projects, "Projects", "Team Collaboration"),
		feat("client_portal", projects, "Projects", "Client Portal"),
		feat("expense_tracking", projects, "Projects", "Expense Tracking"),
		feat("budget_tracking", projects, "Projects", "Budget Tracking"),
		feat("workload_planning", projects, "Projects", "Workload Planning"),
		feat("project_automation", projects, "Projects", "Status Rules and Automations"),
		feat("basic_invoicing", projects, "Invoicing", "Basic Invoicing"),
		feat("advanced_invoicing", projects, "Invoicing", "Advanced Invoicing"),
		feat("recurring_invoices", projects, "Invoicing", "Recurring Invoices"),
		lim("max_projects", projects, "Limits", "Projects", ""),
		lim("max_clients", projects, "Limits", "Clients", ""),
		lim("max_staff_users", projects, "Limits", "Staff Users", ""),
		lim("max_storage_gb", projects, "Limits", "Storage", "GB"),
		meteredLim("max_invoices_per_month", projects, "Limits", "Invoices", "/ month", ""),

		// ─── Platform & API (cross-cutting) ───────────────────────────────────
		feat("custom_branding", platform, "Platform & API", "Custom Branding (Logo, Colors, Font)"),
		feat("basic_analytics", platform, "Platform & API", "Analytics Dashboard"),
		feat("advanced_analytics", platform, "Platform & API", "Advanced Analytics (Superset)"),
		feat("api_access", platform, "Platform & API", "REST API Access"),
		feat("webhooks", platform, "Platform & API", "Outbound Webhook Subscriptions"),
		feat("custom_integrations", platform, "Platform & API", "Custom Third-Party Integrations"),
		feat("audit_trail", platform, "Platform & API", "Audit Trail"),
		feat("priority_support", platform, "Platform & API", "Priority Support"),
		feat("premium_support", platform, "Platform & API", "Premium Support (SLA)"),
		feat("sms_notifications", platform, "Platform & API", "SMS Notifications"),
		feat("push_notifications", platform, "Platform & API", "Push Notifications"),
		// Messaging behaviours every business has (owner, 2026-12-15), on every plan through
		// universalFeatures: birthday greetings from notifications and WhatsApp credit auto-convert
		// (switched by credits.whatsapp_auto_convert). The WhatsApp inbox backup to Google Drive is
		// in the catalog but on no plan until a first backup has worked.
		feat("birthday_greetings", platform, "Platform & API", "Birthday Greetings (email and WhatsApp)").
			described("Sends each contact a birthday greeting by email and WhatsApp on the day."),
		feat("whatsapp_inbox_archive", platform, "Platform & API", "WhatsApp Inbox Backup to Google Drive").
			described("Each finished month's WhatsApp conversations are saved to the business's own Google Drive."),
		feat("whatsapp_credit_auto_convert", platform, "Platform & API", "WhatsApp Credit Auto-Convert").
			described("When one kind of WhatsApp credit runs out, the shortfall is moved from your fullest other kind at its price, so the message still goes out."),
		lim("max_users", platform, "Limits", "Users", ""),
		meteredLim("api_calls_per_month", platform, "Limits", "API Calls", "/ month", ""),

		// ─── Purchasable Add-ons (is_included=false on plans) ─────────────────
		feat("extra_rider_slot", ordering, "Add-ons", "Extra Rider Slot"),
		feat("extra_outlet", ordering, "Add-ons", "Extra Outlet / Branch"),
		feat("hotel_module_addon", ordering, "Add-ons", "Hotel Module Add-on"),
		feat("route_optimization_addon", ordering, "Add-ons", "Route Optimization Add-on"),
		feat("advanced_analytics_addon", platform, "Add-ons", "Advanced Analytics Add-on"),
		feat("extra_api_quota_bundle", platform, "Add-ons", "Extra API Quota Bundle"),
		feat("dedicated_support_addon", platform, "Add-ons", "Dedicated Support Add-on"),
		feat("extra_transporter_portal", truload, "Add-ons", "Extra Transporter Portal Seat"),

		// ─── Library Management ───────────────────────────────────────────────
		feat("library_catalog", library, "Library", "Catalog & OPAC Search"),
		feat("library_circulation", library, "Library", "Circulation (Checkout / Return / Renew)"),
		feat("library_holds", library, "Library", "Holds & Reservations"),
		feat("library_members", library, "Library", "Member Management"),
		feat("library_fines", library, "Library", "Fines & Fees"),
		feat("library_ebooks", library, "Library", "E-books & Controlled Digital Lending"),
		lim("max_library_titles", library, "Limits", "Catalog Titles", ""),
		lim("max_library_members", library, "Limits", "Library Members", ""),
		lim("max_library_branches", library, "Limits", "Library Branches", ""),
	}
	return entries
}())

// sharedServiceTag marks a code that belongs to no one service. It never grants service access
// (subscriptions.resolveActiveServiceTags leaves it out).
const sharedServiceTag = "platform"

// mergeSharedCodes keeps one entry per code. A code several services list (mpesa_integration in both
// treasury and ISP) is shared, so it is tagged sharedServiceTag. Each code is one row, so without this
// the last listing won and granted its service to every plan holding the code: that is how every
// PowerSuite tenant came to show ISP billing. A service is reached through codes only it lists.
func mergeSharedCodes(entries []catalogEntry) []catalogEntry {
	at := make(map[string]int, len(entries))
	out := make([]catalogEntry, 0, len(entries))
	for _, e := range entries {
		i, seen := at[e.code]
		if !seen {
			at[e.code] = len(out)
			out = append(out, e)
			continue
		}
		if out[i].service != e.service {
			out[i].service = sharedServiceTag
		}
	}
	return out
}

// catalogCodeIndex is the set of canonical feature/limit codes in the catalog,
// built once from featureCatalog. Used to validate plan-feature seeding.
var catalogCodeIndex = func() map[string]bool {
	m := make(map[string]bool, len(featureCatalog))
	for _, e := range featureCatalog {
		m[e.code] = true
	}
	return m
}()

// catalogLimitIndex maps every LIMIT-kind catalog code to its owning service_tag.
// It is the authoritative set of limit keys a plan's tier_limits_json may use, and
// powers the seed-time validation that keeps plan limits linked to the catalog
// instead of drifting as free-form strings. Built once from featureCatalog.
var catalogLimitIndex = func() map[string]string {
	m := make(map[string]string)
	for _, e := range featureCatalog {
		if e.kind == featuredefinition.KindLIMIT {
			m[e.code] = e.service
		}
	}
	return m
}()

// featureCodeAliases maps legacy / duplicate feature codes emitted by older plan
// seeds to their canonical catalog code, eliminating feature-key drift. Extend
// this when consolidating duplicate keys instead of editing every plans_*.go.
//
// NOTE: this table is shared by feature codes AND tier-limit keys (both pass
// through canonicalFeatureCode). Do not add a limit-only alias whose key also
// names a distinct FEATURE add-on — it would corrupt
// seedPlanFeatures. Fix such drift at the plan-seed source instead.
var featureCodeAliases = map[string]string{
	"paystack_gateway": "paystack_integration", // duplicate online-gateway key
	"paystack":         "paystack_integration",
}

// canonicalFeatureCode resolves a feature code to its canonical catalog code via
// the alias table (identity if no alias). It does not validate membership.
func canonicalFeatureCode(code string) string {
	if c, ok := featureCodeAliases[code]; ok {
		return c
	}
	return code
}

// IsInCatalog reports whether a (canonicalized) code exists in the catalog.
func isInCatalog(code string) bool {
	return catalogCodeIndex[canonicalFeatureCode(code)]
}

// limitServiceTag returns the owning service_tag of a LIMIT code, and whether it
// exists as a catalog LIMIT.
func limitServiceTag(code string) (string, bool) {
	s, ok := catalogLimitIndex[canonicalFeatureCode(code)]
	return s, ok
}

// seedFeatureCatalog upserts every catalog entry by feature_code (idempotent).
func seedFeatureCatalog(ctx context.Context, tx *ent.Tx) error {
	for i, e := range featureCatalog {
		valueType := e.valueType
		if err := featuredefinition.ValueTypeValidator(valueType); err != nil {
			valueType = featuredefinition.ValueTypeBool
		}

		existing, err := tx.FeatureDefinition.Query().
			Where(featuredefinition.FeatureCodeEQ(e.code)).
			Only(ctx)

		switch {
		case err == nil:
			upd := existing.Update().
				SetServiceTag(e.service).
				SetCategory(e.category).
				SetLabel(e.label).
				SetKind(e.kind).
				SetValueType(valueType).
				SetIsRateLimited(e.metered).
				SetUnit(e.unit).
				SetNatsEvent(e.nats).
				SetSortOrder(i).
				SetIsActive(true)
			if e.defaultLim != nil {
				upd = upd.SetDefaultLimit(*e.defaultLim)
			} else {
				upd = upd.ClearDefaultLimit()
			}
			if e.description != "" {
				upd = upd.SetDescription(e.description)
			}
			if _, serr := upd.Save(ctx); serr != nil {
				return fmt.Errorf("update feature definition %s: %w", e.code, serr)
			}
		case ent.IsNotFound(err):
			cr := tx.FeatureDefinition.Create().
				SetFeatureCode(e.code).
				SetServiceTag(e.service).
				SetCategory(e.category).
				SetLabel(e.label).
				SetKind(e.kind).
				SetValueType(valueType).
				SetIsRateLimited(e.metered).
				SetUnit(e.unit).
				SetNatsEvent(e.nats).
				SetSortOrder(i).
				SetIsActive(true)
			if e.defaultLim != nil {
				cr = cr.SetDefaultLimit(*e.defaultLim)
			}
			if e.description != "" {
				cr = cr.SetDescription(e.description)
			}
			if _, serr := cr.Save(ctx); serr != nil {
				return fmt.Errorf("create feature definition %s: %w", e.code, serr)
			}
		default:
			return fmt.Errorf("lookup feature definition %s: %w", e.code, err)
		}
	}
	return nil
}
