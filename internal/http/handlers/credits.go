package handlers

import (
	"encoding/json"
	"errors"
	"io"
	httpware "github.com/Bengo-Hub/httpware"
	"net/http"
	"strconv"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/credits"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// CreditsHandler exposes the shared credits engine: S2S spend and refund for services that send
// or meter (notifications-api, marketflow-ai), and tenant-facing balance, history and purchase.
type CreditsHandler struct {
	log         *zap.Logger
	svc         *credits.Service
	internalKey string
}

// NewCreditsHandler creates the handler. internalKey is INTERNAL_SERVICE_KEY.
func NewCreditsHandler(log *zap.Logger, svc *credits.Service, internalKey string) *CreditsHandler {
	return &CreditsHandler{log: log.Named("credits.handler"), svc: svc, internalKey: internalKey}
}

func (h *CreditsHandler) isService(r *http.Request) bool {
	return httpware.ValidServiceKey(r, h.internalKey)
}

type creditSpendRequest struct {
	TenantID      string `json:"tenant_id"`
	Units         int64  `json:"units"`
	Key           string `json:"key"`
	Description   string `json:"description"`
	PlatformScope bool   `json:"platform_scope"`
	// BoughtFirst spends bought units before the plan allowance (media and premium models).
	BoughtFirst bool `json:"bought_first"`
	// AllowOwed applies the short balance rule (decision 267): finished work that costs more than
	// the balance takes it to 0 and the answer's owed field is the rest, settled by the next
	// purchase or grant. AI credits only; ignored for the other services.
	AllowOwed bool `json:"allow_owed"`
}

// Consume godoc
// @Summary Spend credit units for one send (S2S)
// @Description Spends units in order: a live legacy allowance, the bundle balance, then overage (SMS, or WhatsApp while a legacy tier runs) up to the platform cap. A WhatsApp send names its category service and spends only that wallet. AI credits with allow_owed (finished work only) take the balance to 0 and record the rest as owed (decision 267); the answer's owed field says how much, and the next purchase or grant settles it first. Idempotent per key. Answers 200 with allowed=false and a reason when refused, so callers can tell a refusal from a failure (5xx) and never send free on a failure.
// @Tags Credits
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param service path string true "sms, whatsapp_marketing, whatsapp_utility, whatsapp_authentication, whatsapp_service or ai_credits (whatsapp is an alias of whatsapp_utility)"
// @Param request body creditSpendRequest true "Spend request"
// @Success 200 {object} map[string]any
// @Router /s2s/credits/{service}/consume [post]
func (h *CreditsHandler) Consume(w http.ResponseWriter, r *http.Request) {
	if !h.isService(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "service key required"})
		return
	}
	var req creditSpendRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	tenantID, err := uuid.Parse(req.TenantID)
	if err != nil || req.Units < 0 || req.Key == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id, key and a non-negative units value are required"})
		return
	}
	dec, err := h.svc.Consume(r.Context(), credits.ConsumeInput{
		TenantID: tenantID, Service: chi.URLParam(r, "service"), Units: req.Units, Key: req.Key,
		Description: req.Description, PlatformScope: req.PlatformScope, BoughtFirst: req.BoughtFirst,
		AllowOwed: req.AllowOwed,
	})
	if err != nil {
		h.log.Error("credits consume failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "credit check failed"})
		return
	}
	writeJSON(w, http.StatusOK, dec)
}

type creditRefundRequest struct {
	TenantID   string `json:"tenant_id"`
	ConsumeKey string `json:"consume_key"`
	RefundKey  string `json:"refund_key"`
}

// Refund godoc
// @Summary Reverse a spend (S2S)
// @Description Restores the units and overage taken under consume_key, for example when the provider rejected the message. Idempotent per refund_key.
// @Tags Credits
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param service path string true "sms, whatsapp_marketing, whatsapp_utility, whatsapp_authentication, whatsapp_service or ai_credits (whatsapp is an alias of whatsapp_utility)"
// @Param request body creditRefundRequest true "Refund request"
// @Success 200 {object} map[string]any
// @Router /s2s/credits/{service}/refund [post]
func (h *CreditsHandler) Refund(w http.ResponseWriter, r *http.Request) {
	if !h.isService(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "service key required"})
		return
	}
	var req creditRefundRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	tenantID, err := uuid.Parse(req.TenantID)
	if err != nil || req.ConsumeKey == "" || req.RefundKey == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id, consume_key and refund_key are required"})
		return
	}
	res, err := h.svc.Refund(r.Context(), tenantID, chi.URLParam(r, "service"), req.ConsumeKey, req.RefundKey)
	if err != nil {
		h.log.Error("credits refund failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "refund failed"})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *CreditsHandler) tenant(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(resolveOwnTenantID(r))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id required"})
		return uuid.Nil, false
	}
	return id, true
}

