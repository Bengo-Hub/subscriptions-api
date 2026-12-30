package subscriptions

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/product"
	"github.com/bengobox/subscription-service/internal/ent/productsubscription"
	"github.com/bengobox/subscription-service/internal/ent/subscriptionplan"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// Outcomes of a plan request from a tenant that already has a subscription (POST /subscription).
const (
	AddOnOutcomeAddOn    = "add_on"    // the plan was added as an add-on
	AddOnOutcomeMainPlan = "main_plan" // the plan became the main plan (ChangePlan)
	AddOnOutcomeCovered  = "covered"   // refused: the tenant already has everything in it

	// AddOnReasonSameService and AddOnReasonSuperset say why a request became a main plan change.
	AddOnReasonSameService = "same_service"
	AddOnReasonSuperset    = "superset"
	// AddOnReasonAnchor: the requested plan is dearer than the main plan, so it becomes the main plan
	// and the old main plan stays as an add-on at its unique share (anchor rule).
	AddOnReasonAnchor = "anchor"
	// ConflictReasonCovered is the ConflictError reason for AddOnOutcomeCovered.
	ConflictReasonCovered = "covered"
)

// AddOnInput is a plan request from a tenant that already has a main subscription.
type AddOnInput struct {
	TenantID     uuid.UUID
	PlanCode     string
	BillingCycle string // only used when the request becomes a main plan change
	RequestedBy  string
	ByPlatform   bool
	// FreeUntilRenewal bills nothing for the rest of the current period. Only the platform owner can
	// ask for it; the coming renewal bills the new plans as usual.
	FreeUntilRenewal bool
	// Terms the UI showed with the request; recorded on the add-on row.
	TermsVersion    string
	TermsAccepted   bool
	TermsAcceptedBy uuid.UUID
}

// AddOnBreakdown shows how an add-on was priced. Amounts are before VAT.
//
//	full_price        = base_price x months of the main billing cycle
//	charged_per_cycle = round(base_price x charged_share, 2) x months
//	covered_amount    = full_price - charged_per_cycle
//	charged_amount    = what is billed now: charged monthly price (or the rise over the add-on tier
//	                    it replaces) x months x share of the main period left (ProratedUpgradeCharge);
//	                    0 during the main trial (billed with the main plan's first invoice)
type AddOnBreakdown struct {
	FullPrice       float64    `json:"full_price"`
	CoveredShare    float64    `json:"covered_share"`
	CoveredAmount   float64    `json:"covered_amount"`
	ChargedAmount   float64    `json:"charged_amount"`
	ChargedPerCycle float64    `json:"charged_per_cycle"`
	ProratedTo      *time.Time `json:"prorated_to"`
	Currency        string     `json:"currency"`
	Method          string     `json:"method"`
	UniqueItems     []string   `json:"unique_items,omitempty"`
}

// AddOnPayment is the payment to collect for an add-on invoice, in the shape the upgrade and
// checkout flows use.
type AddOnPayment struct {
	InvoiceID        string  `json:"invoice_id,omitempty"`
	InvoiceNumber    string  `json:"invoice_number,omitempty"`
	AmountDue        float64 `json:"amount_due,omitempty"`
	IntentID         string  `json:"intent_id,omitempty"`
	InitiateURL      string  `json:"initiate_url,omitempty"`
	AuthorizationURL string  `json:"authorization_url,omitempty"`
	Amount           float64 `json:"amount,omitempty"`
	Currency         string  `json:"currency,omitempty"`
	PayURL           string  `json:"pay_url,omitempty"`
}

// AddOnBill is what the add-on invoicer bills: the prorated rest of the current period and, when
// the renewal invoice is already out without the add-on, the coming period at NextPeriodMonthly.
type AddOnBill struct {
	ProductCode       string
	Plan              *ent.SubscriptionPlan
	Share             AddOnShare
	Proration         ProratedCharge
	NextPeriodMonthly float64
}

