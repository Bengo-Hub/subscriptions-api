package credits

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/product"
	"github.com/bengobox/subscription-service/internal/ent/productsubscription"
	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// Treasury reference type for every credit purchase (bundle or tier).
const RefTypeCreditPurchase = "credit_purchase"

// PurchaseKind is what a tenant is buying.
type PurchaseKind string

const (
	KindBundle PurchaseKind = "bundle"
	KindTier   PurchaseKind = "tier"
)

// PurchaseInput describes a standalone credit purchase.
type PurchaseInput struct {
	TenantID  uuid.UUID
	Service   string
	Kind      PurchaseKind
	Code      string // bundle code or tier code
	ReturnURL string
	// Phone, when set, makes the intent an M-Pesa payment that Treasury pushes (STK) to this
	// number at once, instead of a "pending" intent the payer completes on the pay page. Only the
	// service route sets it (MarketFlow's WhatsApp "Buy credits" button, Sprint 17), always after
	// the person tapped to confirm.
	Phone string
	// Source and SourceRef are stored on the intent metadata so the caller can match the payment
	// when Treasury reports it (for example "marketflow_whatsapp" and its own reference).
	Source    string
	SourceRef string
}

// PromptMethod is the payment method of an intent with a phone: Treasury sends the M-Pesa prompt.
const PromptMethod = "mpesa"

// PurchaseOffer is the priced result of resolving a purchase.
type PurchaseOffer struct {
	Service  billing.MeteredService
	Kind     PurchaseKind
	Code     string
	Units    int64
	PriceKES float64
	Label    string
	// Retired offers are granted for payments already made but never sold again.
	Retired bool
}

// withVAT is the amount to charge for a price at a VAT percentage (0: none), and the VAT in it,
// both rounded to the cent.
func withVAT(price, ratePct float64) (total, vat float64) {
	if ratePct <= 0 {
		return price, 0
	}
	vat = math.Round(price*ratePct) / 100
	return math.Round((price+vat)*100) / 100, vat
}

// ResolveOffer prices a purchase from the registry. Prices never come from the client.
func ResolveOffer(service string, kind PurchaseKind, code string) (PurchaseOffer, error) {
	spec, ok := billing.LookupMeteredService(service)
	if !ok {
		return PurchaseOffer{}, fmt.Errorf("unknown credit service %q", service)
	}
	switch kind {
	case KindBundle:
		b, ok := spec.Bundle(code)
		if !ok {
			return PurchaseOffer{}, fmt.Errorf("unknown %s bundle %q", spec.Label, code)
		}
		return PurchaseOffer{Service: spec, Kind: kind, Code: code, Units: b.Units, PriceKES: b.PriceKES, Retired: b.Retired,
			Label: fmt.Sprintf("%s bundle: %d units", spec.Label, b.Units)}, nil
	case KindTier:
		t, ok := spec.Tier(code)
		if !ok {
			return PurchaseOffer{}, fmt.Errorf("unknown %s tier %q", spec.Label, code)
		}
		return PurchaseOffer{Service: spec, Kind: kind, Code: code, Units: t.MonthlyUnit, PriceKES: t.PriceKES, Retired: t.Retired,
			Label: fmt.Sprintf("%s %s monthly plan", tierFamilyLabel(spec), t.Name)}, nil
	}
	return PurchaseOffer{}, fmt.Errorf("unknown purchase kind %q", kind)
}

// tierFamilyLabel names a tier by its product, not one category: a WhatsApp tier's allowance is
// shared by every WhatsApp category.
func tierFamilyLabel(spec billing.MeteredService) string {
	if spec.Group == billing.GroupWhatsApp {
		return "WhatsApp"
	}
	return spec.Label
}

// IntentMetadata is stored on the Treasury intent and read back on payment.
func (o PurchaseOffer) IntentMetadata(tenantID uuid.UUID) map[string]any {
	return map[string]any{
		"tenant_id": tenantID.String(), "credit_service": o.Service.Code,
		"purchase_kind": string(o.Kind), "purchase_code": o.Code, "units": o.Units, "price_kes": o.PriceKES,
	}
}

