package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	serviceclient "github.com/Bengo-Hub/shared-service-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/customaddon"
	"github.com/bengobox/subscription-service/internal/ent/subscriptioncredit"
	"github.com/bengobox/subscription-service/internal/ent/subscriptioncredittransaction"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
	"github.com/bengobox/subscription-service/internal/payref"
)

// InvoiceService generates platform→tenant subscription invoices in treasury-api and
// drives the durable pay link + email. It owns the billing-event side; treasury owns the
// invoice document, PDF and ledger. Reused by the scheduled job and the manual
// platform-owner endpoints.
type InvoiceService struct {
	log              *zap.Logger
	orm              *ent.Client
	svc              *subscriptions.Service // for outbox event writes
	treasury         *serviceclient.Client
	ispBillingClient *serviceclient.Client // isp-billing S2S (exact active PPPoE count); may be nil
	apiKey           string
	platformTenantID string
	treasuryUIBase   string // e.g. https://books.codevertexafrica.com (for /pay)
	treasuryAPIBase  string // browser-facing PDF base — pass cfg.Services.TreasuryPublicAPI here,
	// NEVER the S2S-facing TreasuryAPI value (that one is commonly pointed at the cluster-internal
	// Service DNS, which a browser can never resolve).
	vatRate float64
	overage *OverageService
}

// NewInvoiceService constructs the subscription invoice service.
func NewInvoiceService(log *zap.Logger, orm *ent.Client, svc *subscriptions.Service, treasury, ispBillingClient *serviceclient.Client, apiKey, platformTenantID, treasuryUIBase, treasuryAPIBase string, vatRate float64) *InvoiceService {
	return &InvoiceService{
		log:              log.Named("billing.invoice"),
		orm:              orm,
		svc:              svc,
		treasury:         treasury,
		ispBillingClient: ispBillingClient,
		apiKey:           apiKey,
		platformTenantID: platformTenantID,
		treasuryUIBase:   treasuryUIBase,
		treasuryAPIBase:  treasuryAPIBase,
		vatRate:          vatRate,
		overage:          NewOverageService(log, orm),
	}
}

// InvoiceResult summarizes a generated subscription invoice.
type InvoiceResult struct {
	InvoiceID     string  `json:"invoice_id"`
	InvoiceNumber string  `json:"invoice_number"`
	Amount        float64 `json:"amount"`
	Currency      string  `json:"currency"`
	PayURL        string  `json:"pay_url"`
	PDFURL        string  `json:"pdf_url"`
	Skipped       bool    `json:"skipped"` // true when an invoice for this period already exists
}

func (s *InvoiceService) headers() map[string]string {
	h := map[string]string{}
	if s.apiKey != "" {
		h["X-API-Key"] = s.apiKey
	}
	return h
}

