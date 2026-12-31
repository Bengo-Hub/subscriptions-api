# Subscription Service - Implementation Plan

## Executive Summary

**System Purpose**: Centralized subscription and licensing management platform for the entire Codevertex ecosystem, providing multi-tenant SaaS capabilities with tiered pricing, feature gating, usage tracking, and automated billing integration.

**March 20, 2026 update**: Added **ServiceChargePlan** entity and per-service subscription flexibility. Service charge plans allow the platform to charge a commission (percentage, fixed, or tiered) per transaction processed through a service instead of (or in addition to) flat subscription fees. Each `ProductSubscription` can now reference a `ServiceChargePlan` and/or an `override_plan_id` for per-service plan flexibility — enabling the same tenant to have different subscription tiers and service charge rates per service. 6 service charge plans seeded: ordering (5%/3%), logistics (7%), POS (2%), TruLoad (10%), and a universal flat fee. Treasury-api updated to accept service charge fields on payment intents and accumulate them during payout settlement.

**Key Capabilities**:
- **Subscription types**: **Product** (a-la-carte), **Tiered Bundles** (Starter, Growth, Prof), **One-time** (summation of product onetime fees), and **Service Charge** (commission-based per transaction).
- **Per-service flexibility**: Different services accessed by the same tenant can have different subscription plans and service charge rates.
- **Core System Features**: SSO, Notifications (Email), Subscription Service, and Payment Gateways are **included by default** in all plans/tiers and not sold as individual products.
- **Credit-Based Notifications**: SMS and WhatsApp require tenants to purchase credits at platform-set rates. Email remains free.
- Subscription plan management (Starter, Growth, Professional tiers)
- Tenant subscription lifecycle (trial, active, cancelled, expired)
- Feature entitlement validation and gating
- Multi-service usage aggregation and tracking
- Overage calculation and billing event generation
- Plan transition workflows (upgrade/downgrade with proration)
- Trinity authorization (RBAC + Licensing + Resource permissions)
- **One-time pricing**: Minimum KES 80,000 per module. A-la-carte combinations sum these individual one-time fees.
- **Treasury integration**: Subscription-api sends **source_service** (and product/tier where applicable) on every payment/billing event to treasury for money-by-source attribution (equity/royalty, analytics).

**Entity Ownership**: This service owns all subscription-related entities: plans, features, tenant subscriptions, usage tracking, overages, feature gates, and plan transitions. **Subscription Service does NOT own**: users/tenants (auth-service), invoices/payments (treasury-service), domain data (respective services).

**Inception Report Alignment**: Implements the 3-tier SaaS model defined in Urban Cafe Food Delivery System Inception Report:
- **Starter (Lite)**: KES 2,500/month - 1-2 Admins, 5 Riders, 300 Orders/Day
- **Growth (Standard)**: KES 6,000/month - 3 Admins, 15 Riders, 1,000 Orders/Day
- **Professional (Scale)**: KES 12,500/month - Unlimited Admins, 30 Riders, 2,500 Orders/Day

**Overage Charges**: Extra Rider (KES 250/month), Extra 100 Orders (KES 375/month)

---

## Technology Stack

### Core Framework
- **Language**: Go 1.22+
- **Architecture**: Clean/Hexagonal architecture
- **HTTP Router**: chi
- **API Documentation**: OpenAPI-first contracts
- **gRPC**: ConnectRPC (optional) for high-throughput feature checks

### Data & Caching
- **Primary Database**: PostgreSQL 16+
- **ORM**: Ent (schema-as-code migrations)
- **Caching**: Redis 7+ for feature gate caching, rate limiting, usage counters
- **Message Broker**: NATS JetStream for event-driven integration

### Supporting Libraries
- **Validation**: go-playground/validator
- **Configuration**: kelseyhightower/envconfig
- **Logging**: zap (structured logging)
- **Tracing**: OpenTelemetry instrumentation
- **Metrics**: Prometheus

### DevOps & Observability
- **Containerization**: Multi-stage Docker builds
- **Orchestration**: Kubernetes (via centralized devops-k8s)
- **CI/CD**: GitHub Actions → ArgoCD
- **Monitoring**: Prometheus + Grafana, OpenTelemetry
- **APM**: Jaeger distributed tracing

---

## Domain Modules & Features

### 1. Plan Management

**Subscription-Specific Features**:
- Plan catalog (Starter, Growth, Professional, Custom)
- Feature definitions and grouping
- Tier limit configuration (max admins, riders, orders, API calls)
- Plan versioning and pricing updates
- Plan comparison matrix generation