// InitiatePurchase creates the Treasury intent. Units are granted only once payment succeeds.
// Buying anything needs an active base subscription; the first bundle or tier activates the
// service for the tenant.
func (s *Service) InitiatePurchase(ctx context.Context, in PurchaseInput) (map[string]any, error) {
	offer, err := ResolveOffer(in.Service, in.Kind, in.Code)
	if err != nil {
		return nil, err
	}
	if s.subs.IsExemptTenant(ctx, in.TenantID) && (!aiService(offer.Service) || s.subs.IsPlatformTenant(ctx, in.TenantID)) {
		return nil, fmt.Errorf("tenant is exempt from subscriptions and needs no purchase")
	}
	if !s.Available(ctx, in.TenantID, offer.Service) {
		return nil, fmt.Errorf("%w: %s", ErrServiceUnavailable, offer.Service.Label)
	}
	cov, err := s.Coverage(ctx, in.TenantID, offer.Service)
	if err != nil {
		return nil, err
	}
	if cov.Sub == nil {
		return nil, fmt.Errorf("an active subscription is required")
	}
	if offer.Retired {
		if offer.Kind == KindTier {
			return nil, fmt.Errorf("monthly plans are no longer sold; buy credits instead")
		}
		return nil, fmt.Errorf("this bundle is no longer sold; choose another")
	}
	// VAT on top only when the platform charges it (treasury: VAT active and eTIMS activated).
	rate := 0.0
	if s.vatRate != nil {
		rate = s.vatRate(ctx)
	}
	total, vat := withVAT(offer.PriceKES, rate)
	meta := offer.IntentMetadata(in.TenantID)
	meta["net_kes"], meta["vat_rate"], meta["vat_kes"] = offer.PriceKES, rate, vat
	if in.Source != "" {
		meta["purchase_source"] = in.Source
	}
	if in.SourceRef != "" {
		meta["purchase_source_ref"] = in.SourceRef
	}
	return s.subs.CreatePaymentIntent(ctx, in.TenantID, purchaseIntentRequest(in, offer, total, meta))
}

// purchaseIntentRequest is the Treasury intent for a purchase: "pending" (the payer chooses how
// to pay on the pay page), or an M-Pesa prompt to in.Phone when one is given.
func purchaseIntentRequest(in PurchaseInput, offer PurchaseOffer, total float64, meta map[string]any) map[string]any {
	req := map[string]any{
		"amount": total, "currency": billing.CreditCurrency, "payment_method": "pending",
		"reference_id":   subscriptions.NewPurchaseReference("CRED", in.TenantID, offer.Service.Code),
		"reference_type": RefTypeCreditPurchase, "source_service": "subscriptions",
		"description": offer.Label, "callback_url": in.ReturnURL,
		"metadata": meta,
	}
	if in.Phone != "" {
		req["payment_method"] = PromptMethod
		req["phone_number"] = in.Phone
	}
	return req
}

// NormalizeKenyanPhone returns a Kenyan mobile number as 2547XXXXXXXX or 2541XXXXXXXX (Treasury's
// STK format), accepting +254..., 254... and 07.../01...; ok is false for anything else.
func NormalizeKenyanPhone(raw string) (string, bool) {
	digits := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c >= '0' && c <= '9':
			digits = append(digits, c)
		case c == '+' && i == 0, c == ' ', c == '-':
		default:
			return "", false
		}
	}
	d := string(digits)
	switch {
	case len(d) == 10 && d[0] == '0':
		d = "254" + d[1:]
	case len(d) == 9 && (d[0] == '7' || d[0] == '1'):
		d = "254" + d
	}
	if len(d) != 12 || d[:3] != "254" || (d[3] != '7' && d[3] != '1') {
		return "", false
	}
	return d, true
}

// grantSettledIntent is FulfilIntent's grant (reconcile.go), without the queue.
func (s *Service) grantSettledIntent(ctx context.Context, tenantID, intentID uuid.UUID) error {
	paid, err := s.subs.GetSettledPurchase(ctx, tenantID, intentID, RefTypeCreditPurchase)
	if err != nil {
		return err
	}
	kind, _ := paid.Metadata["purchase_kind"].(string)
	if PurchaseKind(kind) == KindMix {
		return s.fulfilMix(ctx, tenantID, intentID, paid.Amount, paid.Metadata)
	}
	service, _ := paid.Metadata["credit_service"].(string)
	code, _ := paid.Metadata["purchase_code"].(string)
	offer, err := ResolveOffer(service, PurchaseKind(kind), code)
	if err != nil {
		return err
	}
	if paid.Amount+0.005 < offer.PriceKES {
		return fmt.Errorf("payment intent %s paid KES %.2f, less than the KES %.2f %s", intentID, paid.Amount, offer.PriceKES, offer.Label)
	}
	key := "intent:" + intentID.String()
	if err := s.Grant(ctx, tenantID, offer, 1, key, intentID); err != nil {
		return err
	}
	if auto, _ := paid.Metadata[metaAutoTopup].(bool); !auto {
		s.spreadPurchase(ctx, tenantID, offer, key)
	}
	return nil
}