// due reports whether there may be something to bill: the rest of this period, or the coming period
// when its renewal invoice is already out.
func (b AddOnBill) due() bool { return b.Proration.NetAmount > 0 || b.NextPeriodMonthly > 0 }

// UpgradeBill is what the upgrade invoicer bills for a main plan change applied at once: the price
// difference for the rest of the period and, under the anchor rule, the old main plan that stays as
// an add-on. Both go on one invoice, so there is one payment to make.
type UpgradeBill struct {
	From, To *ent.SubscriptionPlan
	Charge   ProratedCharge
	Kept     *AddOnBill
}

func (b UpgradeBill) due() bool { return b.Charge.NetAmount > 0 || (b.Kept != nil && b.Kept.due()) }

// AddOnPurchaseResult is the answer to a plan request from a subscribed tenant.
type AddOnPurchaseResult struct {
	Outcome        string              `json:"outcome"`
	BecameMainPlan bool                `json:"became_main_plan"`
	Reason         string              `json:"reason,omitempty"`
	AddOn          *AddOnInfo          `json:"add_on,omitempty"`
	Breakdown      *AddOnBreakdown     `json:"breakdown,omitempty"`
	Subscription   *SubscriptionResult `json:"subscription"`
	*AddOnPayment
}

// SetAddOnInvoicer registers the billing hook that raises an add-on's invoice and returns the
// payment to collect. It runs after the add-on is committed; a failure leaves the add-on on and is
// logged (the platform owner can raise the invoice again).
func (s *Service) SetAddOnInvoicer(fn func(ctx context.Context, sub *ent.TenantSubscription, bill AddOnBill) (*AddOnPayment, error)) {
	s.invoiceAddOn = fn
}

// HasSubscription reports whether the tenant has a subscription row.
func (s *Service) HasSubscription(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	return s.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(tenantID)).Exist(ctx)
}

// addOnProductCode is the product an add-on plan sells: its metadata product, else its service tag.
func addOnProductCode(plan *ent.SubscriptionPlan) string {
	if p, ok := plan.Metadata[planMetaProductKey].(string); ok && strings.TrimSpace(p) != "" {
		return strings.TrimSpace(p)
	}
	if plan.ServiceTag != nil {
		return *plan.ServiceTag
	}
	return ""
}

func sameServiceTag(a, b *ent.SubscriptionPlan) bool {
	return a.ServiceTag != nil && b.ServiceTag != nil && *a.ServiceTag != "" && *a.ServiceTag == *b.ServiceTag
}

