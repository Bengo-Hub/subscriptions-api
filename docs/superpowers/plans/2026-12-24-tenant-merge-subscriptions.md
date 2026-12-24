# Tenant merge, step 2: subscriptions-api merge handler

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** when auth asks, move the source business's (S) billing records into the target (T) and close S's subscription, then answer auth.

**Architecture:** a JetStream consumer on `auth.tenant.merge.requested` (stream `auth`) calls `tenantmerge.Service.Handle`, which does the whole move in one database transaction and writes `subscription.tenant.merge.completed` or `.failed` to the outbox in that transaction. Ent and the raw-SQL credit ledger share the transaction: the handler begins a `*sql.Tx` and builds an `*ent.Tx` over it (a driver on that transaction whose own `Tx` is `dialect.NopTx`), so the subscription code that takes an `*ent.Tx` and billing's ledger helpers that take a `*sql.Tx` write in one commit.

**Tech Stack:** Go, ent, database/sql, NATS JetStream (shared-events).

**Spec:** auth-api `docs/superpowers/specs/2026-12-19-tenant-merge-design.md` (the subscriptions row and Goal 8), and the event contract in auth-api `docs/integrations.md`, "Merge events".

## Global Constraints

- Only the step named `subscriptions` in the request's `steps` is ours. A request without it is acked and ignored.
- Answer subject: `subscription.tenant.merge.completed` / `.failed`, aggregate type `subscription.tenant.merge`, aggregate id = merge id, tenant id = T, payload `{merge_id, service: "subscriptions", rows}` or `{merge_id, service: "subscriptions", reason}`. `subscription.>` is already in `RequiredSubjects`.
- Nothing is charged or refunded. Paid time left on S's plan is not refunded (owner, 2026-12-19).
- Usage history (`usage_events`, `overage_charges`) stays on S.
- No new hard-coded configuration. No AI-style punctuation in comments or docs.

## Review Focus

- A redelivered request after a success: it must answer `completed` again with the same rows and move nothing twice.
- A merge where T has no wallet for a tag S holds credits in: the wallet is created on T.
- S's STANDARD support agreement must not become a second standard agreement on T.
- S already cancelled or expired before the merge: the step still completes (nothing to close).
- A cancelled S must not send the tenant admin the normal "your subscription was cancelled" email.

What production holds (read-only, 24 Dec 2026): the-nook has a TRIAL on TREASURY_LITE, one ACTIVE STANDARD agreement with no fee cycles, wallets `ai_credits` 0 and `ai_credits_quota` 20, no owed credits, loyalty credit, email domains, licences, add-ons or grants, and 4 usage rows. urban-loft is ACTIVE on POWERSUITE_HOSP_PRO.

---

### Task 1: the consumer, the handler skeleton and the answer

**Files:** Create `internal/modules/tenantmerge/merge.go`, `merge_test.go`; create `internal/modules/consumers/tenant_merge.go` and its test; modify `internal/app/app.go`.

**Interfaces:**
- `type Request struct { MergeID, SourceID, TargetID uuid.UUID; SourceSlug, TargetSlug string; HQOutletID uuid.UUID; Steps []Step }`, `type Step struct { Service string; History bool }`, parsed from the auth payload (`merge_id`, `source_tenant_id`, `source_slug`, `target_tenant_id`, `target_slug`, `hq_outlet_id`, `steps`).
- `func (s *Service) Handle(ctx context.Context, req Request) (Result, error)`; `type Result struct { Rows int; Already bool }`.
- `func New(db *sql.DB, log *zap.Logger) *Service`.
- Idempotency: S's `tenant_subscriptions.metadata.merge` = `{merge_id, merged_into, rows, at}`. A request whose merge id is already recorded answers `completed` with the recorded rows and moves nothing.
- `TenantMergeConsumer` follows `OutletCreatedConsumer`: durable and queue `subscription-service-tenant-merge`, `settleMsg`. A malformed payload is acked and logged. A `Handle` error is answered `failed` with the error text (and acked, as auth retries by request).