**Entities Owned**:
- `subscription_plans` - Plan definitions
- `plan_features` - Features per plan
- `plan_limits` - Tier limits per plan
- `plan_pricing` - Pricing history and versions

**Integration Points**:
- **Admin UI**: Plan management interface
- **All Services**: Query available plans API

### 1b. Credits (SMS, WhatsApp, AI credits, API tokens)

One prepaid ledger and price list for every unit the platform sells, with SMS and WhatsApp sends gated on an active
subscription. Bundles, WhatsApp credits sold per message category (monthly plans retired 2026-11-12), SMS credits only
(no overage since 2026-11-12), checkout add-ons and the monthly allowance refill are described in
[messaging-credits.md](messaging-credits.md).

**Follow-ups from the WhatsApp category credits change (2026-11-12):**
- The notifications credit guide sorts a tenant's messages by the delivery log's notification id (manifest file names
  plus a few fixed ids), not the Meta template actually sent; billing itself uses the template.
- While a retired WhatsApp tier is live, the admin overview counts units used from the shared `whatsapp_quota` under
  each of the four categories.
- A WhatsApp send charged under the old `whatsapp` code before the deploy and retried after it under another category
  can be charged twice (rare; refunds by hand).
- Regenerate the Swagger docs (`docs.go`) in subscriptions-api and notifications-api.
- A refund of an SMS send charged as overage before the change cannot reverse that overage row (SMS has no overage
  metric any more); handle any such case by hand.

**Entities Used**: `api_token_wallets`, `api_token_transactions` (ledger, keyed by `service_tag`), `overage_charges`,
`product_subscriptions` (service activation and tier period), `service_configs` (`messaging.overage_cap_kes`)

### 2. Tenant Subscriptions

**Subscription-Specific Features**:
- Subscription creation (onboarding)
- Trial period management (14-day default)
- Subscription activation and renewal
- Cancellation workflows
- Pause/resume functionality
- Subscription expiry handling

**Entities Owned**:
- `tenant_subscriptions` - Active subscriptions
- `subscription_history` - Subscription lifecycle events
- `trial_tracking` - Trial period management

**Integration Points**:
- **auth-service**: Tenant creation → auto-assign Starter plan
- **treasury-service**: Renewal → emit billing event. All payment/billing events to treasury MUST include **source_service** (`"subscription"`) and, where applicable, **product** and **tier** so treasury can attribute income by source.

### 3. Feature Entitlements

**Subscription-Specific Features**:
- Real-time feature access validation
- Feature gate caching (Redis)
- JWT claims integration
- Manual feature overrides (admin)
- Feature usage analytics

**Entities Owned**:
- `feature_gates` - Feature access control
- `feature_overrides` - Manual admin overrides
- `feature_access_logs` - Access audit trail

**Integration Points**:
- **auth-service**: JWT claims extension
- **All Services**: Feature access validation API

### 4. Usage Tracking

**Subscription-Specific Features**:
- Multi-service usage aggregation
- Metric types: order_count, rider_count, api_calls, active_users
- Daily/monthly snapshots
- Usage forecasting and trending
- Usage analytics dashboard

**Entities Owned**:
- `usage_tracking` - Raw usage reports
- `usage_snapshots` - Daily aggregated usage
- `usage_forecasts` - Projected usage

**Integration Points**:
- **ordering-service**: Report order count
- **pos-service**: Report POS transactions
- **logistics-service**: Report rider count, delivery tasks
- **auth-service**: Report active users
- **All Services**: Report API call counts

### 5. Overage Management

**Subscription-Specific Features**:
- Overage detection (daily batch job)
- Overage calculation (quantity × unit price)
- Overage threshold configuration
- Overage alerts and notifications
- Billing event emission to treasury

**Entities Owned**:
- `overage_charges` - Calculated overages
- `overage_policies` - Overage rules per plan
- `overage_alerts` - Threshold breach tracking

**Integration Points**:
- **treasury-service**: Emit overage billing events
- **notifications-service**: Overage alerts

### 6. Plan Transitions

**Built (2026-10-27)**, see [upgrade-trials.md](upgrade-trials.md):
- Upgrade trials: a higher tier of the same product free for the configured days, switched on for
  every tenant or per tenant by the platform owner (`subscriptions.upgrade_trial_enabled` /
  `subscriptions.upgrade_trial_days`, platform row plus tenant override rows).
- Period-end transitions: a tenant's upgrade (with or without a trial, or paid early at checkout)
  is scheduled for the next renewal date and that renewal bills the new plan; a plan-change
  invoice covers the difference when the renewal invoice was already out.