// PurchaseAddOn handles a plan request from a tenant that already has a main subscription. What the
// request does, and its price, come from planStack.decide, which also makes the quote the tenant
// saw (QuotePlans):
//   - a main plan change runs through ChangePlan with its upgrade, downgrade and trial rules;
//     add-ons the new plan covers in full are retired with a credit. Under the anchor rule the old
//     main plan stays as an add-on, in the same transaction and on the same invoice;
//   - an add-on is co-terminous with the main plan and billed at the share the tenant does not
//     already have (addon_pricing.go);
//   - a request that cannot be met is a ConflictError (409).
func (s *Service) PurchaseAddOn(ctx context.Context, in AddOnInput) (*AddOnPurchaseResult, error) {
	if err := s.guardExempt(ctx, in.TenantID); err != nil {
		return nil, err
	}
	sub, err := s.getSubscription(ctx, in.TenantID)
	if err != nil {
		return nil, err
	}
	planRef, err := s.client.SubscriptionPlan.Query().
		Where(subscriptionplan.PlanCodeEQ(in.PlanCode), subscriptionplan.IsActiveEQ(true)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %s", ErrPlanNotFound, in.PlanCode)
		}
		return nil, fmt.Errorf("lookup plan: %w", err)
	}
	if !planRef.IsPublic && !in.ByPlatform {
		return nil, fmt.Errorf("%w: %s", ErrPlanNotFound, in.PlanCode)
	}
	plan, err := planWithFeatures(ctx, s.client, planRef.ID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	st, err := loadPlanStack(ctx, s.client, sub, now)
	if err != nil {
		return nil, err
	}
	mv, err := st.decide(plan)
	if err != nil {
		return nil, err
	}

	switch {
	case mv.outcome == AddOnOutcomeMainPlan:
		change := ChangePlanInput{
			TenantID: in.TenantID, NewPlanCode: plan.PlanCode, BillingCycle: in.BillingCycle,
			ByPlatform: in.ByPlatform, RequestedBy: in.RequestedBy, FreeUntilRenewal: in.FreeUntilRenewal,
		}
		if mv.keep != nil {
			change.keep, change.keepLine = mv.keep, addOnLine(sub, mv.keep.plan, mv.keep.share, in, now)
		}
		res, pay, err := s.changePlan(ctx, change)
		if err != nil {
			return nil, err
		}
		return &AddOnPurchaseResult{Outcome: AddOnOutcomeMainPlan, BecameMainPlan: true, Reason: mv.reason, Subscription: res, AddOnPayment: pay}, nil
	case mv.resume:
		return s.resumeAddOn(ctx, sub, mv.product, mv.existing, plan, mv.share)
	case mv.atRenewal:
		// A cheaper add-on tier starts at the renewal: the tenant keeps the tier it paid for.
		return s.scheduleAddOnTier(ctx, sub, mv.product, mv.existing, plan, mv.share)
	}

	direction := "addon_added"
	if mv.oldPlan != nil {
		direction = "addon_changed"
	}
	if err := s.commitProductLine(ctx, sub, mv.product, addOnLine(sub, plan, mv.share, in, now), direction); err != nil {
		return nil, err
	}
	if in.FreeUntilRenewal {
		mv.charge = st.noCharge()
	}
	s.log.Info("add-on applied", zap.String("tenant_id", sub.TenantID.String()), zap.String("plan_code", plan.PlanCode),
		zap.Float64("charged_share", mv.share.ChargedShare), zap.Float64("prorated_net", mv.charge.NetAmount))

	res := &AddOnPurchaseResult{Outcome: AddOnOutcomeAddOn, Breakdown: addOnBreakdown(sub, plan, mv.share, mv.charge)}
	bill := AddOnBill{ProductCode: mv.product.Code, Plan: plan, Share: mv.share, Proration: mv.charge, NextPeriodMonthly: mv.share.ChargedPrice - mv.oldCharged}
	if s.invoiceAddOn != nil && bill.due() {
		res.AddOnPayment = s.raiseInvoice(ctx, sub, plan, func(ictx context.Context) (*AddOnPayment, error) { return s.invoiceAddOn(ictx, sub, bill) })
	}
	return s.finishAddOnResult(ctx, res, sub.TenantID, mv.product.Code)
}

// raiseInvoice runs a billing hook for a change that is already committed. It keeps going when the
// caller goes away, and a failure leaves the change in place: it is logged and the platform owner
// can raise the invoice again.
func (s *Service) raiseInvoice(ctx context.Context, sub *ent.TenantSubscription, plan *ent.SubscriptionPlan, raise func(context.Context) (*AddOnPayment, error)) *AddOnPayment {
	ictx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	pay, err := raise(ictx)
	if err != nil {
		s.log.Warn("invoice for the rest of the period not raised", zap.String("tenant_id", sub.TenantID.String()),
			zap.String("plan_code", plan.PlanCode), zap.Error(err))
		return nil
	}
	return pay
}