- [x] Tests: `TestHandleIgnoresOtherSteps`, `TestHandleTwiceAnswersOnce` (second call `Already`, one answer row per call, nothing moved twice), `TestParseRequest`.
- [x] Implement, wire the consumer next to `OutletCreatedConsumer`, run `go test ./internal/modules/tenantmerge/ ./internal/modules/consumers/` (build slot), commit `feat(merge): answer auth's merge request`.

Built 2026-12-24, with these changes from the text above:
- `New(client *ent.Client, subs *subscriptions.Service, log *zap.Logger)` for now; Task 2 adds the `*sql.DB` and the credit services. The answer goes through `subscriptions.WriteOutboxEventPublic`, so the envelope is the one every other event of this service has.
- `Result` gains `Skipped` (the request has no `subscriptions` step).
- A failure is not always answered at once. `ErrCannotMerge` (a reason the owner must act on) is answered `failed` and acked. Any other error goes back to JetStream with `settleMsg`'s backoff, and the last delivery (`consumerMaxDeliver`) answers `failed`, so a database blip retries quietly and a lasting fault still shows in auth. Tested by `TestTenantMergeConsumerHandle` and `TestFailAnswers`.
- S with no subscription at all answers `completed` with 0 rows.

### Task 2: credits move to T

**Files:** Create `internal/modules/billing/merge_credits.go` and `merge_credits_db_test.go`.

