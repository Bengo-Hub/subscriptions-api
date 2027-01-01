// Package credits applies subscription entitlement and pricing rules on top of the shared
// credits ledger in billing/credit_ledger.go. It decides whether a tenant may spend a credit
// service (SMS, WhatsApp, AI credits), sells bundles and tiers through Treasury intents, and
// keeps recurring allowances in step with the subscription. Wallet arithmetic itself never
// lives here: every movement goes through billing.TokenWalletService.
package credits

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/productsubscription"
	"github.com/bengobox/subscription-service/internal/ent/serviceconfig"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// Reason codes returned to callers when a spend is refused, in addition to the ledger's own
// billing.ReasonInsufficient and billing.ReasonOverageCap.
const (
	ReasonNoSubscription      = "no_subscription"
	ReasonServiceNotActivated = "service_not_activated"
	ReasonUnknownService      = "unknown_service"
)

// OverageCapConfigKey is the platform-level service_configs key holding the maximum pending
// (not yet invoiced) overage in KES before sends pause.
const OverageCapConfigKey = "messaging.overage_cap_kes"

// DefaultOverageCapKES applies when no platform config row exists.
const DefaultOverageCapKES = 500.0

// Service is the credits entitlement and fulfilment layer.
type Service struct {
	log     *zap.Logger
	orm     *ent.Client
	wallets *billing.TokenWalletService
	subs    *subscriptions.Service
	// vatRate is the VAT percentage to add on a purchase (billing.InvoiceService.PlatformVATRate);
	// nil adds none.
	vatRate func(ctx context.Context) float64

	capMu    sync.RWMutex
	capValue float64
	capAt    time.Time

	// avail caches the channel switches (availability.go).
	avail availCache

	// purchaseAlert tells the platform admins a paid purchase could not be granted
	// (purchase_alert.go); nil sends nothing.
	purchaseAlert PurchaseAlert
}

// New creates the credits service.
func New(log *zap.Logger, orm *ent.Client, wallets *billing.TokenWalletService, subs *subscriptions.Service) *Service {
	return &Service{log: log.Named("credits"), orm: orm, wallets: wallets, subs: subs}
}

// Wallets exposes the shared ledger for read endpoints.
func (s *Service) Wallets() *billing.TokenWalletService { return s.wallets }

// Coverage is a tenant's entitlement to one credit service right now.
type Coverage struct {
	Sub *ent.TenantSubscription
	// Exempt spends bypass entitlement and billing entirely (Service.exempt).
	Exempt bool
	// Covered is true when the tenant may spend existing units.
	Covered bool
	Reason  string
	// OverageOK is true when spending beyond units is allowed and billed at the unit price.
	OverageOK bool
	// Unlimited is true when the recurring allowance has no cap (unlimited tier or plan).
	Unlimited bool
	// QuotaLive is true when the recurring allowance wallet applies to this spend.
	QuotaLive bool
	// Product is the activation row, when the service has one.
	Product *ent.ProductSubscription
}

// paidPerUse reports whether each unit of the service costs the platform money at a provider: AI
// work, SMS and WhatsApp messages. They are free only for the platform owner's own tenant (owner,
// 2026-11-12 for AI; 2027-01-01 for messages: "only send messages if the tenant has whatsapp
// credits"). The demo sandbox, whose password is public, and tenants flagged exempt keep their
// exemption for plans and the other services, but need credits for these like anyone.
func paidPerUse(spec billing.MeteredService) bool {
	return spec.Code == billing.ServiceAI || spec.BundleTag == billing.ServiceAI ||
		spec.Code == billing.ServiceSMS || spec.Group == billing.GroupWhatsApp
}

// exempt reports whether the tenant uses the service without credits and without buying any.
func (s *Service) exempt(ctx context.Context, tenantID uuid.UUID, spec billing.MeteredService) bool {
	if paidPerUse(spec) {
		return s.subs.IsPlatformTenant(ctx, tenantID)
	}
	return s.subs.IsExemptTenant(ctx, tenantID)
}

