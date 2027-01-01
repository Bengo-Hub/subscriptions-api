package subscriptions

import (
	"context"
	"fmt"
	"time"

	serviceclient "github.com/Bengo-Hub/shared-service-client"
	"github.com/bengobox/subscription-service/internal/domain"
	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/emaillicense"
	"github.com/bengobox/subscription-service/internal/ent/planfeature"
	"github.com/bengobox/subscription-service/internal/ent/productsubscription"
	"github.com/bengobox/subscription-service/internal/ent/subscriptionplan"
	enttenant "github.com/bengobox/subscription-service/internal/ent/tenant"
	"github.com/bengobox/subscription-service/internal/ent/tenantfeaturegrant"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"
)

// Service handles subscription lifecycle operations with state machine validation.
type Service struct {
	client         *ent.Client
	log            *zap.Logger
	treasuryClient *serviceclient.Client
	treasuryAPIKey string
	// platformTenantID is the platform owner tenant that issues subscription invoices.
	// It is exempt from subscriptions alongside the demo/codevertex tenants. See exemption.go.
	platformTenantID uuid.UUID
	addonResolver    AddonResolver
	// uiBaseURL is the subscriptions UI origin for links in tenant emails (SetUIBaseURL).
	uiBaseURL string
	// reissueRenewalInvoice voids and reissues an open renewal invoice whose plan changed
	// (SetRenewalInvoiceReissuer).
	reissueRenewalInvoice func(ctx context.Context, tenantID uuid.UUID)
	// planApplied runs after a plan change took effect (SetPlanAppliedHook): the credits module
	// moves the included allowance to the new plan.
	planApplied func(ctx context.Context, sub *ent.TenantSubscription, from, to *ent.SubscriptionPlan)
	// invoiceUpgrade bills the prorated rest of the current period after an upgrade applied at
	// once and returns the payment to collect (SetUpgradeInvoicer).
	invoiceUpgrade func(ctx context.Context, sub *ent.TenantSubscription, bill UpgradeBill) (*AddOnPayment, error)
	// invoiceAddOn raises an add-on's invoice and returns the payment to collect (SetAddOnInvoicer).
	invoiceAddOn func(ctx context.Context, sub *ent.TenantSubscription, bill AddOnBill) (*AddOnPayment, error)
	// emailPolicy paces the email licence lifecycle (SetEmailLicensePolicy); nil uses the defaults.
	emailPolicy *EmailLicensePolicy
	// emailTreasury replaces the Treasury calls of the email licence lifecycle in tests.
	emailTreasury emailLicenseTreasury
}

// SetAddonResolver registers the credit add-on pricer used at checkout.
func (s *Service) SetAddonResolver(r AddonResolver) { s.addonResolver = r }

// New creates a subscription lifecycle service. platformTenantID is the operating
// platform-owner tenant UUID (PLATFORM_TENANT_ID); pass uuid.Nil to disable id-based
// exemption (slug-based exemption still applies).
func New(client *ent.Client, log *zap.Logger, treasuryClient *serviceclient.Client, treasuryAPIKey string, platformTenantID uuid.UUID) *Service {
	return &Service{
		client:           client,
		log:              log.Named("subscriptions.service"),
		treasuryClient:   treasuryClient,
		treasuryAPIKey:   treasuryAPIKey,
		platformTenantID: platformTenantID,
	}
}

// --- Input/Output types ---

// CreateInput defines the payload for creating a subscription.
type CreateInput struct {
	TenantID       uuid.UUID `json:"tenant_id"`
	PlanCode       string    `json:"plan_code"`
	BundleCode     string    `json:"bundle_code,omitempty"`
	TrialDays      int       `json:"trial_days,omitempty"`
	ReferredByCode string    `json:"referred_by_code,omitempty"` // Type-A referral: code of the referrer
	// BillingCycle is the tenant's chosen billing period (MONTHLY/SEMI_ANNUAL/ANNUAL).
	// Empty defaults to the plan's cycle. SEMI_ANNUAL/ANNUAL waive the one-time setup fee.
	BillingCycle string `json:"billing_cycle,omitempty"`
	// TenantSlug/TenantName let the creator (auth-api S2S when a tenant is created) seed the
	// local tenant projection on demand, avoiding an FK violation when the async tenant sync
	// has not run yet.
	TenantSlug string `json:"tenant_slug,omitempty"`
	TenantName string `json:"tenant_name,omitempty"`
	// Terms & Conditions acceptance — required for tenant self-serve subscribe. The UI sends
	// the version it displayed plus accepted=true; the accepting user is stamped for audit.
	TermsVersion    string    `json:"terms_version,omitempty"`
	TermsAccepted   bool      `json:"terms_accepted,omitempty"`
	TermsAcceptedBy uuid.UUID `json:"terms_accepted_by,omitempty"`
	// TermsLater is set by the handler, never from the body, when nobody of the business is there to
	// accept: auth-api's own sign-up trial, which charges nothing, and a platform owner who sets the
	// plan. No acceptance is recorded; the dashboard asks an admin of the business for it. (Without
	// it every new tenant was left with no plan from 2026-06-20 to 2026-11-25.)
	TermsLater bool `json:"-"`
	// PlanTrialOnly is set by the handler for everybody but our own services and the platform
	// owner: trial_days comes from the caller, so it counts up to the trial of the plan.
	PlanTrialOnly bool `json:"-"`
}

// ChangePlanInput defines the payload for upgrading or downgrading.
type ChangePlanInput struct {
	TenantID    uuid.UUID `json:"tenant_id"`
	NewPlanCode string    `json:"new_plan_code"`
	// BillingCycle optionally switches the billing period with the plan change
	// (MONTHLY/SEMI_ANNUAL/ANNUAL); empty keeps the current cycle.
	BillingCycle string `json:"billing_cycle,omitempty"`
	// ByPlatform is set by the handler for the platform owner, whose change applies at once.
	ByPlatform bool `json:"-"`
	// RequestedBy is the acting user id, kept on a scheduled change for audit.
	RequestedBy string `json:"-"`
	// FreeUntilRenewal bills nothing for the rest of the current period (AddOnInput).
	FreeUntilRenewal bool `json:"-"`
	// keep is the plan being left when it stays as an add-on (anchor rule), with its product row.
	// Set by PurchaseAddOn only.
	keep     *keptMainPlan
	keepLine productLine
}

// CancelInput defines the payload for cancellation.
type CancelInput struct {
	TenantID uuid.UUID
	Reason   string
}

// RenewInput defines the payload for renewal.
type RenewInput struct {
	TenantID uuid.UUID
	PlanCode string // optional: renew on a different plan
	// BillingCycle optionally switches the billing period on renewal
	// (MONTHLY/SEMI_ANNUAL/ANNUAL); empty keeps the current cycle.
	BillingCycle string
	// IntentID is the treasury payment intent that triggered this renewal (from the
	// payment.succeeded event). When it matches the subscription's pending_intent_id
	// metadata, the billing period/plan chosen at checkout is applied atomically.
	IntentID string
	// Payment is the payment behind this renewal, so the renewal confirmation can say what was
	// paid (nil for a renewal with no payment, such as a manual or free one).
	Payment *RenewalPayment
}

// RenewalPayment is what the tenant paid for a renewal, as treasury reported it.
type RenewalPayment struct {
	Amount    string
	Currency  string
	Method    string
	Reference string
}

// InitiateSubscriptionInput defines the payload for starting a subscription checkout.
type InitiateSubscriptionInput struct {
	TenantID  uuid.UUID `json:"tenant_id"`
	PlanCode  string    `json:"plan_code"`
	ReturnURL string    `json:"return_url,omitempty"` // Callback after payment
	// BillingCycle is the chosen billing period (MONTHLY/SEMI_ANNUAL/ANNUAL). The checkout
	// amount is months × base_price, plus the one-time setup fee when the period is shorter
	// than SetupFeeWaiverMonths (6) and the fee has not been charged yet.
	BillingCycle string `json:"billing_cycle,omitempty"`
	// Addons are credit bundles or tiers (SMS, WhatsApp, AI credits) bought with the plan and
	// paid in the same intent. They are priced server side by the registered AddonResolver.
	Addons []AddonSelection `json:"addons,omitempty"`
}

// AddonSelection names one credit add-on chosen at checkout.
type AddonSelection struct {
	Service string `json:"service"`
	Kind    string `json:"kind"` // bundle or tier
	Code    string `json:"code"`
}

// AddonOffer is the priced result of resolving an AddonSelection.
type AddonOffer struct {
	PriceKES float64
	Label    string
	// Recurring offers (tiers) are charged for every month of the chosen billing period.
	Recurring bool
}

// AddonResolver prices a selection. Registered by the credits module at startup so this package
// does not depend on it.
type AddonResolver func(sel AddonSelection) (AddonOffer, error)

// InitiateSubscriptionResult contains payment intent info from Treasury.
type InitiateSubscriptionResult struct {
	IntentID         uuid.UUID       `json:"intent_id"`
	Status           string          `json:"status"`
	Amount           decimal.Decimal `json:"amount"`
	Currency         string          `json:"currency"`
	AuthorizationURL *string         `json:"authorization_url,omitempty"`
	InitiateURL      string          `json:"initiate_url,omitempty"`
}

