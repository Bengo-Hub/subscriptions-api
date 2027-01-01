# Messaging and AI credits

subscriptions-api owns every prepaid unit sold on the platform: SMS, WhatsApp messages, AI credits and
the eTIMS API tokens. One engine, one ledger, one price list. Services that send or meter ask this
service whether a unit may be spent and report each spend. Nothing else keeps a wallet.

## What tenants can buy

| Service | Bundles | Monthly plans | Beyond bundles |
|---|---|---|---|
| SMS (`sms`) | 100, 500, 1000, 5000 units at KES 1 each | none | not allowed, prepaid only (since 2026-11-12) |
| WhatsApp promotions and broadcasts (`whatsapp_marketing`) | 100, 500, 1000, 5000 credits at KES 4 each | none | not allowed, prepaid only |
| WhatsApp order, payment and account updates (`whatsapp_utility`) | 100, 500, 1000, 5000 credits at KES 1 each | none | not allowed, prepaid only |
| WhatsApp login and verification codes (`whatsapp_authentication`) | 100, 500, 1000, 5000 credits at KES 1 each | none | not allowed, prepaid only |
| WhatsApp replies to customers (`whatsapp_service`) | 100, 500, 1000, 5000 credits at KES 1 each | none | not allowed, prepaid only |
| AI credits | 60, 150, 400, 1000 credits | Paid MarketFlow plans only (`ai_credits_monthly`, from the first payment, none during a trial; follows the plan on a switch). No other subscription plan grants AI credits | not allowed, prepaid only |

Bundle units never expire. No plan includes SMS or WhatsApp messages: both are credits only.

### WhatsApp categories (since 2026-11-12)

WhatsApp is sold as four wallets, one per Meta pricing category. 1 credit pays for 1 message to 1 recipient, and a
send spends only from its own category's wallet. The lowest price is KES 1 a message, replies included. Tenants see
the plain names, never Meta's category words alone:

| Plain name | Meta category | What falls in it |
|---|---|---|
| Promotions and broadcasts | MARKETING | holiday and occasion greetings, offers, broadcast announcements |
| Order, payment and account updates | UTILITY | order and delivery updates, receipts, invoices, payment reminders, bookings, account notices |
| Login and verification codes | AUTHENTICATION | one-time sign-in and password reset codes |
| Replies to customers | SERVICE | free-form replies inside Meta's 24 hour window, such as inbox replies |

Names, explanations, prices and bundle sizes live in `internal/modules/billing/whatsapp_categories.json`. Buying any
category activates the one `whatsapp_messaging` row. notifications-api decides the category of each send from the
Meta template it uses (`internal/whatsapp/templatesync/templates.json`); a send with no template is a reply.
Test messages from the provider Test button are never charged.

The old single `whatsapp` code is an alias of `whatsapp_utility`, so payments started for an old WhatsApp bundle
still settle (as utility credits) and older callers keep working. Migration
`20261112090000_whatsapp_category_credits.sql` moved every legacy `whatsapp` balance: hadia's 100 units became 90
utility and 10 reply credits, every other tenant's balance became utility credits 1:1, with one ledger row per moved
amount on each side.

The WhatsApp monthly tiers (Tier 1, Tier 2, Pro) are retired. They are no longer sold, renewed or invoiced. A tenant
whose tier was paid keeps its allowance, shared by every category, until the paid period ends, then uses credits only.

### Moving value between WhatsApp categories (2026-12-15)

Tenants kept buying one kind while sends in the other kinds were refused (Urban Loft held 485 credits in one kind and
none in the rest). Value now moves between the four wallets at the price ratio of `whatsapp_categories.json`, exactly:
b credits of the source are worth a credits of the destination (the ratio in lowest terms, today 1 promotion credit = 4
credits of any other kind), only whole blocks move, and what does not make a whole credit stays in the source. Prices
are read from the JSON text as exact fractions, never as floats, and the total KES value is checked unchanged before
commit. Each move writes a `rebalance_out` row on the source and a `rebalance_in` row on the destination (ref type
`whatsapp_rebalance`, metadata `reason`, `from`, `to`, `from_units`, `to_units`, `value_kes`), described "Moved N
credits from X (KES V)". Neither counts as use, a purchase or a grant in any report. Code:
`billing/whatsapp_rebalance.go` and `billing/whatsapp_spread.go`.

