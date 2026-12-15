package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/emaillicense"
	"github.com/bengobox/subscription-service/internal/ent/emailplan"
	"github.com/bengobox/subscription-service/internal/ent/product"
	"github.com/bengobox/subscription-service/internal/ent/productsubscription"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// emailLicensePurchaseDescription reads naturally for both the common
// single-seat case (a tenant admin adding exactly one new user — the same
// PurchaseEmailLicenses code path as a bulk buy, just quantity=1, per this
// session's explicit "single license purchase per user must be supported"
// requirement) and a bulk purchase.
func emailLicensePurchaseDescription(quantity int, planCode, cycle string) string {
	period := ""
	if cycle == EmailBillingYearly {
		period = " for one year"
	}
	if quantity == 1 {
		return fmt.Sprintf("Email hosting: 1 x %s seat%s", planCode, period)
	}
	return fmt.Sprintf("Email hosting: %d x %s seats%s", quantity, planCode, period)
}

// EmailLicensePurchaseInput carries the plan/quantity for a new email-hosting
// license purchase intent.
type EmailLicensePurchaseInput struct {
	TenantID  uuid.UUID
	PlanCode  string
	Quantity  int
	ReturnURL string
	// BillingCycle is monthly or yearly; empty means monthly.
	BillingCycle string
}

// CreateEmailLicensePurchaseIntent creates a Treasury payment intent for N
// email-hosting seats at the given plan tier. Buying seats is a discrete,
// tenant-initiated, one-off paid action — mirrors AddonHandler.PurchaseAddon's
// pattern (addon.go) rather than provisioning immediately: licenses are only
// created once FulfillEmailLicensePurchase runs on confirmed payment, so a
// purchase that's never actually paid for never grants a license.
func (s *Service) CreateEmailLicensePurchaseIntent(ctx context.Context, in EmailLicensePurchaseInput) (map[string]any, error) {
	if s.treasuryClient == nil {
		return nil, fmt.Errorf("payment service unavailable")
	}

	plan, err := s.client.EmailPlan.Query().
		Where(emailplan.CodeEQ(in.PlanCode), emailplan.IsActive(true)).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("unknown or inactive plan_code %q", in.PlanCode)
	}

	cycle, err := ParseEmailBillingCycle(in.BillingCycle)
	if err != nil {
		return nil, err
	}
	price, err := emailPurchasePrice(plan, cycle)
	if err != nil {
		return nil, err
	}

	req := map[string]any{
		"amount":         price * float64(in.Quantity),
		"currency":       "KES",
		"payment_method": "pending",
		"reference_id":   NewPurchaseReference("EMAILLIC", in.TenantID, fmt.Sprintf("%s-%d", in.PlanCode, in.Quantity)),
		"reference_type": "email_license_purchase",
		"source_service": "subscriptions",
		"description":    emailLicensePurchaseDescription(in.Quantity, in.PlanCode, cycle),
		"callback_url":   in.ReturnURL,
		// Read back at fulfillment time via GetIntent — plan_code/quantity
		// don't reliably survive the webhook/NATS notification's own wire
		// shape, but the stored intent's metadata is the authoritative
		// source (same read-back pattern treasury-api's own
		// CheckTransactionStatus uses for its Metadata).
		"metadata": map[string]any{
			"tenant_id": in.TenantID.String(),
			"plan_code": in.PlanCode,
			"quantity":  in.Quantity,

			metaEmailBillingCycle: cycle,
		},
	}

	return s.CreatePaymentIntent(ctx, in.TenantID, req)
}

// GetEmailLicensePurchaseIntentMetadata reads back a Treasury payment
// intent's own stored metadata to recover plan_code/quantity at fulfillment
// time. Neither the Treasury webhook body nor the treasury.payment.succeeded
// NATS event reliably carries arbitrary intent metadata (no generic
// Metadata/quantity field in either wire shape) — the intent itself is the
// authoritative source, same read-back pattern treasury-api's own
// CheckTransactionStatus uses for intent.Metadata.
func (s *Service) GetEmailLicensePurchaseIntentMetadata(ctx context.Context, tenantID, intentID uuid.UUID) (planCode string, quantity int, err error) {
	paid, err := s.GetSettledPurchase(ctx, tenantID, intentID, "email_license_purchase")
	if err != nil {
		return "", 0, err
	}

	planCode, quantity, ok := parsePlanCodeAndQuantity(paid.Metadata)
	if !ok {
		return "", 0, fmt.Errorf("payment intent %s has no valid plan_code/quantity in metadata", intentID)
	}
	return planCode, quantity, nil
}