**Interfaces:**
- `func (s *TokenWalletService) MoveForMergeTx(ctx context.Context, tx *sql.Tx, from, to, mergeID uuid.UUID) (int, error)` returns the ledger rows written. Wallets are locked tenant by tenant in tenant id order, each with `lockWalletsOpt` (S's wallets optional, so none is created on S).
- `func (s *CreditService) MoveForMergeTx(ctx context.Context, tx *ent.Tx, m MergeMove) (int, error)` moves the loyalty credit; `type MergeMove struct { From, To, MergeID uuid.UUID; FromSlug, ToSlug string }`.
- Bought credits move: for each registered service's `BundleTag` wallet of S with a positive balance, lock both wallets (`lockWallets` order), write an `adjustment` row on S (`tokens -n`, ref_type `tenant_merge_out`, key `merge:<id>|out|<tag>`) and on T (`tokens +n`, ref_type `tenant_merge_in`, key `merge:<id>|in|<tag>`), and set the balances. `lifetime_granted` on T is not raised (they were not granted to T).
- Owed units move with them: S's `owedOutstanding` n becomes an `adjustment` row on S with `owed_delta -n` and an `overage` row on T with `tokens 0`, `owed_delta +n`.
- Plan allowance wallets (`QuotaTag`) stay with S: they belong to S's plan, which closes.
- Loyalty credit (`subscription_credits.balance_kes`) moves the same way, with a `manual_adjusted` transaction on each side described "Moved from <S slug> in a business merge" / "Moved to <T slug>".

- [x] Tests: S with 40 AI bundle credits, 20 allowance and 5 owed into T with no AI wallet gives T a bundle wallet of 40, owed 5, S bundle 0, S allowance still 20; a second call with the same merge id writes nothing (the keys are taken); loyalty 300 KES moves.
- [x] Implement, run the billing DB tests (build slot), commit `feat(merge): move bought credits and owed units to the target`.

Built 2026-12-24, with these changes from the text above:
- One merge transaction for ent and the ledger: `tenantmerge.entTx` builds an `*ent.Tx` over the handler's `*sql.Tx` (`txDriver`, whose own `Tx` is `dialect.NopTx`). The ent client has no hooks, so nothing is lost by the second client.
- The moved credits are `adjustment` rows on both sides (`tenant_merge_out` / `tenant_merge_in`), and the owed units move as `adjustment` rows with `tokens 0` and `owed_delta` -n on S and +n on T, so the move never counts as T's use. Then `settleOwed` runs on T's wallet, as after any credit: T's balance pays what it owes first. So the test is S owing 3 AI credits (an ordinary short spend) and holding 40 SMS credits and a 20 allowance, T holding 10 AI credits: T ends with 40 SMS and 7 AI credits, nobody owes anything, the allowance stays on S, and a replay writes nothing. A balance and an owed amount on the same wallet cannot happen through the ledger, because any credit settles what is owed.
- Loyalty: `CreditService.MoveForMergeTx` debits S only while the balance is still what it read (a conditional update), and does not raise T's `lifetime_earned_kes`. `ensureWallet` gained `ensureWalletOn(client)` so it runs on the transaction.
- `subscriptions.WriteOutboxEventTx` returns the outbox error, so a lost answer fails the step instead of being only logged.

### Task 3: agreements, the subscription and email

**Files:** Modify `internal/modules/tenantmerge/merge.go`, `internal/modules/subscriptions/service.go`; add migration `<ts>_tenant_email_domain_outlet.sql`, schema `tenant_email_domain.go` (`outlet_id` UUID, optional, nillable, indexed), atlas.sum.

**Interfaces:**
- `func (s *Service) CloseForMergeTx(ctx context.Context, tx *ent.Tx, sub *ent.TenantSubscription, targetSlug string, mergeID uuid.UUID) error` in `subscriptions`: status CANCELLED (from any open status; an already closed one is left as it is), `cancelled_at`, `cancel_reason` "Merged into <T slug>", a running upgrade trial closed with outcome `merged`, add-ons synced, email licences suspended, and `tenant.subscription.updated` written. It does not write `subscription.cancelled`, so no cancellation email goes out. `CancelSubscription` and it share one helper for the common part.
- Fix on the way: `cascadeSuspendEmailLicensesTx` filters licences by `tenant_subscription_id` with the tenant id, so it never matches. It now takes the subscription.
- Support agreements: S's STANDARD agreements end (status ENDED, metadata `ended_by_merge`). SPECIAL agreements move to T (`tenant_id`, `tenant_subscription_id`), with their unpaid fee cycles.
- Email: S's `tenant_email_domains` move to T's subscription with `outlet_id` = the request's `hq_outlet_id`. S's email licences move to T's email-hosting product subscription; when T has none, S's product subscription row moves to T.
- Rows = agreements moved or ended + cycles + domains + licences + credit rows + 1 for the closed subscription.

- [x] Tests on the Nook shape: after `Handle`, S is CANCELLED with the reason, S's STANDARD agreement ENDED and T's untouched, no `subscription.cancelled` outbox row and one `tenant.subscription.updated`, a SPECIAL agreement and its pending cycle on T, a domain on T with the outlet, and the answer row's `rows`.
- [x] Implement, `go generate ./internal/ent`, migration and `atlas migrate hash` over LF copies, run the module tests (build slot), commit `feat(merge): close the source subscription and move agreements and email`.

Built 2026-12-24, with these changes from the text above:
- No migration: the domain's outlet is `metadata.outlet_id`, on the metadata the table already has (the standing rule prefers metadata to a new column). A domain that already names an outlet keeps it.
- `CloseForMergeTx(ctx, tx, sub, targetSlug) (*ent.TenantSubscription, bool, error)` closes any status but CANCELLED and EXPIRED, including DORMANT, which `canTransition` does not allow for a cancellation. It and `CancelSubscription` share `closeSubscriptionTx`. The running upgrade trial closes with the new outcome `merged`.
- The licence cascade now takes the subscription. Before this it filtered licences by the tenant id, so a cancellation never suspended any mailbox. A cascade error now fails the cancellation instead of being logged, because Postgres had already aborted the transaction by then.
- S's STANDARD cycles not yet invoiced (`PENDING`) are waived, so the closed plan bills nothing more. Cycles already invoiced or overdue stay with S for the owner.
- A target with no subscription is `ErrCannotMerge` (answered failed at once), checked before anything moves. Tests: `TestHandleClosesSource` (6 rows on the Nook shape) and `TestHandleNeedsTargetSubscription`.
- Rows = credit and loyalty ledger rows + agreements ended or moved + cycles waived or moved + domains + mailboxes and product subscriptions moved + 1 for the closed subscription.

### Task 4: docs, full run, push

- [ ] Update `docs/` (the events this service consumes and publishes) and the decisions file Part B.
- [ ] `go test ./...` and `go build ./...` (build slot), secret scan, push to master, watch CI by `headSha`.