* **Auto-convert at send.** When a send's own kind (and a live allowance) cannot cover it, `Consume` moves the
  smallest exact amount from the fullest other kind (by KES value; the next one only when the fullest is not enough)
  in the same transaction, then spends. If all of them together cannot cover it, nothing moves and the send is
  refused as before. The S2S check answers the same way. The rows are keyed `<send key>|convert|<source>|out` and
  `|in`, so a retried send converts once. A refund later returns the units to the send's own kind. It is on by
  default and switched by `credits.whatsapp_auto_convert` in `service_configs` ("true" or "false"; the platform row
  applies to everyone, a tenant row overrides it), editable as `whatsapp_auto_convert` on
  `PUT /api/v1/admin/credits/settings`. Plan feature `whatsapp_credit_auto_convert` is on every plan.
* **Spread (one-off, platform owner).** `POST /api/v1/admin/credits/whatsapp/spread` splits each tenant's total
  WhatsApp value again: floors first (20 replies, 20 sign-in codes, promotions keep the larger of 50 and the busiest
  day of promotions in the window), the rest by each kind's share of the last 90 days of use in KES; a tenant with no
  use keeps the rest where it is. The body is optional: `tenant_id`, `apply` (default false, a dry run that writes
  nothing and returns the plan), `key` (default `whatsapp-spread-2026-12`, one rebalance per tenant under
  `<key>:<tenant id>`, so a repeat moves nothing twice), `days`, `service_floor`, `authentication_floor`,
  `marketing_floor`. With apply the plan is worked out again on the locked balances.
* **Spread at purchase (2026-12-28).** A paid bundle of one kind also fills the kinds that have run short, whichever
  page it was bought on: replies, sign-in codes and order updates up to 20, promotions up to 50. At most half of the
  bought credits move, so the buyer's kind keeps the larger part, and a kind already at its amount gets nothing. The
  amounts are sent to the pages as `starting_units` on `GET /api/v1/credits`. Not spread: a split purchase (its buyer
  chose the lines), an automatic top-up, a kind with auto top-up on (less in it could set off another card charge), a
  platform grant, and any tenant with auto-convert off. It runs after the grant under `<grant key>:spread`, so a
  repeated payment event moves nothing twice, and a failure is logged and never fails the purchase. Code:
  `credits/whatsapp_purchase_spread.go`, `billing.PlanPurchaseSpread`.

The price list is public at `GET /api/v1/credits/catalog`. The registry is `internal/modules/billing/credit_services.go`.
Adding a credit product means adding one entry there.

## How a send is paid for

1. The allowance of the current period (AI credits from a MarketFlow plan, or a retired WhatsApp tier still inside
   its paid period).
2. The bundle balance.
3. Overage, only while a retired WhatsApp tier is still live, at the category's price. SMS is credits only since
   2026-11-12: a send that does not fit is refused (`insufficient_credits`, shown as "buy SMS credits"); auto top-up,
   where switched on, buys more before the balance runs out. SMS overage already invoiced stays on its invoice. Overage accrues in one open `overage_charges` row per subscription and is added to the
   next subscription invoice. Sends pause when unpaid overage reaches the platform cap
   (`messaging.overage_cap_kes` in `service_configs`, default KES 500). Paying the invoice or buying a bundle
   lets sending continue.

Who may send:

* Every ordinary tenant needs an active or trial subscription and the service activated. The first bundle or plan
  bought activates it.