// parsePlanCodeAndQuantity extracts plan_code/quantity from a decoded
// payment intent's metadata map. A pure function (no I/O) so the JSON-number
// vs. int decoding edge case can be unit-tested without a real Treasury
// call: encoding/json always decodes a bare number into float64 for a
// map[string]any target, but a caller could plausibly hand this an
// already-typed int too (e.g. from a Go-side construction in a test), so
// both are handled explicitly rather than assuming one shape.
func parsePlanCodeAndQuantity(metadata map[string]any) (planCode string, quantity int, ok bool) {
	planCode, _ = metadata["plan_code"].(string)
	switch q := metadata["quantity"].(type) {
	case float64:
		quantity = int(q)
	case int:
		quantity = q
	}
	return planCode, quantity, planCode != "" && quantity > 0
}

// FulfillEmailLicensePurchase provisions N AVAILABLE EmailLicense rows for a
// tenant, denormalizing storage/features from the given plan. Extracted from
// what used to be EmailLicenseHandler.PurchaseEmailLicenses's own transaction
// so both the Treasury webhook and the treasury.payment.succeeded NATS
// consumer can call it once payment is actually confirmed.
//
// Idempotent per payment intent: each seat's id is derived from the intent id
// and its index, so when the webhook and the NATS consumer both deliver the
// same payment (or either one is redelivered) the second insert hits the
// primary key, the transaction rolls back and nothing is granted twice.
func (s *Service) FulfillEmailLicensePurchase(ctx context.Context, tenantID, intentID uuid.UUID, planCode string, quantity int, cycle string) ([]*ent.EmailLicense, error) {
	if intentID == uuid.Nil {
		return nil, fmt.Errorf("payment intent id is required to fulfil an email licence purchase")
	}
	if quantity <= 0 {
		return nil, fmt.Errorf("quantity must be positive, got %d", quantity)
	}

	plan, err := s.client.EmailPlan.Query().
		Where(emailplan.CodeEQ(planCode), emailplan.IsActive(true)).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("unknown or inactive plan_code %q: %w", planCode, err)
	}

	tenantSub, err := s.client.TenantSubscription.Query().
		Where(tenantsubscription.TenantIDEQ(tenantID)).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("tenant has no active subscription: %w", err)
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}

	// A subscription with no product rows yet first gets its plan defaults, so email-hosting is
	// never its only row (see EnsurePlanDefaultProducts).
	if _, err := EnsurePlanDefaultProducts(ctx, tx.Client(), tenantSub.ID); err != nil {
		_ = tx.Rollback()
		return nil, err
	}

	prodSub, err := tx.ProductSubscription.Query().
		Where(productsubscription.TenantSubscriptionID(tenantSub.ID), productsubscription.ProductCode("email-hosting")).
		Only(ctx)
	if ent.IsNotFound(err) {
		emailProduct, perr := tx.Product.Query().Where(product.CodeEQ("email-hosting")).Only(ctx)
		if perr != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("email-hosting product not seeded: %w", perr)
		}
		prodSub, err = tx.ProductSubscription.Create().
			SetTenantSubscriptionID(tenantSub.ID).
			SetProductCode("email-hosting").
			SetProductID(emailProduct.ID).
			Save(ctx)
	}
	if err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("resolve email-hosting product subscription: %w", err)
	}

	// Paid through one billing cycle (month or year) from fulfilment. The renewal job bills the
	// next one before this date; see email_license_lifecycle.go.
	paidThrough := EmailLicensePeriodEnd(time.Now().UTC(), cycle)
	created := make([]*ent.EmailLicense, 0, quantity)
	for i := 0; i < quantity; i++ {
		lic, err := tx.EmailLicense.Create().
			SetID(EmailLicenseSeatID(intentID, i)).
			SetMetadata(map[string]any{"purchase_intent_id": intentID.String(), metaEmailBillingCycle: cycle}).
			SetTenantSubscriptionID(tenantSub.ID).
			SetProductSubscriptionID(prodSub.ID).
			SetEmailPlanID(plan.ID).
			SetStatus("AVAILABLE").
			SetStorageQuotaGB(plan.StoragePerUserGB).
			SetFeaturesJSON(plan.FeaturesJSON).
			SetExpiresAt(paidThrough).
			Save(ctx)
		if err != nil {
			_ = tx.Rollback()
			if ent.IsConstraintError(err) {
				s.log.Info("email licence purchase already fulfilled, skipping",
					zap.String("tenant_id", tenantID.String()), zap.String("intent_id", intentID.String()))
				return nil, nil
			}
			return nil, fmt.Errorf("create email license: %w", err)
		}
		created = append(created, lic)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit purchase licenses: %w", err)
	}

	return created, nil
}