// Catalog godoc
// @Summary Price list for SMS, WhatsApp and AI credits
// @Description Bundle sizes and the per-message price of each service. WhatsApp is four category services, each with a plain name and explanation. Public, no tenant state.
// @Tags Credits
// @Produce json
// @Success 200 {object} map[string]any
// @Router /credits/catalog [get]
func (h *CreditsHandler) Catalog(w http.ResponseWriter, r *http.Request) {
	// currency is the one all prices in the list are in (billing.CreditCurrency).
	writeJSON(w, http.StatusOK, map[string]any{"services": h.svc.PlatformCatalog(r.Context()), "currency": billing.CreditCurrency})
}

// List godoc
// @Summary Credit balances for the acting tenant
// @Description Bundle units, plan allowance, owed overage against the cap, owed AI credits (owed_units, decision 267) and what can be bought, for every credit service; purchase_issues lists paid purchases whose grant is being retried or gave up.
// @Tags Credits
// @Produce json
// @Security BearerAuth
// @Success 200 {object} map[string]any
// @Router /credits [get]
func (h *CreditsHandler) List(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	snaps, err := h.svc.Snapshots(r.Context(), tenantID)
	if err != nil {
		h.log.Error("credits snapshot failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load credits"})
		return
	}
	// Paid purchases whose grant is being retried or gave up (credits/reconcile.go). A read failure
	// leaves them out; the balances still load.
	issues, err := h.svc.PurchaseIssues(r.Context(), tenantID)
	if err != nil {
		h.log.Warn("credit purchase issues not read", zap.Error(err))
	}
	if issues == nil {
		issues = []credits.PurchaseIssue{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": snaps, "purchase_issues": issues})
}

// Transactions godoc
// @Summary Credit history of a service (bought units and the plan allowance)
// @Tags Credits
// @Produce json
// @Security BearerAuth
// @Param service path string true "sms, whatsapp_marketing, whatsapp_utility, whatsapp_authentication, whatsapp_service or ai_credits (whatsapp is an alias of whatsapp_utility)"
// @Param limit query int false "Default 50, max 200"
// @Param offset query int false "Rows to skip"
// @Success 200 {object} map[string]any
// @Router /credits/{service}/transactions [get]
func (h *CreditsHandler) Transactions(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	spec, found := billing.LookupMeteredService(chi.URLParam(r, "service"))
	if !found || (spec.ProductCode == "" && spec.PlanQuotaKey == "") {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown service"})
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	// The allowance wallet is listed too, so a spend paid from the plan's credits shows.
	entries, total, err := h.svc.Wallets().ListServiceTransactions(r.Context(), tenantID, spec.BundleTag, spec.QuotaTag, limit, offset)
	if err != nil {
		h.log.Error("credits transactions failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load history"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": entries, "total": total, "limit": limit, "offset": offset})
}

type creditPurchaseRequest struct {
	Kind      string `json:"kind"`
	Code      string `json:"code"`
	ReturnURL string `json:"return_url,omitempty"`
}

// Purchase godoc
// @Summary Buy a bundle or monthly plan
// @Description Creates a Treasury payment intent. Units or the plan are granted once payment succeeds. Prices come from the registry, never from the request.
// @Tags Credits
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param service path string true "sms, whatsapp_marketing, whatsapp_utility, whatsapp_authentication, whatsapp_service or ai_credits (whatsapp is an alias of whatsapp_utility)"
// @Param request body creditPurchaseRequest true "Purchase request"
// @Success 200 {object} map[string]any
// @Router /credits/{service}/purchase [post]
func (h *CreditsHandler) Purchase(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req creditPurchaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	intent, err := h.svc.InitiatePurchase(r.Context(), credits.PurchaseInput{
		TenantID: tenantID, Service: chi.URLParam(r, "service"),
		Kind: credits.PurchaseKind(req.Kind), Code: req.Code, ReturnURL: req.ReturnURL,
	})
	if err != nil {
		writePurchaseError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, intent)
}

// ConfirmPurchase godoc
// @Summary Grant a paid credit purchase now
// @Description Called by the page that took the payment once Treasury reports it paid, so the units are in the balance before the page reloads it. Treasury is asked for the intent's status, so nothing is granted for an unpaid intent; the grant is keyed by intent, so the treasury.payment.succeeded event granting the same purchase changes nothing. 202 with status pending while the payment is still open.
// @Tags Credits
// @Produce json
// @Security BearerAuth
// @Param intent_id path string true "Treasury payment intent id returned by the purchase"
// @Success 200 {object} map[string]any
// @Success 202 {object} map[string]any
// @Router /credits/purchases/{intent_id}/confirm [post]
func (h *CreditsHandler) ConfirmPurchase(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	intentID, err := uuid.Parse(chi.URLParam(r, "intent_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid intent id"})
		return
	}
	if err := h.svc.FulfilIntent(r.Context(), tenantID, intentID); err != nil {
		if !errors.Is(err, subscriptions.ErrIntentNotSettled) {
			h.log.Warn("credit purchase confirm failed", zap.String("tenant_id", tenantID.String()),
				zap.String("intent_id", intentID.String()), zap.Error(err))
		}
		writeConfirmError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "granted", "intent_id": intentID.String()})
}

// writeConfirmError answers a confirm that granted nothing: 202 pending while the payment can still
// go through (the page asks again), 409 for an intent that will never grant (failed, another kind
// of payment, paid short).
func writeConfirmError(w http.ResponseWriter, err error) {
	if errors.Is(err, subscriptions.ErrIntentNotSettled) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	writeJSON(w, http.StatusConflict, map[string]string{"status": "refused", "error": "this payment did not buy credits"})
}

type creditMixPurchaseRequest struct {
	Lines     []credits.MixLine `json:"lines"`
	ReturnURL string            `json:"return_url"`
}

// PurchaseMix godoc
// @Summary Buy credits for several kinds of one group (the WhatsApp kinds) in one payment
// @Description Each line is a service and its credits (10 to 100,000), priced at that service's unit price; every line must belong to the same group. One Treasury intent; each line is granted when the payment succeeds.
// @Tags Credits
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body creditMixPurchaseRequest true "Split purchase"
// @Success 200 {object} map[string]any
// @Failure 400 {object} map[string]string
// @Router /credits/purchase-mix [post]
func (h *CreditsHandler) PurchaseMix(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req creditMixPurchaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	intent, err := h.svc.InitiateMixPurchase(r.Context(), tenantID, req.Lines, req.ReturnURL)
	if err != nil {
		writePurchaseError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, intent)
}

type creditS2SPurchaseRequest struct {
	TenantID  string `json:"tenant_id"`
	Code      string `json:"code"`
	Phone     string `json:"phone"`
	Source    string `json:"source"`
	SourceRef string `json:"source_ref,omitempty"`
}

// S2SPurchase godoc
// @Summary Buy a credit bundle with an M-Pesa prompt to a phone (S2S)
// @Description For a service acting on a person's explicit tap (MarketFlow's WhatsApp "Buy credits" button). Bundles only; the price comes from the registry; the intent is platform-billed (credit_purchase) and Treasury sends the M-Pesa prompt to the phone at once. Units are granted when Treasury reports the payment, exactly like a portal purchase. Never call it without the person's confirmation.
// @Tags Credits
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param service path string true "ai_credits (or another credit service)"
// @Param request body creditS2SPurchaseRequest true "Purchase request"
// @Success 200 {object} map[string]any
// @Router /s2s/credits/{service}/purchase [post]
func (h *CreditsHandler) S2SPurchase(w http.ResponseWriter, r *http.Request) {
	if !h.isService(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "service key required"})
		return
	}
	var req creditS2SPurchaseRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	tenantID, err := uuid.Parse(req.TenantID)
	phone, phoneOK := credits.NormalizeKenyanPhone(req.Phone)
	if err != nil || req.Code == "" || !phoneOK || req.Source == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id, code, source and a Kenyan mobile phone are required"})
		return
	}
	intent, err := h.svc.InitiatePurchase(r.Context(), credits.PurchaseInput{
		TenantID: tenantID, Service: chi.URLParam(r, "service"), Kind: credits.KindBundle, Code: req.Code,
		Phone: phone, Source: req.Source, SourceRef: req.SourceRef,
	})
	if err != nil {
		writePurchaseError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, intent)
}

