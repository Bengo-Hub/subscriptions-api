package subscriptions

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/emaillicense"
	"github.com/bengobox/subscription-service/internal/ent/emailplan"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// Email licence lifecycle (Phase 4 of the 2026-11-30 mail plan). expires_at is the date a seat is
// paid through. Each seat costs its plan's monthly price per month:
//
//	expires_at - RenewLead   the next month is billed (saved card, else a pay link)
//	expires_at               unpaid seats keep working through the grace period
//	expires_at + Grace       unpaid seats are SUSPENDED (suspend_reason "billing")
//	+ Suspension             still unpaid, the seat is EXPIRED (the provisioner archives it)
//
// Paying the renewal at any point before expiry extends expires_at by one month and lifts a billing
// suspension (license.reactivated). Every payment uses the email_license_purchase reference type,
// which Treasury already books as a platform-billed seat purchase; metadata.kind tells a purchase,
// a renewal and an upgrade apart.

// EmailLicenseRefType is the Treasury reference_type of every email licence payment.
const EmailLicenseRefType = "email_license_purchase"

// Kinds of email licence payment, stored as the intent's metadata.kind (absent means purchase).
const (
	EmailPaymentKindRenewal = "renewal"
	EmailPaymentKindUpgrade = "upgrade"
)

// EmailSuspendReasonBilling marks a seat suspended for an unpaid renewal.
const EmailSuspendReasonBilling = "billing"

// Licence metadata keys written by the lifecycle.
const (
	metaRenewalBilledFor   = "renewal_billed_for"     // expires_at (RFC 3339) the renewal was billed for
	metaRenewalIntentID    = "renewal_intent_id"      // pay-link intent of that renewal
	metaRenewalCollection  = "renewal_collection"     // saved_card or pay_link
	metaLastRenewalPayment = "last_renewal_intent_id" // payment that last extended the seat
	metaEmailAutoRenew     = "auto_renew"             // false stops renewal billing for the seat
	metaRenewalPayURL      = "renewal_pay_url"        // Treasury pay page of that renewal intent
	metaRenewalAmount      = "renewal_amount"         // total of that renewal payment (all the tenant's seats in it)
)

// EmailLicensePolicy paces the lifecycle.
type EmailLicensePolicy struct {
	RenewLead  time.Duration
	Grace      time.Duration
	Suspension time.Duration
	// MaxTenantFailures consecutive tenant billing failures end a sweep's billing step, so a
	// Treasury outage costs a few timeouts, not one per tenant.
	MaxTenantFailures int
	// TenantTimeout bounds the Treasury calls for one tenant.
	TenantTimeout time.Duration
}

// DefaultEmailLicensePolicy is used when nothing is configured.
func DefaultEmailLicensePolicy() EmailLicensePolicy {
	return EmailLicensePolicy{
		RenewLead:         3 * 24 * time.Hour,
		Grace:             7 * 24 * time.Hour,
		Suspension:        30 * 24 * time.Hour,
		MaxTenantFailures: 3,
		TenantTimeout:     30 * time.Second,
	}
}

// EmailLicensePolicyFromDays builds the policy from configured day counts. A negative value (or a
// lead below one day) keeps the default.
func EmailLicensePolicyFromDays(renewLeadDays, graceDays, suspendDays int) EmailLicensePolicy {
	p := DefaultEmailLicensePolicy()
	day := 24 * time.Hour
	if renewLeadDays >= 1 {
		p.RenewLead = time.Duration(renewLeadDays) * day
	}
	if graceDays >= 0 {
		p.Grace = time.Duration(graceDays) * day
	}
	if suspendDays >= 0 {
		p.Suspension = time.Duration(suspendDays) * day
	}
	return p
}

// SetEmailLicensePolicy sets the lifecycle pacing (config EMAIL_LICENSE_*).
func (s *Service) SetEmailLicensePolicy(p EmailLicensePolicy) { s.emailPolicy = &p }

func (s *Service) emailLicensePolicy() EmailLicensePolicy {
	if s.emailPolicy != nil {
		return *s.emailPolicy
	}
	return DefaultEmailLicensePolicy()
}

// EmailLicensePeriodEnd is the end of the one-month period that starts at from.
func EmailLicensePeriodEnd(from time.Time) time.Time { return from.UTC().AddDate(0, 1, 0) }

// emailLicenseTreasury is the part of Treasury the lifecycle calls; *Service implements it.
type emailLicenseTreasury interface {
	CreatePaymentIntent(ctx context.Context, tenantID uuid.UUID, req map[string]any) (map[string]any, error)
	ChargeSavedCard(ctx context.Context, tenantID uuid.UUID, authCode string, req map[string]any) (SavedCardCharge, error)
}

func (s *Service) emailTreasuryAPI() emailLicenseTreasury {
	if s.emailTreasury != nil {
		return s.emailTreasury
	}
	return s
}