- Immediate transitions: downgrades to a plan costing the same or less, platform owner changes and
  "Apply now", and checkout with no paid time left.
- Signup trials expire through the normal grace window.
- State lives in `tenant_subscriptions.metadata` (`upgrade_trial`, `scheduled_plan_change`, trial
  history), with no new tables.

**Not built**: proration credit on downgrades, transition approval workflows. The earlier
`plan_transitions`, `proration_calculations` and `transition_approvals` tables were never created
and are not planned; the metadata history covers the audit need.

**Integration Points**:
- **treasury-service**: Proration invoicing
- **auth-service**: JWT claims update
- **All Services**: Feature entitlement refresh

### 7. Billing Integration

**Subscription-Specific Features**:
- Billing event generation (renewal, overage, proration, one-time)
- **source_service**: Subscription-api sends **source_service** (and product/tier where applicable) on every payment/billing event to treasury so treasury can attribute income by source (money-by-source analytics, equity/royalty allocation).
- Invoice request creation
- Payment confirmation handling
- Dunning workflows (failed payments)
- Subscription suspension on non-payment

**Entities Owned**:
- `billing_events` - Events sent to treasury (with source_service)
- `payment_confirmations` - Payment status tracking
- `dunning_attempts` - Failed payment retry tracking

**Integration Points**:
- **treasury-service**: Emit billing events with source_service, consume payment events
- **notifications-service**: Payment failure alerts

---

## Cross-Cutting Concerns

### Testing
- Go test suites with table-driven tests
- Testcontainers for integration testing
- Pact for contract tests
- Feature gate performance testing

### Observability
- Structured logging (zap)
- Tracing via OpenTelemetry
- Metrics exported via Prometheus
- Distributed tracing via Tempo/Jaeger

### Security
- OWASP ASVS baseline
- TLS everywhere
- Secrets via Vault/Parameter Store
- Rate limiting & anomaly detection middleware
- JWT validation via auth-service
- **RBAC:** Local RBAC schema implemented (`subscriptions_permissions`, `subscriptions_roles`, `role_permissions`, `subscriptions_users`, `user_role_assignments`). System roles: `subscriptions_admin`, `billing_manager`, `viewer`. Plan and config mutations require `is_platform_owner`. API validates JWT via `shared-auth-client` middleware.
- **Subscription tiering in auth layer**: Each microservice (ordering, logistics, treasury, etc.) integrates subscription tier via JWT claims (`sub_plan`, `sub_status`, `sub_features`, `sub_limits`, `sub_expires`) — no runtime calls to subscriptions-api needed for feature gates.
- **Seed:** 85 plans seeded across 10 service tags (`ordering`, `pos`, `logistics`, `inventory`, `erp`, `treasury`, `truload`, `marketflow`, `isp_billing`, `projects`) at STARTER/GROWTH/PROFESSIONAL × MONTHLY/ANNUAL. 6 service charge plans seeded. Seeder is idempotent and runs from the container entrypoint (`scripts/entrypoint.sh`) on every pod start, right after `subscription-migrate` and before the API starts; a seed failure is logged and does not stop the pod. MarketFlow Autopilot features (`marketflow_autopilot`, `autopilot_auto_publish`, limit `max_autopilot_agents`) were added on 2026-11-14 (see `subscription-plans/plan-feature-matrix.md`).
- **Discounts & Promo Codes**: Plans support `discount_rules` for Yearly (fixed %), Loyal customers, and New Customer promotions.
- **Notification Credits**: Implementation of `TenantCredit` system for SMS/WhatsApp. Platform admins set rates; tenants purchase bucketed credits.

### Scalability
- Stateless HTTP layer
- Background workers via NATS/Redis streams
- Subscription claims baked into JWT at issuance — no runtime Redis feature-gate lookups needed
- Redis initialized for future use (rate limiting, session data)
- Usage aggregation batch processing

### Data Modelling
- Ent schemas + Atlas versioned migrations (in `internal/ent/migrate/migrations/`) ✅
- Tenant/outlet discovery webhooks
- Outbox pattern for reliable domain events ✅ **IMPLEMENTED** (shared-events v0.2.0 library)
- Immutable audit trail for subscription changes
- `service_tag` on `subscription_plans` — 10 canonical tags, 85 seeded plans ✅ **IMPLEMENTED**

---

## API & Protocol Strategy