type creditAdminGrantRequest struct {
	Units  int64  `json:"units"`
	Reason string `json:"reason"`
	Key    string `json:"key"`
}

// AdminGrant godoc
// @Summary Add credit units to a tenant without a payment
// @Tags Credits
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Param service path string true "sms, whatsapp_marketing, whatsapp_utility, whatsapp_authentication, whatsapp_service or ai_credits (whatsapp is an alias of whatsapp_utility)"
// @Param request body creditAdminGrantRequest true "Grant request"
// @Success 200 {object} map[string]any
// @Router /admin/tenants/{tenant_id}/credits/{service}/grant [post]
func (h *CreditsHandler) AdminGrant(w http.ResponseWriter, r *http.Request) {
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenant_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}
	var req creditAdminGrantRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Units <= 0 || req.Reason == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a positive units value and a reason are required"})
		return
	}
	bal, applied, err := h.svc.AdminGrant(r.Context(), tenantID, chi.URLParam(r, "service"), req.Units, req.Reason, req.Key)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"balance": bal, "applied": applied})
}

// adminPurchaseIssue is a stuck purchase as the platform admin sees it: with the last error, which
// the tenant's own list leaves out because it can name internal services.
type adminPurchaseIssue struct {
	credits.PurchaseIssue
	LastError string `json:"last_error"`
}