// Coverage resolves the entitlement of tenantID to the service.
func (s *Service) Coverage(ctx context.Context, tenantID uuid.UUID, spec billing.MeteredService) (Coverage, error) {
	if s.exempt(ctx, tenantID, spec) {
		return Coverage{Exempt: true, Covered: true}, nil
	}
	if !s.Available(ctx, tenantID, spec) {
		// Switched off at platform level (availability.go): nothing is spent or bought.
		return Coverage{Reason: ReasonServiceUnavailable}, nil
	}
	sub, err := s.subs.SubscriptionByTenant(ctx, tenantID)
	if err != nil {
		if ent.IsNotFound(err) {
			return Coverage{Reason: ReasonNoSubscription}, nil
		}
		return Coverage{}, err
	}
	cov := Coverage{Sub: sub}
	if sub.Status != tenantsubscription.StatusACTIVE && sub.Status != tenantsubscription.StatusTRIAL {
		cov.Reason = ReasonNoSubscription
		return cov, nil
	}

	if spec.ProductCode != "" {
		ps, err := s.orm.ProductSubscription.Query().
			Where(
				productsubscription.TenantSubscriptionIDEQ(sub.ID),
				productsubscription.ProductCodeEQ(spec.ProductCode),
				productsubscription.StatusEQ(productsubscription.StatusActive),
			).Only(ctx)
		if err != nil {
			if ent.IsNotFound(err) {
				cov.Reason = ReasonServiceNotActivated
				return cov, nil
			}
			return Coverage{}, err
		}
		cov.Product = ps
	}
	cov.Covered = true

	switch {
	case len(spec.Tiers) > 0:
		// Recurring tier: overage and the allowance apply only while the paid period is live.
		if tier, live := liveTier(spec, cov.Product, time.Now()); live {
			cov.QuotaLive = true
			cov.OverageOK = spec.AllowsOverage()
			cov.Unlimited = tier.MonthlyUnit < 0
		}
	case spec.PlanQuotaKey != "":
		limit, _, err := s.allowance(ctx, sub, spec.PlanQuotaKey)
		if err != nil {
			return Coverage{}, err
		}
		cov.QuotaLive = limit != 0
		cov.Unlimited = limit < 0
	default:
		cov.OverageOK = spec.AllowsOverage()
	}
	return cov, nil
}

