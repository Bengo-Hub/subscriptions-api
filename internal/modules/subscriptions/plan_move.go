package subscriptions

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/planfeature"
	"github.com/bengobox/subscription-service/internal/ent/productsubscription"
	"github.com/bengobox/subscription-service/internal/ent/subscriptionplan"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// What a plan request does to a subscription is decided here, once, for both the purchase
// (PurchaseAddOn) and the price shown before it (QuotePlans), so the price a company reads is the
// price it is billed.

// PlanMetaCustomQuote marks a plan sold at an agreed price only. Its base price is 0, so without
// this check anybody could take it for free.
const PlanMetaCustomQuote = "custom_quote"

// ConflictReasonContactSales is the ConflictError reason for a plan sold by quote.
const ConflictReasonContactSales = "contact_sales"

// IsCustomQuotePlan reports whether a plan is sold at an agreed price only.
func IsCustomQuotePlan(p *ent.SubscriptionPlan) bool {
	return p != nil && metaBool(p.Metadata, PlanMetaCustomQuote)
}

func contactSalesErr(p *ent.SubscriptionPlan) error {
	return conflictErr(ConflictReasonContactSales, fmt.Sprintf("%s is priced for each business. Contact us for a quote.", p.Name))
}

// planStack is a subscription with everything needed to decide and price any plan request. It is
// loaded once, so a page of plans needs no query for each plan.
type planStack struct {
	sub      *ent.TenantSubscription
	main     *ent.SubscriptionPlan
	rows     []*ent.ProductSubscription // live add-on and overlay rows
	plans    map[uuid.UUID]*ent.SubscriptionPlan
	products map[string]*ent.Product
	shared   map[string]bool
	policy   AddOnPricingPolicy
	now      time.Time
}

func loadPlanStack(ctx context.Context, client *ent.Client, sub *ent.TenantSubscription, now time.Time) (*planStack, error) {
	st := &planStack{sub: sub, now: now, plans: map[uuid.UUID]*ent.SubscriptionPlan{}, products: map[string]*ent.Product{}}
	var err error
	if st.rows, err = addOnRows(ctx, client, sub.ID, productsubscription.StatusActive, productsubscription.StatusTrial); err != nil {
		return nil, err
	}
	ids := []uuid.UUID{sub.PlanID}
	for _, r := range st.rows {
		ids = append(ids, *r.OverridePlanID)
	}
	plans, err := client.SubscriptionPlan.Query().
		Where(subscriptionplan.IDIn(ids...)).
		WithFeatures(func(q *ent.PlanFeatureQuery) { q.Where(planfeature.IsIncludedEQ(true)) }).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("load the plans of the subscription: %w", err)
	}
	for _, p := range plans {
		st.plans[p.ID] = p
	}
	if st.main = st.plans[sub.PlanID]; st.main == nil {
		return nil, fmt.Errorf("the plan of the subscription was not found")
	}
	prods, err := client.Product.Query().All(ctx)
	if err != nil {
		return nil, fmt.Errorf("load products: %w", err)
	}
	for _, p := range prods {
		st.products[p.Code] = p
	}
	if st.shared, err = sharedFeatureCodes(ctx, client); err != nil {
		return nil, err
	}
	st.policy = LoadAddOnPricingPolicy(ctx, client)
	return st, nil
}

// planMove is what a plan request does, decided before anything is written.
type planMove struct {
	outcome string // AddOnOutcomeAddOn or AddOnOutcomeMainPlan
	reason  string // why it is a main plan change

	// atRenewal: a cheaper plan starts at the next renewal, the company keeps what it paid for.
	atRenewal bool
	// charge is the prorated rest of the period for the plan asked for (or its rise over the plan
	// or tier it replaces).
	charge ProratedCharge

	// Add-on moves.
	product    *ent.Product
	share      AddOnShare
	existing   *ent.ProductSubscription // the billed add-on of the same product, when there is one
	oldPlan    *ent.SubscriptionPlan
	oldCharged float64
	resume     bool // the same add-on again, its removal is cancelled

	// keep is the main plan that stays as an add-on (anchor rule); nil when nothing of it is left.
	keep *keptMainPlan
}