* Only the platform tenant `codevertex` sends SMS and WhatsApp (and runs AI work) without credits. The demo tenant
  `codevertex-demo` and tenants flagged subscription exempt keep their exemption for plans and for services that cost
  nothing per use, but need an active subscription and credits to send, like anyone (owner, 1 January 2027: "only send
  messages if the tenant has connected their whatsapp number and has whatsapp credits"). Before that day the demo sent
  121 WhatsApp messages with neither. The rule is `credits.Service.exempt`.
* Platform scope sends (one time codes, platform invoices and reminders) are never charged to a tenant.

## Ledger

The ledger is the existing `api_token_wallets` and `api_token_transactions` pair, keyed by `service_tag`.

| service_tag | Holds |
|---|---|
| `sms`, `whatsapp_marketing`, `whatsapp_utility`, `whatsapp_authentication`, `whatsapp_service`, `ai_credits` | purchased bundle units |
| `whatsapp_quota`, `ai_credits_quota` | the recurring allowance of the current period (`whatsapp_quota` only while a retired tier runs) |
| `whatsapp` | the retired single WhatsApp wallet, emptied by the 2026-11-12 migration |
| `etims_api` | API tokens (prepaid only) |

Every movement runs in one database transaction with the wallet rows locked in tag order. A movement can carry
an idempotency key, enforced by the unique index on `(wallet_id, idempotency_key)`, so a redelivered event or a
retried send applies once. The code is `internal/modules/billing/credit_ledger.go`; the entitlement rules are in
`internal/modules/credits`.

Ledger actions: `topup` (paid bundle), `grant`, `deduction`, `overage` (a unit sent beyond quota and bundle, the
balance does not move), `refund`, `adjustment` (quota resets, admin grants, migration), `rebalance_out` and
`rebalance_in` (value moved between WhatsApp categories, see above).

### Owed AI credits (decision 267, 2026-12-06)

The owner's short balance rule: when finished work (a MarketFlow render's cost floor top-up after a backup provider or a
redo clip) costs more credits than the tenant has left, the balance goes to 0, the rest is recorded as owed and the work
is still delivered. Only a service marked `Owable` in the registry takes part (AI credits), and only a spend that asks
for it with `allow_owed` on `POST /s2s/credits/ai_credits/consume`. marketflow-ai sends it from its one post-render
charge; a quote or the start of work never does, so those still refuse a short balance.

I used the existing ledger instead of a new table or column:

* The owed part of a spend is an `overage` row on the AI bundle wallet, tokens `-n`, metadata `owed_delta: n`, key
  `<spend key>|owed`. It counts in the month's use like any other spend. The answer's `owed` field is `n`.
* Any later credit to either AI wallet (a paid bundle, a grant, an admin grant or the monthly allowance reset) pays
  what is owed first in the same transaction: an `adjustment` row, ref type `owed_settled`, tokens `-n`,
  metadata `owed_delta: -n`, key `<credit key>|owed`. A replayed credit settles nothing twice.
* Refunding the spend forgives what is still owed and returns to the bundle any part a purchase already settled.
* The owed balance is the sum of `owed_delta` over the tenant's AI wallets: `owed_units` on the AI credits entry of
  `GET /api/v1/credits` (`TokenWalletService.OwedUnits`). Crediting an owable wallet locks both of its wallets, so a
  spend, a purchase and an allowance reset never count the same owed units twice.

Code: `internal/modules/billing/credit_owed.go`; tests in `credit_owed_db_test.go`.

## Interfaces

Service to service, with the internal service key:

* `GET /api/v1/s2s/credits/{service}/check` asks without recording anything.
* `GET /api/v1/s2s/credits/{service}/holders` lists the tenants with credits left (`tenant_ids`); any WhatsApp category
  counts for all of them. notifications-api uses it to give people on the shared WhatsApp number to businesses in turn,
  and still asks `check` for the one it picks.