// Decision is the outcome of a spend request.
type Decision struct {
	Allowed bool   `json:"allowed"`
	Exempt  bool   `json:"exempt,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Trial is true while the tenant is on a trial: its included credits are the starter grant only,
	// which callers keep off paid providers (owner, 2026-12-03: media needs bought credits).
	Trial bool `json:"trial,omitempty"`
	billing.ConsumeResult
}

// ConsumeInput is one spend request from a service that sends or meters.
type ConsumeInput struct {
	TenantID uuid.UUID
	Service  string
	Units    int64
	// Key makes the spend idempotent, for example the message id.
	Key         string
	Description string
	// PlatformScope marks platform-owned sends (OTP, platform invoices) that are never billed.
	PlatformScope bool
	// BoughtFirst spends bought units before the plan allowance (media and premium models, decision 240).
	BoughtFirst bool
	// AllowOwed applies the short balance rule (decision 267) on an owable service: finished work
	// that costs more than the balance takes it to 0 and the rest is owed (billing/credit_owed.go).
	AllowOwed bool
}

// Consume decides and records a spend. Exempt tenants and platform-scope sends are allowed and
// write nothing.
func (s *Service) Consume(ctx context.Context, in ConsumeInput) (Decision, error) {
	spec, ok := billing.LookupMeteredService(in.Service)
	if !ok || spec.ProductCode == "" && spec.PlanQuotaKey == "" {
		return Decision{Reason: ReasonUnknownService}, nil
	}
	if in.Key == "" {
		return Decision{}, errors.New("idempotency key is required")
	}
	if in.PlatformScope {
		return Decision{Allowed: true, Exempt: true}, nil
	}
	cov, err := s.Coverage(ctx, in.TenantID, spec)
	if err != nil {
		return Decision{}, err
	}
	if cov.Exempt {
		return Decision{Allowed: true, Exempt: true}, nil
	}
	if !cov.Covered {
		return Decision{Reason: cov.Reason}, nil
	}
	req := billing.ConsumeRequest{
		TenantID: in.TenantID, Service: spec, Units: in.Units, Key: in.Key, Description: in.Description,
		SubscriptionID: cov.Sub.ID, AllowOverage: cov.OverageOK, UnlimitedQuota: cov.Unlimited && cov.QuotaLive,
		BoughtFirst: in.BoughtFirst, AllowOwed: in.AllowOwed,
	}
	if spec.Group == billing.GroupWhatsApp {
		req.AutoConvert = s.AutoConvertEnabled(ctx, in.TenantID)
	}
	if !cov.QuotaLive {
		// An expired tier must not keep spending its stale allowance between the expiry and the
		// next quota job run.
		req.Service.QuotaTag = ""
	}
	if cov.OverageOK {
		req.OverageCapKES = s.overageCap(ctx)
	}
	res, err := s.wallets.Consume(ctx, req)
	if err != nil {
		return Decision{}, err
	}
	return Decision{Allowed: res.Allowed, Reason: res.Reason, ConsumeResult: res}, nil
}

// Refund reverses a spend, for example when the provider rejected the message.
func (s *Service) Refund(ctx context.Context, tenantID uuid.UUID, service, consumeKey, refundKey string) (billing.ConsumeResult, error) {
	spec, ok := billing.LookupMeteredService(service)
	if !ok {
		return billing.ConsumeResult{}, fmt.Errorf("unknown credit service %q", service)
	}
	var subID uuid.UUID
	if sub, err := s.subs.SubscriptionByTenant(ctx, tenantID); err == nil {
		subID = sub.ID
	}
	return s.wallets.RefundConsume(ctx, tenantID, spec, subID, consumeKey, refundKey)
}

// overageCap returns the platform pause threshold, cached for a minute.
func (s *Service) overageCap(ctx context.Context) float64 {
	s.capMu.RLock()
	if !s.capAt.IsZero() && time.Since(s.capAt) < time.Minute {
		v := s.capValue
		s.capMu.RUnlock()
		return v
	}
	s.capMu.RUnlock()

	v := DefaultOverageCapKES
	cfg, err := s.orm.ServiceConfig.Query().
		Where(serviceconfig.ConfigKeyEQ(OverageCapConfigKey), serviceconfig.TenantIDIsNil()).
		Only(ctx)
	if err == nil {
		if f, perr := strconv.ParseFloat(cfg.ConfigValue, 64); perr == nil && f >= 0 {
			v = f
		}
	}
	s.capMu.Lock()
	s.capValue, s.capAt = v, time.Now()
	s.capMu.Unlock()
	return v
}

// OverageCap returns the current platform overage cap in KES (zero means uncapped).
func (s *Service) OverageCap(ctx context.Context) float64 { return s.overageCap(ctx) }

func planLimit(sub *ent.TenantSubscription, key string) int64 {
	return limitOf(sub.Edges.Plan, key)
}

// allowanceLimit is the included monthly allowance the subscription's plan grants for key, or 0
// while the subscription is a paid trial: included credits start with the first payment (owner,
// 2026-11-14). Bought bundles are spendable during a trial as before.
func allowanceLimit(sub *ent.TenantSubscription, key string) int64 {
	if sub.Status == tenantsubscription.StatusTRIAL {
		// A trial gets the small starter grant of AI credits only (owner, 2026-12-03), never the
		// plan's monthly allowance, which starts with the first payment. The renewal keys it
		// ":trial", so it is granted once for the trial period.
		if key == aiAllowanceKey && TrialStarterCredits > 0 {
			return TrialStarterCredits
		}
		return 0
	}
	return planLimit(sub, key)
}

// allowance is the included monthly allowance for key that is in force for sub: the paid plan's
// (allowanceLimit), raised by the plan of a paid product add-on, such as MarketFlow Growth bought
// next to a Treasury plan. Before 2026-12-04 only the base plan was read, so an add-on's included
// AI credits were shown on the usage page but never granted. An add-on still on its own trial
// grants the starter credits only, like a trial subscription; trial is then true, and the
// refill keys that grant apart from the first paid month's.
func (s *Service) allowance(ctx context.Context, sub *ent.TenantSubscription, key string) (limit int64, trial bool, err error) {
	limit = allowanceLimit(sub, key)
	if sub.Status == tenantsubscription.StatusTRIAL || limit < 0 {
		return limit, sub.Status == tenantsubscription.StatusTRIAL, nil
	}
	rows, err := s.orm.ProductSubscription.Query().
		Where(
			productsubscription.TenantSubscriptionIDEQ(sub.ID),
			productsubscription.StatusIn(productsubscription.StatusActive, productsubscription.StatusTrial),
			productsubscription.OverridePlanIDNotNil(),
		).
		WithOverridePlan().
		All(ctx)
	if err != nil {
		return limit, false, err
	}
	trialAddon := false
	for _, ps := range rows {
		l := limitOf(ps.Edges.OverridePlan, key)
		switch {
		case l == 0:
		case ps.Status == productsubscription.StatusTrial:
			trialAddon = true
		case l < 0:
			return -1, false, nil
		case l > limit:
			limit = l
		}
	}
	if limit == 0 && trialAddon && key == aiAllowanceKey && TrialStarterCredits > 0 {
		return TrialStarterCredits, true, nil
	}
	return limit, false, nil
}

// aiAllowanceKey is the plan limit that grants included AI credits.
const aiAllowanceKey = "ai_credits_monthly"

// TrialStarterCredits is the trial's one-time AI credit grant, set at startup from
// CREDITS_TRIAL_STARTER (default 20; 0 turns it off).
var TrialStarterCredits int64 = 20

// limitOf reads a numeric tier limit from a plan (0 when the plan or the key is missing).
func limitOf(plan *ent.SubscriptionPlan, key string) int64 {
	if plan == nil {
		return 0
	}
	switch v := plan.TierLimitsJSON[key].(type) {
	case float64:
		return int64(v)
	case int:
		return int64(v)
	case int64:
		return v
	}
	return 0
}

// Check answers "could this spend go through right now" without recording anything, so an HTTP
// API can refuse early. It mirrors Consume's rules; the real decision is still made by Consume.
func (s *Service) Check(ctx context.Context, tenantID uuid.UUID, service string, units int64, platformScope bool) (Decision, error) {
	spec, ok := billing.LookupMeteredService(service)
	if !ok || spec.ProductCode == "" && spec.PlanQuotaKey == "" {
		return Decision{Reason: ReasonUnknownService}, nil
	}
	if platformScope {
		return Decision{Allowed: true, Exempt: true}, nil
	}
	cov, err := s.Coverage(ctx, tenantID, spec)
	if err != nil {
		return Decision{}, err
	}
	if cov.Exempt {
		return Decision{Allowed: true, Exempt: true}, nil
	}
	if !cov.Covered {
		return Decision{Reason: cov.Reason}, nil
	}
	// The answer carries the spendable balances (bundle_balance, quota_balance), so a caller can
	// read the balance with units=0 (marketflow-ai's Balance). quota_balance is the live
	// allowance only: a stale allowance the plan no longer grants reads 0, and an unlimited
	// allowance reads -1.
	var bundleBal, quotaBal int64
	if bal, err := s.wallets.GetBalance(ctx, tenantID, spec.BundleTag); err == nil {
		bundleBal = bal.Balance
	}
	if cov.QuotaLive && spec.QuotaTag != "" {
		if cov.Unlimited {
			quotaBal = -1
		} else if bal, err := s.wallets.GetBalance(ctx, tenantID, spec.QuotaTag); err == nil {
			quotaBal = bal.Balance
		}
	}
	decide := func(allowed bool, reason string) Decision {
		d := Decision{Allowed: allowed, Reason: reason}
		d.BundleBalance, d.QuotaBalance = bundleBal, quotaBal
		d.Trial = cov.Sub != nil && cov.Sub.Status == tenantsubscription.StatusTRIAL
		return d
	}
	if cov.Unlimited && cov.QuotaLive {
		return decide(true, ""), nil
	}
	have := bundleBal + quotaBal
	if have >= units {
		return decide(true, ""), nil
	}
	// Consume would cover the shortfall from another WhatsApp category (auto-convert), so the
	// check says yes too.
	if spec.Group == billing.GroupWhatsApp && s.AutoConvertEnabled(ctx, tenantID) {
		bal := map[string]int64{}
		for _, c := range billing.WhatsAppCategories() {
			if c.Code == spec.BundleTag {
				continue
			}
			if b, err := s.wallets.GetBalance(ctx, tenantID, c.Code); err == nil {
				bal[c.Code] = b.Balance
			}
		}
		if billing.CanAutoConvert(spec.BundleTag, units-have, bal) {
			return decide(true, ""), nil
		}
	}
	if !cov.OverageOK {
		return decide(false, billing.ReasonInsufficient), nil
	}
	if limit := s.overageCap(ctx); limit > 0 {
		pending, err := s.pendingOverageKES(ctx, tenantID, spec.OverageMetric)
		if err != nil {
			return Decision{}, err
		}
		if pending+float64(units-have)*spec.UnitPriceKES > limit {
			return decide(false, billing.ReasonOverageCap), nil
		}
	}
	return decide(true, ""), nil
}

// WithVAT adds VAT on top of purchases at the rate the platform charges (0 when it charges none).
func (s *Service) WithVAT(rate func(ctx context.Context) float64) *Service {
	s.vatRate = rate
	return s
}