// keptMainPlan is the plan the subscription leaves, kept as an add-on of the new main plan.
type keptMainPlan struct {
	product *ent.Product
	plan    *ent.SubscriptionPlan
	share   AddOnShare
	charge  ProratedCharge
}

// shareOf prices plan as an add-on of main next to the live add-ons. Rows of skipProduct are left
// out. With the anchor rule an add-on pays for what is new against the main plan and the dearer
// add-ons, so cheaper billed add-ons do not count.
func (st *planStack) shareOf(plan, main *ent.SubscriptionPlan, skipProduct string) AddOnShare {
	cov := NewCoverage(main)
	for _, r := range st.rows {
		p := st.plans[*r.OverridePlanID]
		if r.ProductCode == skipProduct || (st.policy.Anchor && IsBilledAddOn(r) && p.BasePrice < plan.BasePrice) {
			continue
		}
		cov.Add(p)
	}
	return computeAddOnShare(plan, cov, st.shared, st.policy)
}

// owned prices plan against everything the company already has, without the row except (the billed
// add-on that plan would replace).
func (st *planStack) owned(plan *ent.SubscriptionPlan, except *ent.ProductSubscription) AddOnShare {
	cov := NewCoverage(st.main)
	for _, r := range st.rows {
		if r != except {
			cov.Add(st.plans[*r.OverridePlanID])
		}
	}
	return computeAddOnShare(plan, cov, st.shared, st.policy)
}

// decide works out what asking for plan does. A request that cannot be met is a ConflictError.
//
//  1. The plan it is on already, a one-time licence on either side, a plan sold by quote: refused.
//  2. A plan of the main plan's own service: a main plan change.
//  3. A plan that covers every feature and limit of the main plan: a main plan change.
//  4. An add-on it already has: refused, or resumed when it was due to end.
//  5. A plan whose every feature and limit the company already has: refused as covered.
//  6. A plan dearer than the main plan (anchor rule): it becomes the main plan and the old main
//     plan stays as an add-on that pays only for what is still new.
//  7. Anything else: an add-on, priced at the share the company does not already have. Another
//     tier of an add-on moves it, a dearer tier now and a cheaper one at the next renewal.
func (st *planStack) decide(plan *ent.SubscriptionPlan) (planMove, error) {
	switch {
	case plan.ID == st.main.ID:
		return planMove{}, conflictErr("already_subscribed", fmt.Sprintf("You are already on %s.", plan.Name))
	case plan.BillingCycle == "ONE_TIME":
		return planMove{}, conflictErr("one_time_plan", "One-time licences are bought through checkout.")
	case st.main.BillingCycle == "ONE_TIME":
		return planMove{}, conflictErr("perpetual_main_plan", "Services cannot be added to a one-time licence yet. Please contact support.")
	case IsCustomQuotePlan(plan):
		return planMove{}, contactSalesErr(plan)
	case !grantsAccess(st.sub.Status):
		return planMove{}, conflictErr("subscription_inactive",
			fmt.Sprintf("Your subscription is %s. Renew it before you take %s.", strings.ToLower(string(st.sub.Status)), plan.Name))
	case sameServiceTag(plan, st.main):
		return st.mainPlanMove(plan, AddOnReasonSameService)
	case IsSupersetPlan(plan, st.main, st.shared):
		return st.mainPlanMove(plan, AddOnReasonSuperset)
	}

	productCode := addOnProductCode(plan)
	mv := planMove{outcome: AddOnOutcomeAddOn, product: st.products[productCode]}
	if productCode == "" || mv.product == nil {
		return planMove{}, conflictErr("no_product", fmt.Sprintf("%s cannot be added to a subscription.", plan.Name))
	}
	for _, r := range st.rows {
		if r.ProductCode != productCode {
			continue
		}
		if *r.OverridePlanID == plan.ID {
			if IsBilledAddOn(r) && metaBool(r.Metadata, MetaAddOnCancelAtPeriodEnd) {
				mv.resume, mv.existing, mv.share = true, r, st.shareOf(plan, st.main, productCode)
				return mv, nil
			}
			return planMove{}, conflictErr("already_added", fmt.Sprintf("%s is already on your subscription.", plan.Name))
		}
		if IsBilledAddOn(r) {
			mv.existing, mv.oldPlan = r, st.plans[*r.OverridePlanID]
			mv.oldCharged = st.shareOf(mv.oldPlan, st.main, productCode).ChargedPrice
		}
	}
	if st.owned(plan, mv.existing).FullyCovered() {
		return planMove{}, conflictErr(ConflictReasonCovered, fmt.Sprintf("Everything in %s is already covered by your plan.", plan.Name))
	}
	if st.policy.Anchor && plan.BasePrice > st.main.BasePrice {
		return st.mainPlanMove(plan, AddOnReasonAnchor)
	}

	mv.share = st.shareOf(plan, st.main, productCode)
	switch {
	case st.sub.Status == tenantsubscription.StatusTRIAL:
		// Free until the main trial ends, then billed with the main plan's first invoice.
		mv.charge = st.noCharge()
	case mv.oldPlan != nil && mv.share.ChargedPrice < mv.oldCharged:
		mv.atRenewal = true
	case mv.share.ChargedPrice > mv.oldCharged && !st.sub.CurrentPeriodEnd.After(st.now):
		return planMove{}, conflictErr("invoice_outstanding", "Pay the outstanding subscription invoice before adding a service.")
	default:
		mv.charge = ProratedUpgradeCharge(st.sub, mv.oldCharged, mv.share.ChargedPrice, st.now)
	}
	return mv, nil
}