* `POST /api/v1/s2s/credits/{service}/consume` spends units. Always send a stable `key` for the send attempt. The answer
  is 200 with `allowed` true or false and a `reason`. A 5xx means unknown, and the caller must not send.
* `POST /api/v1/s2s/credits/{service}/refund` reverses a spend by `consume_key` when the provider rejected it.
* `POST /api/v1/s2s/credits/import` moves balances from the retired notifications wallet tables.

Tenant facing:

* `GET /api/v1/credits` balances, a live legacy tier, owed overage and what can be bought. WhatsApp categories carry
  `group`, `name`, `meta_category` and `explainer`.
* `GET /api/v1/credits/{service}/transactions` bundle history.
* `POST /api/v1/credits/{service}/purchase` creates a Treasury intent for a bundle.
* `POST /api/v1/credits/{service}/auto-renew` turns renewal off (a retired tier cannot be turned back on).

Platform owner:

* `POST /api/v1/admin/tenants/{tenant_id}/credits/{service}/grant` adds units without a payment.
* `POST /api/v1/admin/tenants/{tenant_id}/credits/purchases/{intent_id}/grant` grants a paid purchase the reconcile job gave
  up on. It asks Treasury for the payment and uses the payment's own key, so a repeat or a later confirm adds nothing, and it
  clears the purchase. Use it for a failed purchase, never the units grant above: a later confirm would add those again.
* `GET /api/v1/admin/tenants/{tenant_id}/credits/purchases` lists the tenant's purchases still retrying or given up, oldest
  first, with the last error that the tenant's own `purchase_issues` leaves out. The platform tenant page in
  subscriptions-ui shows them with a Grant button that calls the route above.
* `GET /api/v1/admin/credits/tenants` lists who holds what. See the next section.
* `GET /api/v1/admin/credits/overview` gives platform totals per service.
* `GET` and `PUT /api/v1/admin/credits/settings` read and change the messaging settings.

## Platform reporting and settings

These routes need the platform owner role and read the ledger with SQL aggregates, so they stay cheap as tenants and
ledger rows grow. Months are UTC calendar months.

`GET /api/v1/admin/credits/tenants?service=sms|whatsapp|ai_credits&q=&status=&limit=&offset=` returns one row per tenant
that has a wallet, an activation or overage for the service, newest activity first. `q` matches tenant name or slug,
`status` is one of `active`, `capped`, `not_activated`, `exempt`, `limit` defaults to 25 (max 100). The answer is
`{service, data, total, limit, offset}`. Each row has the tenant id, slug and name, the base plan name and status,
bundle balance, quota balance, tier code, name, period end and whether it is still live, `auto_renew`,
`overage_pending_kes`, `overage_cap_kes`, `capped`, `units_used_month`, `last_activity_at`, `exempt` and `status`.
A tenant is `capped` when its unpaid overage plus one more unit would pass the cap, which is the point where sends pause.
A lapsed tier shows no quota, matching what a send would see. `total` is zero when the offset is past the last row.

`GET /api/v1/admin/credits/overview` returns `{month_start, overage_cap_kes, services}` with, per service, tenants
activated, units sold (paid bundles) and consumed this month, bundle revenue this month, overage accrued this month,
overage still unpaid, and tenants at or over the cap. Tier subscription revenue is billed on the subscription invoice and
is not part of the bundle revenue figure.

`GET /api/v1/admin/credits/settings` and `PUT` with `{"overage_cap_kes": 500}` manage the one platform setting that
the engine reads, `messaging.overage_cap_kes`. Zero means no cap, the upper bound is 1,000,000 and two decimal places are
allowed. The write stores the value in `service_configs`, clears the cache on the replica that served it and the other
replicas see it within a minute. The same call also takes `low_balance_ratio`, `low_balance_units`, `channels` and
`whatsapp_auto_convert` (see "Moving value between WhatsApp categories"). The low balance threshold column on a wallet
is a fixed per-wallet value that no messaging rule reads.