- **REST-first**: Versioned routes (`/v1/{tenant}/subscriptions`), documented via OpenAPI
- **gRPC**: ConnectRPC for high-throughput feature checks (optional)
- **Webhooks**: Billing events, feature entitlement changes
- **Events**: NATS JetStream for async integration
- **Idempotency**: Keys, correlation IDs, distributed tracing context propagation

---

## Compliance & Risk Controls

- Align with Kenya Data Protection Act: explicit consent flows, user data export/delete endpoints, audit logging
- Subscription compliance: billing transparency, proration accuracy, cancellation policies
- Usage tracking compliance: data retention policies, usage data privacy
- Disaster recovery playbook, RTO/RPO targets (<1 hour)

---

## Sprint Delivery Plan

See `docs/sprints/` folder for detailed sprint plans:
- Sprint 0: Platform Foundations (scaffolding, database, CI/CD)
- Sprint 1: Plan Management (plan CRUD, feature definitions)
- Sprint 2: Tenant Subscriptions (subscription lifecycle, trial management)
- Sprint 3: Feature Entitlements (feature gates, JWT integration)
- Sprint 4: Usage Tracking (multi-service aggregation, snapshots)
- Sprint 5: Overage Management (detection, calculation, billing events)
- Sprint 6: Plan Transitions (upgrade/downgrade, proration)
- Sprint 7: Billing Integration (treasury events, payment handling)
- Sprint 8: Admin UI (plan management, subscription dashboard)
- Sprint 9: Hardening (performance testing, security audit)
- Sprint 10: Launch & Support (production deployment, monitoring)

---

## Runtime Ports & Environments

- **Local development**: Service runs on port **4005**
- **Cloud deployment**: All backend services listen on **port 4000** for consistency behind ingress controllers

---

## References

- [Integration Guide](docs/integrations.md)
- [Entity Relationship Diagram](docs/erd.md)
- [Sprint Plans](docs/sprints/)
- [API Documentation](docs/api/openapi.yaml)

## Pricing and catalogue backlog (December 2026)

Source: [cash control and commerce backlog](https://github.com/Bengo-Hub/codevertex-private-docs/blob/main/shared-docs-internal/backlog/2026-12-cash-control-commerce-backlog.md) (private), raised from a client proposal in December 2026. Item numbers (C1, C2 ...) match that doc.

- [x] C22: Gold one-time licence and support figures (f579019).
- [x] C23, C31: Onboarding profile and extras line scaled by sites, training and travel (c0dabdd).
- [x] C30: Add-on anchor rule, whole-shilling rounding (c0dabdd).
- [x] C33: PowerSuite Enterprise tier, Gold capped at 10 branches without ERP, ERP Starter includes Gold, employee overage price on every ERP tier (698bdaf, cebc839).
- [x] C35 (subscriptions side): `POST /api/v1/s2s/usage/seats` (service key) stores the owning service's seat count in subscription metadata `seat_counts`, keeping the peak since the last invoice. The invoice bills seats above `max_employees` at `overage_employee_price_per_month` and then resets the peak. Never refuses.
- [x] 2026-12-19 (owner): PowerSuite Plus at 3,000 between Basic and Professional, Treasury Lite at 2,500, and the private Dedicated Platform family (6k/10k/18k/30k). gram-auto-spares and sofain-limited moved to Plus, Hadia to Dedicated Growth at a custom 8,000 (bdd368e, 848c595). Details in `docs/subscription-plans/plan-feature-matrix.md`.
- [ ] Tenant merge (one tenant becomes an outlet of another, such as The Nook into urban-loft): design written (auth-api `docs/superpowers/specs/2026-12-19-tenant-merge-design.md`, owner decisions on tax PIN, roles and failure recorded), design approved 2026-12-19; build plan and build wait until Taka confirms the Nook merge. On merge, the outlet's own subscription is closed (no refund for paid time), its support agreements and credit balances move to the parent, and the parent's plan must have room; no automatic upgrade or charge. History moves per service only on request.
- [x] 2026-12-30: ERP plans hold everything of the PowerSuite plan they promise (95a090a), every plan is priced for the company before it is taken, and a dearer plan of another service is one step with one invoice (fcb4ac0). Details in `docs/subscription-workflows.md` section 22 and `docs/sprints/2026-12-erp-upgrade-from-powersuite.md`.
- [ ] C35 (erp-api side): report the active employee count on hire and exit, plus a daily bounded reconcile.
- [ ] Add feature codes for the new cash control, approvals, off-system receipts, interchangeable items and statement image import features as they ship (C1 to C13, C32, C36 to C38).