func (st *planStack) noCharge() ProratedCharge {
	return ProratedCharge{Months: addOnMonths(st.sub), PeriodStart: st.sub.CurrentPeriodStart, PeriodEnd: st.sub.CurrentPeriodEnd, From: st.now}
}

// mainPlanMove is a move of the main plan to plan. For the anchor rule the old main plan is kept
// as an add-on when the new plan does not cover all of it.
func (st *planStack) mainPlanMove(plan *ent.SubscriptionPlan, reason string) (planMove, error) {
	mv := planMove{outcome: AddOnOutcomeMainPlan, reason: reason}
	timing, err := timeMainPlanMove(st.sub, st.main, plan, st.now)
	if err != nil {
		return planMove{}, err
	}
	mv.atRenewal, mv.charge = timing.atRenewal, timing.charge
	if reason != AddOnReasonAnchor {
		return mv, nil
	}
	code := addOnProductCode(st.main)
	share := st.shareOf(st.main, plan, code)
	if share.FullyCovered() {
		return mv, nil
	}
	keep := &keptMainPlan{product: st.products[code], plan: st.main, share: share, charge: st.noCharge()}
	if keep.product == nil {
		return planMove{}, conflictErr("no_product", fmt.Sprintf("%s cannot be kept next to %s. Please contact support.", st.main.Name, plan.Name))
	}
	if st.sub.Status == tenantsubscription.StatusACTIVE {
		keep.charge = ProratedUpgradeCharge(st.sub, 0, share.ChargedPrice, st.now)
	}
	mv.keep = keep
	return mv, nil
}

// mainPlanTiming says when a company's own main plan change starts and what the rest of the
// current period costs.
type mainPlanTiming struct {
	atRenewal bool
	charge    ProratedCharge
}