Reasons a spend is refused: `no_subscription`, `service_not_activated`, `insufficient_credits`, `overage_cap`.

## Buying

* Standalone: the purchase endpoint creates a Treasury intent with `reference_type=credit_purchase`. The payment
  consumer grants it when `payment.succeeded` arrives, keyed by the intent id. Treasury charges it on the platform's
  collecting account whatever gateway the tenant has, and refuses a tenant user who tries to settle it by hand.
* Fulfilment reads the intent back (`subscriptions.GetSettledPurchase`, shared with email licences and API tokens) and
  grants only a `succeeded` intent of the expected type that paid at least the offer's price.
* With a plan: `POST /subscription/initiate` accepts `addons` (`service`, `kind`, `code`). The prices are added to the
  one payment, the selection is kept in the subscription metadata (`pending_credit_addons`) beside the pending
  intent, and it is granted when that intent pays. A free plan or a trial cannot carry add-ons.
* Recurring plans: none are on sale. The invoice renewal line and the renewal grant skip retired tiers, so a WhatsApp
  tier bought before 2026-11-12 simply ends with its paid period.
* Platform owner grants are adjustments with a reason, never top-ups, so revenue reports stay clean.
* Split purchase (2026-12-03): `POST /api/v1/credits/purchase-mix` with `lines` of `{service, units}` buys
  several kinds of one group (the four WhatsApp kinds) in one payment. Each line is 10 to 100,000 credits at
  that kind's `UnitPriceKES`; the server prices it, never the client. The intent carries `purchase_kind=mix`
  and the lines, and fulfilment grants each line once (`intent:<id>:<service>`). I added it because a single
  bundle on one WhatsApp kind left Hadia's sign-in codes at zero while another kind sat unused; the buy screen
  in notifications-ui now proposes a split across the kinds the tenant actually sends.

## Auto top-up

A tenant can have a bundle bought automatically with the saved card when the bundle balance falls below a number the tenant
chooses (`PUT /api/v1/credits/{service}/auto-topup`, read with `GET`, also shown as `auto_topup` in `GET /api/v1/credits`). The
tenant picks the bundle and a monthly spend limit (default KES 5,000, at most KES 100,000, at least one bundle). It needs the
service activated and a saved card. Each WhatsApp category has its own setting (activation metadata `auto_topup` for
utility, which inherited the old WhatsApp setting, and `auto_topup_<service>` for the others).

Safety rules, all tested:

* At most one attempt per service per day. The Treasury reference carries the day (`AUTOTOP-<tenant>-<service>-<yyyymmdd>`),
  so even a replayed attempt cannot charge twice, and the attempt is recorded before the card is charged.
* The monthly limit counts what was charged; a month change resets it. At the limit nothing is bought: SMS and WhatsApp sends
  stop once the credits run out.
* A declined card or a refusal switches the setting off, records the reason and sends the tenant admin an email and a WhatsApp
  message (`credits_auto_topup_failed`, WhatsApp template `credits_auto_topup_failed_v1_btn`). Nothing is counted as spent.
* A Treasury server error means the outcome is unknown: it is not retried the same day, not counted, and the setting stays on.
* Subscription exempt tenants, suspended subscriptions and tenants with no setting are never charged automatically; an
  exempt tenant that needs credits buys them by hand.

The hourly credits job runs it after the allowance refill. The units arrive through the normal `credit_purchase` payment event.
After deploying notifications-api, run the WhatsApp template sync so the new template is submitted to Meta; until it is approved
the tenant still gets the email.

## Background work

`jobs.StartCreditsJob` runs hourly. It sets each recurring allowance to the current month's value (a live retired
tier's units, zero once it lapses, the plan's `ai_credits_monthly`). The shared `whatsapp_quota` is set once per run. Each reset is keyed by month, so any number of runs on any
number of replicas change nothing after the first.