// SubscriptionResult is returned from lifecycle operations.
type SubscriptionResult struct {
	ID       uuid.UUID `json:"id"`
	TenantID uuid.UUID `json:"tenant_id"`
	PlanCode string    `json:"plan_code"`
	PlanName string    `json:"plan_name"`
	// TierOrder is the resolved plan's tier rank (1=Starter, 2=Growth, 3=Professional; higher
	// for licenses). Lets clients gate by tier: a feature whose cheapest unlocking plan is at
	// tier ≤ TierOrder (same family) is unlocked, so the upgrade wrapper never shows for
	// at/below-tier features. 0 for exempt/demo (always unlocked anyway).
	TierOrder int `json:"tier_order"`
	// FacilityType is the resolved plan's presentation-only facility/use-case hint (e.g.
	// hospital-api's Afya family: "chemist" | "clinic" | "facility" | "hospital"), read from the
	// plan's Metadata JSON (see cmd/seed/plans_hospital.go's afyaTier.facilityType). Empty for
	// plan families that don't set it — callers must not assume it's always populated. Additive:
	// consumed by hospital-ui's adaptive sidebar (facility-nomenclature.ts) via this same
	// GET /subscription / GET /tenants/{id}/subscription response, no new endpoint needed.
	FacilityType       string         `json:"facility_type,omitempty"`
	Status             string         `json:"status"`
	BundleCode         *string        `json:"bundle_code,omitempty"`
	TrialEndsAt        *time.Time     `json:"trial_ends_at,omitempty"`
	CurrentPeriodStart time.Time      `json:"current_period_start"`
	CurrentPeriodEnd   time.Time      `json:"current_period_end"`
	CancelledAt        *time.Time     `json:"cancelled_at,omitempty"`
	CancelReason       *string        `json:"cancel_reason,omitempty"`
	Features           []string       `json:"features"`
	Limits             map[string]int `json:"limits"`
	// ActiveProducts is the product_code of every currently-active ProductSubscription — minted
	// into the JWT active_products claim so the app-switcher can show only activated apps
	// without an extra network call. See ActiveProductCodes.
	ActiveProducts []string `json:"active_products,omitempty"`
	// ActiveServiceTags is the set of FeatureDefinition.service_tag values the tenant currently
	// has ANY entitlement in (main plan's own service_tag + the service_tag of every feature
	// code in Features, including product-overlay and TenantFeatureGrant additions), minted into
	// the JWT active_service_tags claim. This is coarser than Features: it answers "is this whole
	// module part of the tenant's plan at all" (e.g. "erp"), which a PowerSuite tenant below the
	// tier that unlocks its first ERP feature has none of — distinct from activeServiceTags()
	// below, which only looks at a plan's single primary service_tag and is wrong for a bundle.
	ActiveServiceTags []string `json:"active_service_tags,omitempty"`
	// AccessStatus is derived gating state for clients: "active" (full access),
	// "grace" (past period end but within the grace window — still accessible, pay soon),
	// or "blocked" (expired/cancelled/suspended). GraceEndsAt is set while in grace.
	AccessStatus string     `json:"access_status"`
	GraceEndsAt  *time.Time `json:"grace_ends_at,omitempty"`
	// Scenario resolution — lets each service pick whichever plan scenario a tenant chose.
	// BillingCycle mirrors the plan (MONTHLY/QUARTERLY/ANNUAL/ONE_TIME).
	// BillingMode is the resolved scenario: "recurring" | "one_time" | "service_charge".
	// PlanType mirrors the plan's plan_type (TIERED/STANDALONE_SERVICE/BUNDLE/CUSTOM).
	// IsPerpetual is true for a paid ONE_TIME licence — non-expiring entitlement; auth
	// omits the JWT expiry for these so the subscription gate never blocks them.
	BillingCycle string `json:"billing_cycle"`
	BillingMode  string `json:"billing_mode"`
	PlanType     string `json:"plan_type,omitempty"`
	IsPerpetual  bool   `json:"is_perpetual"`
	// AllowOverage is the tenant's opt-in master switch for pay-as-you-go extra usage.
	// When true, metered throughput limits may be exceeded and the excess accrues as
	// OverageCharge billed on the next renewal.
	AllowOverage bool `json:"allow_overage"`
	// Exempt is true for tenants the platform has exempted from subscriptions entirely
	// (platform/demo tenants + explicitly-flagged tenants). auth-api embeds this as the
	// JWT sub_exempt claim so every downstream service bypasses subscription gating.
	Exempt bool `json:"exempt"`
	// IsDemoBypass marks the public demo tenant's exempt answer, so a product gives the demo its
	// free plan instead of every feature (owner, 2026-12-02; MarketFlow DEMO_PLAN_CODE).
	IsDemoBypass bool `json:"is_demo_bypass,omitempty"`
	// SupportFeeStatus/SupportFeeDueAt reflect the tenant's CURRENT SupportFeeCycle (perpetual/
	// one-time-license tenants only — see internal/ent/schema/support_fee_cycle.go). Empty/nil
	// when the tenant has no support-fee obligation at all. Minted into the JWT
	// support_fee_status/support_fee_due_at claims for RequireSupportFeeCurrentForMutations.
	SupportFeeStatus string     `json:"support_fee_status,omitempty"`
	SupportFeeDueAt  *time.Time `json:"support_fee_due_at,omitempty"`
	// UpgradeTrial is set while a trial of a higher tier runs. PlanCode/TierOrder/Features/Limits
	// then describe the trial plan; UpgradeTrial.BasePlanCode is the plan the tenant pays for.
	UpgradeTrial *UpgradeTrialInfo `json:"upgrade_trial,omitempty"`
	// ScheduledChange is a plan switch waiting for the next renewal date.
	ScheduledChange *ScheduledChangeInfo `json:"scheduled_change,omitempty"`
	// AddOns are the other services' plans on top of the main plan (addons.go): co-terminous with
	// it, billed with it, each at the share the tenant did not already have.
	AddOns []AddOnInfo `json:"add_ons"`
}

// --- State machine ---

// validTransitions maps current status to allowed next statuses.
var validTransitions = map[tenantsubscription.Status][]tenantsubscription.Status{
	tenantsubscription.StatusTRIAL:     {tenantsubscription.StatusACTIVE, tenantsubscription.StatusEXPIRED, tenantsubscription.StatusCANCELLED},
	tenantsubscription.StatusACTIVE:    {tenantsubscription.StatusACTIVE, tenantsubscription.StatusSUSPENDED, tenantsubscription.StatusCANCELLED, tenantsubscription.StatusEXPIRED},
	tenantsubscription.StatusSUSPENDED: {tenantsubscription.StatusACTIVE, tenantsubscription.StatusCANCELLED},
	tenantsubscription.StatusEXPIRED:   {tenantsubscription.StatusACTIVE},
	tenantsubscription.StatusCANCELLED: {tenantsubscription.StatusTRIAL, tenantsubscription.StatusACTIVE},
}

func canTransition(from, to tenantsubscription.Status) bool {
	allowed, ok := validTransitions[from]
	if !ok {
		return false
	}
	for _, s := range allowed {
		if s == to {
			return true
		}
	}
	return false
}

// --- Lifecycle operations ---

// GetSubscriptionResult is implemented in entitlements.go (composite resolution across the
// main plan + active per-product subscriptions).

// InitiateSubscription initiates the payment flow for a new or changed subscription.
func (s *Service) InitiateSubscription(ctx context.Context, in InitiateSubscriptionInput) (*InitiateSubscriptionResult, error) {
	// Demo + platform-owner tenants never own a subscription record.
	if err := s.guardExempt(ctx, in.TenantID); err != nil {
		return nil, err
	}

	// 1. Lookup plan
	plan, err := s.client.SubscriptionPlan.Query().
		Where(
			subscriptionplan.PlanCodeEQ(in.PlanCode),
			subscriptionplan.IsActiveEQ(true),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("plan not found: %s", in.PlanCode)
		}
		return nil, fmt.Errorf("lookup plan: %w", err)
	}

	// A plan sold by quote has no list price. Only a business that is on it at an agreed price can
	// pay for it here; its checkout uses that price below.
	if IsCustomQuotePlan(plan) {
		current, cerr := s.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(in.TenantID)).Only(ctx)
		if cerr != nil && !ent.IsNotFound(cerr) {
			return nil, fmt.Errorf("lookup subscription: %w", cerr)
		}
		if current == nil || current.PlanID != plan.ID || EffectivePrice(current, plan) <= 0 {
			return nil, contactSalesErr(plan)
		}
	}

	// 2. For free plans, activate directly without Treasury
	if plan.BasePrice == 0 && !IsCustomQuotePlan(plan) {
		if len(in.Addons) > 0 {
			return nil, fmt.Errorf("add-ons cannot be bought with a free plan; buy them after activation")
		}
		// A move to a free plan is a downgrade: with paid time left it starts at the next renewal
		// (owner, 2026-11-14), like any cheaper plan.
		if existing, _ := s.client.TenantSubscription.Query().
			Where(tenantsubscription.TenantIDEQ(in.TenantID)).Only(ctx); existing != nil && existing.PlanID != plan.ID {
			if current, cerr := s.client.SubscriptionPlan.Get(ctx, existing.PlanID); cerr == nil && hasPaidTimeLeft(existing, current, time.Now().UTC()) {
				if err := s.schedulePlanChange(ctx, existing, current, plan, existing.CurrentPeriodEnd, ChangeSourceTenant, ""); err != nil {
					return nil, err
				}
				return &InitiateSubscriptionResult{IntentID: in.TenantID, Status: "scheduled", Amount: decimal.Zero, Currency: plan.Currency}, nil
			}
		}
		return s.activateFreePlan(ctx, in, plan)
	}

	// Resolve the chosen billing period (defaults to the plan's own cycle). The checkout
	// amount is months × monthly base price — no automatic discount; paying for
	// SetupFeeWaiverMonths (6) or more months waives the one-time setup fee instead.
	cycle, err := NormalizeBillingCycle(in.BillingCycle)
	if err != nil {
		return nil, err
	}
	if cycle == "" {
		if c, cerr := NormalizeBillingCycle(plan.BillingCycle); cerr == nil && c != "" {
			cycle = c
		} else {
			cycle = tenantsubscription.BillingCycleMONTHLY
		}
	}
	months := BillingCycleMonths(string(cycle))
	if months <= 0 {
		months = 1
	}

	existingSub, _ := s.client.TenantSubscription.Query().
		Where(tenantsubscription.TenantIDEQ(in.TenantID)).
		Only(ctx)
	// Renewing the current plan pays what its renewal invoice would bill: an agreed price, or the
	// scheduled plan when it takes effect by then. List price would under-charge either one.
	unitPrice := plan.BasePrice
	if existingSub != nil && existingSub.PlanID == plan.ID {
		billing, berr := BillingPlanFor(ctx, s.client, existingSub)
		if berr != nil {
			return nil, berr
		}
		unitPrice = EffectivePrice(existingSub, billing)
	}
	// A long prepaid period may bill fewer months than it covers (PREPAY_FREE_MONTHS rule).
	paidMonths := PaidMonths(string(cycle), plan.DiscountRules)
	if cycle == tenantsubscription.BillingCycleONE_TIME {
		paidMonths = 1
	}
	amount := decimal.NewFromFloat(unitPrice).Mul(decimal.NewFromInt(int64(paidMonths)))

	// One-time setup/installation fee: included in the checkout total only when the chosen
	// period does NOT waive it, the tenant's switch is on and this is its first paid period, so
	// a plan change never re-charges it.
	setupFee := s.checkoutSetupFee(ctx, in.TenantID, existingSub, plan)
	waiverMonths := WaiverMonths(plan.Metadata)
	setupFeeIncluded := setupFee > 0 && !CycleWaivesSetupFee(string(cycle), waiverMonths)
	if setupFeeIncluded {
		amount = amount.Add(decimal.NewFromFloat(setupFee))
	}

	// Credit add-ons chosen with the plan are added to the same intent. Recurring ones (tiers)
	// cover every month of the period; bundles are one-off.
	addonMeta := make([]map[string]any, 0, len(in.Addons))
	var addonDesc string
	if len(in.Addons) > 0 {
		if s.addonResolver == nil {
			return nil, fmt.Errorf("add-ons are not available")
		}
		for _, sel := range in.Addons {
			offer, aerr := s.addonResolver(sel)
			if aerr != nil {
				return nil, aerr
			}
			qty := int64(1)
			if offer.Recurring {
				qty = int64(months)
			}
			amount = amount.Add(decimal.NewFromFloat(offer.PriceKES).Mul(decimal.NewFromInt(qty)))
			addonMeta = append(addonMeta, map[string]any{"service": sel.Service, "kind": sel.Kind, "code": sel.Code, "months": qty})
			addonDesc += ", " + offer.Label
		}
	}

	// Description reflects the plan's actual billing cycle (from the DB) — a ONE_TIME perpetual
	// licence is a single charge, not an N-month subscription.
	var description string
	if cycle == tenantsubscription.BillingCycleONE_TIME {
		description = fmt.Sprintf("One-time perpetual licence for %s", plan.Name)
	} else {
		description = fmt.Sprintf("Subscription for %s plan (%d month(s))", plan.Name, months)
		if paidMonths < months {
			description += fmt.Sprintf(", %d month(s) free", months-paidMonths)
		}
	}
	if setupFeeIncluded {
		description += " incl. one-time setup fee"
	} else if setupFee > 0 && CycleWaivesSetupFee(string(cycle), waiverMonths) {
		description += " — setup fee waived"
	}

	description += addonDesc
	req := map[string]any{
		"amount":         amount,
		"currency":       plan.Currency,
		"payment_method": "pending", // User selects method on Treasury-UI
		"reference_id":   fmt.Sprintf("SUB-%s-%d", in.TenantID.String()[:8], time.Now().Unix()),
		"reference_type": "subscription",
		"source_service": "subscriptions",
		"description":    description,
		"callback_url":   in.ReturnURL,
		"metadata": map[string]any{
			"tenant_id":          in.TenantID.String(),
			"plan_code":          plan.PlanCode,
			"billing_cycle":      string(cycle),
			"months":             months,
			"setup_fee":          setupFee,
			"setup_fee_included": setupFeeIncluded,
			"credit_addons":      addonMeta,
		},
	}

	// 3. Call Treasury-API
	resp, err := s.treasuryClient.Post(ctx, TreasuryIntentsPath(in.TenantID), req, s.treasuryHeaders())
	if err != nil || !resp.IsSuccess() {
		return nil, TreasuryFailure("payment initiation failed", resp, err)
	}

	var treasuryResp struct {
		IntentID         uuid.UUID       `json:"intent_id"`
		Status           string          `json:"status"`
		Amount           decimal.Decimal `json:"amount"`
		Currency         string          `json:"currency"`
		AuthorizationURL *string         `json:"authorization_url,omitempty"`
		InitiateURL      string          `json:"initiate_url,omitempty"`
	}
	if err := resp.DecodeJSON(&treasuryResp); err != nil {
		return nil, fmt.Errorf("decode treasury response: %w", err)
	}

	// Bind the checkout choice (billing period / plan / setup-fee inclusion) to this intent
	// on the subscription metadata. treasury's payment.succeeded event does not forward
	// intent metadata, so RenewSubscription recovers the choice via pending_intent_id and
	// applies it only for the matching payment — a stale abandoned checkout can never
	// silently change the billing period of a later invoice payment.
	if existingSub != nil {
		meta := make(map[string]any, len(existingSub.Metadata)+4)
		for k, v := range existingSub.Metadata {
			meta[k] = v
		}
		meta[MetaPendingBillingCycle] = string(cycle)
		meta[MetaPendingPlanCode] = plan.PlanCode
		meta[MetaPendingIntentID] = treasuryResp.IntentID.String()
		meta[MetaPendingSetupFee] = setupFeeIncluded
		if _, err := s.client.TenantSubscription.UpdateOneID(existingSub.ID).SetMetadata(meta).Save(ctx); err != nil {
			s.log.Warn("failed to record pending checkout choice", zap.String("tenant_id", in.TenantID.String()), zap.Error(err))
		}
	}

	return &InitiateSubscriptionResult{
		IntentID:         treasuryResp.IntentID,
		Status:           treasuryResp.Status,
		Amount:           treasuryResp.Amount,
		Currency:         treasuryResp.Currency,
		AuthorizationURL: treasuryResp.AuthorizationURL,
		InitiateURL:      treasuryResp.InitiateURL,
	}, nil
}

