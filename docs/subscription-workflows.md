# Subscription System — Workflows & Architecture Reference

> **Service:** `subscriptions-api` (Go + Ent ORM + NATS + Redis + PostgreSQL)
> **UI:** `subscriptions-ui` (Next.js App Router + TanStack Query v5)
> **Last updated:** 2026-05-30

---

## Table of Contents

1. [Architecture Overview](#1-architecture-overview)
2. [Subscription States](#2-subscription-states)
3. [New Tenant Auto-Provisioning](#3-new-tenant-auto-provisioning)
4. [Trial → First Payment → ACTIVE](#4-trial--first-payment--active)
5. [Monthly / Annual Renewal](#5-monthly--annual-renewal)
6. [Payment Failure & Dunning](#6-payment-failure--dunning)
7. [Auto-Renew Toggle](#7-auto-renew-toggle)
8. [Usage Tracking (22 Subjects)](#8-usage-tracking-22-subjects)
9. [Feature Gating](#9-feature-gating)
10. [Service Charges (Dual Revenue)](#10-service-charges-dual-revenue)
11. [Coupon Redemption & Credit Wallet](#11-coupon-redemption--credit-wallet)
12. [Purchasable Addons](#12-purchasable-addons)
13. [Custom Tenant Addons (Admin-Managed)](#13-custom-tenant-addons-admin-managed)
14. [Platform Admin — Tenant Management](#14-platform-admin--tenant-management)
15. [codevertex-demo Bypass](#15-codevertex-demo-bypass)
16. [codevertex Platform Owner — No Subscription](#16-codevertex-platform-owner--no-subscription)
17. [Frontend ↔ Backend API Map](#17-frontend--backend-api-map)
18. [Seeded Data Reference](#18-seeded-data-reference)
19. [Support agreements for one-time licenses](#19-support-agreements-for-one-time-licenses-2026-10-04)
20. [Signup trial expiry, upgrade trials and scheduled plan changes](#20-signup-trial-expiry-upgrade-trials-and-scheduled-plan-changes-2026-10-27)

---

## 1. Architecture Overview

```
┌────────────────────────────────────────────────────────────────────┐
│                        subscriptions-ui                             │
│  Next.js App Router · TanStack Query v5 · Zustand · shadcn/ui      │
│                                                                     │
│  pages/                                                             │
│   /plans           /billing        /settings      /usage            │
│   /platform/tenants    /platform/subscriptions    /platform/coupons │
│   /platform/tenants/[id]   /platform/configs                        │
│                                                                     │
│  lib/api/*.ts → apiClient (Axios + X-Tenant-ID header injection)    │
│  hooks/use*.ts → TanStack Query (cache key includes tenantId)       │
└──────────────────────┬─────────────────────────────────────────────┘
                       │  HTTP (Axios + JWT Bearer + X-Tenant-ID)
                       ▼
┌──────────────────────────────────────────────────────────────────┐
│                    subscriptions-api (Go)                         │
│  chi router · Ent ORM · httpware middleware                       │
│                                                                   │
│  Handlers: subscription, billing, feature, usage, addon          │
│            coupon, plan, service_charge, config, admin            │
│                                                                   │
│  Jobs:  renewal.go (expiry + renewal, hourly)                     │
│  Consumers: payment_consumer  outlet_created  usage_consumer      │
└──┬────────────────┬──────────────────────┬───────────────────────┘
   │                │                      │
   ▼                ▼                      ▼
PostgreSQL       Redis (counters)      NATS JetStream
(Ent ORM)        usage buckets         pub/sub + outbox
                 feature cache
                 subscription cache
```

---

## 2. Subscription States

```
  [NEW TENANT] ──auto-provision──▶ TRIAL
                                      │
                              trial_ends_at
                              approaches in
                              24h window
                                      │
                     auto_renew=false │ auto_renew=true (default)
                                ▼     ▼
                            EXPIRED   Treasury payment intent
                                          │
                             payment   payment
                             failed    succeeded
                               │          │
                               ▼          ▼
                           SUSPENDED    ACTIVE ◀─── admin override
                               │          │
                     max retries │        │ period_end
                     exceeded    │        │ approaches
                               ▼          ▼
                           CANCELLED   renewal cycle →
```

| State | Description |
|---|---|
| `TRIAL` | Free trial; full feature access; `trial_ends_at` (equal to `current_period_end`) is the expiry. Since 2026-10-27 a lapsed paid-plan trial gets the 7-day grace, then EXPIRED (section 20) |
| `ACTIVE` | Paid and active; `current_period_end` is the next billing date |
| `EXPIRED` | Period ended, no renewal initiated or payment not started |
| `SUSPENDED` | Payment failed; dunning in progress; feature access restricted |
| `CANCELLED` | Tenant cancelled or max dunning attempts exhausted |

---

## 3. New Tenant Auto-Provisioning

```
[auth-api] tenant created (sign-up, or a platform owner or service creating one)
      │
      │ auth.StartTrial: the plan chosen, else the use case's plan
      │ POST /api/v1/subscription
      │   { tenant_id, plan_code, trial_days: 14, tenant_slug, tenant_name }
      ▼
[subscriptions-api] service.CreateSubscription
      │
      └─▶ TenantSubscription row created
            status = TRIAL
            trial_ends_at = now + 14 days
            current_period_end = trial_ends_at
```

auth-api owns the trial. The plan per use case is `TrialPlan` in its `internal/services/usecase`
catalogue. A failed call is kept on the tenant and tried again by auth-api's sweep every 15 minutes,
with a growing wait and at most 8 times. A use case without a trial plan gets none, and the platform
owner assigns one. This service does not listen to `auth.tenant.created`: the consumer that did asked
for a `STARTER` plan that does not exist and never created anything (removed 2026-12-28). The seeded
`subscriptions.trial_days` is never read.

> **Frontend:** `/plans` page allows tenants to select a different plan at onboarding.
> Selecting a plan calls `POST /subscription` with `{ plan_code, billing_cycle, tenant_id? }`.

---

## 4. Trial → First Payment → ACTIVE

```
TRIAL subscription
  │
  │  (renewal job runs every hour; offset 30 min from expiry job)
  ▼
[renewal.go: initiateRenewals()]
  │
  ├─ Queries TRIAL/ACTIVE subs expiring within 24h
  │
  ├─ Checks auto_renew in metadata (missing = true, explicit false = skip)
  │
  ├─ FREE plan? ──yes──▶ Extend period by 30 days (no payment)
  │
  └─ PAID plan + saved card? ──yes──▶ InvoiceService.ChargeSavedCard
                          (period invoice, then
                           POST /api/v1/s2s/{tenant_id}/payments/intents/charge-saved-card,
                           reference SUB-...-C{yymmdd}, once per invoice per day)
                               │
                               │ Treasury charges the saved Paystack card
                               ▼
                     [Paystack processes card]
                               │
                      success  │  failure
                         ┌─────┘  └─────┐
                         ▼              ▼
              treasury.payment      treasury.payment
              .succeeded            .failed
                         │              │
                         ▼              ▼
             [payment_consumer]   [dunning flow]
                         │
                         ├─ svc.RenewSubscription()
                         │      → status = ACTIVE
                         │      → current_period_start = now
                         │      → current_period_end = now + cycle
                         │
                         └─ creditService.EarnLoyaltyCredits()
                                → 5% of payment as KES credits
```

---

## 5. Monthly / Annual Renewal

```
ACTIVE subscription approaching current_period_end
  │
  ▼
[renewal.go: expiry job] ── runs every hour ──▶
  │  An ACTIVE or TRIAL sub past period_end enters grace (grace_until, 7 days):
  │    outbox grace_started (trial_ended for a trial), then daily grace_reminder (grace.go)
  │  Grace elapsed unpaid: marks it EXPIRED, outbox subscription.expired (access blocked email)
  │  See section 21 for what each event carries
  │
  ▼
[renewal.go: initiateRenewals()] ── runs every hour (offset 30m) ──▶
  │  Finds subs expiring within 24h window
  │  Same flow as Trial → ACTIVE (see §4)
  │
  ▼
Payment succeeded ──▶ RenewSubscription()
  │  Updates: status=ACTIVE, period advanced by billing_cycle
  │  Publishes outbox event: subscription.renewed
  │
  ▼
Tenant continues using platform uninterrupted
```

**Billing cycle periods:**

Every recurring plan is priced **per month** (`base_price`); the tenant chooses the billing
period at subscribe/renew time (`billing_cycle` on the tenant subscription — there are no
separate per-cycle plan rows; the legacy `*_YEARLY` rows are retired by the seed). The
period price is `paid months × base_price`. Paid months equal the period's months unless the
plan carries a `PREPAY_FREE_MONTHS` discount rule (the PowerSuite families since 2026-12-09:
12 months upfront pays for 10). `PaidMonths` in `billing_cycle.go` applies it at checkout, on
the renewal invoice, on standing orders, on plan-change invoices and in upgrade proration.
Add-ons are billed for the full period.

| Cycle | Months | Period added | One-time setup fee |
|---|---|---|---|
| `MONTHLY` | 1 | +1 month | Charged on first invoice/checkout |
| `QUARTERLY` | 3 | +3 months | Waived where the plan's threshold is 3 (Lite), else charged |
| `SEMI_ANNUAL` | 6 | +6 months | **WAIVED** (≥ 6 months) |
| `ANNUAL` | 12 | +12 months | **WAIVED** (≥ 6 months) |
| `ONE_TIME` | — | No renewal (perpetual) | Per plan (PowerSuite licences include onboarding) |

**Setup fee, once only (`internal/modules/subscriptions/setup_fee.go`):** the fee is charged
on the tenant's first paid period and never again, so upgrades, downgrades, renewals and
returning after a cancellation do not charge it. It applies only while the switch is on for the
tenant: `subscriptions.setup_fee_enabled` in service config, a tenant row over the platform row,
on when neither exists. The platform owner sets it per tenant on the tenant page
(`PUT /api/v1/admin/tenants/{tenant_id}/setup-fee/policy`). Switching it on after the tenant has
paid does not bill them. `GET /api/v1/subscription/setup-fee?plan_code=` returns what the
checkout will charge, and the subscribe page shows that figure.

**Setup-fee waiver (`internal/modules/subscriptions/billing_cycle.go`):** paying for
the plan's waiver threshold or more months up front waives the one-time onboarding and
training fee entirely. The threshold is plan metadata `setup_fee_waiver_min_months` (6 when
unset, 3 on PowerSuite Lite), copied onto the subscription at create, plan change and admin
assign so renewals and coupons read it from the subscription (`WaiverMonths`). A one-time
licence never waives. The fee — it never appears on the invoice or checkout total. The waiver is stamped in
subscription metadata (`setup_fee_waived`, `setup_fee_waived_amount`,
`setup_fee_waiver_reason`) and `setup_fee_amount` is zeroed. **Discount exclusivity:** a
subscription with an active waiver gets no other special discount — coupon redemption is
rejected for it; manual discounts/coupons apply only where the waiver does not.

**Changing the period:** `PUT /subscription/billing-cycle { billing_cycle }` switches the
period effective next renewal (and applies the waiver immediately when the fee is still
uncharged). At checkout, `POST /subscription/initiate { plan_code, billing_cycle }` binds
the choice to the created payment intent via `pending_*` subscription metadata;
`RenewSubscription` applies it only when the paying intent matches (`pending_intent_id`),
so an abandoned checkout can never change the cycle of a later payment.

**Paying an invoice by hand (2026-12-30):** money recorded on a renewal invoice in treasury arrives
as `treasury.payment.success` with `origin: invoice_settled` and names the plan that invoice billed.
The renewal ignores that plan (`planChosenBy` in `payment_consumer.go`): the payer did not choose it,
and a tenant moved to another plan after the invoice went out would otherwise fall back to the old
one. A plan change scheduled for the renewal is still applied.

---

## 6. Payment Failure & Dunning

```
Treasury reports payment failure
  │
  │ publishes: treasury.payment.failed
  │   { tenant_id, reference_type: "renewal", intent_id }
  ▼
[payment failure consumer / webhook]
  │
  ├─ Sets subscription.status = SUSPENDED
  └─ Publishes outbox event: subscription.payment_failed

[dunning job, daily, billing/dunning_service.go]
  ├─ Skips exempt tenants and dormant accounts awaiting purge (pending_purge)
  ├─ First sight: stores metadata.dunning {started_at, period_end, attempts: 0}
  ├─ Retry day reached: attempts + 1, InvoiceService.ChargeSavedCard (same charge as renewal)
  └─ Past day 7 with 3 attempts: CancelSubscription(reason dunning_exhausted)

                    SUSPENDED
                       │
         ┌─────────────┼─────────────┐
         │             │             │
      attempt 1     attempt 2     attempt 3
      day +1        day +3        day +7
         │             │             │
         └─────────────┴──────┬──────┘
                              │
                    payment   │   still failing
                    succeeds  │   after attempt 3
                       │      ▼
                       ▼   CANCELLED
                    ACTIVE    │
                              └─▶ outbox: subscription.cancelled
```

Days count from `metadata.dunning.started_at`, not `updated_at`: every metadata write moves `updated_at`, so the old clock restarted after each retry and dunning never got past the first attempt. A later suspension (another `period_end`) starts a fresh state. Until 2026-11-01 the retry posted to `/api/v1/payments/intents`, a Treasury route that does not exist, so no dunning retry ever charged.

**Frontend dunning banner** (billing page, planned; no UI reads the dunning state yet):
- Status `SUSPENDED` → shows "Payment failed. Retry on [date]. Attempt X of 3."
- CTA: "Update Payment Method" → triggers Paystack card setup flow

---

## 7. Auto-Renew Toggle

```
Frontend: /settings page
  │
  │  PUT /subscription/settings
  │  { autoRenew: false }
  │  X-Tenant-ID: <tenant_id>
  ▼
[subscription handler: UpdateSettings()]
  │
  └─ Stores: metadata["auto_renew"] = false

At next renewal cycle:
  [renewal.go: initiateRenewals()]
    │
    ├─ Reads metadata["auto_renew"]
    │    • nil / missing → renew (default true)
    │    • explicit false → skip renewal
    │
    └─ If false: log + continue loop, no Treasury intent created
```

> **Warning:** If `auto_renew=false` AND no payment initiated, the subscription will
> transition to EXPIRED via the expiry job after `current_period_end` passes.

---

## 8. Usage Tracking (22 Subjects)

```
[microservice emits billable event]
  │
  │ e.g.: ordering.order.created { tenant_id, order_id, ... }
  │       auth.user.created       { tenant_id, roles: ["rider"] }
  │       pos.sale.finalized      { tenant_id, order_id, ... }
  ▼
[NATS JetStream]
  │
  │ durable consumer: subscription-service-usage-tracker
  ▼
[UsageConsumer.handle()]
  │
  ├─ Maps subject → metric_type (usageSubjectMappings)
  │   "ordering.order.created"      → metric: "orders"
  │   "auth.user.created" + rider   → metric: "riders"
  │   "pos.sale.finalized"          → metric: "transactions"
  │   "logistics.delivery.created"  → metric: "deliveries"
  │   ... (22 total subjects)
  │
  ├─ Increments Redis counter:
  │   key: usage:{tenant_id}:{metric_type}:{period_start}
  │   INCRBY 1 with TTL
  │
  └─ INSERT usage_event row into PostgreSQL (audit trail)

[Tenant queries GET /usage]
  │
  ├─ Reads Redis counters (fast path)
  ├─ Compares against plan tier_limits
  └─ Returns { metrics: [{ name, key, used, limit, unit, resetDate }] }
```

**Tracked Metrics by Service:**

| Subject | Metric | Service |
|---|---|---|
| `ordering.order.created` | orders | ordering |
| `cafe.order.created` | orders | cafe |
| `pos.sale.finalized` | transactions | pos |
| `pos.device.registered` | devices | pos |
| `pos.table.created` | tables | pos |
| `inventory.product.created` | products | inventory |
| `inventory.warehouse.created` | warehouses | inventory |
| `logistics.delivery.created` | deliveries | logistics |
| `logistics.fleet.member_invited` | riders | logistics |
| `logistics.task.eta_updated` | tracking_requests | logistics |
| `auth.user.created` (role-aware) | staff / admins / riders | auth |
| `auth.outlet.created` | outlets | auth |
| `notifications.email.sent` | emails_sent | notifications |
| `marketflow.campaign.created` | campaigns | marketflow |

**SMS, WhatsApp and push**: SMS and WhatsApp are not metered by usage events. Each send is charged against
the credits ledger (bundles, plan allowance, KES 1 overage) through the S2S consume call, see
[messaging-credits.md](messaging-credits.md). Push is free and not metered.

**TruLoad weighings** (2026-12-15): TruLoad reports each weighing to `POST /api/v1/usage` itself and publishes no usage event, so I dropped the unused `truload.shipment.created` subscription.

**POS sales versus orders** (2026-11-12): I count a finalized POS sale once, as a transaction only, so `max_orders_per_month` now meters online ordering alone; I dropped `pos.transaction.created`, which pos-api never published and which would have counted each sale twice.

**Metrics without a NATS subject**: external eTIMS calls are charged by treasury-api's API-key
middleware before the sale is transmitted (token pre-flight through `SpendTokens`), not reported
afterwards; treasury's old `POST /usage/report` client was removed on 2026-10-18.

**Limit checks versus counting**: a service that must refuse an action at the limit asks
`POST /usage/check` (decision only) and lets the event consumer above do the counting, deduplicated
per event. pos-api and ordering-backend both work this way. ordering-backend called
`/usage/report` until 2026-10-18 (`19958a5`), which counted every order twice against
`max_orders_per_day` because `ordering.order.created` is counted too.

**Idempotency ledger**: the consumers record each event in `processed_events` (shared-events
`IdempotencyStore`); a daily job deletes rows older than 30 days (`c4bb773`). Before it existed,
an August 2026 pos.sale.finalized redelivery storm left 4.8M rows and the database at 2 GB (25 MB
after the 2026-10-18 cleanup).

---

## 9. Feature Gating

```
[microservice] needs to check feature access
  │
  │ GET /api/v1/features/{feature_code}/check
  │     X-API-Key: INTERNAL_SERVICE_KEY
  │     X-Tenant-ID: <tenant_id>
  │     (or JWT token)
  ▼
[FeatureHandler.CheckFeature()]
  │
  ├─ Check Redis cache: features:{tenant_id}:{feature_code}
  │   Cache HIT → return cached result (TTL: 5 min)
  │
  ├─ Cache MISS:
  │   ├─ Query TenantSubscription for tenant
  │   ├─ If status = SUSPENDED → most features locked
  │   ├─ If isDemoTenant(slug) → all features allowed
  │   │
  │   ├─ Query PlanFeature for (plan_id, feature_code, is_included=true)
  │   │   → Feature exists → allowed
  │   │   → Feature missing → denied
  │   │
  │   └─ Write result to Redis (TTL 5 min)
  │
  └─ Returns { allowed: true/false, reason: "..." }

[FeatureHandler.ListFeatures()]
  │
  └─ Returns all features for tenant's current plan
     including: addon features (is_included=false) + purchased status
```

**Cache invalidation:** `InvalidateCache(ctx, tenantID)` is called on:
- Subscription status change (activate, suspend, cancel)
- Plan change
- Addon purchase / removal
- Admin override

---

## 10. Service Charges (Dual Revenue)

```
Dual revenue model:
  ┌──────────────────────────────┐
  │  Monthly subscription fee    │ ← KES 2,500–12,500/mo (Paystack)
  └──────────────────────────────┘
  ┌──────────────────────────────┐
  │  Per-transaction charge      │ ← % or flat per treasury transaction
  └──────────────────────────────┘

[treasury-api processes a transaction]
  │
  │ S2S call: GET /api/v1/service-charges/for-tenant
  │           X-API-Key: INTERNAL_SERVICE_KEY
  │           X-Tenant-ID: <tenant_id>
  │           ?service=ordering
  ▼
[ServiceChargeHandler.GetForTenant()]
  │
  ├─ Lookup TenantSubscription for tenant
  ├─ Look for explicit tenant-level charge assignment
  │   (tenant_service_charges table)
  ├─ Fallback to: default service charge plan for the service
  │
  └─ Returns: { charge_type, charge_value, min_charge, max_charge }

[treasury-api applies charge]
  │
  └─ Deducts platform cut from transaction
     e.g. SC_ORDERING_5PCT → 5% of order value, min KES 50, max KES 5,000
```

**Seeded Service Charge Plans:**

| Code | Type | Value | Service | Default |
|---|---|---|---|---|
| `SC_ORDERING_5PCT` | PERCENTAGE | 5% | ordering | ✓ |
| `SC_ORDERING_3PCT` | PERCENTAGE | 3% | ordering | – |
| `SC_LOGISTICS_7PCT` | PERCENTAGE | 7% | logistics | ✓ |
| `SC_POS_2PCT` | PERCENTAGE | 2% | pos | ✓ |
| `SC_UNIVERSAL_FLAT_50` | FLAT | KES 50 | all | – |
| `SC_TRULOAD_10PCT` | PERCENTAGE | 10% | truload | ✓ |

`SC_MARKETFLOW_ADS` (5% of ad budgets) and `SC_MARKETFLOW_AI_CREDIT` are retired: the seed deactivates them. MarketFlow ad budgets go to the client's own ad account at cost, and MarketFlow bills only AI credits (plan or prepaid bundles in the credits ledger).

---

## 11. Coupon Redemption & Credit Wallet

```
[Tenant] enters coupon code on /billing page
  │
  │ POST /subscription/coupon/redeem
  │ { code: "WELCOME20" }
  │ X-Tenant-ID: <tenant_id>
  ▼
[CouponHandler.RedeemCoupon()]
  │
  ├─ Look up coupon by code
  ├─ Validate: is_active, not expired, max_redemptions not reached
  ├─ Validate: applicable to tenant's current plan (applicable_plan_codes[])
  │
  ├─ Calculate credit value:
  │   PERCENTAGE → current_plan_price × (value/100)
  │   FIXED_KES  → value KES directly
  │   FREE_MONTHS → n × monthly_plan_price
  │
  ├─ creditService.AddCredits(ctx, tenantID, amountKes, "coupon", ...)
  │   INSERT credit_wallet_transaction + UPDATE credit_wallet balance
  │
  ├─ Increment coupon.current_redemptions
  │
  └─ Returns { message, credits_earned, new_balance }

[At next billing cycle]
  │
  │ GET /billing/invoice-preview
  ▼
[BillingHandler.GetInvoicePreview()]
  │
  ├─ Get credit_wallet.balance_kes
  ├─ Compute estimated_total = base_price + overages + addons
  ├─ credits_to_apply = min(credits, estimated_total)
  └─ Returns: { estimated_total_kes, credits_to_apply_kes, ... }
```

**Loyalty Credits (earned on payment):**

```
[payment_consumer: treasury.payment.succeeded]
  │
  └─ creditService.EarnLoyaltyCredits(ctx, tenantID, amountKes, intentID)
       → credits = amountKes * 0.05 (5% loyalty rate)
       → INSERT credit_wallet_transaction, type="loyalty"
```

---

## 12. Purchasable Addons

Addons are `PlanFeature` records with `is_included=false` that tenants can purchase individually.

```
[Tenant] views /billing page → Addons section
  │
  │ GET /addons
  │ X-Tenant-ID: <tenant_id>
  ▼
[AddonHandler.ListAddons()]
  │
  ├─ Get tenant's plan_id from TenantSubscription
  ├─ Query PlanFeature WHERE plan_id=? AND is_included=false
  ├─ Check metadata["purchased_addons"] for already-purchased codes
  └─ Returns: [{ feature_code, plan_id, limit_value, overage_unit_price, purchased }]

[Tenant purchases addon]
  │
  │ POST /addons/{feature_code}/purchase
  │ { return_url: "..." }        ← optional, for payment redirect
  ▼
[AddonHandler.PurchaseAddon()]
  │
  ├─ Validate addon exists for plan (is_included=false)
  ├─ Check not already purchased (metadata["purchased_addons"])
  │
  ├─ FREE addon (overage_unit_price == 0)?
  │   └─▶ activateAddon() → metadata["purchased_addons"] += [feature_code]
  │        InvalidateCache() → feature check immediately reflects new addon
  │
  └─ PAID addon?
       └─▶ POST /api/v1/s2s/{tenant_id}/payments/intents
              {
                amount: feature.overage_unit_price,
                reference_type: "addon_purchase",
                metadata: { feature_code, addon: true }
              }
             Returns: { status: "payment_required", intent: { ... } }

[After payment success — treasury.payment.succeeded event]
  │  reference_type = "addon_purchase"
  ▼
[payment_consumer or webhook handler]
  └─ activateAddon() → metadata["purchased_addons"] += [feature_code]
     metadata["addon_activated_at_{code}"] = now
     InvalidateCache()
```

**Remove addon:** `DELETE /addons/{feature_code}` — removes from `metadata["purchased_addons"]`, invalidates cache.

---

## 13. Custom Tenant Addons (Admin-Managed)

Unlike plan addons (§12) which are self-service, custom addons are bespoke line items added by platform admins per-tenant (e.g. dedicated support, custom integration hours, hardware).

**Real example (2026-08-18)**: the one-time eTIMS assisted-integration fee (`billing_cycle:
"one_time"`, `unit_price_kes: 35000|85000|180000`, `service_code: "treasury"`,
`service_addon_type: "etims_integration"`) — created manually once a platform admin approves an
`IntegrationRequest` (owned by auth-api) with `integration_mode: "assisted"`. Skipped entirely for
`self_serve` requests, which pay only ongoing usage (§8, `etims_transactions`).

```
[Platform admin] on /platform/tenants/[id] page
  │
  │ POST /admin/tenants/{tenant_id}/custom-addons
  │ {
  │   name: "Dedicated Support",
  │   billing_cycle: "monthly",
  │   unit_price_kes: 5000,
  │   quantity: 1,
  │   notes: "SLA commitment Q3 2026"
  │ }
  ▼
[CustomAddonHandler.CreateAddon()]
  │
  └─ Creates custom_addon row linked to tenant
     Status: ACTIVE
     Appears in GET /billing/invoice-preview as addons_total_kes line items

[At billing time]
  └─ BillingHandler includes active custom addons in invoice preview + charge
```

---

## 14. Platform Admin — Tenant Management

```
[Platform admin] — has JWT claim is_platform_owner=true

Top-nav tenant filter (Zustand: useTenantFilterStore)
  │  selectedTenant = { id: "...", slug: "...", name: "..." }
  │
  │  apiClient injects header: X-Tenant-ID: <selectedTenant.id>
  ▼
[subscriptions-api: resolveTenantID(r)]
  │
  ├─ IsPlatformOwner(ctx) = true
  │   ├─ X-Tenant-ID header present? → return it (managing selected tenant)
  │   ├─ ?tenantId= query param?     → return it (legacy)
  │   └─ Neither?                    → return "" (platform-wide view)
  │
  └─ IsPlatformOwner(ctx) = false (regular tenant)
      ├─ X-Tenant-ID header present? → return it (explicit)
      └─ Neither?                    → httpware.GetTenantID(ctx) (JWT claims)
```

**Admin-only routes** (middleware: `requirePlatformOwner`):

```
GET  /admin/tenants                      → list all tenants
GET  /admin/subscriptions                → list all subscriptions (with dunning state)
GET  /admin/plans                        → list/manage all plans
PUT  /admin/plans/{id}                   → update plan (price, limits, trial, features)
GET  /admin/tenants/{id}/custom-addons   → list tenant custom addons
POST /admin/tenants/{id}/custom-addons   → create custom addon
PATCH /admin/tenants/{id}/custom-addons/{aid} → update addon
POST /admin/tenants/{id}/subscription/extend-trial → extend trial end date
POST /admin/tenants/{id}/credits/gift    → gift KES credits
GET  /admin/usage/tenants/{id}           → view tenant usage metrics
PUT  /admin/usage/tenants/{id}/override  → override a usage counter (NATS correction)
GET  /admin/coupons                      → list coupons
POST /admin/coupons                      → create coupon
PATCH /admin/coupons/{id}               → update coupon
DELETE /admin/coupons/{id}              → delete coupon
GET  /admin/configs                      → list service configs
POST/PUT/DELETE /admin/configs           → manage configs
GET  /platform/stats                     → MRR, active tenants, churn, trial count
```

---

## 15. codevertex-demo Bypass

```
Request from tenant with slug = "codevertex-demo"
  OR JWT claim is_demo = true
  │
  ▼
[subscription.go: isDemoTenant()]
  │
  ├─ Matches slug "codevertex-demo" OR is_demo=true in JWT
  │
  └─ Returns synthetic subscription:
       {
         id: "demo-subscription-id",
         plan_code: "DEMO_UNLIMITED",
         status: "ACTIVE",
         features: [ALL features],
         limits: { all: -1 },   ← unlimited
       }
       → No DB record required
       → Bypasses all feature gating
       → Bypasses all usage limits
```

---

## 16. codevertex Platform Owner — No Subscription

```
Request from tenant with slug = "codevertex"
  AND JWT claim is_platform_owner = true
  │
  ▼
[httpware middleware: IsPlatformOwner()]
  │
  └─ Platform owner has unrestricted access without a subscription record.
     Routes gated by requirePlatformOwner middleware are accessible.
     Routes that require tenant-specific data use resolveTenantID():
       → If X-Tenant-ID present → acts on that tenant
       → If absent → platform-wide view (admin listings, stats)
```

---

## 17. Frontend ↔ Backend API Map

| Page | Hook | API Function | Backend Endpoint |
|---|---|---|---|
| `/plans` | `usePlans()` | `lib/api/plans.ts: getPlans()` | `GET /plans` |
| `/billing` | `useBilling()` | `lib/api/billing.ts: getBilling()` | `GET /billing` |
| `/billing` | `useInvoicePreview()` | `getInvoicePreview()` | `GET /billing/invoice-preview` |
| `/billing` | `useCreditWallet()` | `getCreditWallet()` | `GET /billing/credits` |
| `/billing` | `useRedeemCoupon()` | `redeemCoupon()` | `POST /subscription/coupon/redeem` |
| `/billing` | `useSetupPaymentMethod()` | `setupPaymentMethod()` | `POST /subscription/payment-method/setup` |
| `/billing` | `useStandingOrder()` | `getStandingOrder()` | `GET /subscription/standing-order` (treasury S2S `GET /s2s/{tenant}/payments/standing-order`) |
| `/billing` | `useRegisterStandingOrder()` | `registerStandingOrder(phone)` | `POST /subscription/standing-order` (amount and frequency from the plan and billing cycle; treasury registers the M-Pesa Ratiba order on the platform paybill) |
| `/settings` | inline query | `apiClient.get('/subscription/settings')` | `GET /subscription/settings` |
| `/settings` | inline mutation | `apiClient.put('/subscription/settings')` | `PUT /subscription/settings` |
| `/usage` | `useUsage()` | `lib/api/usage.ts: getUsage()` | `GET /usage` |
| `/platform/subscriptions` | `useAdminSubscriptions()` | `getAdminSubscriptions()` | `GET /admin/subscriptions` |
| `/platform/tenants` | `useAdminTenants()` | `getAdminTenants()` | `GET /admin/tenants` |
| `/plans`, `/upgrade`, `/downgrade` | `usePlanQuotes()` | `lib/api/plan-quotes.ts: getPlanQuotes()` | `GET /subscription/plan-quotes` |
| `/platform/tenants/[id]` | `useTenantPlanQuotes()` | `getTenantPlanQuotes(id)` | `GET /admin/tenants/{id}/plan-quotes` |
| `/platform/tenants/[id]` | `useTakePlanForTenant()` | `takePlanForTenant(id, plan, billNow)` | `POST /admin/tenants/{id}/plans` |
| `/platform/tenants/[id]` | `useRemoveTenantAddOn()` | `removeTenantAddOn(id, product)` | `DELETE /admin/tenants/{id}/add-ons/{product_code}` |
| `/platform/tenants/[id]` | `useAdminTenantAddons()` | `getAdminTenantAddons(id)` | `GET /admin/tenants/{id}/custom-addons` |
| `/platform/tenants/[id]` | `useAdminTenantUsage()` | `getAdminTenantUsage(id)` | `GET /admin/usage/tenants/{id}` |
| `/platform/coupons` | `useCoupons()` | `listCoupons()` | `GET /admin/coupons` |
| `/platform/configs` | `useConfigs()` | `getConfigs()` | `GET /admin/configs` |

**TanStack Query cache key pattern:**

```typescript
// Tenant-scoped: always include tenantKey in cache key
const selectedTenant = useTenantFilterStore(s => s.selectedTenant)
const tenantKey = selectedTenant?.id ?? null

useQuery({ queryKey: ['billing', tenantKey], ... })
useQuery({ queryKey: ['credit-wallet', tenantKey], ... })

// Platform-wide admin listings: no tenant key (always global)
useQuery({ queryKey: ['admin-subscriptions'], ... })
useQuery({ queryKey: ['admin-tenants'], ... })
```

---

## 18. Seeded Data Reference

### Tenant Subscriptions

| Tenant | Slug | Plan | Billing | Status | Trial Period |
|---|---|---|---|---|---|
| Masterspace Solutions | `mss` | ORDERING_GROWTH | MONTHLY | TRIAL | 14 days |
| Kenya Urban Roads Authority | `kura` | TRULOAD_STARTER | MONTHLY | TRIAL | 14 days |
| UltiChange | `ultichange` | ORDERING_STARTER | MONTHLY | TRIAL | 14 days |
| Codevertex | `codevertex` | — | — | Platform owner (unrestricted) | — |
| Demo Tenant | `codevertex-demo` | — | — | Demo bypass (synthetic ACTIVE) | — |

### Subscription Plans

| Plan Code | Price (KES/mo) | Trial | Description |
|---|---|---|---|
| ORDERING_STARTER | 2,500 | 30 days | Core ordering, 1 outlet, 5 riders, 300 orders/day |
| ORDERING_GROWTH | 6,000 | 14 days | Multi-outlet, 15 riders, 1,000 orders/day, advanced analytics |
| ORDERING_PROFESSIONAL | 12,500 | 14 days | Enterprise, unlimited outlets, unlimited admins |
| ORDERING_STARTER_YEARLY | 27,500 | 30 days | Annual billing (≈ 10 months price) |
| ORDERING_GROWTH_YEARLY | 66,000 | 14 days | Annual billing |
| TRULOAD_STARTER | 2,500 | 14 days | TruLoad logistics org — basic |
| TRULOAD_GROWTH | 6,000 | 14 days | TruLoad with fleet management |
| TRULOAD_PROFESSIONAL | 12,500 | 14 days | TruLoad enterprise |

### Coupons

| Code | Type | Value | Applicable Plans | Max Redemptions |
|---|---|---|---|---|
| `WELCOME20` | PERCENTAGE | 20% off | All | 1 per tenant |
| `ANNUAL10` | PERCENTAGE | 10% off | Annual plans only | Unlimited |
| `DEMO_FREE` | FREE_MONTHS | 1 month free | All | 1 per tenant |
| `STARTER500` | FIXED_KES | KES 500 | STARTER plans | 100 |
| `GROWTH1000` | FIXED_KES | KES 1,000 | GROWTH plans | 50 |

### Service Charge Plans

| Code | Type | Rate | Service | Default |
|---|---|---|---|---|
| `SC_ORDERING_5PCT` | PERCENTAGE | 5% (min KES 50, max KES 5,000) | ordering | ✓ |
| `SC_ORDERING_3PCT` | PERCENTAGE | 3% | ordering | – |
| `SC_LOGISTICS_7PCT` | PERCENTAGE | 7% | logistics | ✓ |
| `SC_POS_2PCT` | PERCENTAGE | 2% | pos | ✓ |
| `SC_UNIVERSAL_FLAT_50` | FLAT | KES 50 | all | – |
| `SC_TRULOAD_10PCT` | PERCENTAGE | 10% | truload | ✓ |

MarketFlow has no service-charge plan: `SC_MARKETFLOW_ADS` and `SC_MARKETFLOW_AI_CREDIT` are deactivated by the seed.

---

## Appendix: Key Metadata Fields on TenantSubscription

The `metadata` JSON column on `tenant_subscriptions` stores dynamic subscription state:

| Key | Type | Description |
|---|---|---|
| `auto_renew` | bool | `false` = skip renewal; missing = `true` (default) |
| `paystack_auth_code` | string | Saved card authorization for auto-charge |
| `payment_method` | object | `{ type, brand, last4, expiryMonth, expiryYear }` |
| `purchased_addons` | []string | Feature codes of self-service addons purchased |
| `addon_activated_at_{code}` | RFC3339 | When a specific addon was activated |
| `dunning` | object | `{ started_at, period_end, attempts }` for the current suspension (replaces `dunning_attempt`, dropped on the next write) |
| `billing_email` | string | Override billing email (fallback: JWT claims email) |
| `seeded` | bool | Internal flag indicating row was created by seed script |
| `tier` | string | Plan code snapshot at seed time |
| `tenant_name` | string | Tenant display name snapshot |
| `upgrade_trial` | object | Running upgrade trial (plan, base plan, `ends_at`, source); see upgrade-trials.md |
| `scheduled_plan_change` | object | Plan switch waiting for `effective_at` (the next renewal date) |
| `upgrade_trials_used` / `upgrade_trial_history` | []string / []object | Plans already tried; last 10 trials with outcome |
| `last_invoice_plan_id` | string | Plan the last renewal invoice billed |
| `last_invoice_plan_price` | number | Monthly price that invoice billed for the plan. A later plan change bills the difference from it, although the agreed price is cleared by the change |
| `plan_change_invoice_*` / `plan_change_payment_refs` | string / []string | Plan-change (price difference) invoice of the cycle and the ids that pay it |
| `trial_lapsed_at` | RFC3339 | A signup trial expired unpaid |

## 18. Automatic collection (2026-09-28)

Three ways a paid renewal is collected, all settling the same treasury subscription invoice:

| Way | How | Where it lands |
|---|---|---|
| Pay link | The emailed invoice link opens the treasury pay page for the subscription intent (reference per invoice, `SUB-...`) | `treasury.payment.succeeded` renews here; treasury settles the invoice from `metadata.invoice_id` |
| Saved card | The renewal job charges the card saved on an earlier Paystack payment through `POST /s2s/{tenant}/payments/intents/charge-saved-card` (reference `SUB-...-C{yymmdd}`, once per invoice per day) | same as the pay link |
| M-Pesa standing order | The tenant sets up a Ratiba standing order on the billing page; each debit arrives as a C2B payment with account reference `RTB...`, which treasury records as a succeeded subscription intent | same as the pay link |

The billing page invoice history comes from treasury `GET /s2s/{platform}/invoices/billed?billed_tenant_id=` (the route it called before did not exist, so the history only ever showed the latest invoice).

## 19. Support agreements for one-time licenses (2026-10-04)

A tenant that bought a license outright (`*_ONE_TIME` plan) still pays for hosting and support. That
charge, and any extra support agreed with a specific tenant, is a **support agreement**
(`support_agreements`). Each billing period of an agreement is a **support charge**
(`support_fee_cycles`).

| Kind | Created by | Default schedule | Price |
|---|---|---|---|
| STANDARD (hosting and support) | The hourly support job, one per license, anchored on the onboarding date | Yearly, charged at the end of each year | The `SUPPORT_*` catalog price for the license tier, prorated to the period length, unless the platform owner sets an agreed amount |
| SPECIAL (extra support) | The platform owner, per tenant | Monthly, charged at the start of each period | The agreed amount per period (required) |

Billing periods: MONTHLY, QUARTERLY, SEMI_ANNUAL, ANNUAL or CUSTOM (every 1 to 36 months, or every
7 to 366 days). Timing: ADVANCE (due when the period starts) or ARREARS (due when it ends). Both
kinds can be changed at any time from Platform > Subscriptions (edit), Platform > Tenants > tenant,
or Platform > Support Billing for single charges.

### Lifecycle

1. **Generate** (hourly). The job creates missing STANDARD agreements, then creates the charge for
   every agreement whose next period is within 7 days of being due. It only scans agreements whose
   `next_period_start` falls in that window (indexed), so its cost follows the amount of due work.
   Periods are computed from a fixed anchor (anchor plus k periods), so a monthly agreement that
   starts on the 31st bills on the last day of short months without drifting. A charge whose due
   date already passed when it is generated (a back-dated agreement) is moved to 7 days from now.
2. **Invoice** (hourly, 7 days before the due date). A treasury invoice is issued by the platform
   tenant (`reference_type=support_fee_cycle`, `invoice_type=support_fee`) with a pay link, and the
   tenant is emailed (`subscription.support_fee_invoice_generated`).
3. **Overdue** (hourly). An unpaid charge past its due date becomes OVERDUE with a 7-day grace
   window and the tenant is emailed (`support_fee_overdue`, then one `support_fee_grace_reminder`
   a day).
4. **Blocked**. Once grace ends, every service refuses create, edit and delete for the tenant with
   `403 support_fee_overdue`; reads keep working. This is the same gate the annual fee always used:
   auth-api mints `support_fee_status` and `support_fee_due_at` from the tenant's **oldest unpaid
   charge** across all agreements, and `authclient.RequireSupportFeeCurrentForMutations(7)` (pos,
   inventory, treasury, ordering, logistics, library, marketflow, erp) compares it with the clock.
5. **Paid**. Paying the pay link, recording a manual payment in treasury, or the platform owner
   marking it paid settles exactly that charge (resolved from `reference_id`) and emits
   `tenant.subscription.updated`, so the block lifts on the tenant's next token refresh.

### Changing an agreement

| Change | Effect |
|---|---|
| Billing period or timing, "from the next period" | The current period stays as billed; the new schedule starts at the next period |
| Billing period or timing, "from today" | The current period is cancelled (WAIVED) if it was not invoiced, and the new schedule starts today |
| Amount | Applies to future periods and to charges that are not invoiced yet |
| Pause | No new periods are billed; issued charges stay payable. Resuming restarts the schedule today, so paused time is never billed |
| End | Future charges that are not invoiced are cancelled; issued charges stay payable |
| One charge: reprice, record payment, waive, issue or re-send invoice | Platform > Support Billing, or the tenant's agreements panel |

### Business or personal collection (2026-10-05)

An agreement's `collection` is `business` (default) or `personal`. A personal agreement is the
platform owner's own engagement with a tenant (for example a dedicated support engineer paid
personally):

- its charges are invoiced with `off_books` on the treasury invoice and on the payment intent;
  treasury posts nothing for them (no ledger, AR or eTIMS), keeps them out of every business
  report and lists them only under the platform owner's Invoices, Personal scope;
- the invoice keeps the company letterhead but shows only the personal PayHero channel ("Payable
  to" the payee), and the pay link offers M-Pesa only, since only the personal channel takes it;
- platform stats leave it out of support MRR, total MRR, ARR and support receivables and report
  it apart (`personalSupportMrr`, `personalSupportReceivables`);
- the billed tenant still books the charge as its own expense and is gated on it like any other
  support charge.

Changing the collection applies to charges invoiced afterwards. Standard hosting and support
agreements stay business. Payments to the platform (plans and support charges) are always charged
on the platform's account and routed by its PayHero routing (support charges to the default
channel unless "Support fees" is routed).

### Endpoints (platform owner)

| Method | Path | Purpose |
|---|---|---|
| GET | `/api/v1/admin/tenants/{tenant_id}/support-agreements` | Agreements with their latest charges and the tenant's outstanding balance |
| POST | `/api/v1/admin/tenants/{tenant_id}/support-agreements` | Create (SPECIAL by default) |
| PUT | `/api/v1/admin/support-agreements/{id}` | Partial update (see the table above) |
| GET | `/api/v1/admin/support-fee-cycles` | Receivables across tenants, paginated, with totals. Filters: `status`, `tenant_id`, `agreement_id`, `kind`, `blocking=true`, `search` |
| PUT | `/api/v1/admin/support-fee-cycles/{id}` | `custom_price` or `clear_custom_price`; `status` PAID or WAIVED with `reason` |
| POST | `/api/v1/admin/support-fee-cycles/{id}/invoice[?force=true]` | Issue now, or re-issue |

The tenant's `GET /api/v1/billing` returns `supportAgreements`, `supportCharges` (unpaid, with pay
links) and `supportBlocked`. `GET /api/v1/platform/stats` reports recurring `mrr` (one-time licenses
excluded), `supportMrr`, `totalMrr`, `arr`, `oneTimeLicenses` and `supportReceivables`, all from SQL
aggregates. The admin subscription list now searches in SQL, so pages and totals match the filter.

### Migration notes

`20261004085958_add_support_agreements.sql` adds `support_agreements`, `support_fee_cycles.agreement_id`
and `period_end`, and makes `support_plan_id` optional. The online migrator runs without
`WithDropIndex`, so `migrate.DropLegacyIndexes` drops the superseded indexes after every migration
(the old unique `(tenant_subscription_id, cycle_number)` would reject the first charge of a second
agreement). Charges created before agreements existed are linked to their tenant's STANDARD
agreement by the first job run.

## 20. Signup trial expiry, upgrade trials and scheduled plan changes (2026-10-27)

### Signup trials now end

Before this change a TRIAL subscription was never expired or invoiced: the expiry, grace and
invoice jobs only looked at ACTIVE rows, so a lapsed trial kept full access. Now:

- the invoice job raises the first invoice for a paid-plan trial 7 days before it ends, due on the
  trial end (every trial path keeps `current_period_end` equal to `trial_ends_at`, including
  `AssignPlanToTenant` with `startTrial`, fixed in the same change);
- when the trial ends unpaid the expiry job sets `grace_until` (7 days) and emits `trial_ended`
  (grace email); daily `grace_reminder` emails follow; then the subscription is EXPIRED and marked
  `trial_lapsed_at`;
- a trial on a free plan (price 0, or a custom price of 0) becomes ACTIVE for the next period, since
  there is nothing to pay;
- paying at any point renews as before and clears grace;
- a trial on a one-time licence plan is not treated as a paid perpetual licence: it keeps trial
  gating and its token carries an expiry; a licence bought through checkout is perpetual as before.

Production had no TRIAL subscriptions when this shipped (7 subscriptions, all ACTIVE), so no live
tenant entered grace on deploy.

### Upgrade trials and upgrades at renewal

A tenant can try a higher tier of its product free for the configured days (platform switch, per
tenant override). Upgrades made before the current period ends, including the one after a trial,
take effect on the next renewal date and that renewal is billed at the new price; the end of an
upgrade trial has no grace. The full rules, configuration, billing, jobs, events and endpoints are
in [upgrade-trials.md](upgrade-trials.md).

## 21. Billing emails name the plan, and blocking and dormancy are emailed (2026-11-12)

On 12 November 2026 a tenant's grace email read "Your subscription for has reached the end of its
billing period" with an empty Plan line. The `grace_started` and `grace_reminder` events carried no
plan (only `trial_ended` added one), and notifications-api read only `plan_code`. Three other
events reached notifications-api with no email mapping at all, so tenants were never told.

What each lifecycle event now carries and which email it sends:

| Event | Payload added | Email (notifications-api) |
|-------|---------------|---------------------------|
| `grace_started`, `grace_reminder`, `trial_ended` | `plan_code`, `plan_name` (the reminder job now loads the plan) | `subscription/grace_reminder` |
| `expired` | plan, invoice number, amount, pay link, `blocked_on` | `subscription/subscription_expired` (new: access blocked) |
| `cancelled` | `plan_code`, `plan_name`, `access_until` (current period end) | `subscription/subscription_cancelled` |
| `created` | already sent `plan_name`; the email now uses it before the code | `subscription/subscription_created` |
| `payment_required` | unchanged | `subscription/account_notice` (new) |
| `dormancy.warning`, `dormancy.suspended` | unchanged; the email uses the event's `notification.message` | `subscription/account_notice` (new); a suspension links to billing@codevertexafrica.com |

`renewal_initiated` stays internal: the `renewed` email that follows a payment is the confirmation.
The grace and cancellation templates also hide the plan line when an event has no plan, so a
missing field can no longer leave a broken sentence.

## 22. Adding another service's plan: add-ons (2026-11-27)

A company that already has a subscription can take any other public plan, for example an ERP plan
next to its PowerSuite plan. One rule set decides whether that plan becomes the main plan or goes on
top as an add-on. The rules come from Stripe and Chargebee practice: add-ons share the main plan's
period, are prorated when taken mid-period, and the tenant gets one bill date.

### What a request becomes

`POST /subscription` with a `plan_code` (and `terms_version` / `terms_accepted`, which I record on
the add-on) is handled by `PurchaseAddOn` when the tenant has a subscription. `planStack.decide`
(`plan_move.go`) makes the decision. The price quote uses the same function, so the page and the
bill cannot differ. In this order:

1. The plan it is already on, or a one-time licence on either side: 409.
2. A plan sold at an agreed price (`custom_quote` in the plan metadata): 409 with reason
   `contact_sales`. Its list price is 0, so without this rule it would be free. A platform owner sets
   it up by assigning the plan with the agreed price.
3. A subscription that is not ACTIVE or TRIAL: 409 `subscription_inactive`. It is renewed first.
4. A plan of the main plan's own service: the plan change flow (`ChangePlan`): a dearer plan now
   with the prorated difference, a cheaper one at the renewal date, trial rules as they are.
5. A plan that holds every feature of the main plan and every limit at least as high (a superset):
   also `ChangePlan`, so it becomes the main plan. Add-ons that the new main plan now covers in full
   end at once, and the unused days of a paid period come back as wallet credit, taken off the next
   invoice.
6. An add-on it already has: 409 `already_added`, or, when that add-on was due to end, it stays.
7. A plan whose every feature and limit the tenant already has (main plan plus add-ons): 409 with
   `outcome: "covered"`.
8. A plan dearer than the main plan (the anchor rule, below): it becomes the main plan, and the old
   main plan stays as an add-on that pays only for what the new plan does not have. Both changes are
   saved together. When nothing of the old plan is left over, it simply ends.
9. Anything else becomes an add-on on that service's product row (`override_plan_id` = the plan).

The features of all plans are added together and each limit is the highest of them. Checkout
(`/subscription/initiate`) and `PUT /subscription/plan` refuse with the same 409 and reason.

### What an add-on costs

I never bill the same thing twice. An add-on plan sells items: its feature codes (shared platform
codes such as branding and M-Pesa are left out) and its capacity limits (overage price keys are
rates and are left out). An item is covered when the tenant already has it; a limit is covered only
when the tenant's value is at least as high, and -1 (unlimited) beats every number. A higher limit
is new and is paid for. Then:

```
weight(item)      = plan metadata feature_weights[item], or 1
charged_share     = weight of uncovered items / weight of all items
charged a month   = base_price x charged_share, to the whole shilling
full price        = charged_share 1, only when nothing overlaps
```

**Anchor rule (owner, 9 December 2026).** A stack of plans never costs less than its dearest plan.
The dearest plan is the main plan and is billed in full. Add-ons are priced dearest first, each
against the main plan and the dearer add-ons, so the order they were bought in never changes the
bill. An overlap between two add-ons is paid once.

Example with invented prices: a company pays 8,000 for a shop plan and takes an ERP plan of 20,000.
The ERP plan becomes the main plan at 20,000. If it has 2 of the 5 items of the shop plan, the shop
plan stays for the other 3 at 8,000 x 3/5 = 4,800, together 24,800 a month. If the ERP plan has all
5, the bill is 20,000 and the shop plan ends.

The platform can change the rules in its service configs, without a release:

| Key | Values | Default |
|---|---|---|
| `subscriptions.addon_overlap_pricing` | `unique_share`, or `full_price` (any new item bills the full price) | `unique_share` |
| `subscriptions.addon_min_charged_share` | the lowest share above 0 that is billed, 0 to 1 | none |
| `subscriptions.addon_anchor_rule` | `off` prices add-ons in the order they were bought, and a dearer plan of another service goes on top as an add-on | on |

The share is worked out again at every renewal against the plan that renewal bills, so a main plan
change reprices every add-on.

### The price before the purchase

`GET /subscription/plan-quotes` (`QuotePlans`, `plan_quotes.go`) prices every public recurring plan
for the company as it stands today. For each plan it says what taking it would do (`action`), what
the monthly bill becomes with one line per plan, what is due now, when it starts, how many of its
items the company already has and what is new.

| `action` | Meaning |
|---|---|
| `current`, `added`, `covered` | The company has it already |
| `upgrade` | Becomes the main plan now. `reason` is `same_service`, `superset` or `anchor` |
| `downgrade` | A cheaper main plan. `starts_at` is the renewal date; without it (on a trial) it starts at once |
| `add_on` | Goes on top. `reason` `resume` keeps an add-on that was due to end |
| `contact_sales` | Sold at an agreed price |
| `unavailable` | Cannot be taken now; `reason` and `message` say why |

A test buys each kind of plan and compares the amount billed and the renewal with the quote
(`TestQuoteIsWhatIsBilled`).

### When it starts and how it is billed

- Main plan on trial: the add-on is on trial to the same end date, costs nothing now and is billed
  on the main plan's first invoice. It never gets trial days of its own.
- Main plan active: the add-on is on at once (the same convention as an upgrade made mid-period)
  and the rest of the period is billed on its own invoice:
  `charged a month x months of the cycle x (period end - now) / (period end - period start)`.
  The invoice line reads "<plan> add-on, prorated to <date>" with that breakdown. If the renewal
  invoice for the period is already out, the same invoice adds the coming period. Paying it never
  renews the subscription. The response carries the payment to collect.
- A move to a dearer main plan bills the price difference for the rest of the period. When the old
  main plan stays as an add-on, its lines are on the same invoice, so there is one payment. The
  difference counts from the price the last renewal invoice billed, so an agreed price is respected
  (`last_invoice_plan_price` in the subscription metadata).
- From a free main plan to a paid plan of another service the rest of the period is billed in full,
  as for an add-on.
- A KES 0 add-on, or one whose new items are free, is on at once with no invoice.
- Moving an add-on to a dearer tier bills the prorated rise now; a cheaper tier starts at renewal.
- The renewal invoice has one line per paid add-on at its share for every month of the main cycle
  (MONTHLY, SEMI_ANNUAL or ANNUAL). Plans carry a monthly price, so every add-on plan has a price for
  any cycle; one-time plans cannot be add-ons. A free main plan with a paid add-on is invoiced like a
  paid plan.
- Rows a platform admin assigns (`POST /admin/tenants/{id}/products`) are complimentary as before:
  they count as already owned and are not billed. To sell a plan to a company, the platform owner
  uses `POST /admin/tenants/{id}/plans`, which follows the rules above. With `bill_now: false` the
  days to the renewal are free; the next period is billed as usual.

### Lifecycle

Add-ons follow the main subscription. When it expires, is cancelled or suspended (dormancy, the
treasury webhook, an admin edit) they are suspended with `deactivated_at`; when it is renewed or
reactivated they come back, and trial add-ons convert when the main trial converts. A tenant admin
removes one with `DELETE /subscription/add-ons/{product_code}`: it keeps working to the renewal, the
renewal invoice leaves it out, and paying that renewal switches it off. Asking for the same plan
again before then keeps it. When the main plan itself includes that app, the app stays on at the level
of the main plan. Every change emits `tenant.subscription.updated` so tokens refresh.

State lives in the product row's `metadata`: `addon`, `addon_source`, `addon_added_at`,
`cancel_at_period_end`, `addon_scheduled_plan_id`, `addon_followed_main`, `addon_retired`.

### API

| Method | Path | Who | What |
|---|---|---|---|
| GET | `/subscription/plan-quotes` | company | Every public plan priced for the company |
| POST | `/subscription` | company | Take a plan. The answer has `outcome` (`add_on` or `main_plan`) and the payment to make |
| DELETE | `/subscription/add-ons/{product_code}` | company | End an add-on at the renewal |
| GET | `/admin/tenants/{tenant_id}/plan-quotes` | platform owner | The same quotes for one company |
| POST | `/admin/tenants/{tenant_id}/plans` | platform owner | Take a plan for a company: `{"plan_code": "...", "bill_now": true}` |
| DELETE | `/admin/tenants/{tenant_id}/add-ons/{product_code}` | platform owner | End an add-on of a company at its renewal |

`GET /subscription` and `GET /tenants/{id}/subscription` gain `add_ons`:

```json
[{"product_code":"marketflow","plan_code":"MARKETFLOW_LITE","plan_name":"MarketFlow Lite",
  "service_tag":"marketflow","status":"active","price":1200,"full_price":1500,"covered_share":0.2,
  "currency":"KES","billing_cycle":"MONTHLY","trial_ends_at":null,
  "current_period_end":"2026-12-17T00:00:00Z","activated_at":"2026-11-27T10:00:00Z",
  "cancel_at_period_end":false,"billed":true}]
```

`price` is what the add-on adds to each bill of the main cycle. `GET /billing/invoice-preview`
keeps `estimated_total_kes` for the plan alone and adds `plan_addons` and `plan_addons_total_kes`.

### MarketFlow Starter in every commerce plan

Every tier of PowerSuite (every family, monthly and one-time), Treasury and ERP now includes
MARKETFLOW_STARTER's features and limits, built from the MarketFlow seed so they stay in step. The
token then carries `marketflow` for those tenants without buying anything. The standalone
Ordering, Inventory and single-POS plans and the ordering bundle are gone from the seed; a seed test
checks every feature they granted is in a PowerSuite tier.

### Client websites: first year in the build price (2026-12-17)

A website built for one client is a project: its build price is invoiced once in treasury and is not a plan. `SUPPORT_WEBSITE` is its yearly domain, hosting and support fee, KES 7,000, hidden from the pricing page and assigned by the platform owner as a support agreement (`cmd/seed/plans_website.go`). A `WEBSITE_ONE_TIME` plan existed from 2026-12-17 and was deleted on 2026-12-19 (owner); The Nook, its only user, moved to Treasury Lite.

The support plan carries the metadata key `first_period_included`. The standard agreement then counts year one as settled and bills in advance: the first charge falls due on the first anniversary of the subscription and covers the year ahead. The invoice goes out 7 days before that date, and the usual reminders follow during the 7 days of grace. Every other support plan still bills in arrears.

The plan opens no product. The tenant has the core services every tenant has (auth, subscriptions, notifications), and gains a service when it buys one, for example MarketFlow.

## 23. Plan agreement (2026-12-30)

An admin of a company reads the agreement for its plan in the dashboard (`/agreement`), downloads it as a PDF and accepts it. Code: `internal/modules/agreements`.

### What the agreement contains

1. The schedule, made from the company's own subscription: both parties, plan, price, billing period, dates, every charge, included features and limits. The charges come from `billing.RecurringCharges`, which reads the same functions as the renewal invoice, so the agreement and the bill always show the same price. A test compares the two.
2. The general terms, one text with a version. The default is `DefaultTerms` in `internal/modules/subscriptions/terms.go`. A platform owner can publish another text, which is stored in `service_configs` (`subscriptions.general_terms`) with the date and time as its version. Deleting it brings the default back.
3. The acceptance, after it is given.

The provider's name, address and logo come from `subscriptions.agreement_provider` in `service_configs`, else from the `PROVIDER_*` variables, which have defaults.

### Accepting

`POST /subscription/agreement/accept` takes the fingerprint (SHA-256) of the text that was on the screen, full name, job title and the confirmation. The service builds the agreement again and refuses with 409 when the fingerprint is another one, because the plan, price or terms changed in the meantime.

- Only the roles admin, owner and superuser of the company itself may accept. A platform owner can read every agreement and never accepts for a customer.
- The row in `plan_agreements` keeps the exact document, both fingerprints, the finished PDF, plan, price, who accepted, when, internet address and browser. A database trigger refuses every later change or deletion.
- The checkout page (`/subscribe`) accepts the agreement of the chosen plan the same way before it starts a trial or a payment (`source` = `checkout`).

### When a company is asked again

The agreement in force must have the terms version, the main plan and the price the company has now. When one of them changes, the state goes back to `waiting` with the reason `terms`, `plan` or `price`. Earlier agreements stay in the list. A checkout that was given up for another plan changes nothing. An add-on does not ask for a new agreement; it is accepted with the general terms when it is bought.

### Copies by email

Both sides get the PDF through notifications-api right after the acceptance: the signer and the billing email, and the platform's alert addresses (else the provider's own address). A failed email is tried again by a job, at most 5 times in all. After that a platform owner can send it again from the list. A PDF above 450 KB is sent as a link.

### Open points

- `POST /subscription` and `/subscription/initiate` do not yet require an agreement record. They still accept `terms_version` and `terms_accepted`, because the older dashboard sends only those.