// buildLines assembles itemized invoice lines (base plan + pending overages + active
// addons − available credits) and returns the lines, the net total, the currency, and
// the wallet credit amount applied (caller must actually deduct this from the tenant's
// SubscriptionCredit balance once the invoice is confirmed created — this function only
// computes, it does not mutate the wallet).
func (s *InvoiceService) buildLines(ctx context.Context, sub *ent.TenantSubscription) ([]map[string]any, float64, string, float64, error) {
	// The renewal invoice bills the plan in force from current_period_end: a plan change
	// scheduled for that renewal (an upgrade made mid-period or the upgrade after a trial) is
	// billed from it, while plan_id still holds the plan in use until then.
	plan, err := subscriptions.BillingPlanFor(ctx, s.orm, sub)
	if err != nil {
		return nil, 0, "", 0, err
	}
	currency := plan.Currency
	if currency == "" {
		currency = "KES"
	}

	lines := make([]map[string]any, 0, 4)
	var taxable float64 // sum of VAT-eligible line subtotals (base + overage + addons)

	// Base plan line (VAT applied exclusive per the platform-seeded VAT-16 default).
	// base_price is per MONTH; the line bills the tenant's chosen billing period
	// (quantity = months: MONTHLY=1, SEMI_ANNUAL=6, ANNUAL=12), less the free months of the
	// plan's PREPAY_FREE_MONTHS rule (12 months bills 10 where the plan carries it).
	months := subscriptions.BillingCycleMonths(string(sub.BillingCycle))
	if months <= 0 {
		months = 1
	}
	paidMonths := subscriptions.PaidMonths(string(sub.BillingCycle), plan.DiscountRules)
	unitPrice := subscriptions.EffectivePrice(sub, plan)
	desc := fmt.Sprintf("Subscription: %s (%s — %d month(s) × %s %.2f)", plan.Name, sub.BillingCycle, paidMonths, currency, unitPrice)
	if paidMonths < months {
		desc = fmt.Sprintf("Subscription: %s (%s — %d months, %d free; %d month(s) × %s %.2f)",
			plan.Name, sub.BillingCycle, months, months-paidMonths, paidMonths, currency, unitPrice)
	}
	lines = append(lines, map[string]any{
		"description": desc,
		"quantity":    paidMonths,
		"unit_price":  unitPrice,
		"tax_rate":    s.vatRate,
	})
	taxable += unitPrice * float64(paidMonths)

	// ISP Billing usage charges (service_tag "isp_billing"): threshold-gated service
	// charge on monthly hotspot sales + per-active-PPPoE-subscriber fee, read from the
	// plan's tier_limits. No-op for every non-ISP plan (guarded by IsISPBillingPlan), so
	// existing billing is unchanged. The base_price line above already covers the KES 500
	// base. VAT is applied exclusive, mirroring the other taxable lines.
	if IsISPBillingPlan(plan) {
		ispLines, err := s.computeISPUsageLines(ctx, sub, plan)
		if err != nil {
			// Don't fail the whole invoice on a usage-aggregation error — log and bill the
			// deterministic base. The next cycle reconciles once the source recovers.
			s.log.Warn("invoice: ISP usage charge computation failed; billing base only", zap.Error(err))
		}
		for _, il := range ispLines {
			lines = append(lines, map[string]any{
				"description": il.Description,
				"quantity":    il.Quantity,
				"unit_price":  il.UnitPrice,
				"tax_rate":    s.vatRate,
			})
			taxable += il.Subtotal
		}
	}

	// One-time setup/onboarding fee — billed once on the first invoice only.
	// Guarded by setup_fee_charged_at (nil = not yet charged); never recurs on renewal.
	// Waived entirely (never on the invoice) for billing periods of the plan's waiver length
	// (6+ months by default, 3+ on PowerSuite Lite). Clients see it as the onboarding and
	// training fee (pricing guide, 2026-12-07).
	if s.svc.SetupFeeDue(ctx, sub) {
		lines = append(lines, map[string]any{
			"description": fmt.Sprintf("One-time onboarding and training fee: %s", plan.Name),
			"quantity":    1,
			"unit_price":  sub.SetupFeeAmount,
			"tax_rate":    s.vatRate,
		})
		taxable += sub.SetupFeeAmount
	}

	// One-time onboarding extras (C23/C31): further sites and first training, billed once and
	// never waived by the long-period setup fee waiver.
	if ex := s.svc.OnboardingExtrasDue(ctx, sub); ex != nil {
		lines = append(lines, map[string]any{
			"description": fmt.Sprintf("One-time onboarding: %d sites and training", ex.Profile.Sites),
			"quantity":    1,
			"unit_price":  ex.Total,
			"tax_rate":    s.vatRate,
		})
		taxable += ex.Total
	}

	// Seats above the plan limit (C35): the peak count since the last charge, never blocked.
	seatOverages := s.svc.SeatOveragesDue(ctx, sub)
	for _, so := range seatOverages {
		lines = append(lines, map[string]any{
			"description": fmt.Sprintf("Extra %s: %d above the %d included (peak %d)", so.Metric.Label, so.Extra, so.Included, so.Peak),
			"quantity":    so.Extra,
			"unit_price":  so.UnitPrice,
			"tax_rate":    s.vatRate,
		})
		taxable += so.Total
	}

	// Pending overage charges
	overages, err := s.overage.ListPendingByTenant(ctx, sub.TenantID)
	if err != nil {
		s.log.Warn("invoice: overage query failed", zap.Error(err))
	}
	for _, o := range overages {
		lines = append(lines, map[string]any{
			"description": fmt.Sprintf("Overage: %s (%.0f units)", o.MetricType, o.UnitsOver),
			"quantity":    o.UnitsOver,
			"unit_price":  o.UnitPriceKes,
			"tax_rate":    s.vatRate,
		})
		taxable += o.UnitsOver * o.UnitPriceKes
	}

	// Recurring credit tiers (WhatsApp) the tenant keeps on auto-renew, paid with the plan.
	tierLines, tierTaxable, terr := tierRenewalLines(ctx, s.orm, sub, months, s.vatRate)
	if terr != nil {
		s.log.Warn("invoice: credit tier lines failed", zap.Error(terr))
	}
	lines = append(lines, tierLines...)
	taxable += tierTaxable

	// Add-ons renew with the main plan: one line per billed add-on, at the share of its plan the
	// main plan billed here does not already include, for every month of the main cycle.
	addOnLines, aerr := subscriptions.AddOnRenewalLines(ctx, s.orm, sub)
	if aerr != nil {
		s.log.Warn("invoice: add-on lines failed", zap.String("tenant_id", sub.TenantID.String()), zap.Error(aerr))
	}
	for _, l := range addOnLines {
		lines = append(lines, map[string]any{
			"description": subscriptions.AddOnLineDescription(l, string(sub.BillingCycle)),
			"quantity":    l.Months,
			"unit_price":  l.Share.ChargedPrice,
			"tax_rate":    s.vatRate,
		})
		taxable += l.Total
	}

	// Active custom addons
	addons, err := s.orm.CustomAddon.Query().
		Where(customaddon.TenantIDEQ(sub.TenantID), customaddon.StatusEQ(customaddon.StatusActive)).
		All(ctx)
	if err != nil {
		s.log.Warn("invoice: addon query failed", zap.Error(err))
	}
	for _, a := range addons {
		lines = append(lines, map[string]any{
			"description": a.Name,
			"quantity":    a.Quantity,
			"unit_price":  a.UnitPriceKes,
			"tax_rate":    s.vatRate,
		})
		taxable += float64(a.UnitPriceKes * a.Quantity)
	}

	// Grand total = taxable + VAT (exclusive).
	total := taxable * (1 + s.vatRate/100)

	// Apply available credits post-tax (untaxed line, floored so total never goes negative).
	// The wallet itself is deducted by the caller once the invoice is confirmed created —
	// see creditApplied below and its use in GenerateAndSend.
	var creditApplied float64
	if credit, err := s.orm.SubscriptionCredit.Query().
		Where(subscriptioncredit.TenantIDEQ(sub.TenantID)).Only(ctx); err == nil && credit.BalanceKes > 0 {
		apply := float64(credit.BalanceKes)
		if apply > total {
			apply = total
		}
		if apply > 0 {
			lines = append(lines, map[string]any{
				"description": "Loyalty credit applied",
				"quantity":    1,
				"unit_price":  -apply,
				"tax_rate":    0,
			})
			total -= apply
			creditApplied = apply
		}
	}

	return lines, total, currency, creditApplied, nil
}