// CreateSubscription provisions a new subscription for a tenant.
// ensureTenant lazily seeds the local tenant projection if it does not exist yet.
// auth is the source of truth; the full record arrives later via the auth.tenant
// sync, which upserts over this minimal row. Without a slug we cannot create a
// valid projection (slug is NOT NULL/unique), so we let the caller proceed and
// surface the underlying FK error. Constraint errors (concurrent create) are
// treated as success.
func (s *Service) ensureTenant(ctx context.Context, id uuid.UUID, slug, name string) error {
	if id == uuid.Nil {
		return nil
	}
	exists, err := s.client.Tenant.Query().Where(enttenant.IDEQ(id)).Exist(ctx)
	if err != nil {
		return fmt.Errorf("check tenant: %w", err)
	}
	if exists {
		return nil
	}
	if slug == "" {
		// Nothing we can seed with; the downstream FK will report the missing tenant.
		return nil
	}
	if name == "" {
		name = slug
	}
	if _, err := s.client.Tenant.Create().
		SetID(id).
		SetName(name).
		SetSlug(slug).
		SetStatus("active").
		SetSyncStatus("pending").
		Save(ctx); err != nil && !ent.IsConstraintError(err) {
		return err
	}
	s.log.Info("seeded tenant projection for subscription", zap.String("tenant_id", id.String()), zap.String("slug", slug))
	return nil
}

func (s *Service) CreateSubscription(ctx context.Context, in CreateInput) (*SubscriptionResult, error) {
	// Demo + platform-owner tenants never own a subscription record.
	if err := s.guardExempt(ctx, in.TenantID); err != nil {
		return nil, err
	}

	// Subscription T&C must be accepted by the tenant before a self-serve subscription is
	// created. (Platform-owner admin assignment goes through a separate path and is exempt.)
	if !in.TermsLater && (!in.TermsAccepted || in.TermsVersion == "") {
		return nil, ErrTermsNotAccepted
	}

	// Ensure the local tenant projection exists before inserting the subscription.
	// At signup, auth-api calls this S2S immediately after creating the tenant —
	// before the async auth.tenant.created projection has run — so without this the
	// insert fails the tenant_subscriptions → tenants foreign key (SQLSTATE 23503).
	if err := s.ensureTenant(ctx, in.TenantID, in.TenantSlug, in.TenantName); err != nil {
		return nil, fmt.Errorf("ensure tenant projection: %w", err)
	}

	// Verify tenant doesn't already have a subscription
	exists, err := s.client.TenantSubscription.Query().
		Where(tenantsubscription.TenantIDEQ(in.TenantID)).
		Exist(ctx)
	if err != nil {
		return nil, fmt.Errorf("check existing subscription: %w", err)
	}
	if exists {
		// The handler sends a subscribed tenant's plan request to PurchaseAddOn first; this only
		// fires on a race between two first subscribes.
		return nil, conflictErr("subscription_exists", "This business already has a subscription. Choose a plan to change to or a service to add.")
	}

	// Lookup plan
	plan, err := s.client.SubscriptionPlan.Query().
		Where(
			subscriptionplan.PlanCodeEQ(in.PlanCode),
			subscriptionplan.IsActiveEQ(true),
		).
		WithFeatures(func(q *ent.PlanFeatureQuery) {
			q.Where(planfeature.IsIncludedEQ(true))
		}).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("plan not found: %s", in.PlanCode)
		}
		return nil, fmt.Errorf("lookup plan: %w", err)
	}
	// Non-public plans (e.g. ETIMS_API_BUNDLED, an eligibility-gated cross-sell tier — see
	// AssignProductPlan) are admin/product-overlay-only. That other path never calls
	// CreateSubscription (AssignPlanToTenant/AssignProductPlan write TenantSubscription/
	// ProductSubscription directly), so this guard only ever blocks the self-serve route it's
	// meant to close — a plan hidden from the public /plans LISTING was otherwise still directly
	// claimable here by anyone who knew its code, since is_public was never actually enforced as
	// an access check until now.
	if !plan.IsPublic {
		return nil, fmt.Errorf("plan not found: %s", in.PlanCode)
	}
	// A business cannot take a plan sold by quote on its own. TermsLater is set for auth-api's sign-up
	// and for the platform owner only.
	if IsCustomQuotePlan(plan) && !in.TermsLater {
		return nil, contactSalesErr(plan)
	}

	// Resolve the tenant's chosen billing period (MONTHLY/SEMI_ANNUAL/ANNUAL); empty
	// defaults to the plan's own cycle, then MONTHLY.
	cycle, err := NormalizeBillingCycle(in.BillingCycle)
	if err != nil {
		return nil, err
	}
	if cycle == "" {
		if c, cerr := NormalizeBillingCycle(plan.BillingCycle); cerr == nil && c != "" {
			cycle = c
		} else {
			cycle = tenantsubscription.BillingCycleMONTHLY
		}
	}

	now := time.Now().UTC()
	status := tenantsubscription.StatusTRIAL
	var trialEndsAt *time.Time
	periodEnd := ResolvePeriodEnd(now, string(cycle)) // perpetual for ONE_TIME, else +1 period

	if in.PlanTrialOnly {
		in.TrialDays = min(in.TrialDays, plan.FreeTrialDays)
	}
	if in.TrialDays > 0 {
		t := now.Add(time.Duration(in.TrialDays) * 24 * time.Hour)
		trialEndsAt = &t
		periodEnd = t
	} else {
		status = tenantsubscription.StatusACTIVE
	}

	// Use a transaction for atomicity
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("start transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	create := tx.TenantSubscription.Create().
		SetTenantID(in.TenantID).
		SetPlanID(plan.ID).
		SetStatus(status).
		SetBillingCycle(cycle).
		SetCurrentPeriodStart(now).
		SetCurrentPeriodEnd(periodEnd).
		// Every subscription gets its own shareable referral code on creation.
		SetReferralCode(generateReferralCode())

	if trialEndsAt != nil {
		create.SetTrialEndsAt(*trialEndsAt)
	}
	if in.BundleCode != "" {
		create.SetBundleCode(in.BundleCode)
	}
	// Snapshot the plan's one-time setup fee onto the subscription; billed once on the
	// first invoice (guarded by setup_fee_charged_at), never on renewal. A billing period
	// of SetupFeeWaiverMonths (6) or longer waives it entirely (amount stays 0 with an
	// audit trail in metadata) — and no other special discount applies to waived subs.
	// The plan's waiver threshold is copied onto the subscription so later checks (renewal,
	// billing-period switch, invoicing, coupons) read the subscription alone.
	waiverMonths := WaiverMonths(plan.Metadata)
	if plan.SetupFee > 0 {
		if CycleWaivesSetupFee(string(cycle), waiverMonths) {
			create.SetMetadata(map[string]any{
				MetaSetupFeeWaived:          true,
				MetaSetupFeeWaivedAmount:    plan.SetupFee,
				MetaSetupFeeWaiverReason:    SetupFeeWaiverReason(string(cycle), waiverMonths),
				MetaSetupFeeWaiverMinMonths: waiverMonths,
			})
		} else {
			create.SetMetadata(map[string]any{MetaSetupFeeWaiverMinMonths: waiverMonths})
			create.SetSetupFeeAmount(plan.SetupFee)
		}
	}

	// Record the T&C acceptance captured above (audit trail of version + who + when).
	if in.TermsAccepted && in.TermsVersion != "" {
		create.SetTermsVersion(in.TermsVersion).SetTermsAcceptedAt(now)
		if in.TermsAcceptedBy != uuid.Nil {
			create.SetTermsAcceptedBy(in.TermsAcceptedBy)
		}
	}
	// New subscriptions start active for dormancy purposes.
	create.SetLastActivityAt(now)

	// Type-A referral attribution: if the tenant signed up via a referral code, record the
	// referrer so they are credited when this tenant pays. A tenant cannot refer itself.
	if in.ReferredByCode != "" {
		if referrerID, ok := s.resolveReferrer(ctx, in.ReferredByCode); ok && referrerID != in.TenantID {
			create.SetReferredBy(referrerID)
		}
	}

	sub, err := create.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("create subscription: %w", err)
	}

	// Every brand-new subscription auto-activates the products its plan covers (plus auth and
	// subscription), no tenant action needed. See PlanDefaultProductCodes.
	if _, err = insertPlanDefaultProducts(ctx, tx.Client(), sub.ID, plan.ID, now); err != nil {
		return nil, err
	}

	// Publish outbox event
	s.writeOutboxEvent(ctx, tx, sub.TenantID, "subscription", sub.ID, "created", map[string]any{
		"tenant_id":     sub.TenantID.String(),
		"plan_code":     plan.PlanCode,
		"plan_name":     plan.Name,
		"status":        string(status),
		"bundle_code":   in.BundleCode,
		"trial_days":    in.TrialDays,
		"billing_cycle": string(cycle),
		"notification": map[string]any{
			"target": "tenant_admin",
		},
	})

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}

	return s.buildResult(sub, plan), nil
}