The daily overage job sums usage events in SQL and no longer applies to SMS or WhatsApp. Those run on the ledger.

### Purchase reconcile (2026-12-06)

A paid purchase is granted by the `treasury.payment.succeeded` consumer, or at once by
`POST /api/v1/credits/purchases/{intent_id}/confirm` from the page that took the payment. Before this, a grant that
failed on every JetStream delivery waited for someone to grant it by hand. Now the consumer queues every failed grant
for `jobs.StartPurchaseReconcileJob`:

* The queue is the table `credit_purchase_retries`, one row per tenant and intent with its status, attempts, next attempt
  time and last error (for support, never sent to the tenant). Queueing an intent again keeps its first row. My first
  version kept it in the tenant subscription's metadata, where other code saving the whole object could drop a purchase;
  the migrator and the start of every job run move anything queued there (`MovePurchaseRetriesToTable`).
* Each purchase is claimed with `FOR UPDATE SKIP LOCKED` and a 10 minute lease, and the attempt is counted at the claim, so
  a pod that dies uses up an attempt instead of retrying forever.
* The job ticks every 10 minutes on every replica and `ClaimPeriod` lets one of them run. A run retries at most 50 due
  purchases, oldest first, each with a 30 second budget, inside a 5 minute run budget.
* Each purchase has its own backoff: 5 minutes doubling to a 6 hour cap with equal jitter (`platform/backoff`), 8
  attempts in all (about 5 to 11 hours). Then it is marked `failed` and the platform admins get one alert.
* The alert goes to the Slack webhook and email list in auth-api's `platform_alert_channels`, the email through
  notifications-api (`NOTIFICATIONS_API_URL`). The row records it, so each purchase is alerted once. A failed send is
  retried with the same backoff and attempt limit, then logged as an error. With neither channel set an
  error is logged. `support_alerted` on the purchase issue is true only once the alert was recorded as sent.
* The grant is `FulfilIntent`, keyed `intent:<id>`, so it never grants twice. Whichever path grants the purchase (the job,
  the confirm route or a late redelivery) deletes its row, also after it was marked `failed`.
* Platform settings in `service_configs` (no tenant): `credits.purchase_reconcile.max_attempts` (at most 50),
  `credits.purchase_reconcile.retry_base_minutes` and `credits.purchase_reconcile.retry_cap_minutes`.
* `GET /api/v1/credits` returns `purchase_issues`, and the MarketFlow billing page shows a notice while a purchase is
  retrying or failed, telling the tenant not to pay again.

Code: `internal/modules/credits/reconcile.go`. The queue, claim, backoff, give-up and confirm paths are tested against
Postgres in `reconcile_db_test.go`, which is skipped without `TEST_DATABASE_URL`.

## Moving old balances

notifications-api used to keep SMS balances and WhatsApp subscriptions in its own tables. They are moved with
`notifications-export-wallets` (dry run by default, `-apply` to write). The import is additive and idempotent:
SMS units become one adjustment per tenant, a live WhatsApp plan keeps its end date and gets the new quota less what was
already used that month. A tenant with no subscription here is reported and skipped. The old tables are not touched and
can be dropped in a later release once the totals have been checked.

## Low-balance alerts (2026-11-03)

Every metered service in `billing/credit_services.go` (AI credits, eTIMS API tokens, SMS, WhatsApp, and any service added later) raises the same alert, `billing.balance.low`, from the one spend path, `TokenWalletService.Consume`. notifications-api turns it into an email and a WhatsApp message with a Buy credits button for the tenant's admin.