// AdminPurchaseIssues godoc
// @Summary A tenant's paid credit purchases whose grant is being retried or gave up
// @Description For the platform admin's tenant page, oldest first, each with its attempts and the last error (support only). Grant one with POST /admin/tenants/{tenant_id}/credits/purchases/{intent_id}/grant.
// @Tags Credits
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Success 200 {object} map[string]any
// @Router /admin/tenants/{tenant_id}/credits/purchases [get]
func (h *CreditsHandler) AdminPurchaseIssues(w http.ResponseWriter, r *http.Request) {
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenant_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id"})
		return
	}
	issues, err := h.svc.PurchaseIssues(r.Context(), tenantID)
	if err != nil {
		h.log.Error("credit purchase issues not read", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load the purchases"})
		return
	}
	out := make([]adminPurchaseIssue, 0, len(issues))
	for _, is := range issues {
		out = append(out, adminPurchaseIssue{PurchaseIssue: is, LastError: is.LastError})
	}
	writeJSON(w, http.StatusOK, map[string]any{"purchases": out})
}

// AdminGrantPurchase godoc
// @Summary Grant a paid credit purchase whose automatic grant failed
// @Description For a purchase the reconcile job gave up on. Treasury is asked for the payment, so only a paid credit purchase grants, and the units are keyed by the payment: a repeated call or a later confirm adds nothing. It clears the purchase from the tenant's purchase_issues. Use it instead of adding units by hand, which a later confirm would add again. 409 with the reason when nothing was granted.
// @Tags Credits
// @Produce json
// @Security BearerAuth
// @Param tenant_id path string true "Tenant UUID"
// @Param intent_id path string true "Treasury payment intent id, as in the alert"
// @Success 200 {object} map[string]any
// @Failure 409 {object} map[string]any
// @Router /admin/tenants/{tenant_id}/credits/purchases/{intent_id}/grant [post]
func (h *CreditsHandler) AdminGrantPurchase(w http.ResponseWriter, r *http.Request) {
	tenantID, terr := uuid.Parse(chi.URLParam(r, "tenant_id"))
	intentID, ierr := uuid.Parse(chi.URLParam(r, "intent_id"))
	if terr != nil || ierr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tenant_id or intent id"})
		return
	}
	by := ""
	if claims, ok := authclient.ClaimsFromContext(r.Context()); ok && claims != nil {
		by = claims.Subject
	}
	fields := []zap.Field{zap.String("tenant_id", tenantID.String()), zap.String("intent_id", intentID.String()), zap.String("by", by)}
	if err := h.svc.FulfilIntent(r.Context(), tenantID, intentID); err != nil {
		h.log.Warn("platform admin could not grant a credit purchase", append(fields, zap.Error(err))...)
		writeJSON(w, http.StatusConflict, map[string]string{"status": "not_granted", "error": err.Error()})
		return
	}
	h.log.Info("platform admin granted a credit purchase", fields...)
	writeJSON(w, http.StatusOK, map[string]string{"status": "granted", "intent_id": intentID.String()})
}