// billingEmail resolves the tenant billing email from subscription metadata.
func billingEmail(sub *ent.TenantSubscription) string {
	if sub.Metadata != nil {
		if be, ok := sub.Metadata["billing_email"].(string); ok && be != "" {
			return be
		}
	}
	return ""
}

// GenerateAndSend creates a subscription invoice in treasury (owned by the platform
// tenant, customer = billed tenant), posts it (AR journal), creates a durable Paystack
// pay link via a subscription-referenced payment intent, emits the invoice_generated
// outbox event (→ email), records markers and marks overages invoiced.
//
// Idempotent: unless force, it skips if an invoice for the current period was already
// generated (tracked in subscription metadata).
func (s *InvoiceService) GenerateAndSend(ctx context.Context, sub *ent.TenantSubscription, force bool) (*InvoiceResult, error) {
	if s.treasury == nil {
		return nil, fmt.Errorf("treasury client not configured")
	}
	periodKey := sub.CurrentPeriodEnd.UTC().Format(time.RFC3339)
	startKey := sub.CurrentPeriodStart.UTC().Format(time.RFC3339)

	// Idempotency guard (skippable with force=true for manual regenerate). A billing cycle is
	// identified by its start: giving the tenant more time moves the period end, not the cycle,
	// so the open invoice's due date moves with it instead of a second invoice being raised
	// (Gram Auto Spares got INV-260927-000028 and INV-261005-000031 for one cycle after a grace
	// edit, because the guard compared only the period end).
	if !force && sub.Metadata != nil {
		sameEnd := stringMeta(sub.Metadata, "last_invoice_period_end") == periodKey
		sameCycle := stringMeta(sub.Metadata, "last_invoice_period_start") == startKey
		if sameEnd || sameCycle {
			if sameCycle && !sameEnd {
				if err := s.MoveOpenInvoiceDueDate(ctx, sub, "subscription period end moved"); err != nil {
					s.log.Warn("invoice: could not move the open invoice's due date", zap.String("subscription_id", sub.ID.String()), zap.Error(err))
				}
			}
			return &InvoiceResult{
				InvoiceID:     stringMeta(sub.Metadata, "last_invoice_id"),
				InvoiceNumber: stringMeta(sub.Metadata, "last_invoice_number"),
				PayURL:        stringMeta(sub.Metadata, "last_invoice_pay_url"),
				PDFURL:        stringMeta(sub.Metadata, "last_invoice_pdf_url"),
				Skipped:       true,
			}, nil
		}
	}

	lines, total, currency, creditApplied, err := s.buildLines(ctx, sub)
	if err != nil {
		return nil, err
	}

	// Resolve customer (billed tenant) snapshot
	customerName := ""
	if sub.Edges.Tenant != nil {
		customerName = sub.Edges.Tenant.Name
	} else if t, err := s.orm.TenantSubscription.QueryTenant(sub).Only(ctx); err == nil {
		customerName = t.Name
	}
	customerEmail := billingEmail(sub)
	now := time.Now().UTC()
	billedPlanID := subscriptions.BillingPlanIDFor(sub)
	planCode, billedPlanPrice := "", 0.0
	if bp, perr := subscriptions.BillingPlanFor(ctx, s.orm, sub); perr == nil {
		planCode, billedPlanPrice = bp.PlanCode, subscriptions.EffectivePrice(sub, bp)
	}

	// 1. Create the invoice under the PLATFORM tenant (issuer); customer = billed tenant.
	invReq := map[string]any{
		"customer_name":  customerName,
		"customer_email": customerEmail,
		"invoice_type":   "subscription",
		"invoice_date":   now.Format(time.RFC3339),
		"due_date":       sub.CurrentPeriodEnd.UTC().Format(time.RFC3339),
		"currency":       currency,
		"reference_id":   sub.ID.String(),
		"reference_type": "subscription",
		"lines":          lines,
		"metadata": map[string]any{
			"billed_tenant_id": sub.TenantID.String(),
			"plan_code":        planCode,
			"period_start":     sub.CurrentPeriodStart.UTC().Format(time.RFC3339),
			"period_end":       periodKey,
		},
	}
	resp, err := s.treasury.Post(ctx, fmt.Sprintf("/api/v1/s2s/%s/invoices", s.platformTenantID), invReq, s.headers())
	if err != nil || !resp.IsSuccess() {
		return nil, fmt.Errorf("treasury create invoice failed: %w", err)
	}
	var inv struct {
		ID            string `json:"id"`
		InvoiceNumber string `json:"invoice_number"`
		PublicToken   string `json:"public_token"`
	}
	if err := json.Unmarshal(resp.Body, &inv); err != nil {
		return nil, fmt.Errorf("decode invoice: %w", err)
	}

	// Mark the one-time setup fee as charged so it is never billed again (renewals skip it).
	// Uses the same SetupFeeDue rule as buildLines: a fee that is waived or switched off was NOT
	// billed above and must not be marked charged.
	if s.svc.SetupFeeDue(ctx, sub) {
		chargedAt := now
		if _, err := s.orm.TenantSubscription.UpdateOneID(sub.ID).SetSetupFeeChargedAt(chargedAt).Save(ctx); err != nil {
			s.log.Warn("invoice: failed to mark setup fee charged", zap.String("subscription_id", sub.ID.String()), zap.Error(err))
		} else {
			sub.SetupFeeChargedAt = &chargedAt
		}
	}
	if ex := s.svc.OnboardingExtrasDue(ctx, sub); ex != nil {
		if err := s.svc.MarkOnboardingExtrasCharged(ctx, sub, ex.Total, now); err != nil {
			s.log.Warn("invoice: failed to mark onboarding extras charged", zap.String("subscription_id", sub.ID.String()), zap.Error(err))
		}
	}
	if len(s.svc.SeatOveragesDue(ctx, sub)) > 0 {
		if err := s.svc.MarkSeatOveragesCharged(ctx, sub, now); err != nil {
			s.log.Warn("invoice: failed to mark seat overages charged", zap.String("subscription_id", sub.ID.String()), zap.Error(err))
		}
	}

	// 2. Send it (status→sent, posts AR journal). No email is emitted by treasury for
	//    subscription invoices — subscriptions drives the email below.
	if _, err := s.treasury.Post(ctx, fmt.Sprintf("/api/v1/s2s/%s/invoices/%s/send", s.platformTenantID, inv.ID), map[string]any{}, s.headers()); err != nil {
		s.log.Warn("invoice: send failed (continuing)", zap.String("invoice_id", inv.ID), zap.Error(err))
	}

	// 3. Create a subscription-referenced payment intent so paying the link renews the
	//    subscription via the existing payment.succeeded consumer, and mints a fresh
	//    Paystack session on each visit (durable link).
	payURL := ""
	payRef := invoicePayRef(sub, inv.ID)
	intentReq := subscriptionIntentRequest(sub, inv.ID, inv.InvoiceNumber, planCode, currency, customerEmail, total, payRef)
	intentResp, err := s.treasury.Post(ctx, fmt.Sprintf("/api/v1/s2s/%s/payments/intents", sub.TenantID), intentReq, s.headers())
	if err == nil && intentResp.IsSuccess() {
		var ir struct {
			IntentID    string `json:"intent_id"`
			InitiateURL string `json:"initiate_url"`
		}
		if json.Unmarshal(intentResp.Body, &ir) == nil {
			q := url.Values{}
			q.Set("tenant", sub.TenantID.String())
			q.Set("amount", fmt.Sprintf("%.2f", total))
			q.Set("currency", currency)
			q.Set("reference_id", payRef)
			q.Set("reference_type", "subscription")
			q.Set("invoice_number", inv.InvoiceNumber)
			if customerEmail != "" {
				q.Set("email", customerEmail)
			}
			if ir.InitiateURL != "" {
				q.Set("initiate_url", ir.InitiateURL)
			}
			if ir.IntentID != "" {
				q.Set("intent_id", ir.IntentID)
			}
			payURL = fmt.Sprintf("%s/pay?%s", s.treasuryUIBase, q.Encode())
		}
	} else {
		s.log.Warn("invoice: payment intent creation failed; pay link will be invoice page", zap.Error(err))
	}
	if payURL == "" && inv.PublicToken != "" {
		// Fallback: public invoice page (still mints a fresh session on Pay).
		payURL = fmt.Sprintf("%s/i/%s", s.treasuryUIBase, inv.PublicToken)
	}
	pdfURL, invoiceURL := publicInvoiceLinks(s.treasuryAPIBase, s.treasuryUIBase, inv.PublicToken)

	// 4. Persist markers + emit the invoice_generated outbox event (→ notifications email).
	meta := cloneMeta(sub.Metadata)
	meta["last_invoice_id"] = inv.ID
	meta["last_invoice_number"] = inv.InvoiceNumber
	meta["last_invoice_period_end"] = periodKey
	meta["last_invoice_period_start"] = startKey
	meta["last_invoice_pay_url"] = payURL
	meta["last_invoice_pdf_url"] = pdfURL
	meta[MetaLastInvoiceURL] = invoiceURL
	meta["last_invoice_total"] = total
	meta["last_invoice_currency"] = currency
	// The plan this invoice billed and its monthly price, so a plan change made after it went out can
	// bill only the difference (ReconcileOpenRenewalInvoice).
	meta[MetaLastInvoicePlanID] = billedPlanID.String()
	if planCode != "" {
		meta[subscriptions.MetaLastInvoicePlanPrice] = billedPlanPrice
	} else {
		delete(meta, subscriptions.MetaLastInvoicePlanPrice)
	}

	tx, err := s.orm.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("tx: %w", err)
	}
	if _, err := tx.TenantSubscription.UpdateOneID(sub.ID).SetMetadata(meta).Save(ctx); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("persist invoice markers: %w", err)
	}
	// Actually consume the wallet credit that was applied as a line above — buildLines only
	// computes the discount, it never mutates the wallet, so this deduction must happen once
	// the invoice is confirmed created (never before: an earlier treasury failure above returns
	// without ever reaching here, leaving the wallet untouched for the next attempt).
	if creditApplied > 0 {
		if wallet, werr := tx.SubscriptionCredit.Query().
			Where(subscriptioncredit.TenantIDEQ(sub.TenantID)).Only(ctx); werr == nil {
			applyInt := int(creditApplied)
			if _, err := tx.SubscriptionCredit.UpdateOneID(wallet.ID).
				SetBalanceKes(wallet.BalanceKes - applyInt).
				SetUpdatedAt(now).
				Save(ctx); err != nil {
				_ = tx.Rollback()
				return nil, fmt.Errorf("deduct applied credit: %w", err)
			}
			invoiceID, _ := uuid.Parse(inv.ID)
			refType := "invoice"
			if _, err := tx.SubscriptionCreditTransaction.Create().
				SetTenantID(sub.TenantID).
				SetCreditID(wallet.ID).
				SetType(subscriptioncredittransaction.TypeAutoApplied).
				SetAmountKes(-applyInt).
				SetNillableRefID(&invoiceID).
				SetNillableRefType(&refType).
				Save(ctx); err != nil {
				_ = tx.Rollback()
				return nil, fmt.Errorf("record applied credit transaction: %w", err)
			}
		} else {
			s.log.Warn("invoice: credit line was applied but wallet not found for deduction", zap.String("tenant_id", sub.TenantID.String()))
		}
	}
	s.svc.WriteOutboxEventPublic(ctx, tx, sub.TenantID, "subscription", sub.ID, "invoice_generated", map[string]any{
		"tenant_id":      sub.TenantID.String(),
		"plan_code":      planCode,
		"amount":         total,
		"currency":       currency,
		"invoice_number": inv.InvoiceNumber,
		"due_date":       sub.CurrentPeriodEnd.UTC().Format(time.RFC3339),
		"pay_url":        payURL,
		"pdf_url":        pdfURL,
		"invoice_url":    invoiceURL,
		"notification": map[string]any{
			"target":          "tenant_admin",
			"recipient_email": customerEmail,
		},
	})
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}

	// 5. Mark pending overages as invoiced (best-effort).
	if err := s.overage.MarkInvoiced(ctx, sub.TenantID); err != nil {
		s.log.Warn("invoice: mark overages invoiced failed", zap.Error(err))
	}

	s.log.Info("subscription invoice generated",
		zap.String("tenant_id", sub.TenantID.String()),
		zap.String("invoice_number", inv.InvoiceNumber),
		zap.Float64("amount", total),
	)
	return &InvoiceResult{
		InvoiceID:     inv.ID,
		InvoiceNumber: inv.InvoiceNumber,
		Amount:        total,
		Currency:      currency,
		PayURL:        payURL,
		PDFURL:        pdfURL,
	}, nil
}