// addOnLine is the product row of a billed add-on taken now: on trial with the main plan, active
// otherwise.
func addOnLine(sub *ent.TenantSubscription, plan *ent.SubscriptionPlan, share AddOnShare, in AddOnInput, now time.Time) productLine {
	line := productLine{
		OverridePlanID: &plan.ID,
		SetMeta: map[string]any{
			MetaAddOn:             true,
			MetaAddOnSource:       AddOnSourceSelfService,
			MetaAddOnAddedAt:      now.Format(time.RFC3339),
			MetaAddOnChargedShare: share.ChargedShare,
		},
		DropMeta: []string{MetaAddOnCancelAtPeriodEnd, MetaAddOnCancelRequestedAt, MetaAddOnCancelRequestedBy,
			MetaAddOnScheduledPlanID, MetaAddOnScheduledPlanCode, MetaAddOnFollowedMain, MetaAddOnRetired, MetaAddOnRetiredAt},
	}
	if in.RequestedBy != "" {
		line.SetMeta[MetaAddOnAddedBy] = in.RequestedBy
	}
	if in.TermsAccepted && in.TermsVersion != "" {
		line.SetMeta["addon_terms_version"] = in.TermsVersion
		line.SetMeta["addon_terms_accepted_at"] = now.Format(time.RFC3339)
		if in.TermsAcceptedBy != uuid.Nil {
			line.SetMeta["addon_terms_accepted_by"] = in.TermsAcceptedBy.String()
		}
	}
	if sub.Status == tenantsubscription.StatusTRIAL {
		trialEnd := sub.CurrentPeriodEnd
		if sub.TrialEndsAt != nil {
			trialEnd = *sub.TrialEndsAt
		}
		line.Status, line.TrialEndsAt = productsubscription.StatusTrial, &trialEnd
	} else {
		line.Status, line.ClearTrial = productsubscription.StatusActive, true
	}
	return line
}

// resumeAddOn clears a pending removal when the tenant asks for the same add-on again.
func (s *Service) resumeAddOn(ctx context.Context, sub *ent.TenantSubscription, prod *ent.Product, row *ent.ProductSubscription, plan *ent.SubscriptionPlan, share AddOnShare) (*AddOnPurchaseResult, error) {
	line := productLine{OverridePlanID: row.OverridePlanID, Status: row.Status,
		DropMeta: []string{MetaAddOnCancelAtPeriodEnd, MetaAddOnCancelRequestedAt, MetaAddOnCancelRequestedBy}}
	if err := s.commitProductLine(ctx, sub, prod, line, "addon_resumed"); err != nil {
		return nil, err
	}
	res := &AddOnPurchaseResult{Outcome: AddOnOutcomeAddOn, Breakdown: addOnBreakdown(sub, plan, share, ProratedCharge{})}
	return s.finishAddOnResult(ctx, res, sub.TenantID, row.ProductCode)
}

// scheduleAddOnTier keeps the add-on on its current tier and moves it to plan at the next renewal.
func (s *Service) scheduleAddOnTier(ctx context.Context, sub *ent.TenantSubscription, prod *ent.Product, row *ent.ProductSubscription, plan *ent.SubscriptionPlan, share AddOnShare) (*AddOnPurchaseResult, error) {
	line := productLine{OverridePlanID: row.OverridePlanID, Status: row.Status,
		SetMeta: map[string]any{MetaAddOnScheduledPlanID: plan.ID.String(), MetaAddOnScheduledPlanCode: plan.PlanCode}}
	if err := s.commitProductLine(ctx, sub, prod, line, "addon_change_scheduled"); err != nil {
		return nil, err
	}
	res := &AddOnPurchaseResult{Outcome: AddOnOutcomeAddOn, Breakdown: addOnBreakdown(sub, plan, share, ProratedCharge{})}
	return s.finishAddOnResult(ctx, res, sub.TenantID, row.ProductCode)
}