// Grant applies an offer to a tenant: bundles add units, tiers activate the service for months
// (extending a running period) and refill the allowance. key makes it apply once.
func (s *Service) Grant(ctx context.Context, tenantID uuid.UUID, offer PurchaseOffer, months int, key string, refID uuid.UUID) error {
	if months <= 0 {
		months = 1
	}
	switch offer.Kind {
	case KindBundle:
		if err := s.ensureActivated(ctx, tenantID, offer.Service, nil); err != nil {
			return err
		}
		unit := offer.PriceKES / float64(offer.Units)
		_, _, err := s.wallets.Credit(ctx, billing.CreditRequest{
			TenantID: tenantID, ServiceTag: offer.Service.BundleTag, Units: offer.Units, Action: "topup",
			Key: key, RefID: refID, RefType: "payment", Description: offer.Label, UnitCostKES: &unit,
		})
		return err
	case KindTier:
		return s.activateTier(ctx, tenantID, offer, months, key)
	}
	return fmt.Errorf("unknown purchase kind %q", offer.Kind)
}

// ensureActivated makes sure the tenant has an active activation row for the service, merging
// extra metadata into it. A service without a product code needs none.
func (s *Service) ensureActivated(ctx context.Context, tenantID uuid.UUID, spec billing.MeteredService, extra map[string]any) error {
	if spec.ProductCode == "" {
		return nil
	}
	sub, err := s.subs.SubscriptionByTenant(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("an active subscription is required: %w", err)
	}
	prod, err := s.orm.Product.Query().Where(product.CodeEQ(spec.ProductCode)).Only(ctx)
	if err != nil {
		return fmt.Errorf("product %s: %w", spec.ProductCode, err)
	}
	// A subscription with no product rows yet gets its plan defaults first, so this add-on is
	// never its only row (hadia, 2026-11-12: a lone whatsapp_messaging row made treasury read off).
	if err := s.subs.EnsureDefaultProducts(ctx, sub.ID); err != nil {
		return err
	}
	existing, err := s.orm.ProductSubscription.Query().
		Where(productsubscription.TenantSubscriptionIDEQ(sub.ID), productsubscription.ProductCodeEQ(spec.ProductCode)).
		Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return err
	}
	if existing == nil {
		_, err = s.orm.ProductSubscription.Create().
			SetTenantSubscriptionID(sub.ID).SetProductID(prod.ID).SetProductCode(spec.ProductCode).
			SetStatus(productsubscription.StatusActive).SetActivatedAt(time.Now().UTC()).
			SetMetadata(nonNilMeta(extra)).Save(ctx)
		return err
	}
	if existing.Status == productsubscription.StatusActive && len(extra) == 0 {
		return nil
	}
	meta := map[string]any{}
	for k, v := range existing.Metadata {
		meta[k] = v
	}
	for k, v := range extra {
		meta[k] = v
	}
	_, err = s.orm.ProductSubscription.UpdateOneID(existing.ID).
		SetStatus(productsubscription.StatusActive).ClearDeactivatedAt().SetMetadata(meta).Save(ctx)
	return err
}