// GenerateForTenant loads the tenant's subscription (with plan + tenant edges) and
// generates an invoice. Used by the manual platform-owner endpoint.
func (s *InvoiceService) GenerateForTenant(ctx context.Context, tenantID uuid.UUID, force bool) (*InvoiceResult, error) {
	sub, err := s.loadSub(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	return s.GenerateAndSend(ctx, sub, force)
}

func (s *InvoiceService) loadSub(ctx context.Context, tenantID uuid.UUID) (*ent.TenantSubscription, error) {
	sub, err := s.orm.TenantSubscription.Query().
		Where(tenantsubscription.TenantIDEQ(tenantID)).
		WithPlan().
		WithTenant().
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("load subscription: %w", err)
	}
	return sub, nil
}

// ResendLast re-emits the email for the most recently generated invoice (fresh pay link
// still works — it re-initiates a Paystack session on visit) without creating a new
// invoice. Used by the manual platform-owner "resend" action.
func (s *InvoiceService) ResendLast(ctx context.Context, tenantID uuid.UUID) (*InvoiceResult, error) {
	sub, err := s.loadSub(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	invNo := stringMeta(sub.Metadata, "last_invoice_number")
	if invNo == "" {
		return nil, fmt.Errorf("no invoice to resend; generate one first")
	}
	payURL := stringMeta(sub.Metadata, "last_invoice_pay_url")
	pdfURL := stringMeta(sub.Metadata, "last_invoice_pdf_url")
	currency, _ := sub.Metadata["last_invoice_currency"].(string)
	total, _ := sub.Metadata["last_invoice_total"].(float64)
	planCode := ""
	if sub.Edges.Plan != nil {
		planCode = sub.Edges.Plan.PlanCode
	}

	tx, err := s.orm.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("tx: %w", err)
	}
	s.svc.WriteOutboxEventPublic(ctx, tx, sub.TenantID, "subscription", sub.ID, "invoice_generated", map[string]any{
		"tenant_id":      sub.TenantID.String(),
		"plan_code":      planCode,
		"amount":         total,
		"currency":       currency,
		"invoice_number": invNo,
		"due_date":       sub.CurrentPeriodEnd.UTC().Format(time.RFC3339),
		"pay_url":        payURL,
		"pdf_url":        pdfURL,
		"invoice_url":    stringMeta(sub.Metadata, MetaLastInvoiceURL),
		"notification": map[string]any{
			"target":          "tenant_admin",
			"recipient_email": billingEmail(sub),
		},
	})
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return &InvoiceResult{
		InvoiceID:     stringMeta(sub.Metadata, "last_invoice_id"),
		InvoiceNumber: invNo,
		Amount:        total,
		Currency:      currency,
		PayURL:        payURL,
		PDFURL:        pdfURL,
	}, nil
}