// Check godoc
// @Summary Would this send be allowed (S2S, records nothing)
// @Tags Credits
// @Produce json
// @Security ApiKeyAuth
// @Param service path string true "sms, whatsapp_marketing, whatsapp_utility, whatsapp_authentication, whatsapp_service or ai_credits (whatsapp is an alias of whatsapp_utility)"
// @Param tenant_id query string true "Tenant UUID"
// @Param units query int true "Units the send would use"
// @Param platform_scope query bool false "Platform-owned send, never billed"
// @Success 200 {object} map[string]any
// @Router /s2s/credits/{service}/check [get]
func (h *CreditsHandler) Check(w http.ResponseWriter, r *http.Request) {
	if !h.isService(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "service key required"})
		return
	}
	tenantID, err := uuid.Parse(r.URL.Query().Get("tenant_id"))
	units, uerr := strconv.ParseInt(r.URL.Query().Get("units"), 10, 64)
	if err != nil || uerr != nil || units < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tenant_id and a non-negative units value are required"})
		return
	}
	dec, err := h.svc.Check(r.Context(), tenantID, chi.URLParam(r, "service"), units, r.URL.Query().Get("platform_scope") == "true")
	if err != nil {
		h.log.Error("credits check failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "credit check failed"})
		return
	}
	writeJSON(w, http.StatusOK, dec)
}

// Holders godoc
// @Summary Tenants with credits left for a service (S2S)
// @Description For notifications-api, which gives people on the shared WhatsApp number to the businesses that can answer, in turn. A WhatsApp category counts credits of every category. Ask check before relying on one tenant.
// @Tags Credits
// @Produce json
// @Security ApiKeyAuth
// @Param service path string true "sms, whatsapp_marketing, whatsapp_utility, whatsapp_authentication, whatsapp_service or ai_credits"
// @Success 200 {object} map[string][]string
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Router /s2s/credits/{service}/holders [get]
func (h *CreditsHandler) Holders(w http.ResponseWriter, r *http.Request) {
	if !h.isService(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "service key required"})
		return
	}
	ids, err := h.svc.Holders(r.Context(), chi.URLParam(r, "service"))
	if errors.Is(err, credits.ErrUnknownService) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		h.log.Error("credit holders failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list credit holders"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tenant_ids": ids})
}

// WhatsAppUsage godoc
// @Summary WhatsApp credits bought and spent per tenant and category (S2S)
// @Description For notifications-api's platform cost report: per tenant and WhatsApp credit wallet, credits bought and the KES paid for them, credits spent net of refunds, overage KES and an estimate of the revenue the spent credits earned, for whole UTC days from and to (inclusive, at most 366 days). The retired tiers' shared allowance is its own line (whatsapp_quota).
// @Tags Credits
// @Produce json
// @Security ApiKeyAuth
// @Param from query string true "First day, YYYY-MM-DD (UTC)"
// @Param to query string true "Last day, YYYY-MM-DD (UTC)"
// @Success 200 {object} credits.WhatsAppUsage
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Router /s2s/credits/whatsapp-usage [get]
func (h *CreditsHandler) WhatsAppUsage(w http.ResponseWriter, r *http.Request) {
	if !h.isService(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "service key required"})
		return
	}
	rng, err := credits.ParseWhatsAppUsageRange(r.URL.Query().Get("from"), r.URL.Query().Get("to"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	out, err := h.svc.WhatsAppUsage(r.Context(), rng)
	if err != nil {
		h.log.Error("whatsapp usage failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load WhatsApp usage"})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type creditImportRequest struct {
	DryRun bool                   `json:"dry_run"`
	Items  []credits.LegacyWallet `json:"items"`
}

// Import godoc
// @Summary Move legacy notifications balances into the credits ledger (S2S)
// @Description Additive and idempotent. With dry_run it reports without writing.
// @Tags Credits
// @Accept json
// @Produce json
// @Security ApiKeyAuth
// @Param request body creditImportRequest true "Import request"
// @Success 200 {object} map[string]any
// @Router /s2s/credits/import [post]
func (h *CreditsHandler) Import(w http.ResponseWriter, r *http.Request) {
	if !h.isService(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "service key required"})
		return
	}
	var req creditImportRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Items) == 0 || len(req.Items) > 500 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "between 1 and 500 items are required"})
		return
	}
	results := make([]credits.ImportResult, 0, len(req.Items))
	for _, it := range req.Items {
		res, err := h.svc.ImportLegacy(r.Context(), it, req.DryRun)
		if err != nil {
			h.log.Error("credits import failed", zap.String("tenant_id", it.TenantID.String()), zap.Error(err))
			res.Skipped = "error: " + err.Error()
		}
		results = append(results, res)
	}
	writeJSON(w, http.StatusOK, map[string]any{"dry_run": req.DryRun, "results": results})
}