- **When.** A spend that leaves the remaining units at or below the low mark, or at zero. Until 1 January 2027 only a spend that crossed the mark counted, so a tenant that started below it heard nothing before zero. Remaining is the allowance plus the bundle for a service with a monthly allowance, or the bundle alone for a prepaid-only service.
- **WhatsApp is one balance (2027-01-01).** With auto-convert on, the WhatsApp kinds count together in KES (`resource` is `whatsapp`, `unit` is `KES`), because a send stops only when all of them are used up. The mark of 50 reads as KES 50, one message at the lowest price per KES. The owner gets one warning for all kinds, never one for each. With auto-convert off each kind is its own balance, as before.
- **Low mark.** `billing.low_balance_threshold` (ServiceConfig, default `0.20`) of the period's total. The total is the allowance plus the bundle, recorded on the allowance reset row (`period_total`). A service without an allowance (bought bundles, such as WhatsApp) uses `billing.low_balance_units` (default 50), else its bundle wallet's `low_balance_threshold`. The WhatsApp allowance of the retired plan tiers counts only while it is above zero: its empty monthly reset row used to replace the 50 with 20% of one kind's leftover (Hadia's mark was 1.6, Alpha's 0).
- **Platform default, tenant override (2026-12-03).** Both keys have a platform row (`tenant_id` NULL) that every tenant inherits and an optional tenant row that overrides it; nothing is copied to a tenant until it customises. The platform owner sets the default with `PUT /api/v1/admin/credits/settings` (`low_balance_ratio`, `low_balance_units`); a tenant sets its own with `PUT /api/v1/credits/alert-settings` or goes back to the default with `inherit=true`. The ledger resolves the marks in one indexed query per tenant, cached five minutes and dropped on change (`billing.lowMarksFor`).
- **Once.** One alert per tenant, service, level (`low` or `empty`) and month. A top-up re-arms it. The claim is a `balance_alert` marker on the spend's ledger rows and the event is written to the outbox in the same transaction, so a rolled-back spend raises nothing.
- **Shared logic.** The crossing check, the event shape and the dedupe key come from shared-events `balancealert` (v0.11.0), which marketflow-ai also uses for the platform owner's provider balances. The `subscription` stream binds `billing.>`.
- **Adding a service.** Register it in `credit_services.go` with a `Label` and a `Unit`; nothing else is needed for alerts.

## Credits added (2026-12-28)

`TokenWalletService.Credit` writes `billing.credits.added` to the outbox in the credit's own transaction, for every purchase, grant or adjustment that leaves the tenant with units to spend. The payload is `tenant_id`, `service` (the service code), `units` and `balance`. Refunds and monthly allowance resets are not announced. notifications-api uses it for every WhatsApp kind that can pay for a reply: customers who wrote while the business had no credits are then answered.

## Notes for operators

* Changing a price or a bundle size is a code change in the registry plus a release. Existing tenants keep the units
  they already bought.
* The overage cap can be changed without a release through `PUT /api/v1/admin/credits/settings`.
* marketflow-ai spends one AI credit per chat message through the consume endpoint and refunds it when no answer was
  produced. The old one time `MARKETFLOW_AI_CREDITS_*` plans are switched off by the seed; the same two packs are
  catalog bundles. Only a tenant that resolves to a real tenant row is billed, and the platform tenant is exempt.
* The old `addon_purchase` path (`/api/v1/addons`) was removed: it had no payment consumer branch that settled it.
  The plan-feature add-on seed was removed with it.

## AI credits for video ads (proposed, not seeded, 2026-10-22)

Status: **proposed, not seeded.** Nothing in this section is live. Design source:
`.claude/plans/marketflow-ads-autopilot-2026-10-22.md` (section 4.4). The registry and seed change only when the
MarketFlow ads autopilot work is built. The prices below are a proposal for the platform owner to confirm.

AI credits will pay for MarketFlow video ads (scripts, storyboards, renders) as well as chat. They stay in the same
`ai_credits` ledger. There is no new wallet and no new service tag.

### Rules

* **Cost basis KES 5.** One credit stands for at most KES 5 of real provider cost (vendor price, FX at the daily
  rate plus a 5% buffer, 15% for retries and failures). Credits consumed per output come from MarketFlow's model
  registry as `ceil(cost_kes / 5)`, never from code.