// timeMainPlanMove times and prices a company's own move from one main plan to another:
//   - with paid time left a cheaper plan starts at the next renewal, a dearer one now, with the
//     price difference charged for the rest of the period;
//   - from a free plan to a paid plan of another service the rest of the period is charged in full.
//     That plan is something new the company buys, as an add-on would be;
//   - a trial, or a move with nothing to charge, applies at once.
func timeMainPlanMove(sub *ent.TenantSubscription, oldPlan, newPlan *ent.SubscriptionPlan, now time.Time) (mainPlanTiming, error) {
	oldPrice, newPrice := EffectivePrice(sub, oldPlan), EffectivePrice(sub, newPlan)
	active := sub.Status == tenantsubscription.StatusACTIVE
	if newPrice > oldPrice && active && !sub.CurrentPeriodEnd.After(now) {
		return mainPlanTiming{}, conflictErr("invoice_outstanding", "Pay the outstanding subscription invoice before you change your plan.")
	}
	newService := oldPrice == 0 && active && oldPlan.BillingCycle != "ONE_TIME" && !sameServiceTag(oldPlan, newPlan)
	if newPlan.ID == oldPlan.ID || !(hasPaidTimeLeft(sub, oldPlan, now) || newService) {
		return mainPlanTiming{}, nil
	}
	if newPrice < oldPrice {
		return mainPlanTiming{atRenewal: true}, nil
	}
	// The period was paid at PaidMonths of its months, so the difference is scaled the same way (12
	// months paying 10 charges 10 months of the difference, pro rata).
	scale := float64(PaidMonths(string(sub.BillingCycle), newPlan.DiscountRules)) / float64(addOnMonths(sub))
	return mainPlanTiming{charge: ProratedUpgradeCharge(sub, oldPrice*scale, newPrice*scale, now)}, nil
}

// Renewal invoice markers on the subscription, written when a renewal invoice is raised.
const (
	// MetaLastInvoicePlanID is the plan the last renewal invoice billed.
	MetaLastInvoicePlanID = "last_invoice_plan_id"
	// MetaLastInvoicePlanPrice is the monthly price that invoice billed for the plan. An agreed price
	// is cleared when the plan changes, so the difference for the coming period needs this record.
	MetaLastInvoicePlanPrice = "last_invoice_plan_price"
	metaLastInvoiceID        = "last_invoice_id"
	metaLastInvoiceStart     = "last_invoice_period_start"
)

// RenewalInvoiceOut reports whether the renewal invoice for the coming period was already raised.
func RenewalInvoiceOut(sub *ent.TenantSubscription) bool {
	return metaString(sub.Metadata, metaLastInvoiceID) != "" &&
		metaString(sub.Metadata, metaLastInvoiceStart) == sub.CurrentPeriodStart.UTC().Format(time.RFC3339)
}

// InvoicedPlanPrice is the monthly price the last renewal invoice billed for plan.
func InvoicedPlanPrice(sub *ent.TenantSubscription, plan *ent.SubscriptionPlan) float64 {
	if v, ok := sub.Metadata[MetaLastInvoicePlanPrice].(float64); ok && metaString(sub.Metadata, MetaLastInvoicePlanID) == plan.ID.String() {
		return v
	}
	return EffectivePrice(sub, plan)
}

// keepInvoicedPrice records what an open renewal invoice billed for the plan being left, before the
// agreed price is cleared. Invoices raised since the marker exists carry it already.
func keepInvoicedPrice(meta map[string]any, sub *ent.TenantSubscription, oldPlan *ent.SubscriptionPlan) {
	if sub.CustomBasePrice == nil || !RenewalInvoiceOut(sub) {
		return
	}
	if _, ok := meta[MetaLastInvoicePlanPrice]; ok {
		return
	}
	if id := metaString(meta, MetaLastInvoicePlanID); id == "" || id == oldPlan.ID.String() {
		meta[MetaLastInvoicePlanID] = oldPlan.ID.String()
		meta[MetaLastInvoicePlanPrice] = *sub.CustomBasePrice
	}
}