type creditAutoRenewRequest struct {
	AutoRenew bool `json:"auto_renew"`
}

// SetAutoRenew godoc
// @Summary Turn monthly plan renewal on or off
// @Description Turning it off keeps the plan until the end of the paid period and stops it appearing on the next invoice. The WhatsApp tiers are retired: they can be switched off but never back on.
// @Tags Credits
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param service path string true "whatsapp"
// @Param request body creditAutoRenewRequest true "Renewal choice"
// @Success 200 {object} map[string]any
// @Router /credits/{service}/auto-renew [post]
func (h *CreditsHandler) SetAutoRenew(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req creditAutoRenewRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	if err := h.svc.SetTierAutoRenew(r.Context(), tenantID, chi.URLParam(r, "service"), req.AutoRenew); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"auto_renew": req.AutoRenew})
}

type creditAutoTopupRequest struct {
	Enabled         bool     `json:"enabled"`
	Threshold       int64    `json:"threshold"`
	BundleCode      string   `json:"bundle_code"`
	MonthlyLimitKES *float64 `json:"monthly_limit_kes,omitempty"`
}

// GetAutoTopup godoc
// @Summary Auto top-up setting for a service
// @Tags Credits
// @Produce json
// @Security BearerAuth
// @Param service path string true "sms or a WhatsApp category service (whatsapp_marketing, whatsapp_utility, whatsapp_authentication, whatsapp_service)"
// @Success 200 {object} credits.AutoTopup
// @Router /credits/{service}/auto-topup [get]
func (h *CreditsHandler) GetAutoTopup(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	a, err := h.svc.GetAutoTopup(r.Context(), tenantID, chi.URLParam(r, "service"))
	if err != nil {
		h.autoTopupError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// SetAutoTopup godoc
// @Summary Turn auto top-up on or off
// @Description Buys the chosen bundle with the saved card when the bundle balance falls below the threshold. At most one purchase per service per day, never above the monthly limit (default KES 5000). A declined card switches it off and notifies the tenant admin.
// @Tags Credits
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param service path string true "sms or a WhatsApp category service (whatsapp_marketing, whatsapp_utility, whatsapp_authentication, whatsapp_service)"
// @Param request body creditAutoTopupRequest true "Auto top-up setting"
// @Success 200 {object} credits.AutoTopup
// @Router /credits/{service}/auto-topup [put]
func (h *CreditsHandler) SetAutoTopup(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req creditAutoTopupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	a, err := h.svc.SetAutoTopup(r.Context(), tenantID, chi.URLParam(r, "service"), credits.AutoTopupInput{
		Enabled: req.Enabled, Threshold: req.Threshold, BundleCode: req.BundleCode, MonthlyLimitKES: req.MonthlyLimitKES,
	})
	if err != nil {
		h.autoTopupError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// GetAlertSettings godoc
// @Summary The tenant's low-balance alert lines and the platform default they inherit
// @Description low_balance_units is the credits left on a bought bundle (WhatsApp, SMS) when the running-low email and WhatsApp go; low_balance_ratio is the share of a recurring allowance (AI credits). ratio_custom and units_custom say whether the tenant set its own.
// @Tags Credits
// @Produce json
// @Security BearerAuth
// @Success 200 {object} credits.AlertSettings
// @Router /credits/alert-settings [get]
func (h *CreditsHandler) GetAlertSettings(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	out, err := h.svc.TenantAlertSettings(r.Context(), tenantID)
	if err != nil {
		h.log.Error("alert settings read failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "alert settings could not be loaded"})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// SetAlertSettings godoc
// @Summary Set the tenant's own low-balance alert lines, or go back to the platform default
// @Description Send low_balance_units (0 to 1,000,000; 0 means only when empty) and/or low_balance_ratio (0.01 to 0.9), or inherit=true to drop the tenant's own values.
// @Tags Credits
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body credits.AlertSettingsInput true "Alert lines"
// @Success 200 {object} credits.AlertSettings
// @Failure 400 {object} map[string]string
// @Router /credits/alert-settings [put]
func (h *CreditsHandler) SetAlertSettings(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	var req credits.AlertSettingsInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	out, err := h.svc.SetTenantAlertSettings(r.Context(), tenantID, req)
	if errors.Is(err, credits.ErrAlertSettings) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		h.log.Error("alert settings update failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "alert settings could not be saved"})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *CreditsHandler) autoTopupError(w http.ResponseWriter, err error) {
	if errors.Is(err, credits.ErrAutoTopup) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	h.log.Error("auto top-up failed", zap.Error(err))
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "auto top-up could not be saved"})
}

// AdminTenants godoc
// @Summary Tenants holding a messaging or AI credit position (platform owner)
// @Description One row per tenant with a wallet, activation or overage for the service: plan, bundle balance, tier and renewal, pending overage against the cap, units used this UTC month and last activity. Sorted by last activity.
// @Tags Credits
// @Produce json
// @Security BearerAuth
// @Param service query string true "sms, whatsapp or ai_credits"
// @Param q query string false "Search tenant name or slug"
// @Param status query string false "active, capped, not_activated or exempt"
// @Param limit query int false "Default 25, max 100"
// @Param offset query int false "Rows to skip"
// @Success 200 {object} credits.AdminTenantPage
// @Failure 400 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /admin/credits/tenants [get]
func (h *CreditsHandler) AdminTenants(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	page, err := h.svc.ListTenants(r.Context(), credits.AdminListParams{
		Service: q.Get("service"), Q: q.Get("q"), Status: q.Get("status"), Limit: limit, Offset: offset,
	})
	if err != nil {
		if errors.Is(err, credits.ErrInvalidAdminQuery) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		h.log.Error("credits admin tenants failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load tenants"})
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// AdminOverview godoc
// @Summary Platform totals per credit service (platform owner)
// @Description For each service: tenants activated, units sold and consumed this UTC month, bundle revenue this month, overage accrued this month, overage still unpaid, and tenants at or over the cap.
// @Tags Credits
// @Produce json
// @Security BearerAuth
// @Success 200 {object} credits.AdminOverview
// @Failure 403 {object} map[string]string
// @Router /admin/credits/overview [get]
func (h *CreditsHandler) AdminOverview(w http.ResponseWriter, r *http.Request) {
	out, err := h.svc.Overview(r.Context())
	if err != nil {
		h.log.Error("credits admin overview failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load overview"})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// AdminGetSettings godoc
// @Summary Platform messaging settings (platform owner)
// @Tags Credits
// @Produce json
// @Security BearerAuth
// @Success 200 {object} credits.AdminSettings
// @Failure 403 {object} map[string]string
// @Router /admin/credits/settings [get]
func (h *CreditsHandler) AdminGetSettings(w http.ResponseWriter, r *http.Request) {
	out, err := h.svc.Settings(r.Context())
	if err != nil {
		h.log.Error("credits admin settings failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load settings"})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type creditAdminSettingsRequest struct {
	OverageCapKES   *float64 `json:"overage_cap_kes"`
	LowBalanceRatio *float64 `json:"low_balance_ratio"`
	LowBalanceUnits *int64   `json:"low_balance_units"`
	// Channels switch credit channels on or off for every business, e.g. {"sms": true} once an
	// SMS provider is fully configured. A business's own service_configs row overrides it.
	Channels map[string]bool `json:"channels"`
	// WhatsAppAutoConvert switches WhatsApp auto-convert for every business (on by default).
	WhatsAppAutoConvert *bool `json:"whatsapp_auto_convert"`
}

// AdminPutSettings godoc
// @Summary Change platform messaging settings (platform owner)
// @Description overage_cap_kes is the most unpaid overage in KES a tenant can run up before SMS and WhatsApp sends pause. 0 means no cap, the maximum is 1,000,000, two decimal places at most. Takes effect immediately on the serving replica and within one minute on the others. low_balance_ratio (0.01 to 0.9) and low_balance_units (0 to 1,000,000) are the platform default low-balance alert lines every tenant inherits. channels switches credit channels (sms, whatsapp, ai_credits) for every business; a channel that is off cannot be bought or used. SMS is off until set. whatsapp_auto_convert (default true) lets a WhatsApp send whose own category is empty take credits from the fullest other category at the price ratio. Send any one or more fields.
// @Tags Credits
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body creditAdminSettingsRequest true "Settings"
// @Success 200 {object} credits.AdminSettings
// @Failure 400 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /admin/credits/settings [put]
func (h *CreditsHandler) AdminPutSettings(w http.ResponseWriter, r *http.Request) {
	var req creditAdminSettingsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
		(req.OverageCapKES == nil && req.LowBalanceRatio == nil && req.LowBalanceUnits == nil && len(req.Channels) == 0 &&
			req.WhatsAppAutoConvert == nil) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "send overage_cap_kes, low_balance_ratio, low_balance_units, channels or whatsapp_auto_convert"})
		return
	}
	if req.OverageCapKES != nil {
		if err := credits.ValidateOverageCap(*req.OverageCapKES); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	if err := credits.ValidateAlertLine(req.LowBalanceRatio, req.LowBalanceUnits); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := credits.ValidateChannels(req.Channels); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(req.Channels) > 0 {
		if err := h.svc.SetPlatformChannels(r.Context(), req.Channels); err != nil {
			h.log.Error("credits admin channel update failed", zap.Error(err))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save settings"})
			return
		}
	}
	if req.WhatsAppAutoConvert != nil {
		if err := h.svc.SetPlatformAutoConvert(r.Context(), *req.WhatsAppAutoConvert); err != nil {
			h.log.Error("credits admin auto-convert update failed", zap.Error(err))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save settings"})
			return
		}
	}
	if req.LowBalanceRatio != nil || req.LowBalanceUnits != nil {
		if err := h.svc.SetPlatformAlertLine(r.Context(), req.LowBalanceRatio, req.LowBalanceUnits); err != nil {
			h.log.Error("credits admin alert line update failed", zap.Error(err))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save settings"})
			return
		}
	}
	var (
		out credits.AdminSettings
		err error
	)
	if req.OverageCapKES != nil {
		out, err = h.svc.SetOverageCap(r.Context(), *req.OverageCapKES)
	} else {
		out, err = h.svc.Settings(r.Context())
	}
	if err != nil {
		h.log.Error("credits admin settings update failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save settings"})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// AdminWhatsAppSpread godoc
// @Summary Spread WhatsApp credit value between categories (platform owner)
// @Description Per tenant, splits the total KES value of its WhatsApp credits by use in the last days (default 90), floors first: service_floor replies (20), authentication_floor sign-in codes (20), and promotions keep the larger of marketing_floor (50) and the busiest day of promotions. Moves are exact at the price ratio; what does not make a whole credit stays where it is. A dry run (the default) writes nothing; apply true writes the moves under key plus the tenant id, so a repeat moves nothing twice. tenant_id limits the run to one tenant.
// @Tags Credits
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body credits.SpreadParams false "Options"
// @Success 200 {object} credits.SpreadReport
// @Failure 400 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /admin/credits/whatsapp/spread [post]
func (h *CreditsHandler) AdminWhatsAppSpread(w http.ResponseWriter, r *http.Request) {
	var p credits.SpreadParams
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
			return
		}
	}
	rep, err := h.svc.SpreadWhatsApp(r.Context(), p)
	if err != nil {
		if errors.Is(err, credits.ErrInvalidAdminQuery) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		h.log.Error("whatsapp spread failed", zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "spread failed"})
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// Referrals godoc
// @Summary Gift a friend: the tenant's invite link code, terms, progress and invited businesses
// @Description Each side gets the reward once, when the invited business makes its first payment; an inviter is rewarded for at most invite_cap businesses. credit_value_kes is one credit's price in the smallest bundle.
// @Tags Credits
// @Produce json
// @Security BearerAuth
// @Success 200 {object} map[string]any
// @Router /credits/referrals [get]
func (h *CreditsHandler) Referrals(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenant(w, r)
	if !ok {
		return
	}
	sum, err := h.svc.ReferralSummary(r.Context(), tenantID)
	if err != nil {
		h.log.Error("referral summary failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load invitations"})
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

// writePurchaseError answers a refused purchase: 409 with code service_unavailable for a channel
// switched off at platform level (SMS until its provider is configured), 400 otherwise.
func writePurchaseError(w http.ResponseWriter, err error) {
	if errors.Is(err, credits.ErrServiceUnavailable) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": credits.ReasonServiceUnavailable})
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
}
