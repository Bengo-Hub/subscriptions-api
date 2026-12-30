package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// metaProrationInvoices lists the upgrades and add-ons already invoiced, so a retried call never
// bills the same change twice.
const metaProrationInvoices = "proration_invoice_keys"

// prorationKey identifies one upgrade within one billing period.
func prorationKey(from, to uuid.UUID, periodStart time.Time) string {
	return from.String() + ":" + to.String() + ":" + periodStart.UTC().Format(time.RFC3339)
}

// addOnInvoiceKey identifies one add-on plan within one billing period.
func addOnInvoiceKey(plan uuid.UUID, periodStart time.Time) string {
	return "addon:" + plan.String() + ":" + periodStart.UTC().Format(time.RFC3339)
}

// InvoiceProratedUpgrade bills the rest of the current period after an upgrade applied at once
// (owner, 2026-11-14): one line for the monthly price difference times the months of the period
// times the share of the period left (subscriptions.ProratedUpgradeCharge), VAT on top when the
// platform charges it, due at once. When the old main plan stays as an add-on (anchor rule) its
// lines go on the same invoice, so there is one payment to make. Paying it never renews the
// subscription: its ids go into plan_change_payment_refs like the scheduled plan-change invoice.
// The renewal itself is billed at the new plan by the normal renewal invoice (or
// ReconcileOpenRenewalInvoice when it is out). Returns the payment to collect, or nil when there
// was nothing to bill or it was billed already.
func (s *InvoiceService) InvoiceProratedUpgrade(ctx context.Context, tenantID uuid.UUID, bill subscriptions.UpgradeBill) (*subscriptions.AddOnPayment, error) {
	if s.treasury == nil {
		return nil, nil
	}
	sub, err := s.loadSub(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	from, to, charge := bill.From, bill.To, bill.Charge
	currency := planCurrency(to)
	var lines []map[string]any
	var net float64
	if charge.NetAmount > 0 {
		lines = append(lines, map[string]any{
			"description": fmt.Sprintf("Upgrade from %s to %s, %s to %s (%d month(s) x %s %.2f difference x %.0f%% of the period left)",
				from.Name, to.Name, charge.From.UTC().Format("02 Jan 2006"), charge.PeriodEnd.UTC().Format("02 Jan 2006"),
				charge.Months, currency, charge.MonthlyDiff, charge.Fraction*100),
			"quantity":   1,
			"unit_price": charge.NetAmount,
			"tax_rate":   s.vatRate,
		})
		net = charge.NetAmount
	}
	meta := map[string]any{
		"plan_change_from": from.PlanCode,
		"proration":        true,
		"period_end":       sub.CurrentPeriodEnd.UTC().Format(time.RFC3339),
	}
	if bill.Kept != nil {
		keptLines, keptNet := s.addOnBillLines(sub, *bill.Kept)
		lines, net = append(lines, keptLines...), net+keptNet
		meta["add_on"] = bill.Kept.ProductCode
	}
	if len(lines) == 0 {
		return nil, nil
	}
	return s.raiseOneOffInvoice(ctx, sub, oneOffInvoice{
		key:      prorationKey(from.ID, to.ID, sub.CurrentPeriodStart),
		planCode: to.PlanCode,
		currency: currency,
		net:      net,
		lines:    lines,
		meta:     meta,
		logMsg:   "upgrade proration invoice raised",
	})
}

func planCurrency(p *ent.SubscriptionPlan) string {
	if p.Currency == "" {
		return "KES"
	}
	return p.Currency
}

// InvoiceAddOn bills an add-on taken mid-period (owner, 27 November 2026), due at once:
//   - the prorated rest of the current period, one line labelled "<plan> add-on, prorated to
//     <date>" with the breakdown: charged monthly price (the share of the list price the tenant
//     did not already have, or its rise over the tier it replaces) x months x share of the period
//     left;
//   - when the renewal invoice for this cycle is already out (it was raised without the add-on),
//     the coming period too: NextPeriodMonthly x months.
//
// Paying it never renews the subscription (plan_change_payment_refs). Returns the payment to
// collect, or nil when there was nothing to bill or it was billed already.
func (s *InvoiceService) InvoiceAddOn(ctx context.Context, sub *ent.TenantSubscription, bill subscriptions.AddOnBill) (*subscriptions.AddOnPayment, error) {
	if s.treasury == nil {
		return nil, nil
	}
	full, err := s.loadSub(ctx, sub.TenantID)
	if err != nil {
		return nil, err
	}
	lines, net := s.addOnBillLines(full, bill)
	if len(lines) == 0 {
		return nil, nil
	}
	return s.raiseOneOffInvoice(ctx, full, oneOffInvoice{
		key:      addOnInvoiceKey(bill.Plan.ID, full.CurrentPeriodStart),
		planCode: bill.Plan.PlanCode,
		currency: planCurrency(bill.Plan),
		net:      net,
		lines:    lines,
		meta: map[string]any{
			"add_on":        bill.ProductCode,
			"proration":     true,
			"charged_share": bill.Share.ChargedShare,
			"period_end":    full.CurrentPeriodEnd.UTC().Format(time.RFC3339),
		},
		logMsg: "add-on invoice raised",
	})
}

// addOnBillLines are the invoice lines of one add-on and their total before VAT: the rest of the
// current period and, when the renewal invoice went out without it, the coming period.
func (s *InvoiceService) addOnBillLines(full *ent.TenantSubscription, bill subscriptions.AddOnBill) ([]map[string]any, float64) {
	currency, charge := planCurrency(bill.Plan), bill.Proration
	var lines []map[string]any
	var net float64
	if charge.NetAmount > 0 {
		lines = append(lines, map[string]any{
			"description": fmt.Sprintf("%s add-on, prorated to %s (%d month(s) x %s %.2f a month x %.0f%% of the period left; list price %s %.2f a month, %.0f%% already in your plan)",
				bill.Plan.Name, charge.PeriodEnd.UTC().Format("02 Jan 2006"), charge.Months, currency, charge.MonthlyDiff,
				charge.Fraction*100, currency, bill.Share.FullPrice, bill.Share.CoveredShare*100),
			"quantity":   1,
			"unit_price": charge.NetAmount,
			"tax_rate":   s.vatRate,
		})
		net += charge.NetAmount
	}
	if subscriptions.RenewalInvoiceOut(full) && bill.NextPeriodMonthly > 0 {
		months := subscriptions.BillingCycleMonths(string(full.BillingCycle))
		if months <= 0 {
			months = 1
		}
		lines = append(lines, map[string]any{
			"description": fmt.Sprintf("%s add-on, next period from %s (%d month(s) x %s %.2f)",
				bill.Plan.Name, full.CurrentPeriodEnd.UTC().Format("02 Jan 2006"), months, currency, bill.NextPeriodMonthly),
			"quantity":   months,
			"unit_price": bill.NextPeriodMonthly,
			"tax_rate":   s.vatRate,
		})
		net += bill.NextPeriodMonthly * float64(months)
	}
	return lines, net
}

// oneOffInvoice is an invoice raised outside the renewal cycle (an upgrade or an add-on).
type oneOffInvoice struct {
	key      string
	planCode string
	currency string
	net      float64
	lines    []map[string]any
	meta     map[string]any
	logMsg   string
}

// raiseOneOffInvoice creates, sends and links a payment intent for a one-off invoice, records its
// key (idempotency) and payment refs (so paying it never renews), and emits invoice_generated.
func (s *InvoiceService) raiseOneOffInvoice(ctx context.Context, sub *ent.TenantSubscription, in oneOffInvoice) (*subscriptions.AddOnPayment, error) {
	var done []string
	if raw, ok := sub.Metadata[metaProrationInvoices].([]any); ok {
		for _, v := range raw {
			if k, ok := v.(string); ok {
				if k == in.key {
					return nil, nil // already invoiced
				}
				done = append(done, k)
			}
		}
	}
	total := in.net * (1 + s.vatRate/100)
	customerName := ""
	if sub.Edges.Tenant != nil {
		customerName = sub.Edges.Tenant.Name
	}
	customerEmail := billingEmail(sub)
	now := time.Now().UTC()
	meta := map[string]any{"billed_tenant_id": sub.TenantID.String(), "plan_code": in.planCode}
	for k, v := range in.meta {
		meta[k] = v
	}
	resp, err := s.treasury.Post(ctx, fmt.Sprintf("/api/v1/s2s/%s/invoices", s.platformTenantID), map[string]any{
		"customer_name":  customerName,
		"customer_email": customerEmail,
		"invoice_type":   "subscription",
		"invoice_date":   now.Format(time.RFC3339),
		"due_date":       now.Format(time.RFC3339),
		"currency":       in.currency,
		"reference_id":   sub.ID.String(),
		"reference_type": "subscription",
		"lines":          in.lines,
		"metadata":       meta,
	}, s.headers())
	if err != nil || !resp.IsSuccess() {
		if err == nil {
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("treasury create invoice: %w", err)
	}
	var inv struct {
		ID            string `json:"id"`
		InvoiceNumber string `json:"invoice_number"`
		PublicToken   string `json:"public_token"`
	}
	if err := json.Unmarshal(resp.Body, &inv); err != nil {
		return nil, fmt.Errorf("decode invoice: %w", err)
	}
	if _, err := s.treasury.Post(ctx, fmt.Sprintf("/api/v1/s2s/%s/invoices/%s/send", s.platformTenantID, inv.ID), map[string]any{}, s.headers()); err != nil {
		s.log.Warn("one-off invoice: send failed (continuing)", zap.String("invoice_id", inv.ID), zap.Error(err))
	}

	pay := &subscriptions.AddOnPayment{
		InvoiceID: inv.ID, InvoiceNumber: inv.InvoiceNumber, AmountDue: total, Amount: total, Currency: in.currency,
	}
	payRef := invoicePayRef(sub, inv.ID)
	refs := []string{inv.ID, payRef}
	intentResp, ierr := s.treasury.Post(ctx, fmt.Sprintf("/api/v1/s2s/%s/payments/intents", sub.TenantID),
		subscriptionIntentRequest(sub, inv.ID, inv.InvoiceNumber, in.planCode, in.currency, customerEmail, total, payRef), s.headers())
	if ierr == nil && intentResp.IsSuccess() {
		var ir struct {
			IntentID         string `json:"intent_id"`
			InitiateURL      string `json:"initiate_url"`
			AuthorizationURL string `json:"authorization_url"`
		}
		if json.Unmarshal(intentResp.Body, &ir) == nil && ir.IntentID != "" {
			refs = append(refs, ir.IntentID)
			pay.IntentID, pay.InitiateURL, pay.AuthorizationURL = ir.IntentID, ir.InitiateURL, ir.AuthorizationURL
		}
	}
	pdfURL, invoiceURL := publicInvoiceLinks(s.treasuryAPIBase, s.treasuryUIBase, inv.PublicToken)
	if inv.PublicToken != "" {
		pay.PayURL = fmt.Sprintf("%s/i/%s", s.treasuryUIBase, inv.PublicToken)
	}

	subMeta := cloneMeta(sub.Metadata)
	keys := make([]any, 0, len(done)+1)
	for _, k := range done {
		keys = append(keys, k)
	}
	subMeta[metaProrationInvoices] = append(keys, in.key)
	subMeta[subscriptions.MetaPlanChangePaymentRefs] = subscriptions.AppendPlanChangePaymentRefs(subMeta, refs...)

	tx, err := s.orm.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("tx: %w", err)
	}
	if _, err := tx.TenantSubscription.UpdateOneID(sub.ID).SetMetadata(subMeta).Save(ctx); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("persist invoice markers: %w", err)
	}
	s.svc.WriteOutboxEventPublic(ctx, tx, sub.TenantID, "subscription", sub.ID, "invoice_generated", map[string]any{
		"tenant_id":      sub.TenantID.String(),
		"plan_code":      in.planCode,
		"amount":         total,
		"currency":       in.currency,
		"invoice_number": inv.InvoiceNumber,
		"due_date":       now.Format(time.RFC3339),
		"pay_url":        pay.PayURL,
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
	s.log.Info(in.logMsg, zap.String("tenant_id", sub.TenantID.String()),
		zap.String("invoice_number", inv.InvoiceNumber), zap.String("plan_code", in.planCode), zap.Float64("amount", total))
	return pay, nil
}
