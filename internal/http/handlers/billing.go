package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	serviceclient "github.com/Bengo-Hub/shared-service-client"
	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/supportagreement"
	"github.com/bengobox/subscription-service/internal/ent/supportfeecycle"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// s2sHTTPClient is the HTTP client used for service-to-service calls (e.g. CRM
// upsert to marketflow). It enforces a timeout so calls cannot hang indefinitely.
var s2sHTTPClient = &http.Client{Timeout: 15 * time.Second}

// BillingHandler handles billing-related endpoints.
type BillingHandler struct {
	log              *zap.Logger
	client           *ent.Client
	treasuryClient   *serviceclient.Client
	serviceKey       string // shared S2S key sent as X-API-Key to treasury and marketflow
	marketflowURL    string
	platformTenantID string // issuer tenant for subscription invoices (owns the invoice doc in treasury)
	treasuryUIBase   string // public treasury-ui base, for invoice pay links
	treasuryAPIBase  string // public treasury-api base, for invoice PDFs
}

// WithPublicTreasuryURLs sets the public treasury bases used for invoice PDF and pay links.
func (h *BillingHandler) WithPublicTreasuryURLs(uiBase, apiBase string) *BillingHandler {
	h.treasuryUIBase, h.treasuryAPIBase = strings.TrimRight(uiBase, "/"), strings.TrimRight(apiBase, "/")
	return h
}

// NewBillingHandler creates a new billing handler.
func NewBillingHandler(log *zap.Logger, client *ent.Client, treasuryClient *serviceclient.Client, treasuryAPIKey, marketflowURL, platformTenantID string) *BillingHandler {
	return &BillingHandler{
		log:              log.Named("billing.handler"),
		client:           client,
		treasuryClient:   treasuryClient,
		serviceKey:       treasuryAPIKey,
		marketflowURL:    marketflowURL,
		platformTenantID: platformTenantID,
	}
}