func nonNilMeta(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// activateTier extends the tier period by months from the later of now and the running period
// end (same tier), activates the service and refills the allowance.
func (s *Service) activateTier(ctx context.Context, tenantID uuid.UUID, offer PurchaseOffer, months int, key string) error {
	sub, err := s.subs.SubscriptionByTenant(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("an active subscription is required: %w", err)
	}
	now := time.Now().UTC()
	base := now
	var prevMeta map[string]any
	if ps, perr := s.orm.ProductSubscription.Query().
		Where(productsubscription.TenantSubscriptionIDEQ(sub.ID), productsubscription.ProductCodeEQ(offer.Service.ProductCode)).
		Only(ctx); perr == nil {
		prevMeta = ps.Metadata
	} else if !ent.IsNotFound(perr) {
		return perr
	}
	if applied, _ := prevMeta["last_grant_key"].(string); applied == key {
		return nil
	}
	if prev, ok := prevMeta[MetaTierPeriodEnd].(string); ok && prevMeta[MetaTierCode] == offer.Code {
		if t, perr := time.Parse(time.RFC3339, prev); perr == nil && t.After(now) {
			base = t
		}
	}
	autoRenew := true
	if v, ok := prevMeta[MetaTierAutoRenew].(bool); ok {
		autoRenew = v
	}
	end := base.AddDate(0, months, 0)
	if err := s.ensureActivated(ctx, tenantID, offer.Service, map[string]any{
		MetaTierCode: offer.Code, MetaTierPeriodEnd: end.Format(time.RFC3339),
		MetaTierAutoRenew: autoRenew, "last_grant_key": key,
	}); err != nil {
		return err
	}
	if offer.Service.QuotaTag != "" && offer.Units >= 0 {
		if _, err := s.wallets.SetQuota(ctx, tenantID, offer.Service.QuotaTag, offer.Units, key, offer.Label); err != nil {
			return err
		}
	}
	return nil
}

// AddonResolver returns the checkout pricer to register on the subscriptions service.
func AddonResolver() subscriptions.AddonResolver {
	return addonResolver(nil)
}

// AddonResolver is the checkout pricer that also refuses a channel switched off at platform level
// (availability.go), so a plan checkout cannot sell SMS units while SMS is off.
func (s *Service) AddonResolver() subscriptions.AddonResolver {
	return addonResolver(s)
}

func addonResolver(s *Service) subscriptions.AddonResolver {
	return func(sel subscriptions.AddonSelection) (subscriptions.AddonOffer, error) {
		offer, err := ResolveOffer(sel.Service, PurchaseKind(sel.Kind), sel.Code)
		if err != nil {
			return subscriptions.AddonOffer{}, err
		}
		if s != nil && !s.Available(context.Background(), uuid.Nil, offer.Service) {
			return subscriptions.AddonOffer{}, fmt.Errorf("%w: %s", ErrServiceUnavailable, offer.Service.Label)
		}
		if offer.Retired {
			return subscriptions.AddonOffer{}, fmt.Errorf("%s is no longer sold", offer.Label)
		}
		return subscriptions.AddonOffer{PriceKES: offer.PriceKES, Label: offer.Label, Recurring: offer.Kind == KindTier}, nil
	}
}

// addonGrantKey is the idempotency key of the add-on at position i of a checkout.
func addonGrantKey(intentID uuid.UUID, i int) string {
	return fmt.Sprintf("intent:%s:%d", intentID, i)
}

// FulfilCheckoutAddons grants the credit add-ons bought with a plan checkout. The selection is
// read from the subscription metadata bound to the intent at checkout, and applies only when the
// paying intent matches, so invoice payments and stale checkouts never grant anything. Each
// grant is keyed by intent and position, so a redelivered payment event grants nothing twice.
func (s *Service) FulfilCheckoutAddons(ctx context.Context, tenantID, intentID uuid.UUID) error {
	sub, err := s.subs.SubscriptionByTenant(ctx, tenantID)
	if err != nil {
		return err
	}
	pending, _ := sub.Metadata[subscriptions.MetaPendingCreditAddons].(map[string]any)
	if pending == nil || pending["intent_id"] != intentID.String() {
		return nil
	}
	raw, _ := pending["addons"].([]any)
	granted := make([]PurchaseOffer, 0, len(raw))
	for i, item := range raw {
		m, _ := item.(map[string]any)
		service, _ := m["service"].(string)
		kind, _ := m["kind"].(string)
		code, _ := m["code"].(string)
		months := 1
		if f, ok := m["months"].(float64); ok && f >= 1 {
			months = int(f)
		}
		offer, err := ResolveOffer(service, PurchaseKind(kind), code)
		if err != nil {
			return err
		}
		if err := s.Grant(ctx, tenantID, offer, months, addonGrantKey(intentID, i), intentID); err != nil {
			return err
		}
		granted = append(granted, offer)
	}
	// Only once every add-on is in, so a kind bought in the same checkout is not filled as well.
	for i, offer := range granted {
		s.spreadPurchase(ctx, tenantID, offer, addonGrantKey(intentID, i))
	}
	meta := make(map[string]any, len(sub.Metadata))
	for k, v := range sub.Metadata {
		if k != subscriptions.MetaPendingCreditAddons {
			meta[k] = v
		}
	}
	_, err = s.orm.TenantSubscription.UpdateOneID(sub.ID).SetMetadata(meta).Save(ctx)
	return err
}

// AdminGrant lets the platform team add units to a tenant's bundle wallet without a payment, for
// goodwill or manual settlement. It is an adjustment row naming the reason, never a top-up, so
// revenue reports keep working. key makes a repeated call apply once.
func (s *Service) AdminGrant(ctx context.Context, tenantID uuid.UUID, service string, units int64, reason, key string) (int64, bool, error) {
	spec, ok := billing.LookupMeteredService(service)
	if !ok {
		return 0, false, fmt.Errorf("unknown credit service %q", service)
	}
	if err := s.ensureActivated(ctx, tenantID, spec, nil); err != nil {
		return 0, false, err
	}
	return s.wallets.Credit(ctx, billing.CreditRequest{
		TenantID: tenantID, ServiceTag: spec.BundleTag, Units: units, Action: "adjustment",
		Key: key, RefType: "admin_grant", Description: reason,
	})
}