// Errors of the lifecycle and its tenant actions.
var (
	ErrEmailRenewalPartial      = errors.New("email licence renewal billing partially failed")
	ErrEmailSuspendPartial      = errors.New("email licence suspension sweep partially failed")
	ErrEmailLicenseNotFound     = errors.New("license not found")
	ErrEmailLicenseEnded        = errors.New("the licence has ended; buy a new seat instead")
	ErrEmailLicenseNotSuspended = errors.New("the licence is not suspended")
	ErrEmailUnsuspendForbidden  = errors.New("only the platform can lift this suspension")
	ErrEmailLicenseUnpaid       = errors.New("the renewal is unpaid; paying it reactivates the mailbox")
	ErrUnknownEmailPlan         = errors.New("unknown or inactive plan_code")
)

func copyMeta(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+3)
	for k, v := range m {
		out[k] = v
	}
	return out
}

func emailLicenseEnded(lic *ent.EmailLicense) bool {
	return lic.Status == emaillicense.StatusEXPIRED || lic.Status == emaillicense.StatusDELETED
}

func suspendedForBilling(lic *ent.EmailLicense) bool {
	return lic.Status == emaillicense.StatusSUSPENDED && lic.SuspendReason != nil && *lic.SuspendReason == EmailSuspendReasonBilling
}

// renewalDue reports whether the billing step should bill this seat now.
func renewalDue(lic *ent.EmailLicense, now time.Time, p EmailLicensePolicy) bool {
	if lic.ExpiresAt == nil || lic.Edges.EmailPlan == nil {
		return false
	}
	switch {
	case lic.Status == emaillicense.StatusAVAILABLE, lic.Status == emaillicense.StatusASSIGNED, suspendedForBilling(lic):
	default:
		return false // ended, or suspended for abuse or by hand
	}
	if on, ok := lic.Metadata[metaEmailAutoRenew].(bool); ok && !on {
		return false
	}
	if billed, _ := lic.Metadata[metaRenewalBilledFor].(string); billed == lic.ExpiresAt.UTC().Format(time.RFC3339) {
		return false // this period was billed already
	}
	// Past the end of the suspension the expiry step takes it.
	return now.Before(lic.ExpiresAt.Add(p.Grace + p.Suspension))
}

// BillDueEmailLicenseRenewals bills the next month of every seat within RenewLead of its
// expires_at, one Treasury payment per tenant. A tenant with a saved card is charged; otherwise, or
// when the card is declined, a pay-link intent is created and email.billing.renewal_due tells the
// tenant admin. Each seat is billed once per period (metadata.renewal_billed_for), and the Treasury
// reference is derived from the seats and their period, so a retry after a lost answer gets the same
// intent back instead of a second charge.
func (s *Service) BillDueEmailLicenseRenewals(ctx context.Context, log *zap.Logger, now time.Time) (int, error) {
	p := s.emailLicensePolicy()
	candidates, err := s.client.EmailLicense.Query().
		Where(
			emaillicense.ExpiresAtNotNil(),
			emaillicense.ExpiresAtLTE(now.Add(p.RenewLead)),
			emaillicense.StatusIn(emaillicense.StatusAVAILABLE, emaillicense.StatusASSIGNED, emaillicense.StatusSUSPENDED),
		).
		WithEmailPlan().
		Order(ent.Asc(emaillicense.FieldTenantSubscriptionID), ent.Asc(emaillicense.FieldID)).
		All(ctx)
	if err != nil {
		return 0, fmt.Errorf("query email licences due for renewal: %w", err)
	}
	groups := map[uuid.UUID][]*ent.EmailLicense{}
	var order []uuid.UUID
	for _, lic := range candidates {
		if !renewalDue(lic, now, p) {
			continue
		}
		if _, seen := groups[lic.TenantSubscriptionID]; !seen {
			order = append(order, lic.TenantSubscriptionID)
		}
		groups[lic.TenantSubscriptionID] = append(groups[lic.TenantSubscriptionID], lic)
	}

	billed, failed, consecutive := 0, 0, 0
	for i, tsID := range order {
		if ctx.Err() != nil {
			failed += len(order) - i
			break
		}
		if p.MaxTenantFailures > 0 && consecutive >= p.MaxTenantFailures {
			log.Error("email licence renewal billing gave up for this sweep after consecutive failures; the rest are billed on the next run",
				zap.Int("consecutive_failures", consecutive), zap.Int("tenants_left", len(order)-i))
			failed += len(order) - i
			break
		}
		tctx, cancel := context.WithTimeout(ctx, p.TenantTimeout)
		n, err := s.billTenantEmailRenewal(tctx, log, tsID, groups[tsID], now)
		cancel()
		if err != nil {
			failed++
			consecutive++
			log.Warn("email licence renewal billing failed for a tenant", zap.String("tenant_subscription_id", tsID.String()),
				zap.Int("seats", len(groups[tsID])), zap.Error(err))
			continue
		}
		consecutive = 0
		billed += n
	}
	if failed > 0 {
		return billed, fmt.Errorf("%d of %d tenants not billed: %w", failed, len(order), ErrEmailRenewalPartial)
	}
	return billed, nil
}

