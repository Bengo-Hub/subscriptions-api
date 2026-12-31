# Subscription Service - Integration Guide

**Last Updated:** May 22, 2026

## Overview

This document describes how external services integrate with the Subscription service. The Subscription Service is the centralized licensing and subscription management platform, providing feature gating, plan management, and billing integration for the entire Codevertex ecosystem.

**Key principle**: Feature gates and subscription status are baked into the JWT at token issuance by auth-api. Services read from JWT claims at runtime — no runtime calls to subscriptions-api are needed for routine feature checks.

---

## Table of Contents

1. [JWT Claims Structure](#jwt-claims-structure)
2. [Trinity Authorization Pattern](#trinity-authorization-pattern)
3. [Internal Service Integrations](#internal-service-integrations)
4. [S2S Authentication](#s2s-authentication)
5. [API Endpoints Reference](#api-endpoints-reference)
6. [Event-Driven Architecture](#event-driven-architecture)
7. [Error Handling & Resilience](#error-handling--resilience)

---

## JWT Claims Structure

When auth-api issues a JWT, it calls `GET /api/v1/tenants/{tenant_id}/subscription` on subscriptions-api to enrich the token with subscription data. The JWT contains these subscription fields:

```json
{
  "sub": "user-uuid",
  "tenant_id": "tenant-uuid",
  "email": "user@example.com",
  "roles": ["admin", "user"],
  "sub_plan": "ORDERING-GROWTH-MONTHLY",
  "sub_status": "ACTIVE",
  "subscription_features": [
    "customer_portal",
    "loyalty_program",
    "multi_outlet",
    "api_webhooks"
  ],
  "sub_limits": {
    "max_riders": 15,
    "max_orders_per_month": 1000,
    "max_admins": 3
  },
  "sub_expires": 1751328000
}
```

**Field names** (exact JSON keys in the JWT):

| JWT Field | Go Struct Field | Description |
|-----------|----------------|-------------|
| `sub_plan` | `SubscriptionPlan` | Plan code (e.g. `ORDERING-GROWTH-MONTHLY`) |
| `sub_status` | `SubscriptionStatus` | Status: `ACTIVE`, `TRIAL`, `EXPIRED`, `CANCELLED`, `PAUSED` |
| `subscription_features` | `SubscriptionFeatures` | Feature codes enabled for this plan |
| `sub_limits` | `SubscriptionLimits` | Plan limits as `map[string]int` |
| `sub_expires` | `SubscriptionExpires` | Current period end as Unix timestamp (int64) |

> **Critical**: Do NOT use `subscription_features`, `subscription_limits`, `subscription_status`, or `subscription_plan` — those are internal DB column names, not JWT keys. The JWT uses the short `sub_*` prefix.

### Reading Claims in Go Services

Using `shared-auth-client`:

```go
claims, ok := authclient.ClaimsFromContext(r.Context())
if !ok {
    // No JWT — handle as unauthenticated
    return
}

// Check subscription status
if claims.IsSubscriptionActive() {
    // ACTIVE or TRIAL
}

// Check specific feature
for _, f := range claims.SubscriptionFeatures {
    if f == "loyalty_program" {
        // feature enabled
    }
}

// Read limits
maxRiders := claims.SubscriptionLimits["max_riders"]

// Bypass checks for platform owners and superusers
if claims.IsSuperuser() || claims.IsPlatformOwner {
    // full access
}
```

---

## Trinity Authorization Pattern

```
Authorization = RBAC (Auth-Service) + Licensing (Subscription-Service) + Resources (Domain Services)
```

### Full Request Authorization Flow

```go
func (s *OrderingService) CreateOrder(ctx context.Context, req CreateOrderRequest) error {
    claims, ok := authclient.ClaimsFromContext(ctx)
    if !ok {
        return ErrUnauthorized
    }

    // Layer 1: RBAC — from JWT roles
    if !hasPermission(claims.Roles, "orders:create") {
        return ErrForbidden
    }

    // Layer 2: Licensing — from JWT subscription_features (no runtime call needed)
    if !claims.IsSuperuser() && !claims.IsPlatformOwner && !claims.IsSubscriptionActive() {
        return ErrSubscriptionInactive
    }

    // Layer 3: Resource limits — from JWT sub_limits. Counted against the tenant's
    // current billing period (not a calendar day/month) — see usage.go / usage_consumer.go.
    maxOrders := claims.SubscriptionLimits["max_orders_per_month"]
    if maxOrders > 0 && periodOrders >= maxOrders {
        return ErrPeriodLimitExceeded
    }

    return s.createOrder(ctx, req)
}
```

### Subscription Gate Middleware (All Go Services)

All mutation routes are guarded by this inline middleware (mutations-only; GET/HEAD/OPTIONS pass through):

```go
api.Use(func(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
            next.ServeHTTP(w, r)
            return
        }
        claims, ok := authclient.ClaimsFromContext(r.Context())
        if !ok {
            next.ServeHTTP(w, r)
            return
        }
        if claims.IsSuperuser() || claims.IsPlatformOwner || claims.IsSubscriptionActive() {
            next.ServeHTTP(w, r)
            return
        }
        w.Header().Set("Content-Type", "application/json")
        w.WriteHeader(http.StatusForbidden)
        _, _ = w.Write([]byte(`{"error":"Your subscription is not active. Please renew to continue.","code":"subscription_inactive","upgrade":true}`))
    })
})
```

---

## Internal Service Integrations

### Auth Service

**Integration type**: NATS events (inbound) + REST API (S2S, outbound for JWT enrichment)

**How auth-api uses subscriptions-api**:

1. At JWT issuance, auth-api calls `GET /api/v1/tenants/{tenant_id}/subscription` with `X-API-Key: INTERNAL_SERVICE_KEY` to fetch subscription data and embed `sub_plan`, `sub_status`, `subscription_features`, `sub_limits`, `sub_expires` into the token.
2. When subscriptions-api emits a `tenant.subscription.updated` event (on any plan change), auth-api consumes it and marks cached tokens for re-issuance.

**Events consumed by subscriptions-api from auth-api**:
- `auth.outlet.created` → unlock the PowerSuite family a new outlet's use case needs
- `auth.tenant.merge.requested` → this service's step of a tenant merge (below)

**Tenant merge (2026-12-24).** When auth merges one business (S) into another (T) as one more of
its outlets, it asks every service on `auth.tenant.merge.requested` (durable and queue
`subscription-service-tenant-merge`, stream `auth`). This service runs the `subscriptions` step in
one transaction and answers `subscription.tenant.merge.completed` `{merge_id, service, rows}` or
`.failed` `{merge_id, service, reason}`, aggregate id = merge id, tenant id = T. In that
transaction:
- S's bought credits on every service's bundle wallet, and the units S still owes, move to T's
  wallets. T's balance pays what it owes first, as after any top-up. S's plan allowances stay with
  S's plan.
- S's loyalty credit moves to T.
- S's STANDARD support agreements end, and their cycles not yet invoiced are waived. T keeps its
  own. S's SPECIAL agreements move to T with every cycle not yet paid.
- S's email domains join T's subscription and serve the outlet S became (`metadata.outlet_id`).
  S's mailboxes join T's subscription to the same email product, or S's product subscription moves.
- S's subscription closes (`CANCELLED`, reason "Merged into <T slug>") with no cancellation email,
  and `tenant.subscription.updated` (direction `merged`) goes out.
- Nothing is charged or refunded, and usage history stays on S.

A redelivered request answers again with the recorded rows and moves nothing twice (S's
subscription `metadata.merge`). A reason the owner must act on (T has no subscription) is
answered failed at once; any other error retries with backoff and the last delivery answers
failed, so auth shows it with a Retry. Design: auth-api
`docs/superpowers/specs/2026-12-19-tenant-merge-design.md`; plan:
`docs/superpowers/plans/2026-12-24-tenant-merge-subscriptions.md`.

**S2S endpoint**:
- `GET /api/v1/tenants/{tenant_id}/subscription` — Returns full subscription with features and limits. Called with `X-API-Key` header.

---

### Treasury Service

**Integration type**: NATS events (bidirectional)

**Events published by subscriptions-api** (consumed by treasury):
- `subscription.created` — New subscription provisioned; treasury may create initial invoice
- `subscription.renewed` — Renewal billing event

**Events consumed by subscriptions-api** (published by treasury):
- `treasury.payment.succeeded` → Activate subscription
- `treasury.payment.failed` → Suspend/initiate dunning workflow

**Subscription initiation flow**:

1. Tenant calls `POST /api/v1/subscription/initiate`
2. Subscriptions-api creates a payment intent via treasury-api
3. Response includes `initiate_url` — tenant is redirected to the shared payment page
4. Treasury processes payment and emits `treasury.payment.succeeded`
5. Subscriptions-api activates the subscription

**Treasury webhook contract** (S2S — `POST /api/v1/webhooks/treasury/payment-status`):

```
Auth: X-API-Key: INTERNAL_SERVICE_KEY
Content-Type: application/json

{
  "payment_intent_id": "pi_xxxx",
  "status": "completed" | "failed",
  "tenant_id": "uuid",
  "plan_code": "ORDERING-GROWTH-MONTHLY",
  "amount": 6000.00,
  "currency": "KES"
}
```

- `completed` → sets subscription `ACTIVE`, updates `current_period_start/end`, publishes `subscription.activated`, invalidates feature cache.
- `failed` → sets subscription `SUSPENDED`, publishes `subscription.payment_required`, invalidates feature cache.

**Add-on purchases**: SMS, WhatsApp (one service per message category) and AI credit bundles are bought through `POST /api/v1/credits/{service}/purchase`
(`reference_type: "credit_purchase"`, see [messaging-credits.md](messaging-credits.md)). The older plan-feature add-on
endpoints (`/api/v1/addons`) were removed on 2026-10-19: they took payment but never switched anything on.

**Renewal flow** (background job):

1. Hourly job finds `ACTIVE` subscriptions expiring within 24h
2. Paid plans with a saved card: the period's invoice is charged to the card through `POST /api/v1/s2s/{tenant}/payments/intents/charge-saved-card`. Without a saved card the tenant pays from the emailed invoice link.
3. On payment completion, the payment.succeeded event renews the subscription.

**Every payment intent goes through S2S** (2026-11-01). Plan checkouts, credit bundles and tiers, email licences and API token top-ups are platform-billed payments, and since 2026-10-02 Treasury refuses those on the tenant-user route `/api/v1/{tenant}/payments/intents` with a 403. subscriptions-api builds every intent path with `subscriptions.TreasuryIntentsPath` (`/api/v1/s2s/{tenant}/payments/intents`), and `subscriptions.TreasuryFailure` reports Treasury's status and reason when a call is refused. Until this fix every purchase failed with "payment initiation failed: %!w(<nil>)". One-off purchases take their reference from `subscriptions.NewPurchaseReference`, which adds a unique part: Treasury returns the existing intent for a repeated reference, so API token top-ups (one reference per tenant and service) and repeat email licence purchases (one per plan and quantity) used to get the first purchase's intent back.

**External eTIMS API metering** (2026-08-18) — a narrower, one-directional slice of the same
usage pipeline above, specifically for treasury-api's `/api/v1/external/etims/*` route group
(API-key-authenticated external consumers, not tenant-JWT sessions):

1. Treasury-api's API-key middleware charges each external eTIMS call before it reaches
   `TransmitExternalSale` (token pre-flight through `SpendTokens`; an insufficient balance
   refuses the call, an unreachable subscriptions-api fails open). The older after-the-fact
   `POST /usage/report` call and treasury's `ReportUsage` client were removed (2026-10-18,
   treasury-api `326efaf9`).
2. `etims_transactions` is registered in `internal/modules/billing/overage_eligibility.go`'s
   `meteredMetrics` map (`PlanLimitKey: etims_transactions_per_month`, `OveragePriceKey:
   overage_etims_price_per_100_month`) — no new billing code, it flows through the exact same
   `UsageEvent` → `OverageCharge` → renewal-invoice pipeline every other metered metric uses.
3. This metric is meaningful ONLY for a `tenant_subscription` on the `etims-api-access` product
   (`ETIMS_API_BASIC`/`_GROWTH`/`_SCALE` plans, seeded in `cmd/seed/etims_api.go`) — an onboarded
   platform tenant's own eTIMS usage through its regular POS/treasury plan never reports this
   metric and is entirely unaffected.
4. The one-time assisted-integration fee (KES 35,000/85,000/180,000) is applied via the existing
   `CustomAddon` mechanism (`billing_cycle=one_time`), created manually by a platform admin once
   an `IntegrationRequest` (owned by auth-api) is approved as `integration_mode=assisted` — never
   automatic, and never for `self_serve` requests.

See treasury-api's [`docs/integrations/external-etims-api.md`](../../finance-service/treasury-api/docs/integrations/external-etims-api.md) for the full external-developer-facing reference.

---

### Ordering, POS, Logistics, Inventory, ERP, Projects Services

**Integration type**: JWT claims (primary) — no runtime REST calls for feature gates

Services read subscription data from the JWT at request time:

```go
claims, _ := authclient.ClaimsFromContext(ctx)

// Feature check — no HTTP call needed
hasLoyalty := false
for _, f := range claims.SubscriptionFeatures {
    if f == "loyalty_program" {
        hasLoyalty = true
        break
    }
}

// Limit check
maxRiders := claims.SubscriptionLimits["max_riders"]
```

**When to call subscriptions-api at runtime**: Only if you need data not in the JWT — e.g., checking a different tenant's subscription status (admin flows), or verifying after plan change before the next token refresh. Use `GET /api/v1/tenants/{tenant_id}/subscription` with `X-API-Key`.

**Per-service subscription view** (auth-ui billing tab):

`GET /api/v1/tenants/{tenant_id}/subscriptions` returns a `ServiceSubscriptionsResult` with the tenant's overall subscription plus a per-`service_tag` breakdown:

```json
{
  "tenant_id": "uuid",
  "subscription": {
    "id": "uuid",
    "plan_code": "ORDERING-GROWTH-MONTHLY",
    "plan_name": "Ordering Growth Monthly",
    "status": "ACTIVE",
    "current_period_end": "2026-06-30"
  },
  "services": [
    {
      "service_tag": "ordering",
      "status": "ACTIVE",
      "plan_code": "ORDERING-GROWTH-MONTHLY",
      "plan_name": "Ordering Growth Monthly",
      "current_period_end": "2026-06-30"
    },
    {
      "service_tag": "pos",
      "status": "NONE"
    }
  ]
}
```

---

### MarketFlow CRM (November 2026)

**Integration type**: REST API (S2S, outbound)

When a subscriber sets up a card (`SetupPaymentMethod`), subscriptions-api upserts the tenant admin as a contact in marketflow-api. The contact is filed under the platform tenant (`PLATFORM_TENANT_ID`, equal to the platform's tenant id in auth), because subscribers are the platform's customers and not contacts inside their own CRM. It sends a first and last name (the optional `billing_name`, else the email's local part) and the email.

**Config**: `MARKETFLOW_API_URL` (default `https://marketflowapi.codevertexafrica.com`), `PLATFORM_TENANT_ID` and `INTERNAL_SERVICE_KEY`. A CRM failure never blocks card setup.

---

### Notifications Service

**Integration type**: NATS events (subscriptions-api → notifications-api)

Subscriptions-api emits lifecycle events that notifications-api maps to email/SMS/push notifications:

| Event | Notification |
|-------|-------------|
| `subscription.created` | Welcome / trial started |
| `subscription.expired` | Subscription expired — action required |
| `subscription.cancelled` | Cancellation confirmation |
| `subscription.upgraded` | Plan upgrade confirmation |
| `subscription.downgraded` | Plan downgrade notification |

**S2S endpoint** (for scheduled expiry warnings):

`GET /api/v1/subscriptions/expiring` — Returns subscriptions expiring within a configurable window. Called nightly by notifications-api with `X-API-Key`.

**SMS and WhatsApp billing** (notifications-api asks, subscriptions-api decides):

Before every tenant send the worker calls `POST /api/v1/s2s/credits/{service}/consume` with the stable key of the send
attempt, and `POST /api/v1/s2s/credits/{service}/refund` when the provider rejects the message. The HTTP send API uses
`GET /api/v1/s2s/credits/{service}/check` for an early 402. A failing call means the answer is unknown and nothing is sent.
Rules, prices and the ledger are described in [messaging-credits.md](messaging-credits.md).

**Copies of accepted plan agreements** (subscriptions-api asks, notifications-api sends):

`POST /api/v1/notifications/messages` with the template `shared/generic_notification`, the PDF as an attachment and an
`Idempotency-Key` for each side, so a retry for one side never sends the other a second copy. The platform's addresses come
from auth-api `GET /api/v1/s2s/platform-alert-settings`. The rules are in
[subscription-workflows.md](subscription-workflows.md) section 23.

---

### Auth UI (Billing Tab)

**Integration type**: REST API via Next.js proxy

The auth-ui billing tab calls `GET /api/subscriptions?tenant_id={id}` on the Next.js server. The server-side proxy (`app/api/subscriptions/route.ts`) forwards to `GET /api/v1/tenants/{tenant_id}/subscriptions` on subscriptions-api using `INTERNAL_SERVICE_KEY`.

---

## S2S Authentication

All service-to-service calls use the single shared API key:

```
Header: X-API-Key: <INTERNAL_SERVICE_KEY>
```

This is the **only** S2S auth mechanism. Do not create per-service key variables.

Example:

```go
req, _ := http.NewRequestWithContext(ctx, "GET",
    fmt.Sprintf("%s/api/v1/tenants/%s/subscription", subscriptionsBaseURL, tenantID),
    nil,
)
req.Header.Set("X-API-Key", os.Getenv("INTERNAL_SERVICE_KEY"))
```

---

## API Endpoints Reference

### Public Endpoints (No Auth)

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/v1/plans` | List all active plans (all service tags) |
| GET | `/api/v1/plans/{id}` | Get plan by UUID |
| GET | `/api/v1/plans/code/{code}` | Get plan by plan_code (case sensitive) |
| GET | `/api/v1/catalog/features` | Public feature names for pricing pages (used by accounts.codevertexafrica.com/pricing) |
| GET | `/api/v1/service-charges/plans` | List service charge plans |
| GET | `/api/v1/service-charges/plans/{code}` | Get service charge plan by code |

### Authenticated Endpoints

| Method | Path | Auth | Caller |
|--------|------|------|--------|
| GET | `/api/v1/subscription` | JWT | Tenant (self) |
| POST | `/api/v1/subscription` | JWT | Tenant (self) |
| GET | `/api/v1/subscription/plan-quotes` | JWT | Tenant (self): plans page, upgrade and downgrade pages of subscriptions-ui |
| DELETE | `/api/v1/subscription/add-ons/{product_code}` | JWT | Tenant (self) |
| PUT | `/api/v1/subscription/plan` | JWT | Tenant (self) |
| GET, POST, DELETE | `/api/v1/admin/tenants/{tenant_id}/plan-quotes`, `/plans`, `/add-ons/{product_code}` | PO JWT | subscriptions-ui, company page of the platform owner |
| POST | `/api/v1/subscription/initiate` | JWT | Tenant (self) |
| GET | `/api/v1/subscription/settings` | JWT | Tenant (self) |
| PUT | `/api/v1/subscription/settings` | JWT | Tenant (self) |
| GET | `/api/v1/billing` | JWT | Tenant (self) |
| GET | `/api/v1/tenants/{tenant_id}/subscription` | API key or PO JWT | auth-api (JWT enrichment), S2S |
| GET | `/api/v1/tenants/{tenant_id}/subscriptions` | JWT or API key | auth-ui billing tab |
| GET | `/api/v1/subscriptions/expiring` | API key | notifications-api (scheduled) |
| PUT | `/api/v1/subscriptions/{id}/switch-plan` | JWT | Billing UI plan change |
| GET | `/api/v1/features` | JWT | Tenant (self) |
| GET | `/api/v1/features/{code}/check` | JWT | Any service |
| POST | `/api/v1/usage/report` | JWT or API key | Domain services (returns 429 when plan limit exceeded) |
| POST | `/api/v1/usage/check` | API key | Decision only, nothing counted: 200 when one more unit is allowed, 402 with the limit-reached body otherwise. pos-api calls it before creating a sale |
| GET | `/api/v1/usage` | JWT | Tenant (self) |
| GET | `/api/v1/credits` | JWT | Tenant (self) — SMS, WhatsApp and AI credit balances and what can be bought |
| POST | `/api/v1/credits/{service}/purchase` | JWT | Tenant (self) — buy a bundle or monthly plan |
| POST | `/api/v1/webhooks/treasury/payment-status` | X-API-Key | Treasury (S2S webhook) |

---

## Event-Driven Architecture

### NATS Subject Format

`{aggregate_type}.{event_type}`, for example `subscription.upgraded` (aggregate `subscription`, event `upgraded`) and `tenant.subscription.updated`

### Outbound Events (Published by Subscriptions-API)

| Subject | When |
|---------|------|
| `subscription.created` | New subscription provisioned |
| `subscription.activated` | Payment confirmed, subscription active |
| `subscription.upgraded` | Plan tier increased |
| `subscription.downgraded` | Plan tier decreased |
| `subscription.cancelled` | Cancellation |
| `subscription.expired` | Period/trial ended |
| `subscription.renewed` | Renewal (free plan period extended) |
| `subscription.renewal_initiated` | Saved-card charge of the renewal invoice attempted (paid plans) |
| `subscription.payment_required` | Treasury payment failed |
| `subscription.invoice_generated` | Renewal invoice generated |
| `subscription.grace_started`, `subscription.grace_reminder` | Grace period started; reminder during grace |
| `subscription.dormancy.warning`, `subscription.dormancy.suspended` | Dormant tenant warned; suspended |
| `subscription.tenant_activated` | Tenant activated on its first subscription |
| `subscription.support_fee_invoice_generated`, `subscription.support_fee_grace_reminder`, `subscription.support_fee_overdue` | Support fee billing |
| `subscription.agreement_accepted` | An admin accepted the plan agreement (`agreement_id`, `terms_version`, `plan_code`, `price`, `billing_cycle`, `accepted_at`, `document_sha256`) |
| `custom_addon.custom_addon.activated` | Custom add-on activated |
| `email.license.*` | License assigned, unassigned, upgraded, suspended, reactivated or expired (email-provisioner) |
| `email.billing.renewal_due` | Email licence renewal billed by pay link, including a failed saved-card charge (notifications-api emails the tenant) |
| `tenant.subscription.updated` | Any plan change (consistent event on tenant aggregate); direction `merged` when a tenant merge closed the subscription |
| `billing.credits.added` | A tenant bought or was given credits for a metered service (`service`, `units`, `balance`); notifications-api answers the WhatsApp customers who waited for them |
| `subscription.tenant.merge.completed`, `subscription.tenant.merge.failed` | This service's step of a tenant merge finished or failed (auth-api reads it) |
| `tenant.purge` | Tenant data purge requested |

**Event payload example** (`subscription.upgraded`):

```json
{
  "id": "uuid",
  "event_type": "upgraded",
  "aggregate_type": "subscription",
  "aggregate_id": "subscription-uuid",
  "tenant_id": "tenant-uuid",
  "payload": {
    "subscription_id": "uuid",
    "from_plan": "ORDERING-STARTER-MONTHLY",
    "to_plan": "ORDERING-GROWTH-MONTHLY",
    "effective_date": "2026-05-22"
  },
  "timestamp": "2026-05-22T10:30:00Z",
  "version": "1.0"
}
```

### Inbound Events (Consumed by Subscriptions-API)

| Subject | Action |
|---------|--------|
| `auth.outlet.created` | Unlock the PowerSuite family a new outlet's use case needs. A new tenant's trial is not started from an event: auth-api calls `POST /subscription` (`docs/subscription-workflows.md`, section 3) |
| `auth.tenant.merge.requested` | Move the merged business's credits, agreements and email to the business it joined, close its subscription, answer auth (see Auth Service above) |
| `treasury.payment.succeeded` | Activate subscription; with `reference_type=credit_purchase`, grant the SMS, WhatsApp or AI credit bundle or plan; after a subscription payment, grant checkout add-ons and renew recurring tiers |
| `treasury.payment.failed` | Suspend/initiate dunning workflow |

---

## Integration Security

### Authentication

- **JWT**: Validated via JWKS from `https://sso.codevertexafrica.com/api/v1/.well-known/jwks.json`
- **API Key**: `X-API-Key: INTERNAL_SERVICE_KEY` — single shared key for all S2S calls

### Tenant Isolation

- All subscription data scoped by `tenant_id`
- `X-Tenant-ID` header extracted by httpware middleware and matched against JWT claims
- httpware v0.19.1 `TenantV2` runs in report-only mode: a header or URL tenant that differs from the caller's token is logged as `tenant mismatch (report-only)` and the request continues with the token's tenant. Once the logs show no legitimate caller is affected, `ReportOnly` is removed and such requests get 403
- Platform Owner (slug `codevertex`) can access any tenant's data via admin routes

---

## Error Handling & Resilience

### Subscription 403 (Inactive Subscription)

All subscription enforcement returns this discriminated error body:

```json
{
  "error": "Your subscription is not active. Please renew to continue.",
  "code": "subscription_inactive",
  "upgrade": true
}
```

The `upgrade: true` field distinguishes subscription 403s from RBAC 403s. Frontends show an upgrade banner/modal instead of redirecting to unauthorized.

### Usage Rate Limiting (429)

When a domain service calls `POST /api/v1/usage/report` and the tenant has exceeded their plan's metric limit for the current month, the endpoint returns:

```http
HTTP/1.1 429 Too Many Requests
X-RateLimit-Limit: 1000
X-RateLimit-Remaining: 0
X-RateLimit-Reset: 2026-06-01T00:00:00Z
Content-Type: application/json

{"error":"usage limit exceeded","metric":"order_count","limit":"1000"}
```

The limit is loaded from the tenant's active `TenantSubscription` → `SubscriptionPlan.tier_limits_json` (matched to `metric_type` by `limitKeyForMetric`/`inferMetricType`, see `evaluateUsage` in `internal/http/handlers/usage.go`) — **not** the `rate_limit_configs` table, despite the similar name. This is a monthly quota check (has this tenant used up this metric's included allowance this billing period), distinct from request-rate throttling. The Redis counter key is `usage:limit:{tenant_id}:{metric_type}:{YYYY-MM}` — resets automatically at the start of the next month via Redis `EXPIREAT`.

Domain services that receive a 429 should surface an upgrade prompt or reject the operation. Superusers and Platform Owners bypass enforcement.

### Request-Rate Limiting (`rate_limit_configs`)

The `rate_limit_configs` table (seeded in `cmd/seed/rate_limits.go`) is a separate mechanism: a
requests-per-minute ceiling, not a monthly usage quota. `GET /api/v1/tenants/{tenant_id}/rate-limit`
(S2S, `internal/http/handlers/rate_limit.go`) resolves the effective limit for a
`(tenant, service_name, endpoint)` triple — checking the tenant's plan `tier_limits_json` first
(e.g. `api_requests_per_minute` on the `ETIMS_API_*` plans), then falling back to a
`rate_limit_configs` row for that `service_name`, then a hardcoded default. The first live
consumer is treasury-api's external eTIMS API (`internal/http/middleware/apikey_auth.go`), which
caches the resolved limit for 5 minutes and enforces it with a local Redis sliding-window
counter — see `docs/integrations/external-etims-api.md` in treasury-api for the caller-facing
contract (response headers, 429 shape).

### Outbox Retry Policy

- Poll interval: 2 seconds
- Max attempts: 10
- Events marked `FAILED` after max attempts

### S2S Resilience

- JWT enrichment failure: auth-api falls back to issuing token without subscription claims (fail-open, subscription enforcement still applies at each service)
- Subscriptions-api unavailable: services continue using current JWT claims until token expires

---

## References

- [Architecture](architecture.md)
- [ERD](erd.md)
- [Plan](plan.md)
- [Subscription Gating Guide](../../../shared-docs/subscription-gating-guide.md)
- [Trinity Authorization Pattern](../../../shared-docs/TRINITY-AUTHORIZATION-PATTERN.md)