func (s *Service) finishAddOnResult(ctx context.Context, res *AddOnPurchaseResult, tenantID uuid.UUID, productCode string) (*AddOnPurchaseResult, error) {
	full, err := s.GetSubscriptionResult(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	res.Subscription = full
	for i := range full.AddOns {
		if full.AddOns[i].ProductCode == productCode {
			a := full.AddOns[i]
			res.AddOn = &a
		}
	}
	return res, nil
}

func addOnBreakdown(sub *ent.TenantSubscription, plan *ent.SubscriptionPlan, share AddOnShare, proration ProratedCharge) *AddOnBreakdown {
	months := float64(addOnMonths(sub))
	full := round2(plan.BasePrice * months)
	perCycle := round2(share.ChargedPrice * months)
	currency := plan.Currency
	if currency == "" {
		currency = "KES"
	}
	end := sub.CurrentPeriodEnd.UTC()
	return &AddOnBreakdown{
		FullPrice: full, CoveredShare: share.CoveredShare, CoveredAmount: round2(full - perCycle),
		ChargedAmount: proration.NetAmount, ChargedPerCycle: perCycle, ProratedTo: &end,
		Currency: currency, Method: share.Method, UniqueItems: share.UniqueItems,
	}
}

// CancelAddOnAtPeriodEnd marks a self-service add-on to end at the main renewal: the renewal
// invoice leaves it out and paying the renewal switches it off. It keeps working until then.
func (s *Service) CancelAddOnAtPeriodEnd(ctx context.Context, tenantID uuid.UUID, productCode, by string) (*SubscriptionResult, error) {
	if err := s.guardExempt(ctx, tenantID); err != nil {
		return nil, err
	}
	sub, err := s.getSubscription(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	row, err := s.client.ProductSubscription.Query().
		Where(
			productsubscription.TenantSubscriptionIDEQ(sub.ID),
			productsubscription.ProductCodeEQ(productCode),
			productsubscription.OverridePlanIDNotNil(),
			productsubscription.StatusIn(liveAddOnStatuses...),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %s", ErrAddOnNotFound, productCode)
		}
		return nil, fmt.Errorf("lookup add-on: %w", err)
	}
	if !IsBilledAddOn(row) {
		return nil, conflictErr("assigned_by_platform", "This service was added by Codevertex. Please contact support to remove it.")
	}
	if metaBool(row.Metadata, MetaAddOnCancelAtPeriodEnd) {
		return s.GetSubscriptionResult(ctx, tenantID)
	}
	meta := cloneMetadata(row.Metadata)
	meta[MetaAddOnCancelAtPeriodEnd] = true
	meta[MetaAddOnCancelRequestedAt] = time.Now().UTC().Format(time.RFC3339)
	if by != "" {
		meta[MetaAddOnCancelRequestedBy] = by
	}
	delete(meta, MetaAddOnScheduledPlanID)
	delete(meta, MetaAddOnScheduledPlanCode)
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("start transaction: %w", err)
	}
	if err := tx.ProductSubscription.UpdateOneID(row.ID).SetMetadata(meta).Exec(ctx); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("mark add-on for removal: %w", err)
	}
	s.emitSubscriptionUpdatedTx(ctx, tx, sub, "addon_cancel_scheduled")
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return s.GetSubscriptionResult(ctx, tenantID)
}

// productLine is the state a product row is put in by AssignProductPlan and the add-on paths.
type productLine struct {
	OverridePlanID *uuid.UUID
	Status         productsubscription.Status
	TrialEndsAt    *time.Time
	ClearTrial     bool
	SetMeta        map[string]any
	DropMeta       []string
}