// ErrExpirySweepPartial marks an ExpireDueLicenses run in which some due licenses failed.
var ErrExpirySweepPartial = errors.New("email license expiry sweep partially failed")

// ExpireDueLicenses transitions every EmailLicense whose expires_at has
// passed to EXPIRED and publishes the matching license.expired event —
// closing plan Part 5's T5 gap: ExpireEmailLicense (the HTTP handler) only
// ever ran on an explicit admin call, so a license with a real expires_at
// set never actually expired on its own. Intended to be called periodically
// by a StartEmailLicenseExpiryJob-style background job (internal/jobs),
// mirroring this package's other lifecycle sweeps (dormancy.go, grace.go).
// Terminal/inert statuses (EXPIRED, DELETED) are excluded so a re-run is a
// safe no-op for rows already handled. A row that fails is logged and
// skipped; the count of such rows comes back as an error wrapping
// ErrExpirySweepPartial, alongside the number that did expire.
func (s *Service) ExpireDueLicenses(ctx context.Context, log *zap.Logger) (int, error) {
	// expires_at is the paid-through date: a seat ends only after its grace period and its
	// suspension have both run out unpaid (EmailLicensePolicy).
	p := s.emailLicensePolicy()
	cutoff := time.Now().UTC().Add(-(p.Grace + p.Suspension))
	due, err := s.client.EmailLicense.Query().
		Where(
			emaillicense.ExpiresAtNotNil(),
			emaillicense.ExpiresAtLT(cutoff),
			emaillicense.StatusNotIn("EXPIRED", "DELETED"),
		).
		All(ctx)
	if err != nil {
		return 0, fmt.Errorf("query due licenses: %w", err)
	}

	expired := 0
	for _, lic := range due {
		if ctx.Err() != nil {
			break
		}
		tx, err := s.client.Tx(ctx)
		if err != nil {
			log.Warn("expire-due: begin tx failed", zap.String("license_id", lic.ID.String()), zap.Error(err))
			continue
		}

		tenantSub, err := tx.TenantSubscription.Get(ctx, lic.TenantSubscriptionID)
		if err != nil {
			_ = tx.Rollback()
			log.Warn("expire-due: resolve tenant failed", zap.String("license_id", lic.ID.String()), zap.Error(err))
			continue
		}

		updated, err := tx.EmailLicense.UpdateOneID(lic.ID).SetStatus("EXPIRED").Save(ctx)
		if err != nil {
			_ = tx.Rollback()
			log.Warn("expire-due: transition failed", zap.String("license_id", lic.ID.String()), zap.Error(err))
			continue
		}

		var assignedEmail *string
		if updated.AssignedToEmail != nil {
			assignedEmail = updated.AssignedToEmail
		}
		s.WriteOutboxEventPublic(ctx, tx, tenantSub.TenantID, "email", lic.ID, "license.expired", map[string]any{
			"license_id":        lic.ID.String(),
			"assigned_to_email": assignedEmail,
			"domain":            licenceDomain(assignedEmail),
			"expires_at":        lic.ExpiresAt.Format(time.RFC3339),
		})

		if err := tx.Commit(); err != nil {
			log.Warn("expire-due: commit failed", zap.String("license_id", lic.ID.String()), zap.Error(err))
			continue
		}
		expired++
	}
	// Rows left unexpired stay due, so the caller's retry picks up exactly those.
	if failed := len(due) - expired; failed > 0 {
		return expired, fmt.Errorf("%d of %d due licenses not expired: %w", failed, len(due), ErrExpirySweepPartial)
	}
	return expired, nil
}

// emailLicenseSeatNamespace scopes the deterministic seat ids below.
var emailLicenseSeatNamespace = uuid.MustParse("6f1d7c1e-2b44-4f0e-9c8a-3e5d2a9b7c10")

// EmailLicenseSeatID is the stable id of seat index i bought by a payment intent.
func EmailLicenseSeatID(intentID uuid.UUID, i int) uuid.UUID {
	return uuid.NewSHA1(emailLicenseSeatNamespace, []byte(fmt.Sprintf("%s/%d", intentID, i)))
}

func licenceDomain(address *string) string {
	if address == nil {
		return ""
	}
	return MailboxDomain(*address)
}