// emailRenewalItem is one seat of a renewal payment: the seat and the expires_at it renews from.
type emailRenewalItem struct {
	LicenseID uuid.UUID
	PaidFrom  time.Time
}

func emailRenewalReference(tenantID uuid.UUID, lics []*ent.EmailLicense) string {
	h := sha1.New()
	for _, lic := range lics {
		fmt.Fprintf(h, "%s|%s;", lic.ID, lic.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("EMAILREN-%s-%s", strings.ToUpper(tenantID.String()[:8]), hex.EncodeToString(h.Sum(nil))[:12])
}

func (s *Service) billTenantEmailRenewal(ctx context.Context, log *zap.Logger, tsID uuid.UUID, lics []*ent.EmailLicense, now time.Time) (int, error) {
	ts, err := s.client.TenantSubscription.Get(ctx, tsID)
	if err != nil {
		return 0, fmt.Errorf("resolve tenant: %w", err)
	}
	amount := 0.0
	items := make([]any, 0, len(lics))
	earliest := *lics[0].ExpiresAt
	for _, lic := range lics {
		amount += lic.Edges.EmailPlan.PricePerUserMonthly
		items = append(items, map[string]any{
			"license_id": lic.ID.String(),
			"expires_at": lic.ExpiresAt.UTC().Format(time.RFC3339),
			"plan_code":  lic.Edges.EmailPlan.Code,
		})
		if lic.ExpiresAt.Before(earliest) {
			earliest = *lic.ExpiresAt
		}
	}
	ref := emailRenewalReference(ts.TenantID, lics)

	if amount <= 0 {
		// Free tier: nothing to collect, extend at once.
		parsed, _ := parseEmailRenewalItems(map[string]any{"licenses": items})
		return s.applyEmailLicenseRenewal(ctx, ts.TenantID, "free:"+ref, parsed)
	}

	seats := "1 seat"
	if len(lics) > 1 {
		seats = fmt.Sprintf("%d seats", len(lics))
	}
	email, _ := ts.Metadata["billing_email"].(string)
	req := map[string]any{
		"amount":         amount,
		"currency":       "KES",
		"payment_method": "pending",
		"reference_id":   ref,
		"reference_type": EmailLicenseRefType,
		"source_service": "subscriptions",
		"description":    fmt.Sprintf("Email hosting renewal: %s for one month", seats),
		"customer_email": email,
		"metadata": map[string]any{
			"kind":      EmailPaymentKindRenewal,
			"tenant_id": ts.TenantID.String(),
			"licenses":  items,
			"months":    1,
		},
	}
	api := s.emailTreasuryAPI()
	collection, intentID, payURL := "pay_link", "", ""

	if authCode, _ := ts.Metadata["paystack_auth_code"].(string); authCode != "" {
		cardReq := copyMeta(req)
		cardReq["reference_id"] = ref + "-CARD"
		charge, err := api.ChargeSavedCard(ctx, ts.TenantID, authCode, cardReq)
		if err != nil {
			// Outcome unknown. Not marked billed, so the next run asks again with the same
			// reference, which Treasury answers with the same intent instead of charging twice.
			return 0, fmt.Errorf("saved card charge outcome unknown: %w", err)
		}
		if charge.Failure == "" && charge.Status != "failed" {
			collection = "saved_card"
		} else {
			log.Info("email licence renewal: saved card declined, sending a pay link",
				zap.String("tenant_id", ts.TenantID.String()), zap.String("reason", charge.Failure))
		}
	}
	if collection == "pay_link" {
		out, err := api.CreatePaymentIntent(ctx, ts.TenantID, req)
		if err != nil {
			return 0, err
		}
		intentID, _ = out["intent_id"].(string)
		payURL, _ = out["initiate_url"].(string)
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return 0, err
	}
	for _, lic := range lics {
		meta := copyMeta(lic.Metadata)
		meta[metaRenewalBilledFor] = lic.ExpiresAt.UTC().Format(time.RFC3339)
		meta[metaRenewalCollection] = collection
		if intentID != "" {
			meta[metaRenewalIntentID] = intentID
		}
		if payURL != "" {
			// The licences page offers this as "Pay to reactivate" / "Pay renewal".
			meta[metaRenewalPayURL] = payURL
			meta[metaRenewalAmount] = amount
		}
		if _, err := tx.EmailLicense.UpdateOneID(lic.ID).SetMetadata(meta).Save(ctx); err != nil {
			_ = tx.Rollback()
			return 0, fmt.Errorf("mark renewal billed: %w", err)
		}
	}
	if collection == "pay_link" {
		if payURL == "" && s.uiBaseURL != "" {
			payURL = strings.TrimRight(s.uiBaseURL, "/") + "/email-hosting"
		}
		s.writeOutboxEvent(ctx, tx, ts.TenantID, "email", lics[0].ID, "billing.renewal_due", map[string]any{
			"tenant_id":    ts.TenantID.String(),
			"amount":       amount,
			"currency":     "KES",
			"seats":        len(lics),
			"intent_id":    intentID,
			"pay_url":      payURL,
			"due_at":       earliest.UTC().Format(time.RFC3339),
			"plans":        emailRenewalPlanLines(lics),
			"grace_days":   int(s.emailLicensePolicy().Grace / (24 * time.Hour)),
			"notification": map[string]any{"target": "tenant_admin"},
		})
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	log.Info("email licence renewal billed", zap.String("tenant_id", ts.TenantID.String()),
		zap.Int("seats", len(lics)), zap.Float64("amount", amount), zap.String("collection", collection))
	return len(lics), nil
}

// emailRenewalPlanLines summarises a renewal by plan, in first-seen order, for the renewal notice:
// [{plan_code, plan_name, seats, price_per_seat}].
func emailRenewalPlanLines(lics []*ent.EmailLicense) []any {
	var order []string
	lines := map[string]map[string]any{}
	for _, lic := range lics {
		p := lic.Edges.EmailPlan
		if p == nil {
			continue
		}
		line, ok := lines[p.Code]
		if !ok {
			line = map[string]any{"plan_code": p.Code, "plan_name": p.Name, "seats": 0, "price_per_seat": p.PricePerUserMonthly}
			lines[p.Code] = line
			order = append(order, p.Code)
		}
		line["seats"] = line["seats"].(int) + 1
	}
	out := make([]any, 0, len(order))
	for _, code := range order {
		out = append(out, lines[code])
	}
	return out
}

func parseEmailRenewalItems(meta map[string]any) ([]emailRenewalItem, error) {
	raw, ok := meta["licenses"].([]any)
	if !ok || len(raw) == 0 {
		return nil, fmt.Errorf("renewal payment lists no licences")
	}
	out := make([]emailRenewalItem, 0, len(raw))
	for _, r := range raw {
		m, _ := r.(map[string]any)
		idStr, _ := m["license_id"].(string)
		fromStr, _ := m["expires_at"].(string)
		id, err := uuid.Parse(idStr)
		if err != nil {
			return nil, fmt.Errorf("renewal payment has a bad licence id %q", idStr)
		}
		from, err := time.Parse(time.RFC3339, fromStr)
		if err != nil {
			return nil, fmt.Errorf("renewal payment has a bad expires_at %q", fromStr)
		}
		out = append(out, emailRenewalItem{LicenseID: id, PaidFrom: from.UTC()})
	}
	return out, nil
}

// applyEmailLicenseRenewal extends each paid seat by one month from the expires_at it was billed
// for, and lifts a billing suspension. A seat already past that date was renewed before (a
// redelivery, or the webhook and the payment event both arriving), so it is left alone.
func (s *Service) applyEmailLicenseRenewal(ctx context.Context, tenantID uuid.UUID, paymentKey string, items []emailRenewalItem) (int, error) {
	tsID, err := s.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(tenantID)).OnlyID(ctx)
	if err != nil {
		return 0, fmt.Errorf("resolve tenant subscription: %w", err)
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return 0, err
	}
	renewed := 0
	for _, it := range items {
		lic, err := tx.EmailLicense.Get(ctx, it.LicenseID)
		if err != nil || lic.TenantSubscriptionID != tsID {
			s.log.Error("email licence renewal paid for a seat this tenant does not hold; reconcile by hand",
				zap.String("tenant_id", tenantID.String()), zap.String("license_id", it.LicenseID.String()), zap.String("payment", paymentKey))
			continue
		}
		if emailLicenseEnded(lic) {
			s.log.Error("email licence renewal paid after the seat ended; refund or reissue it by hand",
				zap.String("tenant_id", tenantID.String()), zap.String("license_id", lic.ID.String()),
				zap.String("status", string(lic.Status)), zap.String("payment", paymentKey))
			continue
		}
		if lic.ExpiresAt != nil && lic.ExpiresAt.After(it.PaidFrom) {
			continue // already renewed
		}
		meta := copyMeta(lic.Metadata)
		meta[metaLastRenewalPayment] = paymentKey
		upd := tx.EmailLicense.UpdateOneID(lic.ID).SetExpiresAt(EmailLicensePeriodEnd(it.PaidFrom)).SetMetadata(meta)
		reactivate := suspendedForBilling(lic)
		if reactivate {
			upd = upd.SetStatus(restoredStatus(lic)).ClearSuspendReason()
		}
		updated, err := upd.Save(ctx)
		if err != nil {
			_ = tx.Rollback()
			return 0, fmt.Errorf("renew email licence %s: %w", lic.ID, err)
		}
		if reactivate {
			s.writeEmailLicenseReactivated(ctx, tx, tenantID, updated, "renewal")
		}
		renewed++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return renewed, nil
}

// restoredStatus is the status a suspended seat returns to.
func restoredStatus(lic *ent.EmailLicense) emaillicense.Status {
	if lic.AssignedToEmail != nil && *lic.AssignedToEmail != "" {
		return emaillicense.StatusASSIGNED
	}
	return emaillicense.StatusAVAILABLE
}

// writeEmailLicenseReactivated queues license.reactivated for an assigned seat; the provisioner
// re-enables the mailbox and sends the owner a choose-your-password link at notify_email.
func (s *Service) writeEmailLicenseReactivated(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, lic *ent.EmailLicense, reason string) {
	if lic.AssignedToEmail == nil || *lic.AssignedToEmail == "" {
		return
	}
	notify, _ := lic.Metadata["notify_email"].(string)
	s.writeOutboxEvent(ctx, tx, tenantID, "email", lic.ID, "license.reactivated", map[string]any{
		"license_id":        lic.ID.String(),
		"assigned_to_email": *lic.AssignedToEmail,
		"domain":            MailboxDomain(*lic.AssignedToEmail),
		"storage_quota_gb":  lic.StorageQuotaGB,
		"notify_email":      notify,
		"reason":            reason,
	})
}

// FulfillEmailLicensePayment settles a paid email licence intent: a seat purchase, a renewal or an
// upgrade, told apart by metadata.kind. Both the Treasury webhook and the payment event call it;
// each kind is idempotent, so the second delivery changes nothing.
func (s *Service) FulfillEmailLicensePayment(ctx context.Context, tenantID, intentID uuid.UUID) error {
	if intentID == uuid.Nil {
		return fmt.Errorf("payment intent id is required to fulfil an email licence payment")
	}
	paid, err := s.GetSettledPurchase(ctx, tenantID, intentID, EmailLicenseRefType)
	if err != nil {
		return err
	}
	switch kind, _ := paid.Metadata["kind"].(string); kind {
	case EmailPaymentKindRenewal:
		items, err := parseEmailRenewalItems(paid.Metadata)
		if err != nil {
			return fmt.Errorf("payment intent %s: %w", intentID, err)
		}
		_, err = s.applyEmailLicenseRenewal(ctx, tenantID, intentID.String(), items)
		return err
	case EmailPaymentKindUpgrade:
		return s.applyPaidEmailLicenseUpgrade(ctx, tenantID, intentID, paid.Metadata)
	default:
		planCode, quantity, ok := parsePlanCodeAndQuantity(paid.Metadata)
		if !ok {
			return fmt.Errorf("payment intent %s has no valid plan_code/quantity in metadata", intentID)
		}
		_, err = s.FulfillEmailLicensePurchase(ctx, tenantID, intentID, planCode, quantity)
		return err
	}
}

// ProratedEmailUpgradeCharge is what moving a seat from fromPrice to toPrice (monthly) costs now:
// the price difference for the unused share of the current month, plus a whole month's difference
// when the next month was already billed at the old price. Whole KES, rounded up. A downgrade or a
// same-price move costs nothing (no refund either).
func ProratedEmailUpgradeCharge(fromPrice, toPrice float64, expiresAt *time.Time, nextPeriodBilled bool, now time.Time) float64 {
	diff := toPrice - fromPrice
	if diff <= 0 {
		return 0
	}
	share := 1.0
	if expiresAt != nil {
		end := expiresAt.UTC()
		total := end.Sub(end.AddDate(0, -1, 0))
		remaining := end.Sub(now)
		if remaining < 0 {
			remaining = 0
		}
		if remaining > total {
			remaining = total
		}
		share = float64(remaining) / float64(total)
	}
	amount := diff * share
	if nextPeriodBilled {
		amount += diff
	}
	return math.Ceil(amount - 1e-9)
}

// EmailLicenseUpgradeResult is the outcome of a plan change request.
type EmailLicenseUpgradeResult struct {
	License         *ent.EmailLicense `json:"license,omitempty"`
	PaymentRequired bool              `json:"payment_required"`
	Amount          float64           `json:"amount"`
	Intent          map[string]any    `json:"intent,omitempty"`
}

// UpgradeEmailLicense moves a seat to another plan. A move that costs nothing applies at once and
// publishes license.upgraded. One that costs money creates a Treasury intent and changes nothing
// until it is paid (FulfillEmailLicensePayment), so an upgrade is never free.
func (s *Service) UpgradeEmailLicense(ctx context.Context, tenantID, licenseID uuid.UUID, planCode, returnURL string, now time.Time) (EmailLicenseUpgradeResult, error) {
	lic, newPlan, quote, err := s.prepareEmailLicenseUpgrade(ctx, tenantID, licenseID, planCode, now)
	if err != nil {
		return EmailLicenseUpgradeResult{}, err
	}
	if lic.EmailPlanID == newPlan.ID {
		return EmailLicenseUpgradeResult{License: lic}, nil
	}
	fromCode, amount := quote.FromPlanCode, quote.Amount

	if amount <= 0 {
		tx, err := s.client.Tx(ctx)
		if err != nil {
			return EmailLicenseUpgradeResult{}, err
		}
		updated, err := s.applyEmailLicensePlan(ctx, tx, tenantID, lic, newPlan)
		if err != nil {
			_ = tx.Rollback()
			return EmailLicenseUpgradeResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return EmailLicenseUpgradeResult{}, err
		}
		return EmailLicenseUpgradeResult{License: updated}, nil
	}

	meta := map[string]any{
		"kind":           EmailPaymentKindUpgrade,
		"tenant_id":      tenantID.String(),
		"license_id":     lic.ID.String(),
		"from_plan_code": fromCode,
		"to_plan_code":   newPlan.Code,
	}
	if lic.ExpiresAt != nil {
		meta["expires_at"] = lic.ExpiresAt.UTC().Format(time.RFC3339)
	}
	intent, err := s.emailTreasuryAPI().CreatePaymentIntent(ctx, tenantID, map[string]any{
		"amount":         amount,
		"currency":       "KES",
		"payment_method": "pending",
		"reference_id":   NewPurchaseReference("EMAILUPG", tenantID, newPlan.Code),
		"reference_type": EmailLicenseRefType,
		"source_service": "subscriptions",
		"description":    fmt.Sprintf("Email hosting upgrade: 1 seat %s to %s (rest of the month)", fromCode, newPlan.Code),
		"callback_url":   returnURL,
		"metadata":       meta,
	})
	if err != nil {
		return EmailLicenseUpgradeResult{}, err
	}
	return EmailLicenseUpgradeResult{License: lic, PaymentRequired: true, Amount: amount, Intent: intent}, nil
}

// EmailLicenseUpgradeQuote is what a plan change would cost now, before anything is created.
type EmailLicenseUpgradeQuote struct {
	FromPlanCode string  `json:"from_plan_code"`
	ToPlanCode   string  `json:"to_plan_code"`
	Amount       float64 `json:"amount"`
	Currency     string  `json:"currency"`
	// NextPeriodBilled means the coming month was already billed at the old price, so the quote
	// includes a whole month's difference on top of the rest of this month.
	NextPeriodBilled bool `json:"next_period_billed"`
}

// QuoteEmailLicenseUpgrade prices a plan change with the same rule UpgradeEmailLicense charges,
// without creating a payment or changing the seat.
func (s *Service) QuoteEmailLicenseUpgrade(ctx context.Context, tenantID, licenseID uuid.UUID, planCode string, now time.Time) (EmailLicenseUpgradeQuote, error) {
	_, _, quote, err := s.prepareEmailLicenseUpgrade(ctx, tenantID, licenseID, planCode, now)
	return quote, err
}

func (s *Service) prepareEmailLicenseUpgrade(ctx context.Context, tenantID, licenseID uuid.UUID, planCode string, now time.Time) (*ent.EmailLicense, *ent.EmailPlan, EmailLicenseUpgradeQuote, error) {
	lic, err := s.tenantEmailLicense(ctx, tenantID, licenseID, true)
	if err != nil {
		return nil, nil, EmailLicenseUpgradeQuote{}, err
	}
	if emailLicenseEnded(lic) {
		return nil, nil, EmailLicenseUpgradeQuote{}, ErrEmailLicenseEnded
	}
	newPlan, err := s.client.EmailPlan.Query().Where(emailplan.CodeEQ(planCode), emailplan.IsActive(true)).Only(ctx)
	if err != nil {
		return nil, nil, EmailLicenseUpgradeQuote{}, fmt.Errorf("%w %q", ErrUnknownEmailPlan, planCode)
	}
	q := EmailLicenseUpgradeQuote{ToPlanCode: newPlan.Code, Currency: "KES"}
	fromPrice := 0.0
	if lic.Edges.EmailPlan != nil {
		fromPrice, q.FromPlanCode = lic.Edges.EmailPlan.PricePerUserMonthly, lic.Edges.EmailPlan.Code
	}
	if lic.EmailPlanID == newPlan.ID {
		return lic, newPlan, q, nil
	}
	if lic.ExpiresAt != nil {
		billed, _ := lic.Metadata[metaRenewalBilledFor].(string)
		q.NextPeriodBilled = billed == lic.ExpiresAt.UTC().Format(time.RFC3339)
	}
	q.Amount = ProratedEmailUpgradeCharge(fromPrice, newPlan.PricePerUserMonthly, lic.ExpiresAt, q.NextPeriodBilled, now)
	return lic, newPlan, q, nil
}

// tenantEmailLicense loads one of the tenant's seats; any miss is ErrEmailLicenseNotFound.
func (s *Service) tenantEmailLicense(ctx context.Context, tenantID, licenseID uuid.UUID, withPlan bool) (*ent.EmailLicense, error) {
	tsID, err := s.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(tenantID)).OnlyID(ctx)
	if err != nil {
		return nil, ErrEmailLicenseNotFound
	}
	q := s.client.EmailLicense.Query().Where(emaillicense.ID(licenseID), emaillicense.TenantSubscriptionIDEQ(tsID))
	if withPlan {
		q = q.WithEmailPlan()
	}
	lic, err := q.Only(ctx)
	if err != nil {
		return nil, ErrEmailLicenseNotFound
	}
	return lic, nil
}

// SetEmailLicenseAutoRenew turns renewal billing for one seat on or off (metadata.auto_renew). Off
// means the seat is not billed again: it keeps working to expires_at, then runs through the usual
// grace and suspension. A month already billed stays billed.
func (s *Service) SetEmailLicenseAutoRenew(ctx context.Context, tenantID, licenseID uuid.UUID, on bool) (*ent.EmailLicense, error) {
	lic, err := s.tenantEmailLicense(ctx, tenantID, licenseID, false)
	if err != nil {
		return nil, err
	}
	if emailLicenseEnded(lic) {
		return nil, ErrEmailLicenseEnded
	}
	meta := copyMeta(lic.Metadata)
	meta[metaEmailAutoRenew] = on
	return s.client.EmailLicense.UpdateOneID(lic.ID).SetMetadata(meta).Save(ctx)
}

// applyEmailLicensePlan re-denormalises storage and features from the new plan and queues
// license.upgraded inside tx.
func (s *Service) applyEmailLicensePlan(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, lic *ent.EmailLicense, newPlan *ent.EmailPlan) (*ent.EmailLicense, error) {
	updated, err := tx.EmailLicense.UpdateOneID(lic.ID).
		SetEmailPlanID(newPlan.ID).
		SetStorageQuotaGB(newPlan.StoragePerUserGB).
		SetFeaturesJSON(newPlan.FeaturesJSON).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("change email licence plan: %w", err)
	}
	domain := ""
	if lic.AssignedToEmail != nil {
		domain = MailboxDomain(*lic.AssignedToEmail)
	}
	s.writeOutboxEvent(ctx, tx, tenantID, "email", lic.ID, "license.upgraded", map[string]any{
		"license_id":        lic.ID.String(),
		"assigned_to_email": lic.AssignedToEmail,
		"domain":            domain,
		"storage_quota_gb":  updated.StorageQuotaGB,
		"plan_code":         newPlan.Code,
	})
	return updated, nil
}

func (s *Service) applyPaidEmailLicenseUpgrade(ctx context.Context, tenantID, intentID uuid.UUID, meta map[string]any) error {
	licStr, _ := meta["license_id"].(string)
	toCode, _ := meta["to_plan_code"].(string)
	licenseID, err := uuid.Parse(licStr)
	if err != nil || toCode == "" {
		return fmt.Errorf("upgrade payment %s has no valid license_id/to_plan_code", intentID)
	}
	tsID, err := s.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(tenantID)).OnlyID(ctx)
	if err != nil {
		return fmt.Errorf("resolve tenant subscription: %w", err)
	}
	lic, err := s.client.EmailLicense.Get(ctx, licenseID)
	if err != nil || lic.TenantSubscriptionID != tsID {
		s.log.Error("email licence upgrade paid for a seat this tenant does not hold; reconcile by hand",
			zap.String("tenant_id", tenantID.String()), zap.String("license_id", licStr), zap.String("intent_id", intentID.String()))
		return nil
	}
	if emailLicenseEnded(lic) {
		s.log.Error("email licence upgrade paid after the seat ended; refund it by hand",
			zap.String("license_id", lic.ID.String()), zap.String("intent_id", intentID.String()))
		return nil
	}
	// Paid for, so the plan applies even if it was retired from sale since.
	newPlan, err := s.client.EmailPlan.Query().Where(emailplan.CodeEQ(toCode)).Only(ctx)
	if err != nil {
		return fmt.Errorf("upgrade payment %s: plan %q: %w", intentID, toCode, err)
	}
	if lic.EmailPlanID == newPlan.ID {
		return nil // already applied
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return err
	}
	if _, err := s.applyEmailLicensePlan(ctx, tx, tenantID, lic, newPlan); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// UnsuspendEmailLicense lifts a suspension. A tenant admin may lift only its own manual suspension;
// an abuse suspension needs the platform (privileged). A billing suspension is lifted by paying the
// renewal, so it is refused while the seat is unpaid past its grace period.
func (s *Service) UnsuspendEmailLicense(ctx context.Context, tenantID, licenseID uuid.UUID, privileged bool, now time.Time) (*ent.EmailLicense, error) {
	tsID, err := s.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(tenantID)).OnlyID(ctx)
	if err != nil {
		return nil, ErrEmailLicenseNotFound
	}
	lic, err := s.client.EmailLicense.Query().
		Where(emaillicense.ID(licenseID), emaillicense.TenantSubscriptionIDEQ(tsID)).
		Only(ctx)
	if err != nil {
		return nil, ErrEmailLicenseNotFound
	}
	if lic.Status != emaillicense.StatusSUSPENDED {
		return nil, ErrEmailLicenseNotSuspended
	}
	reason := ""
	if lic.SuspendReason != nil {
		reason = *lic.SuspendReason
	}
	switch {
	case reason == EmailSuspendReasonBilling:
		if lic.ExpiresAt != nil && !now.Before(lic.ExpiresAt.Add(s.emailLicensePolicy().Grace)) {
			return nil, ErrEmailLicenseUnpaid
		}
	case reason == "" || reason == "manual":
	case !privileged:
		return nil, ErrEmailUnsuspendForbidden
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, err
	}
	updated, err := tx.EmailLicense.UpdateOneID(lic.ID).SetStatus(restoredStatus(lic)).ClearSuspendReason().Save(ctx)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	s.writeEmailLicenseReactivated(ctx, tx, tenantID, updated, "unsuspended")
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return updated, nil
}