// ChangePlan moves a tenant to another plan. The platform owner's change applies at once with no
// charge for the rest of the period. A tenant's own move follows timeMainPlanMove: a dearer plan
// starts now and the rest of the period is billed at the difference, a cheaper one starts at the
// next renewal.
func (s *Service) ChangePlan(ctx context.Context, in ChangePlanInput) (*SubscriptionResult, error) {
	res, _, err := s.changePlan(ctx, in)
	return res, err
}

// changePlan is ChangePlan with the payment to collect for the rest of the period, when one was
// invoiced.
func (s *Service) changePlan(ctx context.Context, in ChangePlanInput) (*SubscriptionResult, *AddOnPayment, error) {
	// Demo + platform-owner tenants never own a subscription record.
	if err := s.guardExempt(ctx, in.TenantID); err != nil {
		return nil, nil, err
	}

	sub, err := s.getSubscription(ctx, in.TenantID)
	if err != nil {
		return nil, nil, err
	}

	// Only ACTIVE or TRIAL subscriptions can change plans
	if !grantsAccess(sub.Status) {
		return nil, nil, fmt.Errorf("cannot change plan in %s status", sub.Status)
	}

	newPlan, err := s.client.SubscriptionPlan.Query().
		Where(
			subscriptionplan.PlanCodeEQ(in.NewPlanCode),
			subscriptionplan.IsActiveEQ(true),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil, fmt.Errorf("plan not found: %s", in.NewPlanCode)
		}
		return nil, nil, fmt.Errorf("lookup plan: %w", err)
	}
	oldPlan, err := s.client.SubscriptionPlan.Get(ctx, sub.PlanID)
	if err != nil {
		return nil, nil, fmt.Errorf("lookup current plan: %w", err)
	}

	cycle, err := NormalizeBillingCycle(in.BillingCycle)
	if err != nil {
		return nil, nil, err
	}
	if newPlan.ID == oldPlan.ID && cycle == "" {
		return nil, nil, fmt.Errorf("the subscription is already on %s", newPlan.Name)
	}

	now := time.Now().UTC()
	// An upgrade the tenant makes with paid time left applies now; the rest of the period is
	// billed at the difference after the commit (see plan_switch.go).
	var proration ProratedCharge
	if !in.ByPlatform {
		// Self-serve rules: hidden plans (eligibility-gated tiers) stay admin-only, plans sold by
		// quote need an agreed price, and one-time licences are bought through checkout.
		if !newPlan.IsPublic {
			return nil, nil, fmt.Errorf("plan not found: %s", in.NewPlanCode)
		}
		if newPlan.ID != oldPlan.ID && IsCustomQuotePlan(newPlan) {
			return nil, nil, contactSalesErr(newPlan)
		}
		if oldPlan.BillingCycle == "ONE_TIME" || newPlan.BillingCycle == "ONE_TIME" {
			return nil, nil, fmt.Errorf("one-time licences are bought through checkout")
		}
		timing, err := timeMainPlanMove(sub, oldPlan, newPlan, now)
		if err != nil {
			return nil, nil, err
		}
		if timing.atRenewal {
			// A cheaper plan starts at the next renewal (owner, 2026-11-14): the tenant keeps the
			// plan it paid for until then.
			if cycle != "" && cycle != sub.BillingCycle {
				if _, err := s.UpdateBillingCycle(ctx, in.TenantID, string(cycle)); err != nil {
					return nil, nil, err
				}
				if sub, err = s.getSubscription(ctx, in.TenantID); err != nil {
					return nil, nil, err
				}
			}
			if err := s.schedulePlanChange(ctx, sub, oldPlan, newPlan, sub.CurrentPeriodEnd, ChangeSourceTenant, in.RequestedBy); err != nil {
				return nil, nil, err
			}
			res, err := s.GetSubscriptionResult(ctx, in.TenantID)
			return res, nil, err
		}
		if !in.FreeUntilRenewal {
			proration = timing.charge
		}
	}

	metadata := cloneMetadata(sub.Metadata)
	// The move replaces whatever was waiting: a scheduled change and any running trial.
	delete(metadata, MetaScheduledPlanChange)
	if t, ok := upgradeTrialOf(sub); ok {
		metadata = withTrialClosed(metadata, t, TrialOutcomePlanChanged, now)
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("start transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	if in.keep != nil {
		// The rows of the plan being left come first: a subscription without any gets the products of
		// the plan that stays as an add-on, not only the one the add-on row is on.
		if _, err = EnsurePlanDefaultProducts(ctx, tx.Client(), sub.ID); err != nil {
			return nil, nil, err
		}
	}
	update := tx.TenantSubscription.UpdateOneID(sub.ID).SetPlanID(newPlan.ID)
	if newPlan.ID != sub.PlanID {
		update.ClearCustomBasePrice().ClearCustomPriceReason()
		keepInvoicedPrice(metadata, sub, oldPlan)
	}

	// Optional billing-period switch alongside the plan change (effective next renewal).
	// A >= 6-month period waives the still-uncharged one-time setup fee (audit in metadata).
	// The new plan's waiver threshold applies from now on.
	waiverMonths := WaiverMonths(newPlan.Metadata)
	metadata[MetaSetupFeeWaiverMinMonths] = waiverMonths
	if cycle != "" && cycle != tenantsubscription.BillingCycleONE_TIME {
		update.SetBillingCycle(cycle)
		if sub.SetupFeeChargedAt == nil && sub.SetupFeeAmount > 0 && CycleWaivesSetupFee(string(cycle), waiverMonths) {
			metadata[MetaSetupFeeWaived] = true
			metadata[MetaSetupFeeWaivedAmount] = sub.SetupFeeAmount
			metadata[MetaSetupFeeWaiverReason] = SetupFeeWaiverReason(string(cycle), waiverMonths)
			update.SetSetupFeeAmount(0)
		}
	}

	updated, err := update.SetMetadata(metadata).Save(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("update subscription plan: %w", err)
	}
	if newPlan.ID != oldPlan.ID {
		if in.keep != nil {
			// The old main plan stays as an add-on. Its row is written before the product sync, which
			// then leaves the products of that plan on.
			if err = upsertProductLine(ctx, tx.Client(), sub.ID, in.keep.product, in.keepLine, now); err != nil {
				return nil, nil, fmt.Errorf("keep %s as an add-on: %w", oldPlan.PlanCode, err)
			}
		}
		// Product rows follow the plan: the new plan's products are added, the old plan's
		// products it does not include are switched off (overlays and add-ons are kept).
		if _, _, err = SyncPlanProducts(ctx, tx.Client(), sub.ID, oldPlan.ID); err != nil {
			return nil, nil, fmt.Errorf("sync plan products: %w", err)
		}
		// Add-ons the new main plan covers in full end now, with a credit for the unused days of a
		// paid period; the rest are repriced against the new plan at the next renewal.
		if _, err = retireCoveredAddOns(ctx, tx.Client(), updated, newPlan.ID, oldPlan, true, now); err != nil {
			return nil, nil, fmt.Errorf("retire covered add-ons: %w", err)
		}
		s.emitPlanChanged(ctx, tx, updated, oldPlan, newPlan)
	}

	if err = tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit: %w", err)
	}
	var pay *AddOnPayment
	if newPlan.ID != oldPlan.ID {
		if s.planApplied != nil {
			s.planApplied(ctx, updated, oldPlan, newPlan)
		}
		bill := UpgradeBill{From: oldPlan, To: newPlan, Charge: proration}
		if k := in.keep; k != nil {
			bill.Kept = &AddOnBill{ProductCode: k.product.Code, Plan: k.plan, Share: k.share, Proration: k.charge, NextPeriodMonthly: k.share.ChargedPrice}
			if in.ByPlatform || in.FreeUntilRenewal {
				bill.Kept.Proration.NetAmount = 0
			}
		}
		if s.invoiceUpgrade != nil && bill.due() {
			pay = s.raiseInvoice(ctx, updated, newPlan, func(ictx context.Context) (*AddOnPayment, error) { return s.invoiceUpgrade(ictx, updated, bill) })
		}
	}
	// After the invoice above, so the two never write the subscription's invoice markers at once.
	s.afterBillingPlanChange(sub.TenantID, BillingPlanIDFor(sub), BillingPlanIDFor(updated))

	res, err := s.GetSubscriptionResult(ctx, in.TenantID)
	return res, pay, err
}

// CancelSubscription cancels a tenant's subscription.
func (s *Service) CancelSubscription(ctx context.Context, in CancelInput) (*SubscriptionResult, error) {
	sub, err := s.getSubscription(ctx, in.TenantID)
	if err != nil {
		return nil, err
	}

	if !canTransition(sub.Status, tenantsubscription.StatusCANCELLED) {
		return nil, fmt.Errorf("cannot cancel from %s status", sub.Status)
	}

	now := time.Now().UTC()

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("start transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	sub, err = s.closeSubscriptionTx(ctx, tx, sub, in.Reason, TrialOutcomeCancelled, "tenant_subscription_cancelled", now)
	if err != nil {
		return nil, err
	}

	// The cancellation email names the plan and the date access ends.
	cancelled := map[string]any{
		"tenant_id": sub.TenantID.String(),
		"reason":    in.Reason,
		"notification": map[string]any{
			"target": "tenant_admin",
		},
	}
	if p, perr := tx.SubscriptionPlan.Get(ctx, sub.PlanID); perr == nil {
		cancelled["plan_code"], cancelled["plan_name"] = p.PlanCode, p.Name
	}
	if !sub.CurrentPeriodEnd.IsZero() {
		cancelled["access_until"] = sub.CurrentPeriodEnd.Format("02 Jan 2006")
	}
	s.writeOutboxEvent(ctx, tx, sub.TenantID, "subscription", sub.ID, "cancelled", cancelled)

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}

	plan, _ := s.client.SubscriptionPlan.Query().
		Where(subscriptionplan.IDEQ(sub.PlanID)).
		WithFeatures(func(q *ent.PlanFeatureQuery) {
			q.Where(planfeature.IsIncludedEQ(true))
		}).
		Only(ctx)

	return s.buildResult(sub, plan), nil
}