// GetBilling godoc
// @Summary Get billing information
// @Description Returns billing details and payment history for the tenant's subscription
// @Tags Billing
// @Produce json
// @Security BearerAuth
// @Success 200 {object} map[string]interface{}
// @Router /billing [get]
func (h *BillingHandler) GetBilling(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tenantIDStr := resolveTenantID(r)
	if tenantIDStr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id required"})
		return
	}
	tenantID, err := uuid.Parse(tenantIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}

	sub, err := h.client.TenantSubscription.Query().
		Where(tenantsubscription.TenantIDEQ(tenantID)).
		WithPlan().
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"hasSubscription": false,
				"invoices":        []any{},
			})
			return
		}
		h.log.Error("failed to get subscription for billing", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	billing := map[string]any{
		"hasSubscription":    true,
		"subscriptionId":     sub.ID.String(),
		"status":             string(sub.Status),
		"billingCycle":       sub.BillingCycle,
		"currentPeriodStart": sub.CurrentPeriodStart.Format("2006-01-02T15:04:05Z"),
		"currentPeriodEnd":   sub.CurrentPeriodEnd.Format("2006-01-02T15:04:05Z"),
		"nextRenewalDate":    sub.CurrentPeriodEnd.Format("2006-01-02T15:04:05Z"),
	}

	if sub.Edges.Plan != nil {
		// The name shown is the plan the tenant is on right now (a due scheduled change counts before
		// the hourly job moves plan_id); the next amount is what the renewal invoice will bill.
		billing["planCode"] = sub.Edges.Plan.PlanCode
		billing["planName"] = sub.Edges.Plan.Name
		if forceID := subscriptions.PlanIDInForce(sub, time.Now().UTC()); forceID != sub.PlanID {
			if force, ferr := h.client.SubscriptionPlan.Get(ctx, forceID); ferr == nil {
				billing["planCode"] = force.PlanCode
				billing["planName"] = force.Name
			} else {
				h.log.Warn("billing: plan in force not found", zap.Error(ferr))
			}
		}
		effectivePrice := subscriptions.EffectivePrice(sub, sub.Edges.Plan)
		nextAmount := effectivePrice
		if next, nerr := subscriptions.BillingPlanFor(ctx, h.client, sub); nerr == nil {
			nextAmount = subscriptions.EffectivePrice(sub, next)
		} else {
			h.log.Warn("billing: billing plan not found", zap.Error(nerr))
		}
		billing["amount"] = effectivePrice
		billing["nextAmount"] = nextAmount
		// Add-ons billed with the next renewal, kept apart from nextAmount (the plan alone).
		var addOnsTotal float64
		if lines, aerr := subscriptions.AddOnRenewalLines(ctx, h.client, sub); aerr == nil {
			for _, l := range lines {
				addOnsTotal += l.Total
			}
		} else {
			h.log.Warn("billing: add-on lines failed", zap.Error(aerr))
		}
		billing["planAddOnsAmount"] = addOnsTotal
		billing["currency"] = sub.Edges.Plan.Currency
		billing["planType"] = string(sub.Edges.Plan.PlanType)
		// Resolve billing scenario so the UI can hide renewal/auto-renew for
		// perpetual one-time licences and service-charge tenants.
		isPerpetual := sub.Edges.Plan.BillingCycle == "ONE_TIME"
		billing["isPerpetual"] = isPerpetual
		switch {
		case isPerpetual:
			billing["billingMode"] = "one_time"
			billing["nextRenewalDate"] = nil // perpetual licences never renew
		default:
			billing["billingMode"] = "recurring"
		}
	}

	// Extract payment method from metadata if stored
	if sub.Metadata != nil {
		// Saved payment methods (payment_methods, or the legacy single payment_method), method
		// objects only; the default is also exposed as paymentMethod for backwards compatibility.
		if methods := savedPaymentMethods(sub.Metadata); len(methods) > 0 {
			billing["paymentMethods"] = methods
			billing["paymentMethod"] = methods[0]
		}
		if so, ok := sub.Metadata["standing_order"]; ok {
			billing["standingOrder"] = so
		}
		if cc, ok := sub.Metadata["cancel_at_period_end"].(bool); ok && cc {
			billing["cancelAtPeriodEnd"] = true
		}
	}

	// Invoice history: subscription invoices are owned by the platform tenant (not this
	// tenant), so they won't appear in the tenant's own treasury list — surface the latest
	// one from the subscription's stored markers, then any direct treasury invoices.
	invoices := h.fetchInvoices(ctx, tenantID)
	if len(invoices) > 0 {
		// Treasury's list is authoritative; the latest invoice keeps its subscription pay link
		// (the one that renews the subscription on payment).
		if num, _ := sub.Metadata["last_invoice_number"].(string); num != "" {
			pay, _ := sub.Metadata["last_invoice_pay_url"].(string)
			for i := range invoices {
				if invoices[i].ID == num && pay != "" && invoices[i].Status != "paid" {
					invoices[i].PayURL = pay
				}
			}
		}
	} else if row, ok := subscriptionInvoiceRow(sub); ok {
		// Prefer treasury's authoritative invoice (status + amount + currency) over the local
		// sub-status heuristic / stored markers, so a manually-recorded payment is reflected
		// immediately, the row can't show a stale "pending"/false "paid", and the amount always
		// matches the treasury invoice document. Falls back to the local values on error.
		if invID, _ := sub.Metadata["last_invoice_id"].(string); invID != "" {
			if auth, ok := h.fetchSubscriptionInvoice(ctx, invID); ok {
				row.Status = auth.Status
				if auth.Amount > 0 {
					row.Amount = auth.Amount
				}
				if auth.Currency != "" {
					row.Currency = auth.Currency
				}
				row.AmountPaid = auth.AmountPaid
			}
		}
		invoices = append([]invoiceRow{row}, invoices...)
	}
	billing["invoices"] = invoices
	h.addSupportCharges(r, tenantID, billing)

	writeJSON(w, http.StatusOK, billing)
}