// SuspendOverdueEmailLicenses suspends every active seat whose grace period ended unpaid and
// publishes license.suspended (reason billing) for assigned ones. A failed row is logged and left
// for the next run; the count comes back wrapped in ErrEmailSuspendPartial.
func (s *Service) SuspendOverdueEmailLicenses(ctx context.Context, log *zap.Logger, now time.Time) (int, error) {
	cutoff := now.Add(-s.emailLicensePolicy().Grace)
	due, err := s.client.EmailLicense.Query().
		Where(
			emaillicense.ExpiresAtNotNil(),
			emaillicense.ExpiresAtLT(cutoff),
			emaillicense.StatusIn(emaillicense.StatusAVAILABLE, emaillicense.StatusASSIGNED),
		).
		All(ctx)
	if err != nil {
		return 0, fmt.Errorf("query overdue email licences: %w", err)
	}
	suspended := 0
	for _, lic := range due {
		if ctx.Err() != nil {
			break
		}
		if err := s.suspendForBilling(ctx, lic); err != nil {
			log.Warn("suspend overdue email licence failed", zap.String("license_id", lic.ID.String()), zap.Error(err))
			continue
		}
		suspended++
	}
	if failed := len(due) - suspended; failed > 0 {
		return suspended, fmt.Errorf("%d of %d overdue licences not suspended: %w", failed, len(due), ErrEmailSuspendPartial)
	}
	return suspended, nil
}