// FetchInvoicePDF proxies the treasury public/S2S invoice PDF so the subscriptions UI can
// download it with only a subscriptions JWT (no treasury auth).
func (s *InvoiceService) FetchInvoicePDF(ctx context.Context, invoiceID string) ([]byte, error) {
	if s.treasury == nil {
		return nil, fmt.Errorf("treasury client not configured")
	}
	resp, err := s.treasury.Get(ctx, fmt.Sprintf("/api/v1/s2s/%s/invoices/%s/pdf", s.platformTenantID, invoiceID), s.headers())
	if err != nil {
		return nil, err
	}
	if !resp.IsSuccess() {
		return nil, fmt.Errorf("treasury pdf returned status %d", resp.StatusCode)
	}
	return resp.Body, nil
}

// LastInvoiceFor returns a summary of the tenant's most recent subscription invoice from
// stored markers, for the subscriptions UI. Returns nil if none.
func (s *InvoiceService) LastInvoiceFor(ctx context.Context, tenantID uuid.UUID) (*InvoiceResult, error) {
	sub, err := s.loadSub(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	invNo := stringMeta(sub.Metadata, "last_invoice_number")
	if invNo == "" {
		return nil, nil
	}
	currency, _ := sub.Metadata["last_invoice_currency"].(string)
	total, _ := sub.Metadata["last_invoice_total"].(float64)
	return &InvoiceResult{
		InvoiceID:     stringMeta(sub.Metadata, "last_invoice_id"),
		InvoiceNumber: invNo,
		Amount:        total,
		Currency:      currency,
		PayURL:        stringMeta(sub.Metadata, "last_invoice_pay_url"),
		PDFURL:        stringMeta(sub.Metadata, "last_invoice_pdf_url"),
	}, nil
}

// invoicePayRef is the Paystack-visible reference of an invoice's pay link (SUB-{slug}-{hex}). It
// is per INVOICE: treasury intents are idempotent per reference, so a per-subscription reference
// handed every later cycle the first cycle's (already paid) intent. The subscription id travels in
// metadata.entity_id and the invoice in metadata.invoice_id (what settles the treasury invoice).
func invoicePayRef(sub *ent.TenantSubscription, invoiceID string) string {
	id, err := uuid.Parse(invoiceID)
	if err != nil {
		id = sub.ID
	}
	return payref.Build("SUB", "", sub.TenantID, id)
}

// subscriptionIntentRequest is the treasury intent that pays a subscription invoice, shared by the
// pay link and the saved-card renewal so both renew the subscription (reference_type subscription)
// and settle the invoice (metadata.invoice_id) the same way.
func subscriptionIntentRequest(sub *ent.TenantSubscription, invoiceID, invoiceNumber, planCode, currency, email string, amount float64, ref string) map[string]any {
	return map[string]any{
		"reference_id":   ref,
		"reference_type": "subscription",
		"payment_method": "pending",
		"currency":       currency,
		"amount":         amount,
		"source_service": "subscriptions",
		"description":    fmt.Sprintf("Subscription invoice %s", invoiceNumber),
		"customer_email": email,
		"metadata": map[string]any{
			"service":        "subscriptions",
			"entity_id":      sub.ID.String(),
			"tenant_id":      sub.TenantID.String(),
			"plan_code":      planCode,
			"invoice_id":     invoiceID,
			"invoice_number": invoiceNumber,
		},
	}
}

// MoveOpenInvoiceDueDate moves the due date of the cycle's open renewal invoice to the
// subscription's current period end (the tenant was given more time) in treasury, and records
// the new end as invoiced so the renewal job does not raise a second invoice for the same cycle.
// No open invoice for the cycle (none raised yet, or already paid): nothing to move.
func (s *InvoiceService) MoveOpenInvoiceDueDate(ctx context.Context, sub *ent.TenantSubscription, reason string) error {
	invoiceID := stringMeta(sub.Metadata, "last_invoice_id")
	if invoiceID == "" || s.treasury == nil {
		return nil
	}
	if start := stringMeta(sub.Metadata, "last_invoice_period_start"); start != "" &&
		start != sub.CurrentPeriodStart.UTC().Format(time.RFC3339) {
		return nil // the last invoice belongs to an earlier cycle
	}
	periodEnd := sub.CurrentPeriodEnd.UTC().Format(time.RFC3339)
	if stringMeta(sub.Metadata, "last_invoice_period_end") == periodEnd {
		return nil
	}
	resp, err := s.treasury.Post(ctx, fmt.Sprintf("/api/v1/s2s/%s/invoices/%s/extend-due-date", s.platformTenantID, invoiceID),
		map[string]any{"due_date": periodEnd, "reason": reason, "metadata": map[string]any{"period_end": periodEnd}}, s.headers())
	if err != nil {
		return fmt.Errorf("treasury extend due date: %w", err)
	}
	if !resp.IsSuccess() && resp.StatusCode != http.StatusUnprocessableEntity {
		// 422: the invoice is paid or void; the cycle needs no invoice change.
		return fmt.Errorf("treasury extend due date: HTTP %d", resp.StatusCode)
	}
	meta := cloneMeta(sub.Metadata)
	meta["last_invoice_period_end"] = periodEnd
	meta["last_invoice_period_start"] = sub.CurrentPeriodStart.UTC().Format(time.RFC3339)
	if _, err := s.orm.TenantSubscription.UpdateOneID(sub.ID).SetMetadata(meta).Save(ctx); err != nil {
		return fmt.Errorf("record moved due date: %w", err)
	}
	sub.Metadata = meta
	s.log.Info("open renewal invoice due date moved", zap.String("subscription_id", sub.ID.String()),
		zap.String("invoice_id", invoiceID), zap.String("due_date", periodEnd))
	return nil
}

func stringMeta(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func cloneMeta(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+5)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// overageDescription labels an overage invoice line, naming credit services in plain words.
func overageDescription(metric string, units float64) string {
	for _, code := range MeteredServiceCodes() {
		spec, _ := LookupMeteredService(code)
		if spec.OverageMetric == metric {
			return fmt.Sprintf("%s messages beyond plan and bundles (%.0f at KES %.2f)", spec.Label, units, spec.UnitPriceKES)
		}
	}
	return fmt.Sprintf("Overage: %s (%.0f units)", metric, units)
}