// closeSubscriptionTx is the part of closing a subscription that a cancellation and a tenant merge
// share: status CANCELLED, no running trial or waiting plan change, add-ons ended with it, and its
// assigned email licences suspended (suspendReason). The caller writes its own events.
func (s *Service) closeSubscriptionTx(ctx context.Context, tx *ent.Tx, sub *ent.TenantSubscription, reason, trialOutcome, suspendReason string, now time.Time) (*ent.TenantSubscription, error) {
	update := tx.TenantSubscription.UpdateOneID(sub.ID).
		SetStatus(tenantsubscription.StatusCANCELLED).
		SetCancelledAt(now)
	if _, hasTrial := upgradeTrialOf(sub); hasTrial || sub.Metadata[MetaScheduledPlanChange] != nil {
		meta := cloneMetadata(sub.Metadata)
		delete(meta, MetaScheduledPlanChange)
		if t, ok := upgradeTrialOf(sub); ok {
			meta = withTrialClosed(meta, t, trialOutcome, now)
		}
		update.SetMetadata(meta)
	}
	if reason != "" {
		update.SetCancelReason(reason)
	}
	sub, err := update.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("cancel subscription: %w", err)
	}
	// Add-ons end with the main subscription (and come back if it is renewed).
	if err := s.SyncAddOnsWithMainTx(ctx, tx, sub); err != nil {
		return nil, fmt.Errorf("sync add-ons: %w", err)
	}
	// Suspending the licences in the same transaction belongs here, where the licensing logic
	// lives (plan Part 3E), not in email-provisioner's bridge, which acts on the events.
	if err := s.cascadeSuspendEmailLicensesTx(ctx, tx, sub, suspendReason); err != nil {
		return nil, err
	}
	return sub, nil
}

// MergeCloseReason is the cancel reason of a subscription closed by a tenant merge.
func MergeCloseReason(targetSlug string) string { return "Merged into " + targetSlug }

// CloseForMergeTx closes S's subscription in a tenant merge's transaction. It sends no
// cancellation email (S was not cancelled; it became an outlet of the target) and writes
// tenant.subscription.updated so the other services re-read S's access. An already closed
// subscription is left as it is. It returns whether it closed one.
func (s *Service) CloseForMergeTx(ctx context.Context, tx *ent.Tx, sub *ent.TenantSubscription, targetSlug string) (*ent.TenantSubscription, bool, error) {
	if sub.Status == tenantsubscription.StatusCANCELLED || sub.Status == tenantsubscription.StatusEXPIRED {
		return sub, false, nil
	}
	sub, err := s.closeSubscriptionTx(ctx, tx, sub, MergeCloseReason(targetSlug), TrialOutcomeMerged, "tenant_merged", time.Now().UTC())
	if err != nil {
		return nil, false, err
	}
	s.emitSubscriptionUpdatedTx(ctx, tx, sub, "merged")
	return sub, true, nil
}