// addSupportCharges adds the tenant's support agreements and unpaid support charges (with pay
// links) to the billing payload. supportBlocked mirrors RequireSupportFeeCurrentForMutations so
// the UI can explain why create/edit/delete actions are refused. Best-effort: a failure only
// omits the section.
func (h *BillingHandler) addSupportCharges(r *http.Request, tenantID uuid.UUID, billing map[string]any) {
	ctx := r.Context()
	agreements, err := h.client.SupportAgreement.Query().
		Where(supportagreement.TenantIDEQ(tenantID), supportagreement.StatusNEQ(supportagreement.StatusENDED)).
		WithSupportPlan().
		Order(ent.Asc(supportagreement.FieldKind), ent.Asc(supportagreement.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		h.log.Warn("billing: support agreements lookup failed", zap.Error(err))
		return
	}
	cycles, err := h.client.SupportFeeCycle.Query().
		Where(
			supportfeecycle.TenantIDEQ(tenantID),
			supportfeecycle.StatusIn(supportfeecycle.StatusPENDING, supportfeecycle.StatusINVOICED, supportfeecycle.StatusOVERDUE),
		).
		Order(ent.Asc(supportfeecycle.FieldDueDate)).
		WithAgreement().
		All(ctx)
	if err != nil {
		h.log.Warn("billing: support charges lookup failed", zap.Error(err))
		return
	}
	now := time.Now().UTC()
	ags := make([]map[string]any, 0, len(agreements))
	for _, a := range agreements {
		iv := subscriptions.AgreementInterval(a)
		amount := subscriptions.AgreementPeriodAmount(a, a.Edges.SupportPlan)
		ags = append(ags, map[string]any{
			"id":                a.ID,
			"kind":              a.Kind,
			"name":              a.Name,
			"billingCycle":      a.BillingCycle,
			"intervalCount":     a.IntervalCount,
			"intervalUnit":      a.IntervalUnit,
			"periodAmount":      amount,
			"monthlyEquivalent": subscriptions.MonthlyEquivalent(amount, iv),
			"currency":          a.Currency,
			"billingTiming":     a.BillingTiming,
			"status":            a.Status,
			"nextPeriodStart":   a.NextPeriodStart,
		})
	}
	charges := make([]map[string]any, 0, len(cycles))
	blocked := false
	for _, c := range cycles {
		graceEnds := c.DueDate.AddDate(0, 0, subscriptions.SupportFeeGraceDays)
		isBlocking := now.After(graceEnds)
		blocked = blocked || isBlocking
		name := ""
		currency := "KES"
		if c.Edges.Agreement != nil {
			name, currency = c.Edges.Agreement.Name, c.Edges.Agreement.Currency
		}
		pay, _ := c.Metadata["last_invoice_pay_url"].(string)
		pdf, _ := c.Metadata["last_invoice_pdf_url"].(string)
		num, _ := c.Metadata["last_invoice_number"].(string)
		charges = append(charges, map[string]any{
			"id":            c.ID,
			"name":          name,
			"periodStart":   c.PeriodStart,
			"periodEnd":     c.PeriodEnd,
			"dueDate":       c.DueDate,
			"graceEndsAt":   graceEnds,
			"status":        c.Status,
			"amount":        subscriptions.EffectiveSupportPrice(c),
			"invoiceTotal":  c.Metadata["last_invoice_total"],
			"currency":      currency,
			"invoiceNumber": num,
			"payUrl":        pay,
			"pdfUrl":        pdf,
			"blocking":      isBlocking,
		})
	}
	billing["supportAgreements"] = ags
	billing["supportCharges"] = charges
	billing["supportBlocked"] = blocked
}

type invoiceRow struct {
	ID          string   `json:"id"`
	Date        string   `json:"date"`
	Amount      float64  `json:"amount"`
	AmountPaid  *float64 `json:"amountPaid,omitempty"`
	Currency    string   `json:"currency"`
	Status      string   `json:"status"`
	Description string   `json:"description"`
	PdfURL      string   `json:"pdfUrl,omitempty"`
	PayURL      string   `json:"payUrl,omitempty"`
	// Kind is "subscription" or "support": a support invoice is paid through its support charge
	// (supportCharges), so the page must not offer it again as a subscription bill.
	Kind string `json:"kind"`
}

// invoiceKind maps a treasury platform invoice reference_type to the billing page's kind.
func invoiceKind(referenceType string) string {
	if referenceType == "support_fee_cycle" {
		return "support"
	}
	return "subscription"
}

// subscriptionInvoiceRow builds an invoice-history row from the latest subscription invoice
// recorded on the subscription metadata by the invoice generation flow.
func subscriptionInvoiceRow(sub *ent.TenantSubscription) (invoiceRow, bool) {
	m := sub.Metadata
	if m == nil {
		return invoiceRow{}, false
	}
	num, _ := m["last_invoice_number"].(string)
	if num == "" {
		return invoiceRow{}, false
	}
	total, _ := m["last_invoice_total"].(float64)
	cur, _ := m["last_invoice_currency"].(string)
	pdf, _ := m["last_invoice_pdf_url"].(string)
	pay, _ := m["last_invoice_pay_url"].(string)
	date, _ := m["last_invoice_period_end"].(string)
	status := "pending"
	if string(sub.Status) == "ACTIVE" {
		if _, inGrace := m["grace_until"]; !inGrace {
			// Active and not in grace → the latest invoice has effectively been settled.
			status = "paid"
		}
	}
	return invoiceRow{
		ID:          num,
		Date:        date,
		Amount:      total,
		Currency:    cur,
		Status:      status,
		Description: "Subscription invoice " + num,
		PdfURL:      pdf,
		PayURL:      pay,
		Kind:        "subscription",
	}, true
}

// fetchInvoices returns the subscription invoices billed to the tenant, newest first, from
// treasury's S2S billed-invoice list (the invoices belong to the platform tenant, so the tenant's
// own treasury list never had them; the route this used to call did not exist).
func (h *BillingHandler) fetchInvoices(ctx context.Context, tenantID uuid.UUID) []invoiceRow {
	if h.treasuryClient == nil || h.platformTenantID == "" {
		return []invoiceRow{}
	}
	resp, err := h.treasuryClient.Get(ctx,
		fmt.Sprintf("/api/v1/s2s/%s/invoices/billed?billed_tenant_id=%s&limit=50", h.platformTenantID, tenantID),
		h.s2sHeaders())
	if err != nil {
		h.log.Warn("failed to fetch invoices from treasury", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		return []invoiceRow{}
	}
	if !resp.IsSuccess() {
		h.log.Warn("treasury invoices returned non-2xx", zap.Int("status", resp.StatusCode), zap.String("tenant_id", tenantID.String()))
		return []invoiceRow{}
	}
	var raw []struct {
		ID            string  `json:"id"`
		InvoiceNumber string  `json:"invoice_number"`
		CreatedAt     string  `json:"created_at"`
		Amount        float64 `json:"amount"`
		AmountDue     float64 `json:"amount_due"`
		Currency      string  `json:"currency"`
		Status        string  `json:"status"`
		Description   string  `json:"description"`
		PdfPath       string  `json:"pdf_path"`
		PublicToken   string  `json:"public_token"`
		ReferenceType string  `json:"reference_type"`
	}
	if err := resp.DecodeJSON(&raw); err != nil {
		h.log.Warn("failed to decode treasury invoices", zap.Error(err))
		return []invoiceRow{}
	}
	rows := make([]invoiceRow, 0, len(raw))
	for _, inv := range raw {
		date := inv.CreatedAt
		if t, err := time.Parse(time.RFC3339, inv.CreatedAt); err == nil {
			date = t.Format("2006-01-02T15:04:05Z")
		}
		paid := inv.Amount - inv.AmountDue
		row := invoiceRow{
			ID: inv.InvoiceNumber, Date: date, Amount: inv.Amount, AmountPaid: &paid,
			Currency: inv.Currency, Status: inv.Status, Description: inv.Description,
			Kind: invoiceKind(inv.ReferenceType),
		}
		if inv.PdfPath != "" && h.treasuryAPIBase != "" {
			row.PdfURL = h.treasuryAPIBase + inv.PdfPath
		}
		if inv.AmountDue > 0 && inv.PublicToken != "" && h.treasuryUIBase != "" {
			row.PayURL = h.treasuryUIBase + "/i/" + inv.PublicToken
		}
		rows = append(rows, row)
	}
	return rows
}

// authoritativeInvoice is the subset of a treasury invoice the billing page trusts as the
// source of truth for the subscription invoice row.
type authoritativeInvoice struct {
	Status     string
	Amount     float64
	Currency   string
	AmountPaid *float64
}

// fetchSubscriptionInvoice returns the authoritative invoice (status + amount + currency)
// for a platform-owned subscription invoice, fetched by id from treasury S2S. Subscription
// invoices are issued by the platform tenant, so they aren't in the billed tenant's own list —
// this resolves them directly. Returns (_, false) when it can't be determined so callers fall
// back to the local sub-status heuristic / stored markers.
func (h *BillingHandler) fetchSubscriptionInvoice(ctx context.Context, invoiceID string) (authoritativeInvoice, bool) {
	if h.treasuryClient == nil || h.platformTenantID == "" || invoiceID == "" {
		return authoritativeInvoice{}, false
	}
	headers := map[string]string{}
	if h.serviceKey != "" {
		headers["X-API-Key"] = h.serviceKey
	}
	resp, err := h.treasuryClient.Get(ctx, fmt.Sprintf("/api/v1/s2s/%s/invoices/%s", h.platformTenantID, invoiceID), headers)
	if err != nil || !resp.IsSuccess() {
		return authoritativeInvoice{}, false
	}
	// total_amount is a decimal serialized as a JSON string (e.g. "2500") or number — json.Number handles both.
	var inv struct {
		Status        string       `json:"status"`
		PaymentStatus string       `json:"payment_status"`
		TotalAmount   json.Number  `json:"total_amount"`
		AmountPaid    *json.Number `json:"amount_paid"`
		Currency      string       `json:"currency"`
	}
	if err := resp.DecodeJSON(&inv); err != nil {
		return authoritativeInvoice{}, false
	}
	amount, _ := inv.TotalAmount.Float64()
	out := authoritativeInvoice{Amount: amount, Currency: inv.Currency}
	if inv.AmountPaid != nil {
		if paid, err := inv.AmountPaid.Float64(); err == nil {
			out.AmountPaid = &paid
		}
	}
	switch {
	case inv.Status == "paid" || inv.PaymentStatus == "paid":
		out.Status = "paid"
	case inv.PaymentStatus == "partial":
		out.Status = "partial"
	case inv.Status == "void" || inv.Status == "cancelled":
		out.Status = "void"
	default:
		out.Status = "pending"
	}
	return out, true
}

// ConfirmPaymentMethod godoc
// @Summary Confirm payment method after card setup
// @Description Called after successful card_setup payment. Reads the authorization_code from the
// treasury intent metadata and persists it to the subscription for auto-renewal.
// @Tags Billing
// @Accept json
// @Produce json
// @Security BearerAuth
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} map[string]string
// @Router /subscription/payment-method/confirm [post]
func (h *BillingHandler) ConfirmPaymentMethod(w http.ResponseWriter, r *http.Request) {
	tenantIDStr := resolveTenantID(r)
	if tenantIDStr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id required"})
		return
	}
	tenantID, err := uuid.Parse(tenantIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}

	var body struct {
		IntentID string `json:"intent_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.IntentID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "intent_id required"})
		return
	}

	if h.treasuryClient == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "treasury client not configured"})
		return
	}

	headers := map[string]string{}
	if h.serviceKey != "" {
		headers["X-API-Key"] = h.serviceKey
	}

	// Fetch the intent from treasury to extract the auth code saved during verify.
	resp, err := h.treasuryClient.Get(r.Context(),
		fmt.Sprintf("/api/v1/s2s/%s/payments/intents/%s", tenantIDStr, body.IntentID), headers)
	if err != nil || !resp.IsSuccess() {
		h.log.Warn("failed to fetch intent from treasury for card confirm",
			zap.String("tenant_id", tenantIDStr), zap.String("intent_id", body.IntentID))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "could not fetch intent from treasury"})
		return
	}

	var intentResp struct {
		Metadata map[string]any `json:"metadata"`
	}
	if err := resp.DecodeJSON(&intentResp); err != nil || intentResp.Metadata == nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": "no_card_data"})
		return
	}

	authCode, _ := intentResp.Metadata["paystack_auth_code"].(string)
	if authCode == "" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "no_card_data"})
		return
	}

	cardType, _ := intentResp.Metadata["card_type"].(string)
	last4, _ := intentResp.Metadata["card_last4"].(string)
	expMonth, _ := intentResp.Metadata["card_exp_month"].(string)
	expYear, _ := intentResp.Metadata["card_exp_year"].(string)

	sub, err := h.client.TenantSubscription.Query().
		Where(tenantsubscription.TenantIDEQ(tenantID)).
		Only(r.Context())
	if err != nil {
		h.log.Warn("no subscription found for card confirm", zap.String("tenant_id", tenantIDStr))
		writeJSON(w, http.StatusOK, map[string]string{"status": "no_subscription"})
		return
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

	if _, err := h.client.TenantSubscription.UpdateOneID(sub.ID).SetMetadata(meta).Save(r.Context()); err != nil {
		h.log.Error("failed to save card authorization", zap.String("tenant_id", tenantIDStr), zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save payment method"})
		return
	}

	h.log.Info("payment method confirmed and saved", zap.String("tenant_id", tenantIDStr), zap.String("last4", last4))
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "saved",
		"payment_method": map[string]any{
			"type":        "card",
			"brand":       cardType,
			"last4":       last4,
			"expiryMonth": expMonth,
			"expiryYear":  expYear,
		},
	})
}

// SetupPaymentMethod godoc
// @Summary Setup payment method for auto-renewal
// @Description Creates a Paystack payment intent so the tenant can register a card for subscription auto-renewal
// @Tags Billing
// @Produce json
// @Security BearerAuth
// @Success 201 {object} map[string]interface{}
// @Failure 400 {object} map[string]string
// @Failure 503 {object} map[string]string
// @Router /subscription/payment-method/setup [post]
func (h *BillingHandler) SetupPaymentMethod(w http.ResponseWriter, r *http.Request) {
	if h.treasuryClient == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "treasury client not configured"})
		return
	}

	tenantIDStr := resolveTenantID(r)
	if tenantIDStr == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id required"})
		return
	}
	tenantID, err := uuid.Parse(tenantIDStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}

	// Read optional billing_email from request body (takes highest priority).
	var body struct {
		BillingEmail string `json:"billing_email"`
		BillingName  string `json:"billing_name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	// Look up subscription to get billing details
	sub, err := h.client.TenantSubscription.Query().
		Where(tenantsubscription.TenantIDEQ(tenantID)).
		WithPlan().
		Only(r.Context())
	if err != nil && !ent.IsNotFound(err) {
		h.log.Error("failed to fetch subscription for card setup", zap.String("tenant_id", tenantIDStr), zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}

	currency := "KES"
	planCode := "unknown"

	// Email resolution priority:
	// 1. billing_email from request body (explicitly submitted by frontend)
	// 2. billing_email stored in subscription metadata
	// 3. JWT claims email
	customerEmail := body.BillingEmail
	// The admin's name, if the frontend or the subscription metadata carries one.
	billingName := strings.TrimSpace(body.BillingName)

	if sub != nil {
		if billingName == "" && sub.Metadata != nil {
			if bn, ok := sub.Metadata["billing_name"].(string); ok {
				billingName = strings.TrimSpace(bn)
			}
		}
		if sub.Edges.Plan != nil {
			currency = sub.Edges.Plan.Currency
			planCode = sub.Edges.Plan.PlanCode
		}
		if customerEmail == "" && sub.Metadata != nil {
			if be, ok := sub.Metadata["billing_email"].(string); ok && be != "" {
				customerEmail = be
			}
		}
	}
	if customerEmail == "" {
		if claims, ok := authclient.ClaimsFromContext(r.Context()); ok && claims.Email != "" {
			customerEmail = claims.Email
		}
	}
	if customerEmail == "" {
		customerEmail = tenantIDStr + "@subscriptions.internal"
	}

	headers := map[string]string{}
	if h.serviceKey != "" {
		headers["X-API-Key"] = h.serviceKey
	}

	// File the tenant admin as a customer contact in the platform CRM so the card-setup
	// intent is linked. Non-fatal: if marketflow is unavailable the intent is still created
	// without a CRM link.
	var crmContactID string
	if h.marketflowURL != "" && customerEmail != "" && !strings.HasSuffix(customerEmail, "@subscriptions.internal") {
		crmContactID = h.upsertCRMContactByEmail(r.Context(), customerEmail, billingName)
	}

	// Create a pending card-tokenisation intent via treasury S2S.
	// payment_method="pending" so treasury returns an initiate_url in treasury format
	// ({publicBase}/api/v1/pay/{tenantID}/intents/{intentID}/initiate). TreasuryPaymentModal
	// loads treasury-ui with this URL; treasury-ui then initiates Paystack and handles the
	// checkout UI. Treasury charges 1 KES to verify the card; it is automatically refunded
	// after authorization_code is captured — the same pattern used by Stripe, Anthropic, Cursor.
	intentReq := map[string]any{
		"reference_id":   fmt.Sprintf("card-setup-%s-%d", tenantIDStr[:8], time.Now().UnixMilli()),
		"reference_type": "card_setup",
		"payment_method": "pending",
		"currency":       currency,
		"amount":         5, // KES 5 verification charge (Paystack refund minimum); refunded automatically after card is tokenised
		"source_service": "subscriptions",
		"description":    "Card verification (KES 5 charged and refunded automatically after card is saved)",
		"customer_email": customerEmail,
		"metadata": map[string]any{
			"tenant_id": tenantIDStr,
			"plan_code": planCode,
			"purpose":   "card_setup",
		},
	}
	if crmContactID != "" {
		intentReq["crm_contact_id"] = crmContactID
	}

	resp, err := h.treasuryClient.Post(r.Context(), fmt.Sprintf("/api/v1/s2s/%s/payments/intents", tenantIDStr), intentReq, headers)
	if err != nil || !resp.IsSuccess() {
		h.log.Error("failed to create card setup intent", zap.String("tenant_id", tenantIDStr), zap.Error(err))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "failed to create payment intent"})
		return
	}

	var result struct {
		IntentID         string  `json:"intent_id"`
		InitiateURL      string  `json:"initiate_url"`
		AuthorizationURL *string `json:"authorization_url"`
		Status           string  `json:"status"`
	}
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		h.log.Error("failed to decode treasury response", zap.String("tenant_id", tenantIDStr), zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "invalid treasury response"})
		return
	}

	// Card intents return authorization_url (Paystack checkout); pending intents return initiate_url.
	// Always expose a single initiate_url to the frontend.
	initiateURL := result.InitiateURL
	if initiateURL == "" && result.AuthorizationURL != nil && *result.AuthorizationURL != "" {
		initiateURL = *result.AuthorizationURL
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"payment_intent_id": result.IntentID,
		"initiate_url":      initiateURL,
		"status":            result.Status,
	})
}