func (s *Service) suspendForBilling(ctx context.Context, lic *ent.EmailLicense) error {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return err
	}
	ts, err := tx.TenantSubscription.Get(ctx, lic.TenantSubscriptionID)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("resolve tenant: %w", err)
	}
	if _, err := tx.EmailLicense.UpdateOneID(lic.ID).
		SetStatus(emaillicense.StatusSUSPENDED).
		SetSuspendReason(EmailSuspendReasonBilling).
		Save(ctx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if lic.AssignedToEmail != nil && *lic.AssignedToEmail != "" {
		s.writeOutboxEvent(ctx, tx, ts.TenantID, "email", lic.ID, "license.suspended", map[string]any{
			"license_id":        lic.ID.String(),
			"assigned_to_email": *lic.AssignedToEmail,
			"domain":            MailboxDomain(*lic.AssignedToEmail),
			"suspend_reason":    EmailSuspendReasonBilling,
			"expires_at":        lic.ExpiresAt.UTC().Format(time.RFC3339),
		})
	}
	return tx.Commit()
}

// RunEmailLicenseLifecycle runs one sweep: bill renewals, suspend seats past grace, expire seats
// past their suspension. Every step runs even when an earlier one failed; the joined error makes
// the job retry later the same day.
func (s *Service) RunEmailLicenseLifecycle(ctx context.Context, log *zap.Logger) error {
	now := time.Now().UTC()
	billed, billErr := s.BillDueEmailLicenseRenewals(ctx, log, now)
	suspended, suspendErr := s.SuspendOverdueEmailLicenses(ctx, log, now)
	expired, expireErr := s.ExpireDueLicenses(ctx, log)
	err := errors.Join(billErr, suspendErr, expireErr)
	if billed > 0 || suspended > 0 || expired > 0 || err != nil {
		log.Info("email licence lifecycle sweep finished", zap.Int("renewals_billed", billed),
			zap.Int("suspended", suspended), zap.Int("expired", expired), zap.Bool("partial_failure", err != nil))
	}
	return err
}