// RenewSubscription renews an expired or cancelled subscription.
func (s *Service) RenewSubscription(ctx context.Context, in RenewInput) (*SubscriptionResult, error) {
	sub, err := s.getSubscription(ctx, in.TenantID)
	if err != nil {
		return nil, err
	}

	if !canTransition(sub.Status, tenantsubscription.StatusACTIVE) {
		return nil, fmt.Errorf("cannot renew from %s status", sub.Status)
	}

	// Recover the billing period/plan chosen at checkout: InitiateSubscription binds the
	// choice to the treasury intent via pending_* metadata (the payment.succeeded event
	// carries no intent metadata). Applied only when the paying intent matches, so a stale
	// abandoned checkout never changes the cycle of a later invoice payment.
	planCode := in.PlanCode
	cycleStr := in.BillingCycle
	setupFeePaid := false
	pendingIntent, _ := sub.Metadata[MetaPendingIntentID].(string)
	if in.IntentID != "" && pendingIntent == in.IntentID {
		if planCode == "" {
			planCode, _ = sub.Metadata[MetaPendingPlanCode].(string)
		}
		if cycleStr == "" {
			cycleStr, _ = sub.Metadata[MetaPendingBillingCycle].(string)
		}
		setupFeePaid, _ = sub.Metadata[MetaPendingSetupFee].(bool)
	}

	// Use current plan or switch if specified
	planID := sub.PlanID
	var newPlan *ent.SubscriptionPlan
	if planCode != "" {
		newPlan, err = s.client.SubscriptionPlan.Query().
			Where(
				subscriptionplan.PlanCodeEQ(planCode),
				subscriptionplan.IsActiveEQ(true),
			).Only(ctx)
		if err != nil {
			return nil, fmt.Errorf("plan not found: %s", planCode)
		}
	}

	// Switch the billing period when the tenant chose a new one for this renewal.
	cycle := sub.BillingCycle
	if c, cerr := NormalizeBillingCycle(cycleStr); cerr == nil && c != "" {
		cycle = c
	}

	now := time.Now().UTC()
	// Pay-early stacking: extend from the later of now and the current period end so a
	// tenant who pays before expiry keeps their remaining paid days instead of losing them.
	base := now
	if sub.CurrentPeriodEnd.After(now) {
		base = sub.CurrentPeriodEnd
	}
	// A ONE_TIME licence is perpetual — the initial "renewal" that settles its purchase payment
	// must set a far-future period, not stack a single month.
	periodEnd := ResolvePeriodEnd(base, string(cycle))

	// Clear grace + invoice/reminder markers now that payment has been received; the
	// pending checkout markers are one-shot and consumed (or discarded) here too.
	cleanedMeta := make(map[string]any, len(sub.Metadata))
	for k, v := range sub.Metadata {
		switch k {
		case "grace_until", "last_grace_reminder_date", MetaTrialLapsedAt,
			MetaPendingBillingCycle, MetaPendingPlanCode, MetaPendingIntentID, MetaPendingSetupFee:
			// drop — grace ended on payment; checkout choice applied above
		default:
			cleanedMeta[k] = v
		}
	}

	// Setup-fee waiver: a >= 6-month billing period waives the (still-uncharged) one-time
	// setup fee. Stamp the audit trail so the next invoice never bills it.
	waiverMonths := WaiverMonths(sub.Metadata)
	waiveSetupFee := sub.SetupFeeChargedAt == nil && sub.SetupFeeAmount > 0 && CycleWaivesSetupFee(string(cycle), waiverMonths)
	if waiveSetupFee {
		cleanedMeta[MetaSetupFeeWaived] = true
		cleanedMeta[MetaSetupFeeWaivedAmount] = sub.SetupFeeAmount
		cleanedMeta[MetaSetupFeeWaiverReason] = SetupFeeWaiverReason(string(cycle), waiverMonths)
	}
	if in.IntentID != "" {
		cleanedMeta[MetaRenewedIntents] = appendRenewedIntent(sub.Metadata, in.IntentID)
	}

	// A plan paid for early takes effect on the renewal date (base), like any upgrade made
	// before the current period ends; with no paid time left it applies now. A scheduled
	// change whose date has passed is applied here too, since the invoice just paid billed it.
	// One-time licences switch at once: their period end is perpetual.
	if newPlan != nil && newPlan.ID != sub.PlanID {
		if base.After(now) && grantsAccess(sub.Status) && newPlan.BillingCycle != "ONE_TIME" {
			if cur, cerr := s.client.SubscriptionPlan.Get(ctx, sub.PlanID); cerr == nil && cur.BillingCycle != "ONE_TIME" {
				cleanedMeta[MetaScheduledPlanChange] = encodeMeta(&ScheduledPlanChange{
					PlanID: newPlan.ID, PlanCode: newPlan.PlanCode, PlanName: newPlan.Name,
					FromPlanID: cur.ID, FromPlanCode: cur.PlanCode, FromPlanName: cur.Name,
					EffectiveAt: base, Source: ChangeSourceCheckout, RequestedAt: now,
				})
			} else {
				planID = newPlan.ID
			}
		} else {
			planID = newPlan.ID
		}
	} else if pc, ok := PendingPlanChange(sub); ok && !now.Before(pc.EffectiveAt) {
		planID = pc.PlanID
	}
	if planID != sub.PlanID {
		delete(cleanedMeta, MetaScheduledPlanChange)
		if t, ok := upgradeTrialOf(sub); ok {
			outcome := TrialOutcomePlanChanged
			if t.PlanID == planID {
				outcome = TrialOutcomePaid
			}
			cleanedMeta = withTrialClosed(cleanedMeta, t, outcome, now)
		}
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("start transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	update := tx.TenantSubscription.UpdateOneID(sub.ID).
		SetPlanID(planID).
		SetStatus(tenantsubscription.StatusACTIVE).
		SetBillingCycle(cycle).
		// base (not now): the new cycle starts where the paid-for time actually begins — the
		// old period's end when paying early (pay-early stacking above), or now when there was
		// no remaining paid time. Stamping "now" unconditionally here used to record a period
		// start that lagged behind reality by however early the tenant paid, which is also what
		// every usage counter keys off (see billing.UsageCounterKey) — a wrong period_start
		// otherwise drags the usage-reset boundary out of sync with the period it's supposed to
		// represent.
		SetCurrentPeriodStart(base).
		SetCurrentPeriodEnd(periodEnd).
		SetMetadata(cleanedMeta).
		ClearCancelledAt().
		ClearCancelReason().
		ClearTrialEndsAt()
	if planID != sub.PlanID {
		update.ClearCustomBasePrice().ClearCustomPriceReason()
	}
	if waiveSetupFee {
		update.SetSetupFeeAmount(0)
	} else if setupFeePaid && sub.SetupFeeChargedAt == nil {
		// The checkout amount for this intent included the setup fee — mark it charged so
		// the next invoice never bills it again.
		update.SetSetupFeeChargedAt(now)
	}
	// One renewal per paid invoice or intent. The same invoice can be reported paid twice (a
	// hand-recorded payment, then the gateway's late settlement of the same money; each publishes
	// payment.succeeded with intent_id = the invoice id) and each call used to add a period:
	// alpha-china-market's single payment on 2026-10-05 moved it to Nov 5 - Dec 5. The update
	// matches only while the id is not yet recorded; Postgres re-checks that under the row lock,
	// so two concurrent deliveries cannot both renew.
	if in.IntentID != "" {
		update.Where(notRenewedFor(in.IntentID))
	}
	renewed, uerr := update.Save(ctx)
	if ent.IsNotFound(uerr) && in.IntentID != "" {
		_ = tx.Rollback()
		err = nil
		s.log.Info("subscription already renewed for this payment, skipping",
			zap.String("tenant_id", in.TenantID.String()), zap.String("intent_id", in.IntentID))
		current, gerr := s.getSubscription(ctx, in.TenantID)
		if gerr != nil {
			return nil, gerr
		}
		plan, _ := s.client.SubscriptionPlan.Query().Where(subscriptionplan.IDEQ(current.PlanID)).
			WithFeatures(func(q *ent.PlanFeatureQuery) { q.Where(planfeature.IsIncludedEQ(true)) }).Only(ctx)
		return s.buildResult(current, plan), nil
	}
	if uerr != nil {
		err = uerr
		return nil, fmt.Errorf("renew subscription: %w", err)
	}
	prevPlanID := sub.PlanID
	sub = renewed
	if sub.PlanID != prevPlanID {
		// A renewal that moved the plan syncs the product rows, as ChangePlan does.
		if _, _, err = SyncPlanProducts(ctx, tx.Client(), sub.ID, prevPlanID); err != nil {
			return nil, fmt.Errorf("sync plan products: %w", err)
		}
		// The renewal invoice was priced against the new plan, so a covered add-on was not billed
		// and gets no credit.
		if _, err = retireCoveredAddOns(ctx, tx.Client(), sub, sub.PlanID, nil, false, now); err != nil {
			return nil, fmt.Errorf("retire covered add-ons: %w", err)
		}
	}
	// Add-ons renew with the main plan: those cancelled at period end are retired, a cheaper tier
	// waiting for the renewal takes over, and add-ons switched off with the main plan or on trial
	// with it are active again.
	var renewedAddOns int
	if renewedAddOns, err = applyAddOnsAtRenewal(ctx, tx.Client(), sub, now); err != nil {
		return nil, fmt.Errorf("renew add-ons: %w", err)
	}
	if renewedAddOns > 0 {
		s.emitSubscriptionUpdatedTx(ctx, tx, sub, "addons_renewed")
	}
	if err = s.SyncAddOnsWithMainTx(ctx, tx, sub); err != nil {
		return nil, fmt.Errorf("sync add-ons: %w", err)
	}

	renewedPayload := map[string]any{
		"tenant_id":     sub.TenantID.String(),
		"billing_cycle": string(cycle),
		"period_end":    periodEnd.Format(time.RFC3339),
		"notification": map[string]any{
			"target": "tenant_admin",
		},
	}
	if pay := in.Payment; pay != nil {
		// The renewal confirmation is also the payment confirmation (notifications-api
		// subscription_renewed), so it carries what was paid.
		renewedPayload["amount_paid"] = pay.Amount
		renewedPayload["currency"] = pay.Currency
		renewedPayload["payment_method"] = pay.Method
		renewedPayload["payment_reference"] = pay.Reference
	}
	if in.IntentID != "" {
		renewedPayload["intent_id"] = in.IntentID
	}
	if p, perr := tx.SubscriptionPlan.Get(ctx, sub.PlanID); perr == nil {
		renewedPayload["plan_code"] = p.PlanCode
		renewedPayload["plan_name"] = p.Name
		// A renewal that moved plan_id tells auth-api and other services, as ChangePlan does.
		if sub.PlanID != prevPlanID {
			if old, oerr := tx.SubscriptionPlan.Get(ctx, prevPlanID); oerr == nil {
				s.emitPlanChanged(ctx, tx, sub, old, p)
			}
		}
	}
	s.writeOutboxEvent(ctx, tx, sub.TenantID, "subscription", sub.ID, "renewed", renewedPayload)

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	// The included allowance follows a plan the renewal moved to.
	s.NotifyPlanApplied(ctx, sub, prevPlanID)

	plan, _ := s.client.SubscriptionPlan.Query().
		Where(subscriptionplan.IDEQ(sub.PlanID)).
		WithFeatures(func(q *ent.PlanFeatureQuery) {
			q.Where(planfeature.IsIncludedEQ(true))
		}).
		Only(ctx)

	return s.buildResult(sub, plan), nil
}

// UpdateBillingCycle changes the tenant's billing period (MONTHLY/SEMI_ANNUAL/ANNUAL),
// effective from the next renewal/invoice. When the new period is >= SetupFeeWaiverMonths
// (6) and the one-time setup fee has not been charged yet, the fee is waived immediately
// (audit trail in metadata). No other special discount applies to a waived subscription.
func (s *Service) UpdateBillingCycle(ctx context.Context, tenantID uuid.UUID, billingCycle string) (*SubscriptionResult, error) {
	if err := s.guardExempt(ctx, tenantID); err != nil {
		return nil, err
	}
	cycle, err := NormalizeBillingCycle(billingCycle)
	if err != nil {
		return nil, err
	}
	if cycle == "" {
		return nil, fmt.Errorf("billing_cycle is required")
	}
	if cycle == tenantsubscription.BillingCycleONE_TIME {
		return nil, fmt.Errorf("cannot switch a subscription to ONE_TIME")
	}

	sub, err := s.getSubscription(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if sub.Status != tenantsubscription.StatusACTIVE && sub.Status != tenantsubscription.StatusTRIAL {
		return nil, fmt.Errorf("cannot change billing cycle in %s status", sub.Status)
	}

	update := s.client.TenantSubscription.UpdateOneID(sub.ID).SetBillingCycle(cycle)
	waiverMonths := WaiverMonths(sub.Metadata)
	if sub.SetupFeeChargedAt == nil && sub.SetupFeeAmount > 0 && CycleWaivesSetupFee(string(cycle), waiverMonths) {
		meta := make(map[string]any, len(sub.Metadata)+3)
		for k, v := range sub.Metadata {
			meta[k] = v
		}
		meta[MetaSetupFeeWaived] = true
		meta[MetaSetupFeeWaivedAmount] = sub.SetupFeeAmount
		meta[MetaSetupFeeWaiverReason] = SetupFeeWaiverReason(string(cycle), waiverMonths)
		update.SetSetupFeeAmount(0).SetMetadata(meta)
	}
	if _, err := update.Save(ctx); err != nil {
		return nil, fmt.Errorf("update billing cycle: %w", err)
	}
	return s.GetSubscriptionResult(ctx, tenantID)
}

// SwitchPlanByID changes the plan for a subscription identified by its UUID. Platform owner
// only (the handler enforces it), so the change applies at once.
func (s *Service) SwitchPlanByID(ctx context.Context, subscriptionID uuid.UUID, newPlanCode string) (*SubscriptionResult, error) {
	sub, err := s.client.TenantSubscription.Get(ctx, subscriptionID)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("subscription not found")
		}
		return nil, fmt.Errorf("lookup subscription: %w", err)
	}
	return s.ChangePlan(ctx, ChangePlanInput{
		TenantID:    sub.TenantID,
		NewPlanCode: newPlanCode,
		ByPlatform:  true,
	})
}

// ActivateProduct enables a product subscription within a tenant subscription.
func (s *Service) ActivateProduct(ctx context.Context, tenantID uuid.UUID, productCode string) error {
	return s.AssignProductPlan(ctx, tenantID, productCode, "")
}

// AssignProductPlan activates a per-product subscription for a tenant and, when planCode is
// non-empty, points it at that plan via override_plan_id so the plan's features/limits are
// merged into the tenant's COMPOSITE entitlements (multi-use-case: e.g. POS main plan + a
// TruLoad product line). Emits tenant.subscription.updated so caches/JWTs refresh.
func (s *Service) AssignProductPlan(ctx context.Context, tenantID uuid.UUID, productCode, planCode string) error {
	// Demo + platform-owner tenants never own a subscription record.
	if err := s.guardExempt(ctx, tenantID); err != nil {
		return err
	}

	sub, err := s.getSubscription(ctx, tenantID)
	if err != nil {
		return err
	}
	if sub.Status != tenantsubscription.StatusACTIVE && sub.Status != tenantsubscription.StatusTRIAL {
		return fmt.Errorf("cannot activate products in %s status", sub.Status)
	}

	// Resolve the override plan (if a plan code was supplied) and its owning product. The product
	// is resolved up front so an unknown product_code fails clearly before any write. The same
	// row writer (commitProductLine) serves the self-service add-on path (PurchaseAddOn); a row
	// assigned here carries no add-on billing marker, so it stays unbilled as before.
	var overridePlanID *uuid.UUID
	if planCode != "" {
		plan, perr := s.resolveOverridePlan(ctx, tenantID, planCode)
		if perr != nil {
			return perr
		}
		overridePlanID = &plan.ID
	}
	prod, err := s.lookupProduct(ctx, productCode)
	if err != nil {
		return err
	}
	return s.commitProductLine(ctx, sub, prod, productLine{
		OverridePlanID: overridePlanID,
		Status:         productsubscription.StatusActive,
		DropMeta:       []string{MetaAddOnFollowedMain},
	}, "product_activated")
}

// DeactivateProduct disables a product subscription and refreshes composite entitlements.
func (s *Service) DeactivateProduct(ctx context.Context, tenantID uuid.UUID, productCode string) error {
	sub, err := s.getSubscription(ctx, tenantID)
	if err != nil {
		return err
	}

	existing, err := s.client.ProductSubscription.Query().
		Where(
			productsubscription.TenantSubscriptionIDEQ(sub.ID),
			productsubscription.ProductCodeEQ(productCode),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return fmt.Errorf("product subscription not found: %s", productCode)
		}
		return fmt.Errorf("lookup product subscription: %w", err)
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("start transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	now := time.Now().UTC()
	if err = tx.ProductSubscription.UpdateOneID(existing.ID).
		SetStatus(productsubscription.StatusInactive).
		SetNillableDeactivatedAt(&now).
		Exec(ctx); err != nil {
		return fmt.Errorf("deactivate product subscription: %w", err)
	}

	s.emitSubscriptionUpdatedTx(ctx, tx, sub, "product_deactivated")
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// GrantTenantFeature idempotently grants (or re-grants after a revoke) a single named
// feature_definitions code to a tenant, independent of any subscription plan. This is the
// mechanism for platform-admin-controlled add-ons (e.g. per-branch pricing, flash sales) that
// should NOT be bundled into a whole plan the way ProductSubscription/AssignProductPlan
// overlays are -- see tenant_feature_grant.go's schema doc. The grant only unlocks the feature
// code in GetSubscriptionResult's composite features union; the owning service's own
// tenant-facing settings page still gates the actual on/off switch behind FeatureEnabled(code).
func (s *Service) GrantTenantFeature(ctx context.Context, tenantID uuid.UUID, featureCode string, grantedBy uuid.UUID, notes string) error {
	if featureCode == "" {
		return fmt.Errorf("feature_code is required")
	}
	// Best-effort subscription lookup purely to emit the JWT-refresh event below -- a feature
	// grant is independent of subscription existence, so a lookup failure here isn't fatal.
	sub, _ := s.getSubscription(ctx, tenantID)

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("start transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	now := time.Now().UTC()
	existing, qerr := tx.TenantFeatureGrant.Query().
		Where(
			tenantfeaturegrant.TenantIDEQ(tenantID),
			tenantfeaturegrant.FeatureCodeEQ(featureCode),
		).
		Only(ctx)
	switch {
	case qerr == nil:
		upd := tx.TenantFeatureGrant.UpdateOneID(existing.ID).
			SetGrantedBy(grantedBy).
			SetGrantedAt(now).
			ClearRevokedAt().
			ClearRevokedBy()
		if notes != "" {
			upd = upd.SetNotes(notes)
		}
		if _, err = upd.Save(ctx); err != nil {
			return fmt.Errorf("update feature grant: %w", err)
		}
	case ent.IsNotFound(qerr):
		create := tx.TenantFeatureGrant.Create().
			SetTenantID(tenantID).
			SetFeatureCode(featureCode).
			SetGrantedBy(grantedBy).
			SetGrantedAt(now)
		if notes != "" {
			create = create.SetNotes(notes)
		}
		if _, err = create.Save(ctx); err != nil {
			return fmt.Errorf("create feature grant: %w", err)
		}
	default:
		err = fmt.Errorf("check feature grant: %w", qerr)
		return err
	}

	if sub != nil {
		s.emitSubscriptionUpdatedTx(ctx, tx, sub, "feature_granted")
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// RevokeTenantFeature marks a tenant's feature grant revoked (soft -- the row and its
// granted_by/granted_at/notes audit trail are kept, not deleted). Idempotent: revoking an
// already-revoked or nonexistent grant is a no-op.
func (s *Service) RevokeTenantFeature(ctx context.Context, tenantID uuid.UUID, featureCode string, revokedBy uuid.UUID) error {
	existing, err := s.client.TenantFeatureGrant.Query().
		Where(
			tenantfeaturegrant.TenantIDEQ(tenantID),
			tenantfeaturegrant.FeatureCodeEQ(featureCode),
			tenantfeaturegrant.RevokedAtIsNil(),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("lookup feature grant: %w", err)
	}

	sub, _ := s.getSubscription(ctx, tenantID)

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("start transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	now := time.Now().UTC()
	if err = tx.TenantFeatureGrant.UpdateOneID(existing.ID).
		SetRevokedAt(now).
		SetRevokedBy(revokedBy).
		Exec(ctx); err != nil {
		return fmt.Errorf("revoke feature grant: %w", err)
	}

	if sub != nil {
		s.emitSubscriptionUpdatedTx(ctx, tx, sub, "feature_revoked")
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// ListTenantFeatureGrants returns every ACTIVE (non-revoked) feature grant for a tenant, for
// the platform-admin "Add-on Features" panel.
func (s *Service) ListTenantFeatureGrants(ctx context.Context, tenantID uuid.UUID) ([]*ent.TenantFeatureGrant, error) {
	return s.client.TenantFeatureGrant.Query().
		Where(
			tenantfeaturegrant.TenantIDEQ(tenantID),
			tenantfeaturegrant.RevokedAtIsNil(),
		).
		Order(ent.Asc(tenantfeaturegrant.FieldFeatureCode)).
		All(ctx)
}

// activeTenantFeatureGrantCodes returns the feature codes of every active (non-revoked) grant
// for tenantID, for folding into GetSubscriptionResult's composite features union.
func (s *Service) activeTenantFeatureGrantCodes(ctx context.Context, tenantID uuid.UUID) ([]string, error) {
	return s.client.TenantFeatureGrant.Query().
		Where(
			tenantfeaturegrant.TenantIDEQ(tenantID),
			tenantfeaturegrant.RevokedAtIsNil(),
		).
		Select(tenantfeaturegrant.FieldFeatureCode).
		Strings(ctx)
}

// emitSubscriptionUpdatedTx writes the tenant.subscription.updated outbox event (with the
// tenant slug so downstream subscribers can invalidate slug-keyed Redis caches) inside tx.
// Used after product-subscription changes so auth re-mints JWTs with the new composite set.
func (s *Service) emitSubscriptionUpdatedTx(ctx context.Context, tx *ent.Tx, sub *ent.TenantSubscription, direction string) {
	tenantSlug := ""
	if t, terr := tx.Tenant.Get(ctx, sub.TenantID); terr == nil {
		tenantSlug = t.Slug
	}
	s.writeOutboxEvent(ctx, tx, sub.TenantID, "tenant", sub.TenantID, "subscription.updated", map[string]any{
		"tenant_id":   sub.TenantID.String(),
		"tenant_slug": tenantSlug,
		"direction":   direction,
	})
}

// cascadeSuspendEmailLicensesTx suspends every ASSIGNED EmailLicense of the
// subscription inside tx, publishing email.license.suspended for each so
// email-provisioner's already-built consumer locks the corresponding
// Stalwart mailboxes. Best-effort by design (see the caller) — a tenant with
// no email licenses at all is the common case, not an error.
func (s *Service) cascadeSuspendEmailLicensesTx(ctx context.Context, tx *ent.Tx, sub *ent.TenantSubscription, reason string) error {
	// Licences belong to the subscription, not the tenant id (until 2026-12-24 this filtered by the
	// tenant id and so never matched).
	tenantID := sub.TenantID
	licenses, err := tx.EmailLicense.Query().
		Where(emaillicense.TenantSubscriptionIDEQ(sub.ID), emaillicense.StatusEQ("ASSIGNED")).
		All(ctx)
	if err != nil {
		return fmt.Errorf("query assigned email licenses: %w", err)
	}

	for _, lic := range licenses {
		updated, err := tx.EmailLicense.UpdateOneID(lic.ID).
			SetStatus("SUSPENDED").
			SetSuspendReason(reason).
			Save(ctx)
		if err != nil {
			return fmt.Errorf("suspend email license %s: %w", lic.ID, err)
		}
		s.writeOutboxEvent(ctx, tx, tenantID, "email", lic.ID, "license.suspended", map[string]any{
			"license_id":        lic.ID.String(),
			"assigned_to_email": updated.AssignedToEmail,
			"domain":            "codevertexafrica.com",
			"suspend_reason":    reason,
		})
	}
	return nil
}

// ListProducts returns all product subscriptions for a tenant.
func (s *Service) ListProducts(ctx context.Context, tenantID uuid.UUID) ([]*ent.ProductSubscription, error) {
	sub, err := s.getSubscription(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	return s.client.ProductSubscription.Query().
		Where(productsubscription.TenantSubscriptionIDEQ(sub.ID)).
		All(ctx)
}

// ListSubscriptions returns all tenant subscriptions (Admin only).
func (s *Service) ListSubscriptions(ctx context.Context) ([]*SubscriptionResult, error) {
	subs, err := s.client.TenantSubscription.Query().
		WithPlan(func(q *ent.SubscriptionPlanQuery) {
			q.WithFeatures()
		}).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list subscriptions: %w", err)
	}

	results := make([]*SubscriptionResult, len(subs))
	for i, sub := range subs {
		results[i] = s.buildResult(sub, sub.Edges.Plan)
	}
	return results, nil
}

// ServiceSubscriptionEntry describes a tenant's subscription status for one service tag.
type ServiceSubscriptionEntry struct {
	ServiceTag       string     `json:"service_tag"`
	Status           string     `json:"status"` // "ACTIVE", "TRIAL", "EXPIRED", "CANCELLED", "NONE"
	PlanCode         *string    `json:"plan_code,omitempty"`
	PlanName         *string    `json:"plan_name,omitempty"`
	CurrentPeriodEnd *time.Time `json:"current_period_end,omitempty"`
}

// ServiceSubscriptionsResult is returned by GetServiceSubscriptions.
type ServiceSubscriptionsResult struct {
	TenantID     uuid.UUID                  `json:"tenant_id"`
	Subscription *SubscriptionResult        `json:"subscription,omitempty"`
	Services     []ServiceSubscriptionEntry `json:"services"`
}

// GetServiceSubscriptions returns a per-service-tag subscription view for a tenant.
// Each billable service tag is listed; only the tag matching the current plan is ACTIVE.
func (s *Service) GetServiceSubscriptions(ctx context.Context, tenantID uuid.UUID) (*ServiceSubscriptionsResult, error) {
	sub, err := s.client.TenantSubscription.Query().
		Where(tenantsubscription.TenantIDEQ(tenantID)).
		Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, fmt.Errorf("query subscription: %w", err)
	}

	result := &ServiceSubscriptionsResult{TenantID: tenantID}

	// Composite: a tenant is ACTIVE for every service tag covered by the plan in force (an
	// upgrade trial's plan while one runs) AND by any active per-product subscription's
	// override plan (multi-use-case tenants).
	activeTags := map[string]bool{}
	var inForce *ent.SubscriptionPlan
	if sub != nil {
		now := time.Now().UTC()
		if _, p, perr := s.loadPlanInForce(ctx, sub, now); perr == nil {
			inForce = p
			result.Subscription = s.buildResult(sub, p)
			s.attachSchedule(result.Subscription, sub, now)
			activeTags = s.activeServiceTags(ctx, sub, p)
		}
	}

	services := make([]ServiceSubscriptionEntry, 0, len(domain.AllServiceTags))
	for _, tag := range domain.AllServiceTags {
		entry := ServiceSubscriptionEntry{ServiceTag: tag, Status: "NONE"}
		if sub != nil && activeTags[tag] {
			entry.Status = string(sub.Status)
			if inForce != nil {
				code := inForce.PlanCode
				name := inForce.Name
				entry.PlanCode = &code
				entry.PlanName = &name
			}
			entry.CurrentPeriodEnd = &sub.CurrentPeriodEnd
		}
		services = append(services, entry)
	}
	result.Services = services
	return result, nil
}

// ExpiringSubscription represents a subscription nearing expiry.
type ExpiringSubscription struct {
	TenantID         uuid.UUID `json:"tenant_id"`
	PlanCode         string    `json:"plan_code"`
	PlanName         string    `json:"plan_name"`
	CurrentPeriodEnd time.Time `json:"current_period_end"`
	DaysRemaining    int       `json:"days_remaining"`
}

// ListExpiring returns ACTIVE and TRIAL subscriptions whose period (or trial) ends within the
// given number of days. Trials end at current_period_end too (every trial path keeps the two equal).
func (s *Service) ListExpiring(ctx context.Context, days int) ([]ExpiringSubscription, error) {
	now := time.Now().UTC()
	deadline := now.AddDate(0, 0, days)

	subs, err := s.client.TenantSubscription.Query().
		Where(
			tenantsubscription.StatusIn(tenantsubscription.StatusACTIVE, tenantsubscription.StatusTRIAL),
			tenantsubscription.CurrentPeriodEndGTE(now),
			tenantsubscription.CurrentPeriodEndLTE(deadline),
		).
		WithPlan().
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list expiring subscriptions: %w", err)
	}

	results := make([]ExpiringSubscription, 0, len(subs))
	for _, sub := range subs {
		daysLeft := int(sub.CurrentPeriodEnd.Sub(now).Hours() / 24)
		es := ExpiringSubscription{
			TenantID:         sub.TenantID,
			CurrentPeriodEnd: sub.CurrentPeriodEnd,
			DaysRemaining:    daysLeft,
		}
		if sub.Edges.Plan != nil {
			es.PlanCode = sub.Edges.Plan.PlanCode
			es.PlanName = sub.Edges.Plan.Name
		}
		results = append(results, es)
	}
	return results, nil
}

// activateFreePlan provisions a free plan subscription without going through Treasury.
func (s *Service) activateFreePlan(ctx context.Context, in InitiateSubscriptionInput, plan *ent.SubscriptionPlan) (*InitiateSubscriptionResult, error) {
	now := time.Now().UTC()
	periodEnd := now.AddDate(0, 1, 0)

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("start transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// Upsert: update if exists, create if not
	existing, err := tx.TenantSubscription.Query().
		Where(tenantsubscription.TenantIDEQ(in.TenantID)).
		Only(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, fmt.Errorf("query existing subscription: %w", err)
	}

	var saved *ent.TenantSubscription
	if existing != nil {
		upd := tx.TenantSubscription.UpdateOneID(existing.ID).
			SetPlanID(plan.ID).
			SetStatus(tenantsubscription.StatusACTIVE).
			SetCurrentPeriodStart(now).
			SetCurrentPeriodEnd(periodEnd).
			ClearCancelledAt().
			ClearCancelReason()
		if existing.PlanID != plan.ID {
			upd.ClearCustomBasePrice().ClearCustomPriceReason()
		}
		saved, err = upd.Save(ctx)
	} else {
		saved, err = tx.TenantSubscription.Create().
			SetTenantID(in.TenantID).
			SetPlanID(plan.ID).
			SetStatus(tenantsubscription.StatusACTIVE).
			SetCurrentPeriodStart(now).
			SetCurrentPeriodEnd(periodEnd).
			Save(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("provision free subscription: %w", err)
	}
	if _, err = EnsurePlanDefaultProducts(ctx, tx.Client(), saved.ID); err != nil {
		return nil, err
	}
	// A reactivated subscription brings back the add-ons that ended with it.
	if err = s.SyncAddOnsWithMainTx(ctx, tx, saved); err != nil {
		return nil, fmt.Errorf("sync add-ons: %w", err)
	}
	prevPlanID := uuid.Nil
	if existing != nil && existing.PlanID != plan.ID {
		prevPlanID = existing.PlanID
		if _, _, err = SyncPlanProducts(ctx, tx.Client(), saved.ID, prevPlanID); err != nil {
			return nil, fmt.Errorf("sync plan products: %w", err)
		}
	}

	s.writeOutboxEvent(ctx, tx, in.TenantID, "subscription", in.TenantID, "activated", map[string]any{
		"tenant_id": in.TenantID.String(),
		"plan_code": plan.PlanCode,
		"plan_name": plan.Name,
		"status":    "ACTIVE",
		"free_plan": true,
	})

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	if prevPlanID != uuid.Nil {
		s.NotifyPlanApplied(ctx, saved, prevPlanID)
	}

	zero := decimal.Zero
	status := "active"
	return &InitiateSubscriptionResult{
		IntentID: in.TenantID, // reuse tenant ID as a stable token for free plans
		Status:   status,
		Amount:   zero,
		Currency: plan.Currency,
	}, nil
}

// --- Helpers ---

func (s *Service) getSubscription(ctx context.Context, tenantID uuid.UUID) (*ent.TenantSubscription, error) {
	sub, err := s.client.TenantSubscription.Query().
		Where(tenantsubscription.TenantIDEQ(tenantID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("subscription not found for tenant")
		}
		return nil, fmt.Errorf("query subscription: %w", err)
	}
	return sub, nil
}

// SetAllowOverage flips the tenant's opt-in extra-usage master switch and publishes a
// tenant.subscription.updated event so auth-api refreshes the cached claim. Returns the
// rebuilt subscription result.
func (s *Service) SetAllowOverage(ctx context.Context, tenantID uuid.UUID, enabled bool) (*SubscriptionResult, error) {
	sub, err := s.getSubscription(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("start transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	upd := tx.TenantSubscription.UpdateOneID(sub.ID).SetAllowOverage(enabled)
	if enabled {
		upd = upd.SetOverageEnabledAt(time.Now().UTC())
	}
	sub, err = upd.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("update allow_overage: %w", err)
	}

	tenantSlug := ""
	if t, terr := tx.Tenant.Get(ctx, sub.TenantID); terr == nil {
		tenantSlug = t.Slug
	}
	eventPayload := map[string]any{
		"tenant_id":     sub.TenantID.String(),
		"tenant_slug":   tenantSlug,
		"allow_overage": enabled,
		"direction":     "changed",
	}
	s.writeOutboxEvent(ctx, tx, sub.TenantID, "tenant", sub.TenantID, "subscription.updated", eventPayload)

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}

	return s.GetSubscriptionResult(ctx, tenantID)
}

// EffectivePrice returns the recurring price that should actually be charged for sub: its own
// platform-admin custom_base_price override when set, else the plan's list base_price. Lets one
// tenant be billed a sales-agreed rate on the same plan tier every other tenant pays the standard
// price for, without creating a new plan row. Every recurring-billing call site (renewal,
// invoicing, dunning retries, admin revenue listings, billing previews) must read through this
// instead of plan.BasePrice directly — see the ent schema doc on custom_base_price.
//
// The override was agreed for the plan the tenant is on, so it never prices another plan: a
// scheduled upgrade bills the new plan's list price, and every path that moves plan_id clears it.
func EffectivePrice(sub *ent.TenantSubscription, plan *ent.SubscriptionPlan) float64 {
	if sub != nil && sub.CustomBasePrice != nil && (plan == nil || plan.ID == sub.PlanID) {
		return *sub.CustomBasePrice
	}
	if plan == nil {
		return 0
	}
	return plan.BasePrice
}

// EffectiveSupportPrice mirrors EffectivePrice's nil-check pattern for a SupportFeeCycle's
// own custom_price override — the same per-tenant sales-agreement mechanism as
// TenantSubscription.custom_base_price, applied to annual support-fee billing instead of the
// recurring subscription price.
func EffectiveSupportPrice(cycle *ent.SupportFeeCycle) float64 {
	if cycle == nil {
		return 0
	}
	if cycle.CustomPrice != nil {
		return *cycle.CustomPrice
	}
	return cycle.BasePrice
}

func (s *Service) buildResult(sub *ent.TenantSubscription, plan *ent.SubscriptionPlan) *SubscriptionResult {
	result := &SubscriptionResult{
		ID:                 sub.ID,
		TenantID:           sub.TenantID,
		Status:             string(sub.Status),
		BundleCode:         sub.BundleCode,
		TrialEndsAt:        sub.TrialEndsAt,
		CurrentPeriodStart: sub.CurrentPeriodStart,
		CurrentPeriodEnd:   sub.CurrentPeriodEnd,
		CancelledAt:        sub.CancelledAt,
		CancelReason:       sub.CancelReason,
		Features:           []string{},
		Limits:             map[string]int{},
		AllowOverage:       sub.AllowOverage,
		AddOns:             []AddOnInfo{},
	}

	// Derive access status (grace keeps access alive while past-due but within window).
	result.AccessStatus = "blocked"
	switch sub.Status {
	case tenantsubscription.StatusACTIVE, tenantsubscription.StatusTRIAL:
		result.AccessStatus = "active"
		if gu, ok := sub.Metadata["grace_until"].(string); ok && gu != "" {
			if t, err := time.Parse(time.RFC3339, gu); err == nil {
				tu := t.UTC()
				result.GraceEndsAt = &tu
				if time.Now().UTC().Before(tu) {
					result.AccessStatus = "grace"
				}
			}
		}
	}

	// Default scenario: recurring subscription gated by period end / grace.
	result.BillingMode = "recurring"

	// The tenant's chosen billing period wins over the plan default (one plan row serves
	// MONTHLY/SEMI_ANNUAL/ANNUAL periods); ONE_TIME plans below still force one_time mode.
	result.BillingCycle = string(sub.BillingCycle)

	if plan != nil {
		result.PlanCode = plan.PlanCode
		result.PlanName = plan.Name
		result.TierOrder = plan.TierOrder
		if ft, ok := plan.Metadata["facility_type"].(string); ok && ft != "" {
			result.FacilityType = ft
		}
		if result.BillingCycle == "" {
			result.BillingCycle = plan.BillingCycle
		}
		result.PlanType = string(plan.PlanType)
		if plan.Edges.Features != nil {
			for _, f := range plan.Edges.Features {
				result.Features = append(result.Features, f.FeatureCode)
			}
		}
		if plan.TierLimitsJSON != nil {
			for k, v := range plan.TierLimitsJSON {
				if intVal, ok := v.(float64); ok {
					result.Limits[k] = int(intVal)
				} else if intVal, ok := v.(int); ok {
					result.Limits[k] = intVal
				}
			}
		}

		// One-time licence → perpetual entitlement: never expires. Force active access
		// regardless of the stored period end so the gate and JWT treat it as permanent.
		// A licence only being tried (TRIAL, or a trial that lapsed unpaid) is not paid for,
		// so it keeps normal trial gating and its token carries an expiry.
		if plan.BillingCycle == "ONE_TIME" {
			result.BillingMode = "one_time"
			result.BillingCycle = "ONE_TIME" // legacy subs may carry the old MONTHLY default
			_, lapsedTrial := sub.Metadata[MetaTrialLapsedAt]
			paidLicence := sub.Status != tenantsubscription.StatusTRIAL &&
				!(sub.Status == tenantsubscription.StatusEXPIRED && lapsedTrial)
			if paidLicence {
				result.IsPerpetual = true
				if sub.Status != tenantsubscription.StatusCANCELLED && sub.Status != tenantsubscription.StatusSUSPENDED {
					result.AccessStatus = "active"
					result.GraceEndsAt = nil
				}
			}
		}
	}

	return result
}

// WriteOutboxEventPublic is the exported wrapper for use by handlers in other packages.
func (s *Service) WriteOutboxEventPublic(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, aggregateType string, aggregateID uuid.UUID, eventType string, data map[string]any) {
	s.writeOutboxEvent(ctx, tx, tenantID, aggregateType, aggregateID, eventType, data)
}

// WriteOutboxEventTx is WriteOutboxEventPublic for a caller that must know the event was written,
// such as an answer another service waits for.
func (s *Service) WriteOutboxEventTx(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, aggregateType string, aggregateID uuid.UUID, eventType string, data map[string]any) error {
	return writeOutboxRow(ctx, tx, tenantID, aggregateType, aggregateID, eventType, data)
}

func (s *Service) writeOutboxEvent(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, aggregateType string, aggregateID uuid.UUID, eventType string, data map[string]any) {
	if err := writeOutboxRow(ctx, tx, tenantID, aggregateType, aggregateID, eventType, data); err != nil {
		s.log.Warn("failed to write outbox event", zap.String("event_type", eventType), zap.Error(err))
	}
}

func writeOutboxRow(ctx context.Context, tx *ent.Tx, tenantID uuid.UUID, aggregateType string, aggregateID uuid.UUID, eventType string, data map[string]any) error {
	payload := map[string]any{
		"id":             uuid.New().String(),
		"tenant_id":      tenantID.String(),
		"aggregate_type": aggregateType,
		"aggregate_id":   aggregateID.String(),
		"event_type":     eventType,
		"payload":        data,
		"timestamp":      time.Now().UTC().Format(time.RFC3339),
		"version":        "1.0",
	}

	return tx.OutboxEvent.Create().
		SetTenantID(tenantID).
		SetAggregateType(aggregateType).
		SetAggregateID(aggregateID).
		SetEventType(eventType).
		SetPayload(payload).
		SetStatus("PENDING").
		SetAttempts(0).
		Exec(ctx)
}