* **Every selling price is at least 30% above cost**, so each channel carries the platform fee.
* **Prepaid only, no overage** (confirmed 2026-10-22). A spend that does not fit is refused before any vendor is
  called. Low-balance alerts go out at 20% and 0% of the monthly allowance, with a "Buy credits" button.
* **The allowance resets every period.** `credit_services.go` documents that the quota wallet is reset to the
  allowance by `SetQuota` at every period roll, so unused allowance does not carry over. Purchased units never expire.
* **Tenants without a plan pre-buy credits** (decided 2026-10-22). They buy one of the refill bundles below
  through the normal `credit_purchase` intent (platform billed) before anything is generated. From then on every
  tenant uses the same `Check`, `Consume` and `RefundConsume` calls on the same bundle wallet, so there is one
  balance check for everyone and no media is ever produced before it is paid for. There is no per-ad price.

### Proposed refill bundles (replace today's 100 for KES 1000 and 500 for KES 4000; sold to subscribers and to tenants without a plan)

| Bundle | KES | KES per credit | Above cost |
|---|---|---|---|
| 100 credits | 700 | 7.00 | 40% |
| 500 credits | 3,400 | 6.80 | 36% |
| 1,000 credits | 6,600 | 6.60 | 32% |

Per credit, bundles cost 6.60 to 7.00 and AI Studio plans 6.70 to 6.82, all at least 30% above the KES 5.00 cost.
A plan's extra value is its monthly allowance and its capabilities, not a lower credit price. A subscriber discount,
if wanted, fits only on the 100 pack (5% gives 6.65); the same discount on the 500 or 1,000 pack would fall below
the 30% floor. The plans are in `subscription-plans/plan-feature-matrix.md`.

### Credits per output (indicative; live values come from the registry)

| Output | Our cost (KES) | Credits |
|---|---|---|
| Script plus 3 hooks, or one revision | 1 to 2 | 1 |
| Storyboard (6 keyframes) | 3 to 23 | 3 |
| Template or motion ad, 30 s | about 59 | 12 |
| AI presenter, standard avatar, 30 s | about 209 | 42 |
| AI presenter, premium avatar, 30 s | about 366 | 74 |
| Cinematic 20 s, Lite model | about 218 | 44 |
| Cinematic 20 s, Fast model | about 374 | 75 |
| Cinematic 20 s, Standard model | about 1,309 | 262 |
| Vera chat message | under 1 | 1 (unchanged) |

Fixed vendor subscriptions are added per render as a small surcharge (fixed monthly cost divided by last month's
renders, with a volume floor). It is about 2 to 5 credits at launch volumes.

### PowerSuite allowances

* PowerSuite plans no longer grant AI credits (owner decision 2026-11-04). This replaces the earlier 5, 100 and 600 monthly
  allowances. `cmd/seed/plans_powersuite_builders.go` carries no `ai_credits_monthly`, and
  `plans_powersuite_ai_credits_test.go` guards it. ERP tiers build on these limits, so they grant none either.
* The seed runs on every deploy and the next refill clears the old allowances. Bundles a tenant bought stay. Tell affected
  tenants before the deploy.
* The hourly refill would add the AI Studio plan's allowance to the base plan's allowance when a tenant has both.

### Changes when this is built

* `internal/modules/billing/credit_services.go`: the three new bundle sizes and prices in the `ai_credits` entry.
* `cmd/seed`: the AI Studio plan rows and the Gold cap.
* `internal/modules/credits` refill: sum the base-plan and AI Studio plan quotas.
* `credit_purchase` settles to the platform's collecting account: it is in treasury's platform-billed registry
  (`treasury-api/internal/modules/finance/billing_types.go`) since 2026-10-31. Before that one WhatsApp Tier 1 was
  charged on the buying tenant's own PayHero channel; that grant was voided.