// upsertProductLine creates or updates the subscription's row for prod. A row that was not live
// gets a fresh activated_at.
func upsertProductLine(ctx context.Context, client *ent.Client, subID uuid.UUID, prod *ent.Product, line productLine, now time.Time) error {
	existing, err := client.ProductSubscription.Query().
		Where(productsubscription.TenantSubscriptionIDEQ(subID), productsubscription.ProductCodeEQ(prod.Code)).
		Only(ctx)
	switch {
	case err == nil:
		upd := client.ProductSubscription.UpdateOneID(existing.ID).SetStatus(line.Status).ClearDeactivatedAt().SetUpdatedAt(now)
		if !isActiveProductStatus(existing.Status) {
			upd.SetActivatedAt(now)
		}
		if line.OverridePlanID != nil {
			upd.SetOverridePlanID(*line.OverridePlanID)
		}
		if line.TrialEndsAt != nil {
			upd.SetTrialEndsAt(*line.TrialEndsAt)
		} else if line.ClearTrial {
			upd.ClearTrialEndsAt()
		}
		if len(line.SetMeta) > 0 || len(line.DropMeta) > 0 {
			meta := cloneMetadata(existing.Metadata)
			for _, k := range line.DropMeta {
				delete(meta, k)
			}
			for k, v := range line.SetMeta {
				meta[k] = v
			}
			upd.SetMetadata(meta)
		}
		if err := upd.Exec(ctx); err != nil {
			return fmt.Errorf("update product subscription: %w", err)
		}
	case ent.IsNotFound(err):
		create := client.ProductSubscription.Create().
			SetTenantSubscriptionID(subID).
			SetProductID(prod.ID).
			SetProductCode(prod.Code).
			SetStatus(line.Status).
			SetActivatedAt(now)
		if line.OverridePlanID != nil {
			create.SetOverridePlanID(*line.OverridePlanID)
		}
		if line.TrialEndsAt != nil {
			create.SetTrialEndsAt(*line.TrialEndsAt)
		}
		if len(line.SetMeta) > 0 {
			create.SetMetadata(line.SetMeta)
		}
		if err := create.Exec(ctx); err != nil {
			return fmt.Errorf("create product subscription: %w", err)
		}
	default:
		return fmt.Errorf("check product subscription: %w", err)
	}
	return nil
}

// commitProductLine writes one product row in a transaction (after the plan defaults, so the row is
// never the subscription's only one) and emits tenant.subscription.updated so tokens refresh.
func (s *Service) commitProductLine(ctx context.Context, sub *ent.TenantSubscription, prod *ent.Product, line productLine, direction string) (err error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("start transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if _, err = EnsurePlanDefaultProducts(ctx, tx.Client(), sub.ID); err != nil {
		return err
	}
	if err = upsertProductLine(ctx, tx.Client(), sub.ID, prod, line, time.Now().UTC()); err != nil {
		return err
	}
	s.emitSubscriptionUpdatedTx(ctx, tx, sub, direction)
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// resolveOverridePlan looks up an admin overlay plan, with the ETIMS_API_BUNDLED eligibility guard.
func (s *Service) resolveOverridePlan(ctx context.Context, tenantID uuid.UUID, planCode string) (*ent.SubscriptionPlan, error) {
	plan, err := s.client.SubscriptionPlan.Query().
		Where(subscriptionplan.PlanCodeEQ(planCode), subscriptionplan.IsActiveEQ(true)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("plan not found: %s", planCode)
		}
		return nil, fmt.Errorf("lookup plan: %w", err)
	}
	// ETIMS_API_BUNDLED is a zero-fee cross-sell tier for a tenant that ALREADY pays for
	// etims_integration via some other active plan/product, not a free-for-anyone plan.
	// is_public=false already blocks self-serve POST /subscription; this is the second guard, on
	// the only other path (the admin endpoint) that can attach it.
	if planCode == "ETIMS_API_BUNDLED" {
		if err := s.requireEtimsIntegrationEntitlement(ctx, tenantID); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

// lookupProduct resolves a product by code so an unknown code fails clearly before any write.
func (s *Service) lookupProduct(ctx context.Context, code string) (*ent.Product, error) {
	prod, err := s.client.Product.Query().Where(product.CodeEQ(code)).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("product not found: %s", code)
		}
		return nil, fmt.Errorf("lookup product: %w", err)
	}
	return prod, nil
}
