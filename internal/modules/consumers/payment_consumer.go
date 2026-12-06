package consumers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/credits"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
	"github.com/bengobox/subscription-service/internal/platform/backoff"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

const treasuryPaymentSucceededSubject = "treasury.payment.succeeded"

// treasuryPaymentEvent is the payload from treasury's payment.succeeded NATS event.
// Amount is json.Number to handle both float64 and decimal string (treasury publishes
// decimal.Decimal which marshals as a quoted string, e.g. "2500.00").
type treasuryPaymentEvent struct {
	// ID is the shared-events envelope event id (events.Event.ID). Every publisher using
	// shared-events sets it, and it is STABLE across NATS redeliveries of the same event —
	// which makes it the fallback credit idempotency key when the flat payload shape carries
	// no intent_id. See stableCreditRef.
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`
	EventType string    `json:"event_type"`
	Payload   struct {
		IntentID          string      `json:"intent_id"`
		TenantID          string      `json:"tenant_id"`
		ReferenceID       string      `json:"reference_id"`
		ReferenceType     string      `json:"reference_type"`
		Status            string      `json:"status"`
		PlanCode          string      `json:"plan_code"`
		Amount            json.Number `json:"amount"`
		PaystackAuthCode  string      `json:"paystack_auth_code"`
		Currency          string      `json:"currency"`
		PaymentMethod     string      `json:"payment_method"`
		ProviderReference string      `json:"provider_reference"`
		CardLast4         string      `json:"card_last4"`
		CardType          string      `json:"card_type"`
		CardExpMonth      string      `json:"card_exp_month"`
		CardExpYear       string      `json:"card_exp_year"`
		// Metadata is the intent's metadata (Treasury's payment.* events carry it).
		Metadata map[string]any `json:"metadata"`
	} `json:"payload"`
	// Also accept flat structure (some publishers embed payload at top-level)
	TenantID          string      `json:"tenant_id"`
	ReferenceID       string      `json:"reference_id"`
	ReferenceType     string      `json:"reference_type"`
	PlanCode          string      `json:"plan_code"`
	Amount            json.Number `json:"amount"`
	PaystackAuthCode  string      `json:"paystack_auth_code"`
	Currency          string      `json:"currency"`
	PaymentMethod     string      `json:"payment_method"`
	ProviderReference string      `json:"provider_reference"`
	CardLast4         string      `json:"card_last4"`
	CardType          string      `json:"card_type"`
	CardExpMonth      string      `json:"card_exp_month"`
	CardExpYear       string      `json:"card_exp_year"`
}

// treasuryPaymentConsumerName keys processed_events rows for this consumer.
const treasuryPaymentConsumerName = "subscription-service-treasury-payments"

// Retry policy for treasury.payment.succeeded. The consumer options (MaxDeliver 5, AckWait 30 s,
// DeliverNew) are unchanged: nats.go refuses to bind to an existing durable whose config differs.
const (
	treasuryPaymentMaxDeliver = 5
	// treasuryPaymentHandleTimeout stays under the 30 s AckWait so a slow delivery is cancelled
	// (its transaction rolls back) rather than redelivered while it is still running.
	treasuryPaymentHandleTimeout = 25 * time.Second
	treasuryPaymentRetryBase     = 5 * time.Second
	treasuryPaymentRetryCap      = 2 * time.Minute
)

// paymentMsg is the part of a JetStream message settle uses; *nats.Msg satisfies it.
type paymentMsg interface {
	Ack(opts ...nats.AckOpt) error
	NakWithDelay(delay time.Duration, opts ...nats.AckOpt) error
	Metadata() (*nats.MsgMetadata, error)
}

// settle acks a handled payment event, or hands a failed one back to JetStream after an
// exponentially growing, jittered delay. On the last delivery JetStream will not redeliver it,
// so the failure is logged as an error with the event id for a person to reconcile; the message
// is still nacked, which leaves it in the stream rather than marking it handled.
func (c *TreasuryPaymentConsumer) settle(msg paymentMsg, eventID string, err error) {
	c.settleSubject(msg, treasuryPaymentSucceededSubject, eventID, err)
}

// settleSubject is settle for any of this consumer's subjects (named in the logs).
func (c *TreasuryPaymentConsumer) settleSubject(msg paymentMsg, subject, eventID string, err error) {
	if err == nil {
		if aerr := msg.Ack(); aerr != nil {
			c.log.Warn("ack "+subject+" failed", zap.Error(aerr))
		}
		return
	}
	attempt := 1
	if md, mdErr := msg.Metadata(); mdErr == nil && md.NumDelivered > 0 {
		attempt = int(md.NumDelivered)
	}
	delay := backoff.Delay(attempt, treasuryPaymentRetryBase, treasuryPaymentRetryCap)
	fields := []zap.Field{zap.String("event_id", eventID), zap.Int("attempt", attempt),
		zap.Int("max_attempts", treasuryPaymentMaxDeliver), zap.Error(err)}
	if attempt >= treasuryPaymentMaxDeliver {
		c.log.Error(subject+" failed on its last attempt; JetStream will not redeliver it, reconcile this payment by hand", fields...)
	} else {
		c.log.Error("failed to handle "+subject+", retrying later", append(fields, zap.Duration("retry_in", delay))...)
	}
	if nerr := msg.NakWithDelay(delay); nerr != nil {
		c.log.Warn("nak "+subject+" failed", zap.Error(nerr))
	}
}

// TreasuryPaymentConsumer listens for treasury.payment.succeeded events:
//   - card_setup: stores Paystack authorization_code for auto-renewal
//   - subscription/renewal: activates/renews subscription, earns loyalty credits
//   - api_token_topup: credits an ApiTokenWallet (see token_wallet.go)
type TreasuryPaymentConsumer struct {
	log           *zap.Logger
	orm           *ent.Client
	svc           *subscriptions.Service
	creditService *billing.CreditService
	tokenWallet   *billing.TokenWalletService
	credits       *credits.Service
	idem          *eventslib.IdempotencyStore
}

// NewTreasuryPaymentConsumer creates a new consumer.
func NewTreasuryPaymentConsumer(log *zap.Logger, orm *ent.Client, db *sql.DB) *TreasuryPaymentConsumer {
	return &TreasuryPaymentConsumer{
		log:           log.Named("consumers.treasury_payment"),
		orm:           orm,
		creditService: billing.NewCreditService(log, orm),
		tokenWallet:   billing.NewTokenWalletService(log, orm, db),
	}
}

// SetSubscriptionService injects the subscription service for activation flows.
func (c *TreasuryPaymentConsumer) SetSubscriptionService(svc *subscriptions.Service) {
	c.svc = svc
}

// SetCredits injects the credits service that fulfils credit_purchase payments.
func (c *TreasuryPaymentConsumer) SetCredits(svc *credits.Service) { c.credits = svc }

// SetIdempotency wires per-event dedup: RenewSubscription stacks the billing period from
// max(now, current_period_end), so a redelivery after a successful renew (lost ack, AckWait
// expiry post-commit) would EXTEND THE PERIOD TWICE; loyalty/referral credits can likewise
// double-earn when the event carries no intent id. Check-then-mark (not Claim-before-act)
// so a FAILED handling stays unmarked and the redelivery still retries.
func (c *TreasuryPaymentConsumer) SetIdempotency(store *eventslib.IdempotencyStore) {
	c.idem = store
}

// Start subscribes to treasury.payment.succeeded and blocks until ctx is cancelled.
func (c *TreasuryPaymentConsumer) Start(ctx context.Context, js nats.JetStreamContext) error {
	eventslib.SubscribeQueueWithRebind(
		c.log,
		js,
		"treasury",
		treasuryPaymentSucceededSubject,
		"subscription-service-treasury-payments",
		func(msg *nats.Msg) {
			hctx, cancel := context.WithTimeout(ctx, treasuryPaymentHandleTimeout)
			err := c.handle(hctx, msg)
			cancel()
			eventID := ""
			if id, idErr := eventslib.EventIDFromMsg(msg); idErr == nil {
				eventID = id.String()
			}
			c.settle(msg, eventID, err)
		},
		nats.Durable("subscription-service-treasury-payments"),
		nats.AckExplicit(),
		nats.DeliverNew(),
		nats.MaxDeliver(treasuryPaymentMaxDeliver),
		nats.AckWait(30*time.Second),
		nats.ManualAck(),
	)

	c.log.Info("treasury.payment.succeeded consumer started")

	// Failed payments: a renewal's saved-card charge that was accepted as pending and then
	// failed gets its pay link here. Same bounded, spaced-out retries as the success subject.
	eventslib.SubscribeQueueWithRebind(
		c.log,
		js,
		"treasury",
		treasuryPaymentFailedSubject,
		treasuryPaymentFailedConsumerName,
		func(msg *nats.Msg) {
			hctx, cancel := context.WithTimeout(ctx, treasuryPaymentHandleTimeout)
			err := c.handleFailed(hctx, msg)
			cancel()
			eventID := ""
			if id, idErr := eventslib.EventIDFromMsg(msg); idErr == nil {
				eventID = id.String()
			}
			c.settleSubject(msg, treasuryPaymentFailedSubject, eventID, err)
		},
		nats.Durable(treasuryPaymentFailedConsumerName),
		nats.AckExplicit(),
		nats.DeliverNew(),
		nats.MaxDeliver(treasuryPaymentMaxDeliver),
		nats.AckWait(30*time.Second),
		nats.ManualAck(),
	)
	c.log.Info("treasury.payment.failed consumer started")

	<-ctx.Done()
	return nil
}

const (
	treasuryPaymentFailedSubject = "treasury.payment.failed"
	// treasuryPaymentFailedConsumerName is the durable and the processed_events key of the
	// failure subscription.
	treasuryPaymentFailedConsumerName = "subscription-service-treasury-payment-failures"
)

// handleFailed handles treasury.payment.failed. Only an email licence renewal matters today (see
// Service.HandleEmailLicensePaymentFailed); every other failure is acknowledged untouched. The
// payload's metadata and reference skip the Treasury read for failures that cannot qualify.
func (c *TreasuryPaymentConsumer) handleFailed(ctx context.Context, msg *nats.Msg) error {
	var ev treasuryPaymentEvent
	if err := json.Unmarshal(msg.Data, &ev); err != nil {
		c.log.Warn("could not parse treasury payment failure event, skipping", zap.Error(err))
		return nil
	}
	refType := ev.Payload.ReferenceType
	if refType == "" {
		refType = ev.ReferenceType
	}
	if refType != subscriptions.EmailLicenseRefType || c.svc == nil {
		return nil
	}
	if kind, ok := ev.Payload.Metadata["kind"].(string); ok && kind != subscriptions.EmailPaymentKindRenewal {
		return nil // a purchase or an upgrade that failed changes nothing
	}
	var eventID uuid.UUID
	if id, err := eventslib.EventIDFromMsg(msg); err == nil {
		eventID = id
	}
	if c.idem != nil && eventID != uuid.Nil {
		if done, err := c.idem.AlreadyProcessed(ctx, eventID, treasuryPaymentFailedConsumerName); err == nil && done {
			return nil
		}
	}
	tenantIDStr := ev.Payload.TenantID
	if tenantIDStr == "" {
		tenantIDStr = ev.TenantID
	}
	tenantID, err := uuid.Parse(tenantIDStr)
	if err != nil {
		c.log.Warn("invalid tenant_id in treasury payment failure event", zap.String("tenant_id", tenantIDStr))
		return nil
	}
	intentID, err := uuid.Parse(ev.Payload.IntentID)
	if err != nil {
		c.log.Warn("email licence payment failure without a valid intent id, skipping", zap.String("tenant_id", tenantIDStr))
		return nil
	}
	sent, err := c.svc.HandleEmailLicensePaymentFailed(ctx, tenantID, intentID)
	if err != nil {
		return fmt.Errorf("email licence renewal failure %s: %w", intentID, err)
	}
	if sent {
		c.log.Info("email licence renewal card charge failed; pay link sent",
			zap.String("tenant_id", tenantIDStr), zap.String("intent_id", intentID.String()))
	}
	if c.idem != nil && eventID != uuid.Nil {
		if err := c.idem.MarkProcessed(ctx, eventID, treasuryPaymentFailedConsumerName); err != nil {
			c.log.Warn("failed to mark treasury payment failure event processed", zap.Error(err))
		}
	}
	return nil
}

func (c *TreasuryPaymentConsumer) handle(ctx context.Context, msg *nats.Msg) error {
	var ev treasuryPaymentEvent
	if err := json.Unmarshal(msg.Data, &ev); err != nil {
		c.log.Warn("could not parse treasury payment event, skipping", zap.Error(err))
		return nil
	}

	// Resolve the envelope event id unconditionally — NOT only when the idempotency store is
	// wired. It doubles as the credit idempotency key (stableCreditRef) and is stable across
	// redeliveries, so it must be available even on deployments with no store configured.
	var eventID uuid.UUID
	if id, err := eventslib.EventIDFromMsg(msg); err == nil {
		eventID = id
	}

	// Redelivery dedup: skip events this consumer already handled successfully.
	// Fail-open when the message carries no event id or the store is unavailable.
	if c.idem != nil && eventID != uuid.Nil {
		if done, err := c.idem.AlreadyProcessed(ctx, eventID, treasuryPaymentConsumerName); err == nil && done {
			c.log.Info("treasury payment event already processed, skipping", zap.String("event_id", eventID.String()))
			return nil
		}
	}

	// Resolve fields — prefer nested payload, fall back to flat
	tenantIDStr := ev.Payload.TenantID
	if tenantIDStr == "" {
		tenantIDStr = ev.TenantID
	}
	refType := ev.Payload.ReferenceType
	if refType == "" {
		refType = ev.ReferenceType
	}
	authCode := ev.Payload.PaystackAuthCode
	if authCode == "" {
		authCode = ev.PaystackAuthCode
	}
	last4 := ev.Payload.CardLast4
	if last4 == "" {
		last4 = ev.CardLast4
	}
	cardType := ev.Payload.CardType
	if cardType == "" {
		cardType = ev.CardType
	}
	expMonth := ev.Payload.CardExpMonth
	if expMonth == "" {
		expMonth = ev.CardExpMonth
	}
	expYear := ev.Payload.CardExpYear
	if expYear == "" {
		expYear = ev.CardExpYear
	}

	tenantID, err := uuid.Parse(tenantIDStr)
	if err != nil {
		c.log.Warn("invalid tenant_id in treasury payment event", zap.String("tenant_id", tenantIDStr))
		return nil
	}

	// Store card authorization for any event that includes one (card_setup or subscription)
	if authCode != "" {
		if err := c.saveCardAuthorization(ctx, tenantID, authCode, cardType, last4, expMonth, expYear); err != nil {
			c.log.Error("failed to save card authorization", zap.String("tenant_id", tenantIDStr), zap.Error(err))
			// Non-fatal: continue processing
		} else {
			c.log.Info("card authorization stored for auto-renewal",
				zap.String("tenant_id", tenantIDStr),
				zap.String("last4", last4),
			)
		}
	}

	// email_license_purchase: a discrete, one-off paid seat purchase — fulfil
	// (create the AVAILABLE EmailLicense rows) rather than falling through to
	// subscription renewal, which would misinterpret this as a plan payment.
	if refType == "email_license_purchase" {
		if c.svc != nil {
			var intentID uuid.UUID
			if intentIDStr := ev.Payload.IntentID; intentIDStr != "" {
				intentID, _ = uuid.Parse(intentIDStr)
			}
			// A seat purchase, a renewal or an upgrade (intent metadata.kind); each is
			// idempotent per intent, so a redelivery or the webhook arriving too changes nothing.
			if ferr := c.svc.FulfillEmailLicensePayment(ctx, tenantID, intentID); ferr != nil {
				c.log.Error("failed to fulfil email licence payment", zap.String("tenant_id", tenantIDStr), zap.Error(ferr))
				return ferr
			}
			c.log.Info("email licence payment fulfilled via NATS payment event",
				zap.String("tenant_id", tenantIDStr), zap.String("intent_id", intentID.String()))
		}
		c.markProcessed(ctx, eventID)
		return nil
	}

	// credit_purchase: an SMS, WhatsApp or AI credit bundle or tier. Fulfilment is idempotent per
	// intent, so a redelivery cannot grant twice.
	if refType == credits.RefTypeCreditPurchase {
		if c.credits == nil {
			return fmt.Errorf("credits service not wired")
		}
		intentID, perr := uuid.Parse(ev.Payload.IntentID)
		if perr != nil {
			c.log.Warn("credit purchase event without a valid intent id, skipping", zap.String("tenant_id", tenantIDStr))
			c.markProcessed(ctx, eventID)
			return nil
		}
		if ferr := c.credits.FulfilIntent(ctx, tenantID, intentID); ferr != nil {
			c.log.Error("failed to fulfil credit purchase", zap.String("tenant_id", tenantIDStr), zap.Error(ferr))
			// The reconcile job retries it after JetStream's own redeliveries give up
			// (credits/reconcile.go); queueing again keeps the first entry and its attempts.
			if qerr := c.credits.QueueFulfilRetry(context.WithoutCancel(ctx), tenantID, intentID, ferr); qerr != nil {
				c.log.Error("could not queue the credit purchase for the reconcile job", zap.String("intent_id", intentID.String()), zap.Error(qerr))
			}
			return ferr
		}
		c.grantReferralReward(ctx, tenantID)
		c.markProcessed(ctx, eventID)
		return nil
	}

	// api_token_topup: a discrete, one-off ApiTokenWallet purchase (see subscriptions/
	// token_topup.go's CreateTokenTopUpIntent + billing/token_wallet.go's TopUpTokens) — fulfil
	// (credit the wallet) rather than falling through to subscription renewal.
	if refType == "api_token_topup" {
		if c.svc != nil && c.tokenWallet != nil {
			var intentID uuid.UUID
			if intentIDStr := ev.Payload.IntentID; intentIDStr != "" {
				intentID, _ = uuid.Parse(intentIDStr)
			}
			serviceTag, tokens, unitCostKes, merr := c.svc.GetTokenTopUpIntentMetadata(ctx, tenantID, intentID)
			if merr != nil {
				c.log.Error("failed to read token top-up intent metadata", zap.String("tenant_id", tenantIDStr), zap.Error(merr))
				return merr
			}
			// intentID doubles as the ledger ref_id. Redelivery-safe the same way as the
			// email_license_purchase branch above: the idem.AlreadyProcessed/markProcessed guard
			// at the top of handle() (keyed on the envelope eventID) is what actually prevents a
			// redelivered event from crediting the wallet twice — this branch doesn't need its
			// own second dedup layer.
			if _, terr := c.tokenWallet.TopUpTokens(ctx, tenantID, serviceTag, tokens, unitCostKes, intentID); terr != nil {
				c.log.Error("failed to credit token wallet", zap.String("tenant_id", tenantIDStr), zap.Error(terr))
				return terr
			}
			c.log.Info("api token top-up fulfilled via NATS payment event",
				zap.String("tenant_id", tenantIDStr), zap.String("service_tag", serviceTag), zap.Int64("tokens", tokens))
		}
		c.markProcessed(ctx, eventID)
		return nil
	}

	// support_fee_cycle: payment for one support-agreement period (standard hosting and support
	// or a special support agreement). Settles exactly that cycle, resolved from reference_id
	// (the cycle UUID on treasury invoice payments, the SUPFEE payref on intents), and never
	// falls through to RenewSubscription: a support payment does not change the license.
	if refType == "support_fee_cycle" {
		refID := ev.Payload.ReferenceID
		if refID == "" {
			refID = ev.ReferenceID
		}
		if c.svc == nil {
			return fmt.Errorf("subscription service not wired")
		}
		if _, err := c.svc.MarkSupportCyclePaid(ctx, tenantID, refID, ev.Payload.IntentID); err != nil {
			c.log.Error("failed to mark support fee cycle paid", zap.String("tenant_id", tenantIDStr), zap.Error(err))
			return err
		}
		c.log.Info("support fee cycle paid via NATS payment event", zap.String("tenant_id", tenantIDStr))
		c.markProcessed(ctx, eventID)
		return nil
	}

	// "subscription_renewal" is the reference_type used by the auto-renewal job's intents
	// (jobs/renewal.go) — without it here, auto-renewal payments never extended the period.
	if refType != "subscription" && refType != "renewal" && refType != "subscription_renewal" {
		// card_setup or unknown — nothing more to do
		c.markProcessed(ctx, eventID)
		return nil
	}

	// A plan-change invoice (the price difference of a change scheduled after the renewal invoice
	// went out) settles in treasury like any subscription invoice, but the renewal itself is paid
	// by the renewal invoice: renewing here would add a second period.
	if c.svc != nil {
		refID := ev.Payload.ReferenceID
		if refID == "" {
			refID = ev.ReferenceID
		}
		if c.svc.IsPlanChangePayment(ctx, tenantID, ev.Payload.IntentID, refID) {
			c.log.Info("plan-change invoice paid; no renewal", zap.String("tenant_id", tenantIDStr), zap.String("intent_id", ev.Payload.IntentID))
			c.markProcessed(ctx, eventID)
			return nil
		}
	}

	// Subscription payment: activate/renew
	if c.svc != nil {
		planCode := ev.Payload.PlanCode
		if planCode == "" {
			planCode = ev.PlanCode
		}
		// The intent id lets RenewSubscription apply the billing period/plan chosen at
		// checkout (bound via pending_intent_id metadata by InitiateSubscription).
		if _, err := c.svc.RenewSubscription(ctx, subscriptions.RenewInput{
			TenantID: tenantID,
			PlanCode: planCode,
			IntentID: ev.Payload.IntentID,
			Payment:  paymentOf(&ev),
		}); err != nil {
			c.log.Error("failed to renew subscription on payment.succeeded", zap.String("tenant_id", tenantIDStr), zap.Error(err))
			return err
		}
		c.log.Info("subscription renewed via NATS payment event", zap.String("tenant_id", tenantIDStr))

		if c.credits != nil && ev.Payload.IntentID != "" {
			if intentID, perr := uuid.Parse(ev.Payload.IntentID); perr == nil {
				// Credit add-ons chosen at checkout are paid in this same intent.
				if aerr := c.credits.FulfilCheckoutAddons(ctx, tenantID, intentID); aerr != nil {
					c.log.Error("failed to fulfil checkout add-ons", zap.String("tenant_id", tenantIDStr), zap.Error(aerr))
					return aerr
				}
			}
			// Paying the subscription invoice also renews the recurring credit tiers it billed.
			if rerr := c.credits.RenewTiers(ctx, tenantID, ev.Payload.IntentID); rerr != nil {
				c.log.Error("failed to renew credit tiers", zap.String("tenant_id", tenantIDStr), zap.Error(rerr))
				return rerr
			}
		}
	}

	// Earn loyalty credits on successful subscription payment
	amountKes := jsonNumberToInt(ev.Payload.Amount)
	if amountKes == 0 {
		amountKes = jsonNumberToInt(ev.Amount)
	}
	if amountKes > 0 {
		refID := c.stableCreditRef(&ev, eventID, tenantID, refType, amountKes)
		if err := c.creditService.EarnLoyaltyCredits(ctx, tenantID, amountKes, refID); err != nil {
			c.log.Warn("failed to earn loyalty credits", zap.String("tenant_id", tenantIDStr), zap.Error(err))
		}

		// Type-A referral reward: if this paying tenant was referred by another tenant, credit
		// the referrer's wallet a share of THIS tenant's FIRST payment. EarnReferralBonus owns
		// both the one-time gate (referral_bonus_paid) and the per-payment redelivery dedup;
		// the cheap flag check here just avoids the transaction on every later renewal.
		if sub, err := c.orm.TenantSubscription.Query().
			Where(tenantsubscription.TenantIDEQ(tenantID)).
			Only(ctx); err == nil && sub.ReferredBy != nil && !sub.ReferralBonusPaid {
			if err := c.creditService.EarnReferralBonus(ctx, *sub.ReferredBy, tenantID, amountKes, refID); err != nil {
				c.log.Warn("failed to credit referral bonus", zap.String("tenant_id", tenantIDStr), zap.Error(err))
			}
		}
	}
	c.grantReferralReward(ctx, tenantID)

	c.markProcessed(ctx, eventID)
	return nil
}

// grantReferralReward pays the gift a friend AI credits (credits.GrantReferralReward) when this
// paying tenant was invited by another tenant. It runs on a plan payment and on an AI credit
// purchase, and does nothing after the first time (each side is keyed per friend). A failure is
// logged and never fails the payment: the next payment tries again.
func (c *TreasuryPaymentConsumer) grantReferralReward(ctx context.Context, tenantID uuid.UUID) {
	if c.credits == nil || c.orm == nil {
		return
	}
	sub, err := c.orm.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(tenantID)).Only(ctx)
	if err != nil || sub.ReferredBy == nil {
		return
	}
	got, err := c.credits.GrantReferralReward(ctx, *sub.ReferredBy, tenantID)
	switch {
	case err != nil:
		c.log.Warn("gift a friend reward not paid", zap.String("tenant_id", tenantID.String()), zap.Error(err))
	case got.Capped:
		c.log.Info("gift a friend: the inviter has had the most rewards allowed", zap.String("inviter", sub.ReferredBy.String()))
	case got.Inviter > 0 || got.Friend > 0:
		c.log.Info("gift a friend reward paid", zap.String("tenant_id", tenantID.String()),
			zap.String("inviter", sub.ReferredBy.String()), zap.Int64("inviter_credits", got.Inviter), zap.Int64("friend_credits", got.Friend))
	}
}

// creditRefNamespace seeds the deterministic UUIDv5 derived as a last-resort credit
// idempotency key. Arbitrary but FIXED — changing it re-randomises every derived key and
// re-opens the double-credit window it exists to close.
var creditRefNamespace = uuid.MustParse("6f3a1c94-5d2b-4e18-9a77-0c8b1e5f4a20")

// stableCreditRef resolves the idempotency key under which this payment's credits (loyalty
// earn and Type-A referral bonus) are recorded. It MUST be stable across redeliveries of the
// same event: the ref_id is the dedup key both in EarnReferralBonus and in the partial unique
// index on subscription_credit_transactions, so a fresh uuid.New() per delivery — the previous
// behaviour — silently defeated both and credited the wallet again on every redelivery, which
// is a routine occurrence in an at-least-once system (lost ack, AckWait expiry post-commit).
//
// Preference order, most to least specific:
//  1. payload.intent_id — the treasury payment intent; present on the NESTED envelope shape.
//  2. the shared-events envelope event id — stable per published event, so redeliveries of
//     that event share it. Set by every shared-events publisher.
//  3. a deterministic UUIDv5 over the stable business fields this payload actually carries
//     (tenant + reference type + plan + amount + hour-truncated event timestamp). Not a true
//     payment identity — two genuinely distinct identical payments inside one hour collide and
//     the second earns nothing — but it is redelivery-safe, which is the failure mode that
//     actually loses money. Logged at WARN because reaching it means the producer published a
//     flat payload with neither an intent id nor an envelope id, which is a producer-side bug.
func (c *TreasuryPaymentConsumer) stableCreditRef(ev *treasuryPaymentEvent, eventID, tenantID uuid.UUID, refType string, amountKes int) uuid.UUID {
	if intentIDStr := ev.Payload.IntentID; intentIDStr != "" {
		if id, err := uuid.Parse(intentIDStr); err == nil {
			return id
		}
	}
	if eventID != uuid.Nil {
		return eventID
	}

	planCode := ev.Payload.PlanCode
	if planCode == "" {
		planCode = ev.PlanCode
	}
	// Truncate to the hour so clock skew / re-serialisation jitter between deliveries of the
	// same event cannot change the derived key.
	window := ev.Timestamp.UTC().Truncate(time.Hour).Format(time.RFC3339)
	composite := strings.Join([]string{tenantID.String(), refType, planCode, strconv.Itoa(amountKes), window}, "|")
	derived := uuid.NewSHA1(creditRefNamespace, []byte(composite))

	c.log.Warn("treasury payment event carries neither payload.intent_id nor an envelope event id "+
		"— credit idempotency degraded to a derived key; this consumer is only weakly protected "+
		"against redelivery and the PRODUCER should be fixed to publish intent_id",
		zap.String("tenant_id", tenantID.String()),
		zap.String("reference_type", refType),
		zap.String("derived_ref_id", derived.String()),
		zap.String("composite", composite),
	)
	return derived
}

// markProcessed records the event as handled (no-op without a store or event id).
func (c *TreasuryPaymentConsumer) markProcessed(ctx context.Context, eventID uuid.UUID) {
	if c.idem == nil || eventID == uuid.Nil {
		return
	}
	if err := c.idem.MarkProcessed(ctx, eventID, treasuryPaymentConsumerName); err != nil {
		c.log.Warn("failed to mark treasury payment event processed", zap.Error(err))
	}
}

func jsonNumberToInt(n json.Number) int {
	if f, err := n.Float64(); err == nil {
		return int(f)
	}
	return 0
}

func (c *TreasuryPaymentConsumer) saveCardAuthorization(ctx context.Context, tenantID uuid.UUID, authCode, cardType, last4, expMonth, expYear string) error {
	sub, err := c.orm.TenantSubscription.Query().
		Where(tenantsubscription.TenantIDEQ(tenantID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			// No subscription yet — card setup may precede subscription creation.
			// Log and skip; the card details must be re-entered after subscribing.
			c.log.Warn("no subscription found to attach card authorization",
				zap.String("tenant_id", tenantID.String()),
				zap.String("last4", last4),
			)
			return nil
		}
		return err
	}

	meta := make(map[string]any)
	for k, v := range sub.Metadata {
		meta[k] = v
	}
	meta["paystack_auth_code"] = authCode
	meta["payment_method"] = map[string]any{
		"type":        "card",
		"brand":       cardType,
		"last4":       last4,
		"expiryMonth": expMonth,
		"expiryYear":  expYear,
	}

	_, err = c.orm.TenantSubscription.UpdateOneID(sub.ID).
		SetMetadata(meta).
		Save(ctx)
	return err
}

// paymentOf is the payment that renewed the subscription, as the renewal confirmation shows it:
// the amount, currency, method and the provider's receipt (the M-Pesa code), from either payload
// shape treasury publishes.
func paymentOf(ev *treasuryPaymentEvent) *subscriptions.RenewalPayment {
	amount := ev.Payload.Amount.String()
	if amount == "" {
		amount = ev.Amount.String()
	}
	pick := func(a, b string) string {
		if a != "" {
			return a
		}
		return b
	}
	p := &subscriptions.RenewalPayment{
		Amount:    amount,
		Currency:  pick(ev.Payload.Currency, ev.Currency),
		Method:    pick(ev.Payload.PaymentMethod, ev.PaymentMethod),
		Reference: pick(ev.Payload.ProviderReference, ev.ProviderReference),
	}
	if p.Amount == "" && p.Reference == "" {
		return nil
	}
	return p
}