// splitContactName splits a full name into first and last name. With no name it falls back
// to the part of the email before the @ so the contact always has a first name.
func splitContactName(fullName, email string) (string, string) {
	fields := strings.Fields(fullName)
	if len(fields) == 0 {
		local, _, _ := strings.Cut(email, "@")
		return local, ""
	}
	return fields[0], strings.Join(fields[1:], " ")
}

// upsertCRMContactByEmail calls marketflow S2S to create-or-return a contact by email.
// The subscriber is filed under the platform tenant, because the subscriber is the platform
// owner's customer, not a contact of the subscribing tenant. Returns the contact UUID string
// on success; returns "" on any error (non-fatal).
func (h *BillingHandler) upsertCRMContactByEmail(ctx context.Context, email, fullName string) string {
	if h.marketflowURL == "" || h.platformTenantID == "" || email == "" {
		return ""
	}
	firstName, lastName := splitContactName(fullName, email)
	body, _ := json.Marshal(map[string]any{
		"tenant_id":  h.platformTenantID,
		"email":      email,
		"first_name": firstName,
		"last_name":  lastName,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		h.marketflowURL+"/api/v1/internal/contacts/upsert",
		bytes.NewReader(body),
	)
	if err != nil {
		h.log.Warn("crm upsert request build failed", zap.Error(err))
		return ""
	}
	req.Header.Set("Content-Type", "application/json")
	if h.serviceKey != "" {
		req.Header.Set("X-API-Key", h.serviceKey)
	}
	resp, err := s2sHTTPClient.Do(req)
	if err != nil {
		h.log.Warn("crm upsert call failed", zap.String("email", email), zap.Error(err))
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		h.log.Warn("crm upsert non-200", zap.Int("status", resp.StatusCode))
		return ""
	}
	var result struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		h.log.Warn("crm upsert decode failed", zap.Error(err))
		return ""
	}
	return result.ID
}
