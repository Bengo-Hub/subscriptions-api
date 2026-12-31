# Use-Case PowerSuite Plan ↔ Feature Matrix

_Derived from the authoritative specs in this folder (Hospitality/Retail Power-suite
plans). Implemented 2026-07-16 in `cmd/seed/plans_powersuite_usecase.go` (+ `_support.go`,
`plans_powersuite_builders.go`, `migrate_usecase_powersuite.go`). Keep this file in sync with
the builders when tiers change._

> **Pharmacy (Dawa) family retired 2026-08-29.** pos-api's `pharmacy` use case was decisively
> migrated to hospital-service (Codevertex Afya) — see
> `hospital-service/hospital-api/docs/migration-pos-pharmacy.md`. The `powersuite-pharmacy`
> bundle and its three `POWERSUITE_DAWA_*` plan rows are removed from `cmd/seed/bundles.go`.
> A chemist/dispensary tenant's real successor is hospital-api's own `AFYA_CHEMIST` tier
> (`service_tag: "hospital"`, `cmd/seed/plans_hospital.go`), a different product family, not a
> same-family PowerSuite successor. **Follow-up resolved 2026-08-30**: auth-api's
> `defaultTrialPlan` (`internal/services/auth/service.go`) now routes a `pharmacy`/`chemist`
> use_case tenant straight to `AFYA_CHEMIST` — `CreateTrialSubscription` resolves
> `facility_type: "chemist"` automatically from that plan's own metadata, no extra plumbing
> needed. `agrovet` was moved out to `POWERSUITE_DUKA_BASIC` instead (it sells agricultural/
> veterinary inputs over the counter, not human-health dispensing — it was only ever grouped
> with pharmacy/chemist under the retired DAWA family's broad "drug-adjacent retail" umbrella,
> not because it needs hospital-service's clinical workflow).

## Families, prices & products

Two per-use-case PowerSuite families bundling **POS + Inventory + Treasury + Ordering +
Logistics + CRM (MarketFlow) + ERP + Projects** (Projects folded in 2026-09-11, gated
alongside ERP). Plan rows evolved IN PLACE from the POS product lines
(`pos:{family}:{STARTER|PRO|ENTERPRISE}` deterministic ids → stable UUIDs/FKs).

**Pricing revised 2026-12-09** to match the Codevertex Pricing Guide (2026-12-07). Both families
now share one price list, and the Dawa (pharmacy) family is deleted outright: pharmacies use Afya
Chemist.

| Family | Code prefix | Lite /mo (onboarding) | Basic /mo (onboarding) | Professional /mo (onboarding) | Gold /mo (onboarding) | Enterprise /mo (onboarding) | Buy outright Lite/Basic/Pro/Gold/Enterprise | Annual support Lite/Basic/Pro/Gold/Enterprise |
|---|---|---|---|---|---|---|---|---|
| Hospitality | `POWERSUITE_HOSP_` | 1,500 (2.5k) | 2,500 (5k) | 4,000 (10k) | 6,500 (20k) | 8,500 (20k) | 27k / 45k / 90k / 250k / 285k | 5.4k / 9k / 18k / 30k / 45k |
| Retail (Duka) | `POWERSUITE_DUKA_` | 1,500 (2.5k) | 2,500 (5k) | 4,000 (10k) | 6,500 (20k) | 8,500 (20k) | 27k / 45k / 90k / 250k / 285k | 5.4k / 9k / 18k / 30k / 45k |

**Plus tier added 2026-12-19 (owner):** KES 3,000 a month (onboarding 5,000, waived on 6+ months;
licence 54,000; support 10,800 a year) between Basic and Professional in both families, plan codes
`POWERSUITE_{HOSP|DUKA}_PLUS` (also `_ONE_TIME` and `SUPPORT_*_PLUS`). It is for a business that
outgrew Basic but cannot take Professional. Plus is Basic plus `low_stock_alerts`, `stock_alerts`,
`bulk_import`, `multi_cashier` and Paystack, with these limits: staff 20, admins 3, cashiers 5
(hospitality) or 4 (retail), devices 3 or 2, SKUs 3,500, suppliers 25, one branch. Stored
`tier_order` now runs Lite 1, Basic 2, Plus 3, Professional 4, Gold 5, Enterprise 6. Plus is not
a builder tier, so every `tier >= 2` rule still means Professional (`plans_powersuite_plus.go`,
`useCaseSlots`). gram-auto-spares (Duka, paid 3,000 as a custom price on Basic) and sofain-limited
(Hospitality, blocked at Basic's 10 staff) moved to Plus the same day.

**Enterprise tier added 2026-12-09 (owner):** no plan with ERP features costs under 8,000, so ERP
(payroll, HR, leave) and Projects moved from Gold to the new Enterprise tier. Gold keeps the shop
floor, full books, bank reconciliation and budgets (`treasury_budgets`) for up to 10 branches and
warehouses. Enterprise has unlimited branches and payroll for 20 employees; each extra employee is
KES 250 a month (`overage_employee_price_per_month`). Enterprise takes the id namespace
`pos:<family>:SUITE_ENTERPRISE`, because Gold keeps the historical `ENTERPRISE` segment.
ERP Starter and Growth include Gold (10 branches); Professional and Enterprise include PowerSuite
Enterprise (unlimited); every ERP tier bills KES 250 a month per employee above its limit.
`TestEnterpriseTierAndGoldCaps` checks these rules.

**ERP plans hold the whole PowerSuite plan (2026-12-30).** Until then the ERP plans were built from a
generic list, so about 45 features and some limits of the included PowerSuite plan were missing. They
now read the PowerSuite plans of every business type (`erpSuiteFeatures`, `erpSuiteLimits` in
`cmd/seed/plans_erp.go`): Starter and Growth include Gold, Professional and Enterprise include
PowerSuite Enterprise, and each limit is the higher of the two. A company that moves from that
PowerSuite plan to the ERP plan loses nothing and pays for one plan.
`TestERPPlansCoverTheirPowerSuiteTier` checks it. PowerSuite tiers below Enterprise sell no HR or
payroll, so they carry no `max_employees` or `max_departments`.

- Annual support is 20% of the buy-outright price on every tier.
- Buy-outright rows include onboarding and training (`setup_fee` 0).
- Paying 12 months upfront gets 2 months free (`discount_rules`
  `{"type":"PREPAY_FREE_MONTHS","min_months":12,"free_months":2}`, read by `PaidMonths` in
  `billing_cycle.go`). Add-ons are still billed for the full period.
- The onboarding fee is waived on 6+ months prepaid, or 3+ months on Lite (plan metadata
  `setup_fee_waiver_min_months`, copied onto the subscription at create, plan change and admin
  assign). With a 3-month waiver the subscribe page also offers a Quarterly period.
- Professional allows 5 outlets (was 3).
- `tier_order` is the logical tier + 1 (Lite 1, Basic 2, Pro 3, Gold 4, Enterprise 5), because 0 is the exempt
  sentinel and the DB requires `tier_order > 0`.

**Lite ("wakulima", `plans_powersuite_lite.go`)** keeps the daily work of a small shop or kiosk
running and nothing more: POS (orders, receipts, shift and daily reports, M-Pesa, offline sync),
stock tracking, purchase orders and stock take, basic Treasury (wallet, collections, eTIMS,
invoices, transaction reports) and CRM contacts only, with no loyalty or campaigns. Its caps:

| Limit | Lite |
|---|---|
| Outlets, admins, devices, warehouses | 1 each |
| Staff / cashiers | 3 / 1 (hospitality 2 cashiers, 10 tables) |
| SKUs / suppliers / contacts | 500 / 5 / 100 |
| Orders a month | 300 |
| Sales (transactions) a month | 3,000, never blocked: sales over the cap are billed as overage without the opt-in (`NeverBlocks` in `billing/overage_eligibility.go`) |

**Services each PowerSuite tier opens (decision 2026-11-05, Lite added 2026-12-09):**

| Tier | Services |
|---|---|
| 0 Lite | POS, Inventory, Books (basic), CRM contacts |
| 1 Basic | POS, Inventory, Books (basic) |
| 2 Professional | Tier 1 plus Online ordering, Logistics, Marketflow |
| 3 Gold | Tier 2 plus full books, bank reconciliation and budgets, up to 10 branches |
| 4 Enterprise | Gold plus ERP (payroll, HR, leave) and Projects, unlimited branches |

A service opens only through a feature code that belongs to it alone. A code several services list
(`mpesa_integration`, `customer_management`, `basic_analytics`, the `basic_*_access` codes) carries the
`platform` tag, which grants nothing (`mergeSharedCodes`, `resolveActiveServiceTags`).
`TestPowerSuiteTierServices` works this table out from the real catalog.

What tier 1 keeps running on purpose: POS saves customers as Marketflow contacts, because credit
sales and receipts key on `crm_contact_id`, and the Marketflow app itself stays locked. Books keeps
posting to the ledger.

On an upgrade nothing is replayed, and none is needed: the storefront reads items live from
inventory, POS has kept contacts current, logistics pulls outlets every 6 hours, and users appear when
they first sign in.

**Support-fee schedule revised again 2026-12-09**: 20% of the licence for Lite, Basic and Pro (5.4k/9k/18k); Gold stays at 30k on its 250k licence and Enterprise is 45k on its 285k licence (owner, 2026-12-09), replacing
the 2026-09-11 schedule below for PowerSuite. Library keeps its own schedule.

**Support-fee schedule revised 2026-09-11** (was 9k/19k/30k hosp, 9k/18k/30k duka+dawa), capped
at 25k/yr platform-wide across every PowerSuite family, per the same schedule now also seeded
for Library (`SUPPORT_LIBRARY_{STARTER,GROWTH,PROFESSIONAL}`, `plans_library_support.go`,
new — Library had no annual support plan before). `SUPPORT_ERP_*` (`plans_erp.go`) is a
separate, structurally different pricing formula (20% of the 4-tier ERP license price) and is
intentionally NOT part of this schedule — a PowerSuite one-time tenant only ever holds a
`SUPPORT_{HOSP,DUKA,DAWA}_*` row, never `SUPPORT_ERP_*`, so there's no collision.

- **Billing periods:** every recurring tier is ONE monthly-priced row; the tenant chooses
  MONTHLY / SEMI_ANNUAL / ANNUAL at subscribe/renew (price = paid months × base, where 12
  months pays for 10; the waiver threshold is per plan, see above). Only the `_ONE_TIME` rows
  are period-less.
- **`_ONE_TIME` licenses** (`POWERSUITE_{FAM}_{TIER}_ONE_TIME`): perpetual, mirror the
  recurring tier's features/limits exactly; onboarding included since 2026-12-09.
- **`SUPPORT_{FAM}_{TIER}`**: ANNUAL, entitlement-only (no gating features), `is_public=false`,
  `metadata.support_plan=true`, excluded from `retireAnnualPlanRows`.
  The listed price is the yearly list price. Each tenant is billed through a STANDARD support
  agreement that can run monthly, quarterly, semi-annually, yearly or on a custom cycle (prorated
  from this price, or an agreed amount), alongside any special support agreements. See
  subscription-workflows.md section 19.

## Cross-service blocks (shared by all families)

| Block | Tier 1 | Tier 2 adds | Tier 3 adds |
|---|---|---|---|
| Ordering | online_ordering, rider_app, admin_dashboard, paystack_integration, sms/push_notifications, basic_analytics, custom_domain, loyalty_program, wallet, delivery_zones | mpesa_integration, advanced_analytics, multi_outlet, promo_codes, group_ordering, scheduled_delivery, pos_integration | route_optimization, api_webhooks, white_labeling, priority_support, premium_support |
| Logistics | rider_management, delivery_assignment, basic_dispatch, basic_logistics_access (delivery areas and quotes come with the ordering block's delivery_zones) | auto_dispatch (auto-assign and nearest rider), rider_shifts (shift schedule; going online is not gated), rider_payouts (earnings statements and payouts), driver_analytics, performance_reports | **live_tracking** (fleet map and WebSocket streams), **route_optimisation**, api_access, webhooks, custom_integrations |
| CRM | contact_management, lead_management, basic_campaigns, shortlinks, **profile_pages** | unlimited_campaigns, landing_pages, email_sequences, ai_chat_agent, lead_scoring, funnel_builder, automation_workflows, ticketing, helpdesk, sla_policies, knowledge_base, testimonials, **webhooks, deal_pipeline, whatsapp_integration**, paid_ads_launch | white_label, dedicated_account_manager |
| ERP | — (no access; ERP links show locked) | hr_management, leave_management, attendance, basic_reports (**no payroll/appraisals/recruitment/training**) | full ERP: payroll, appraisals, recruitment, training, basic_procurement, asset_management, budgeting, advanced_reports, multi_department, approval_workflows, custom_workflows, staff_fund_from_salary |
| Projects | — (no access, same gate as ERP) | project_management, task_tracking, time_tracking, basic_invoicing, expense_tracking, advanced_invoicing, client_portal, recurring_invoices, team_collaboration | milestone_billing, gantt_chart, budget_tracking, white_label_portal, workload_planning, project_automation |
| Treasury | wallet_management, payment_collection, payment_links, transaction_reports, customer_management, **quotations**, ar_tracking, ap_tracking, tax_codes, etims_integration (never tier-gated — KRA legal), **invoice_generation, mpesa_integration** (T1 since 2026-11-12) | credit_notes, vendor_management, ledger_posting, treasury_approvals, smart_tax_compliance | vouchers, reconciliation, basic_reconciliation, audit_trail, financial_planning, bi_reports |
| POS core | pos_terminal, order_management, receipt_printing, daily_reports, shift_reports, mpesa_pos, offline_sync | multi_cashier | — |
| Inventory core | stock_tracking, purchase_orders, supplier_portal, basic_reports, stock_transfers, **stock_take** (T1 in every family since 2026-11-12; **no bulk_import / stock alerts at T1**) | bulk_import, requisitions, multi_warehouse, inventory_multiple_images, low_stock_alerts*, stock_alerts* | rfqs, procurement_contracts, report_menu_engineering |

\* family variances below.

Year in Review (2026-12-24): `year_recap`, the business and staff year in review, is on every plan
with the other universal features. `customer_year_recap`, sending each consented customer their own
recap, comes with `contact_management` on every plan that has it. Both are marketflow-tagged. The
Truload transporter plans seed their own feature list and carry neither, like the other universal
features.

Budgets, planning and BI gating (decided 2026-09-27): treasury budgets gate on the ERP code
`budgeting` (T3, and every ERP plan that grants it); the Planning module (13-week cash forecast,
rolling forecast, scenarios) gates on `financial_planning` and the BI decision reports on
`bi_reports`, both treasury-tagged, granted at T3 and in every plan that grants
`advanced_reports`; projects-ui's Financials tab and portfolio gate on the projects code
`budget_tracking` (T3).

Projects gating (decided 2026-11-16, projects-api `plan.md` section 10): the board, task drawer and
My Work use `task_tracking`; comments, mentions and attachments use `team_collaboration`; the timer
and timesheets use `time_tracking`; the client portal uses `client_portal`. All four are on every
Projects tier. The Gantt chart and baselines use `gantt_chart`, and milestone and time invoicing use
`milestone_billing` (both T3). Two codes were added at T3: `workload_planning` (workload planner) and
`project_automation` (status rules and automations).

Treasury note: hospitality gets `vendor_management` from T2 ("All"); retail lists
Suppliers & Vendors at T1 so its `psTreasuryBlock(vendorAtT1=true)`.

Basic (2026-11-12): I opened invoices, stock take and the PayHero M-Pesa rail at tier 1 in every family because Basic was blocking core work; bulk import, credit notes, approvals and recurring invoices stay on the paid tiers.

## Family-specific deltas

| | Hospitality | Retail (Duka) |
|---|---|---|
| T1 extras | table_management | barcode_scanning |
| T2 extras | kds, happy_hour, facility_booking, manufacturing, fixed_assets, report_stock_reconciliation, report_food_cost_variance | layaway, commissions, **warranties** (retail-only), manufacturing, fixed_assets, report_stock_reconciliation, report_food_cost_variance |
| T3 extras | hotel_module, conference_events, events_module | (procurement completion only) |
| Never granted | lots_batches, batch_expiry_tracking, expiry_alerts | lots_batches, batch_expiry_tracking, expiry_alerts, hotel stack |

Limits = `powerSuiteLimits(tier)` overlaid with family POS caps (`useCaseSuiteLimits`):
HOSP 2/3/20-tables → 5/10/50 → unlimited (+rooms/conference at Gold); DUKA 1/2 → 5/10 →
unlimited, no tables/rooms keys.

## Superseded rows (hard-deleted by `migrateUseCasePowerSuite`, subscribers migrated first)

| Doomed | Successor |
|---|---|
| `POWERSUITE_{STARTER,GROWTH,PROFESSIONAL}` (+`_YEARLY`, +`_ONE_TIME`), `POS_SUITE_*` (+`_YEARLY`) | same-tier family row by tenant `use_case` (retail-ish→DUKA, pharmacy/chemist/agrovet→DAWA¹, else HOSP); `_ONE_TIME`→family `_ONE_TIME`; `_YEARLY` subscribers keep `billing_cycle=ANNUAL` |
| `POS_DEVICE_{1,5,10}` (+`_YEARLY`) | family BASIC/PRO/GOLD |
| `POS_LICENSE_PER_DEVICE` / `POS_LICENSE_COMPLETE` | family `BASIC_ONE_TIME` / `GOLD_ONE_TIME` |
| `POS_{HOSP,DUKA,DAWA}_LICENSE`¹ (tier-11) | family `GOLD_ONE_TIME` |
| legacy flat `ERP_ONE_TIME` (150k) | `ERP_GROWTH_ONE_TIME` (same price) |
| every remaining `*_YEARLY` row platform-wide | same code minus `_YEARLY` (sub keeps ANNUAL cycle); `ISP_*_YEARLY` → `ISP_BILLING_STARTER` |
| `ORDERING_{STARTER,GROWTH,PROFESSIONAL}`, `INVENTORY_{STARTER,GROWTH,PROFESSIONAL}` (+`INVENTORY_ONE_TIME`), and until 2026-11-06 `TREASURY_{STARTER,GROWTH,PROFESSIONAL}` (2026-09-11; treasury is a standalone product again, see the treasury section below, and is no longer in this set) | same-tier family row by tenant `use_case`; `INVENTORY_ONE_TIME` → family `GOLD_ONE_TIME` (no ORDERING/TREASURY one-time equivalent existed). Confirmed no real tenant runs ordering/inventory/treasury standalone without the others in practice, and every feature/limit these plans granted already exists in the PowerSuite cross-service blocks above — removed from `cmd/seed` entirely (`plans_ordering.go`/`plans_inventory.go`/`plans_treasury.go` deleted). POS has no standalone equivalent — already fully retired in the original 2026-07-16 pass. |
| `LOGISTICS_{STARTER,GROWTH,PROFESSIONAL}`, `MARKETFLOW_{STARTER,GROWTH,PROFESSIONAL}`, `PROJECTS_{STARTER,GROWTH,PROFESSIONAL}` (2026-09-11) | same-tier family row by tenant `use_case`. Logistics was a pure pre-existing duplicate of `psLogisticsBlock` (zero feature/limit gap). MarketFlow's 4 uncovered codes (`profile_pages`, `webhooks`, `deal_pipeline`, `whatsapp_integration`) were added to `psCRMBlock` first so nothing was lost. Projects had zero prior overlap — folded into ERP's remit via the new `psProjectsBlock` (T2+ gate, same as ERP itself) in both PowerSuite and standalone ERP's `erpFeatures`. `plans_logistics.go`/`plans_marketflow.go`/`plans_projects.go` deleted; MarketFlow's 2 AI-credit one-time top-up packs (`MARKETFLOW_AI_CREDITS_100/500`, consumable purchases not tier features, referenced nowhere else in the codebase) survive, relocated to `plans_addons.go`'s `seedAICreditsAddonPlans` — `isDoomed`/`successorCode` explicitly exclude the `MARKETFLOW_AI_CREDITS_` prefix so they're never swept into this migration. |

¹ The `DAWA` family itself was retired 2026-08-29 (see the callout at the top of this doc) —
`migrate_usecase_powersuite.go`'s pharmacy/chemist/agrovet→DAWA mapping is left in the code
unchanged (a leftover doomed-plan subscriber safely logs+skips rather than erroring, per the
Safety note below, and no real tenant was ever on a doomed `POWERSUITE_DAWA_*`/`POS_DAWA_LICENSE`
code), but it no longer resolves to a real plan for a NEW migration going forward.

Safety: a doomed plan whose subscriber has no resolvable successor is logged + KEPT.
Every re-point is logged `MIGRATE sub <id> tenant <id> <old> -> <new>` — feed that log into the
treasury invoice-correction pass (void + regenerate PENDING subscription invoices whose plan
price changed; PAID invoices are never touched).

## Maskani property platform (added 2026-10-08)

`cmd/seed/plans_maskani.go`, service tag `maskani`, monthly, priced by units under management
(Maskani SRDD 25.3). Each tier is the maskani module switches plus the ERP set of the same tier
(`erpFeatures`) plus a treasury block (invoices, ledger, M-Pesa and Paystack from tier 1, the
tier 3 treasury set from Growth). Limits are `erpLimits(tier)` plus `max_units`.

| Plan | KES / month | Units | ERP employees | Staff users | Adds |
|---|---|---|---|---|---|
| `MASKANI_LITE` (2026-12-09) | 3,500 | 30 | 25 | 10 | Starter's features for a small landlord, capped at 30 units |
| `MASKANI_STARTER` | 10,000 | 150 | 25 | 10 | All release 1 modules, payroll, leave, attendance, single level approvals |
| `MASKANI_GROWTH` | 20,000 | 400 | 75 | 30 | Budgeting, approval workflows, asset management, BI reports, marketplace listings |
| `MASKANI_PROFESSIONAL` | 35,000 | 1,000 | 200 | 100 | API access, custom workflows, audit trail, priority support |
| `MASKANI_ENTERPRISE` | Quote (`custom_quote`) | Unlimited | Unlimited | Unlimited | Same features, no limits |

- Module codes `maskani_properties`, `_billing`, `_utilities`, `_sales`, `_estate`, `_maintenance`,
  `_providers`, `_gate`, `_staff`, `_communication`, `_leasing`, `_commercial`, `_portfolios`
  (every tier) and `_marketplace` (Growth up). maskani-api gates each module on
  `maskani_<module>` and also hides modules that are not released yet.
- Owners, occupants, guards and vendor supervisors are portal users and never count as staff.
- No plan setup fee: implementation is quoted per project. Annual prepayment (one month free) is
  handled at invoicing, not as a separate plan.
- `plans_maskani_test.go` checks catalog codes, the tier superset rule and the SRDD limits.

## Treasury on its own (added 2026-11-06)

`cmd/seed/plans_treasury.go`, service tag `treasury`, monthly, no use case (every tenant sees
them). For a tenant that needs payments, invoicing and the ledger but none of POS, inventory,
ordering or ERP, such as Hadia (gift registry escrow) or a property platform that bills through
treasury. SSO and notifications come with every subscription and are never sold separately.
Every own feature is a catalog code owned by treasury or the platform. Since 2026-11-27 every tier
also carries the MarketFlow Starter codes, so the token's `active_service_tags` open treasury and
marketflow.

| Plan | KES / month | Users | Wallets | Adds |
|---|---|---|---|---|
| `TREASURY_LITE` (2026-12-19) | 2,500 | 2 | 1 | Basic books and payment gateways: M-Pesa and card collection, 20 payment links, quotations, invoices, customers and vendors, AR and AP, tax codes, KRA eTIMS. No ledger module, credit notes or approvals. The Nook has been on it since 2026-12-19, with a one-month trial set on its own subscription. |
| `TREASURY_STARTER` | 4,000 | 3 | 3 | M-Pesa and card collection, payment links, quotations, invoices and credit notes, customer and vendor ledgers, AR and AP, double-entry ledger, tax codes, KRA eTIMS, treasury approvals, smart tax advisor |
| `TREASURY_GROWTH` | 8,000 | 10 | Unlimited | Escrow wallets, bulk and scheduled payouts (1,000 rows a run), payment and journal vouchers, full reconciliation, audit trail, cash forecasting, BI reports, treasury budgets (`treasury_budgets`) |
| `TREASURY_PROFESSIONAL` | 15,000 | 25 | Unlimited | Multiple currencies (5), equity and royalty payouts, API access, webhooks, custom integrations |

- Every treasury tier includes MarketFlow Starter (contacts, leads, birthdays) since 2026-11-27.
  Stored `tier_order` is Lite 1, Starter 2, Growth 3, Professional 4.
- 14-day free trial like every family. A longer try-out agreed with one client (Hadia's 60 days)
  is set on that tenant's subscription (`trial_ends_at`), not on the plan.
- Treasury budgets open with ERP `budgeting` or `treasury_budgets` (treasury-api
  `BudgetFeatures`, treasury-ui `BUDGET_FEATURES`); a treasury plan cannot carry `budgeting`,
  which is an ERP code and would open ERP.
- `max_transactions_per_month` is metered on `pos.sale.finalized`, which a treasury-only
  tenant never emits, so on these plans it is informational. A treasury payment meter is an open
  item.
- treasury-api reads a limit of 0 as unlimited, so a tier never sets 0 to mean none; Starter
  omits `max_bulk_payout_rows` and lacks `bulk_payouts`.

## Dedicated Platform plans (private, added 2026-12-19)

`cmd/seed/plans_dedicated.go`, service tag `treasury`, `is_public=false`, no setup fee (the build is
charged by contract), no plan trial. For a platform I build for one client on Codevertex, such as
Hadia. Each tier holds every feature of the treasury tier it maps to plus `priority_support` and
`audit_trail` (`premium_support` from Scale). The platform owner assigns the plan; a price agreed
in the client's contract goes on the subscription as `custom_base_price`.

| Plan | KES / month | Staff users | Includes |
|---|---|---|---|
| `DEDICATED_ESSENTIAL` | 6,000 | 5 | Treasury Starter |
| `DEDICATED_GROWTH` | 10,000 | 15 | Treasury Growth (escrow, bulk payouts) |
| `DEDICATED_SCALE` | 18,000 | 30 | Treasury Professional, premium support |
| `DEDICATED_ENTERPRISE` | 30,000 | Unlimited | Scale with unlimited staff and currencies |

Hadia moved from `TREASURY_GROWTH` to `DEDICATED_GROWTH` with a custom price of 8,000 (its MSA
price), keeping its trial to 2027-01-28.

## Kept as-is (per spec notes)

ERP standalone plans (`ERP_{STARTER,GROWTH,PROFESSIONAL,ENTERPRISE}` + `_ONE_TIME` tiers — now
with attendance from T1, appraisals/recruitment/training from T2, and Projects from T2 via
`psProjectsBlock`), all TruLoad plans, and the remaining standalone service lines (ISP/LIBRARY,
service-charge plans) — these ARE genuinely sold to tenants who want one module without the full
PowerSuite bundle. ERP plans and their `_ONE_TIME` licences include the PowerSuite tier described
under "ERP plans hold the whole PowerSuite plan" above, on top of the generic builders in
`plans_powersuite_builders.go`.

**ORDERING_/INVENTORY_/TREASURY_ removed 2026-09-11** (see "Superseded rows" above) — unlike the
lines still kept, no real tenant runs ordering, inventory, or treasury as a true standalone
module without the others, so these three were reclassified from "legitimate standalone
product" to "redundant duplicate of PowerSuite" and hard-deleted rather than kept.

**LOGISTICS_/MARKETFLOW_/PROJECTS_ removed 2026-09-11** (see "Superseded rows" above) — same
reasoning: no real tenant runs rider-management, CRM, or project-tracking as a true standalone
module independent of the rest of PowerSuite/ERP, and every feature/limit they granted (once
MarketFlow's 4-code gap was closed and Projects was folded into ERP's remit) already exists in
the blocks above.

## Enforcement rollout (2026-07-16, same session — backends + UIs)

Seed verified locally: migrations + `go run ./cmd/seed` → 0 WARN, catalog validation passed,
all superseded rows migrated + hard-deleted, exit 0.

- **auth-api**: `defaultTrialPlan` routes use_case → `POWERSUITE_{HOSP|DUKA|DAWA}_BASIC`.
- **inventory-api**: route gates for stock_take/lots_batches/rfqs/requisitions/
  procurement_contracts/manufacturing/events_module/fixed_assets/report_*/bulk_import;
  **warranties module** (`extras_warranties.go`, mutations gated `warranties`); NEW: field-level
  gates on PUT /inventory/settings (stock_alerts, expiry_alerts, lots_batches,
  batch_expiry_tracking — enabling requires the feature) + `stock_alerts` gate on
  /inventory/analytics/reorder-alerts.
- **treasury-api**: invoice_generation vs quotations split, credit_notes, treasury_approvals,
  smart_tax_compliance, ledger_posting, reconciliation, tax_codes (vouchers has no distinct
  backend surface — rides ledger_posting; gated in treasury-ui nav via `vouchers`).
- **pos-api**: NEW layaway + commissions feature gates; purchase-orders proxy DELETED
  (inventory owns POs; `tenantSlugFromRequest` moved to online_orders_rider.go).
- **erp-api**: payroll/appraisals/recruitment/training/attendance gates (pre-existing).
- **pos-ui**: Purchase Orders page/hook/api DELETED (dashboard quick-action links to
  inventory-ui); Accounting → single Treasury link; CRM & Marketing → single CRM link; NEW
  gated ERP link (hr_management); Sync Monitor moved to platform-owner-only section + page
  guard; settings tabs already use-case-gated.
- **inventory-ui**: MODULE_FEATURE extended (stock_take, lots_batches, rfqs, requisitions,
  procurement_contracts, manufacturing, events_module, fixed_assets, warranties, per-item
  report_* codes); "Ingredient Utilization" → "Stock Reconciliation" (route unchanged); NEW
  Warranties page (`/warranties`, retail-only nav) + gated ERP link; alert/lot/expiry settings
  toggles wrapped in FeatureLock (matching the new API enforcement).
- **treasury-ui**: Sales & Invoicing group gate dropped (T1 keeps Quotations/Customers);
  per-item gates invoice_generation/quotations/credit_notes/vouchers/treasury_approvals;
  dashboard Tax & Compliance card gated smart_tax_compliance; gated ERP link.
- **erp-ui**: nav lock badges + route-level block gates (layout.tsx) for payroll, attendance,
  appraisals (+performance), training, recruitment.
- **subscriptions-ui**: tenant plans view filters `isPublic !== false` (SUPPORT_* rows hidden);
  subscribe page already offers MONTHLY/SEMI_ANNUAL/ANNUAL.

### Still pending (operational / decisions)
1. **Prod rollout**: deploy subscriptions-api → run seed Job → check `MIGRATE …` log →
   treasury invoice-correction pass (void+regen PENDING invoices whose plan price changed) →
   deploy backends/UIs.
2. **Quick-service + services plan families** (doc NOTE): not minted — they currently resolve
   to the HOSP family. Needs a pricing decision (docs say "lower prices" without figures).
3. Backlog from subscriptions-audit.md §5: schedule `CalculateDailyOverages` (daily worker),
   wire per-service usage reporting to /usage/report, remaining capacity limits
   (pos max_devices/max_cashiers…, ordering, inventory inventory_max_sku (SKUs)/max_suppliers),
   discount-rule format mismatch (UI `ANNUAL_DISCOUNT`+value vs API `YEARLY`+percentage).

## Add-ons (platform-grant only, 2026-09-06)

Three feature codes exist in `feature_catalog.go` that are deliberately **never** included in any
`PlanFeature` row for any tier/family, in any current plan builder (`plans_powersuite_usecase.go`,
`plans_powersuite_builders.go`, etc.). The only way a tenant ever has one of these codes in their
composite `features[]` is via an explicit platform-admin `TenantFeatureGrant`
(`POST /admin/tenants/{id}/feature-grants`) — see
`.claude/plans/pricing-multibranch-batch-flashsale-audit-and-plan-2026-09-06.md` for the full
design. Unlike every other row in this document, these are **not** part of any tier's marketed
feature set and should never be added to the cross-service blocks or family-deltas tables above.

| Code | service_tag | Category | What it unlocks |
|---|---|---|---|
| `multi_branch_pricing` | inventory | Pricing | `TenantInventoryConfig.per_outlet_pricing_enabled` toggle — lets the tenant set a different base price per outlet for the same item (`ItemPricing.outlet_id`). |
| `batch_period_pricing` | inventory | Pricing | `TenantInventoryConfig.batch_period_pricing_enabled` toggle — lets the tenant mark down old stock by receiving-batch age (`StockClearance`, the Aging Stock page). |
| `flash_sale` | pos | Pricing | Unlocks the "Is Flash Sale" checkbox on `Promotion`'s storefront banner config (`DiscountFormModal`), rendering a live countdown on the ordering-frontend deals grid instead of a static discount badge. |

Each still requires the tenant's own admin to flip the matching settings-page toggle after the
grant — the grant only makes the toggle available, it doesn't turn anything on by itself.

## `kds`/`happy_hour` moved to Hospitality T2 (2026-09-06)

A pricing/tiering audit (`.claude/plans/pricing-multibranch-batch-flashsale-audit-and-plan-2026-09-06.md`)
found `hospSuiteFeatures` granting `kds`/`happy_hour` at T1 (Starter) while the published price
sheet (`CODEVERTEX AFRICA POS SYSTEMS PRICING MODEL.md`) has always marketed "Kitchen display
(KDS)" and "Happy-hour pricing" as Professional-tier features. Per user decision, the code was
moved to match the price sheet rather than the other way around — `plans_powersuite_usecase.go`'s
`hospSuiteFeatures` now grants both starting at T2. `table_management` stays at T1 (matches the
price sheet's Starter "Table management" line). Requires a reseed to take effect against any
already-seeded database; any Hospitality Starter tenant currently relying on KDS/happy-hour
(granted under the old, unintended T1 gate) will need to upgrade to Professional or receive an
explicit `TenantFeatureGrant`/`ProductSubscription` override once that mechanism exists.

## `use_case` column added (2026-09-05)

Fixed a real, reported bug: because all PowerSuite families share `service_tag: "pos"`, a
retail tenant browsing the pricing page saw hospitality/pharmacy family plans mixed in with
their own (`service_tag` alone can't disambiguate the family — only `plan_code` could,
un-queryably). `SubscriptionPlan` gained an additive, indexed `use_case` column (nullable —
absent means "not vertical-specific, matches any tenant") and `ListPlans`/`ListPlansWithPrices`
gained a matching `use_case` query param. `cmd/seed`'s existing `useCaseFamily` struct now
carries `useCase` (hosp→`hospitality`, duka→`retail`, dawa→`pharmacy`) and every PowerSuite +
`SUPPORT_*` create/update call sets it — no separate backfill script; re-running the normal
seed Job backfills existing rows (verified locally, not yet re-run in prod — see item 1 above,
this is now also part of that same rollout step). auth-ui's Billing tab and subscriptions-ui's
own plans page (`app/plans/page.tsx`) both consume this to filter what a tenant sees; the
subscriptions-ui fix also plugged a stale gap from the DAWA→AFYA_CHEMIST migration note above
— `hospital` was never a key in that page's `USECASE_GROUPS` map at all, so a hospital-service
tenant fell through to "show every group" instead of just its own `AFYA_*` plans.

## MarketFlow standalone plans: Autopilot (seeded, 2026-11-14)

My decision of 2026-11-14 puts Autopilot on the five standalone `MARKETFLOW_*` plans seeded by
`cmd/seed/plans_marketflow.go` (Starter, Lite, Growth, Pro, Business, back since 2026-11-11). It replaces the
Autopilot rows of the proposed AI Studio tables below.

| Code | Kind | Starter | Lite | Growth | Pro | Business |
|---|---|---|---|---|---|---|
| `marketflow_autopilot` (Autopilot agents) | feature | | yes | yes | yes | yes |
| `autopilot_auto_publish` (publish after the veto window) | feature | | | | yes | yes |
| `max_autopilot_agents` | limit (`tier_limits_json`) | no key | 1 | 3 | 10 | -1 (unlimited) |

* All three are in the feature catalog (`cmd/seed/feature_catalog.go`) with `service_tag: marketflow`, category
  AI Studio (the limit sits under Limits) and a description. The limit follows the MarketFlow convention: the
  value lives in the plan's `tier_limits_json`, -1 is unlimited, and no `default_limit` is set.
* marketflow-api reads `autopilot_auto_publish` strictly (fail closed, no demo bypass) through
  `custom_agents.AutoPublishFeature`, together with the tenant's acceptance of the Autopilot terms. Below Pro every
  Autopilot draft waits for approval.
* Production gets the rows on the next pod start: `scripts/entrypoint.sh` runs `subscription-seed` after the
  migrator, and the seed upserts the catalog by `feature_code` and rewrites each MarketFlow plan's features and
  limits, so a rerun changes nothing.
* PowerSuite plans that carry the CRM block get the Autopilot of the MarketFlow tier they match
  (`psMarketflowTier` and `psAutopilotFeatures` in `cmd/seed/plans_powersuite_usecase.go`). The same applies to their
  `SUPPORT_*` rows, which reuse the same features and limits:

| PowerSuite tier | Matches | Why | `marketflow_autopilot` | `autopilot_auto_publish` | `max_autopilot_agents` |
|---|---|---|---|---|---|
| Basic (tier 1) | none | no CRM block at tier 1 | | | no key |
| Professional (tier 2) | MarketFlow Growth | `psCRMBlock(2)` with presenter and cinematic videos, no premium videos, no custom domain | yes | | 3 |
| Gold (tier 3) | MarketFlow Business | `psCRMBlock(3)` with white label, premium videos and unlimited CRM limits | yes | yes | -1 (unlimited) |

  The limit is added in `useCaseSuiteLimits`. ERP plans include Gold or Enterprise of every business type since
  2026-12-30, so they carry the CRM block and the Autopilot of Gold too. PowerSuite plans still include no AI
  credits: Autopilot runs on credits the business buys.

## MarketFlow AI Studio plans (proposed, not seeded, 2026-10-22)

Status: **proposed, not seeded.** Design source: `.claude/plans/marketflow-ads-autopilot-2026-10-22.md`
(section 4.4.2). Credit pricing rules are in `../messaging-credits.md`, under "AI credits for video ads".

### Why a MarketFlow family returns

The standalone `MARKETFLOW_*` plans were removed on 2026-09-11 because every CRM feature they granted already
existed in PowerSuite. The AI Studio family is a different product: monthly AI-credit allowances and video-ad
capabilities (generation, publishing, paid ads launch, Autopilot agents). It is sold standalone or on top of
PowerSuite, because FBOs, course sellers and service businesses need marketing without buying a POS suite. The CRM
features stay in the PowerSuite blocks above and are not duplicated here.

**Current state (2026-11-15):** this Studio family was never built. The live MarketFlow plans are the five
`MARKETFLOW_*` tiers in `cmd/seed/plans_marketflow.go`. Paid tiers include `ai_credits_monthly` (Lite 50,
Growth 150, Pro 400, Business 1,000; Starter none; none during a paid trial). PowerSuite never
includes AI credits; its Pro and Gold tiers include `chat_turns_daily` 60 and 300, Basic none. The table below is
the older proposal, kept for history.

Plan codes: `MARKETFLOW_STUDIO_STARTER`, `MARKETFLOW_STUDIO_GROWTH`, `MARKETFLOW_STUDIO_PRO` on the existing
`marketflow` product (`service_tag: marketflow`, no `use_case`, so it matches any tenant). Each row carries
`ai_credits_monthly`, and the hourly credits refill adds it to the base plan's allowance.

### Tiers

| | Starter | Growth | Pro |
|---|---|---|---|
| Price per month | KES 1,500 | KES 3,500 | KES 7,500 |
| `ai_credits_monthly` | 220 | 520 | 1,120 |
| KES per credit (above KES 5 cost) | 6.82 (36%) | 6.73 (35%) | 6.70 (34%) |
| Roughly buys per month | 13 template ads, or 4 presenter ads | 32 template ads, or 11 presenter ads | 70 template ads, or 24 presenter ads |

### Features (strict superset per tier)

| Code | Starter | Growth | Pro |
|---|---|---|---|
| `ai_static_ads` (posters and carousels, proposed 2026-10-22 for the MarketFlow Marketing OS) | yes | yes | yes |
| `ai_video_template` | yes | yes | yes |
| `ai_video_presenter` | | yes | yes |
| `ai_video_cinematic` (Lite and Fast models) | | yes | yes |
| `paid_ads_launch` | | yes | yes |
| `autopilot_auto_publish` | | yes | yes |
| `ai_video_presenter_premium` | | | yes |
| `ai_video_cinematic_premium` (Standard models) | | | yes |
| `custom_avatar` | | | yes |
| `marketflow_autopilot` | yes | yes | yes |
| `marketflow_story_series` (episodic drama ads with recurring characters, 2026-12-05; `story_episodes_monthly`: Growth 8, Pro 30, Business unlimited) | | yes | yes |
| `marketflow_story_ideas` (ready-made story series ideas, 2026-12-05) | | yes | yes |

### Limits

| Key | Starter | Growth | Pro |
|---|---|---|---|
| `max_connected_social_accounts` | 3 | 8 | 20 |
| `max_autopilot_agents` | 1 | 3 | 10 |
| `max_brand_kits` | 1 | 1 | 3 |

### Related PowerSuite changes (proposed)

* PowerSuite and ERP plans grant no `ai_credits_monthly` (owner decision 2026-11-04). AI credits come from MarketFlow plans
  or purchased bundles only. See `messaging-credits.md` for the rollout note.
* PowerSuite Pro and Gold get `ai_video_template` and `ai_static_ads`, so those tenants can try the studio with purchased credits.
* A tenant without a plan pre-buys refill bundles (see `messaging-credits.md`) and can then use every video type except `custom_avatar` and Autopilot.
* A trial grants 30 credits once per verified phone and business.

These rows need a reseed, a feature catalog entry for each new code (`cmd/seed/feature_catalog.go`), and the platform
owner's confirmation of the prices before seeding.
