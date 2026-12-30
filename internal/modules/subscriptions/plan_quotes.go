package subscriptions

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/planfeature"
	"github.com/bengobox/subscription-service/internal/ent/subscriptionplan"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// Actions of a PlanQuote: what asking for the plan would do.
const (
	QuoteActionCurrent      = "current"       // the main plan already
	QuoteActionAdded        = "added"         // on the subscription as an add-on already
	QuoteActionCovered      = "covered"       // everything in it is included already
	QuoteActionContactSales = "contact_sales" // sold at an agreed price
	QuoteActionUnavailable  = "unavailable"   // cannot be taken now, Message says why
	QuoteActionUpgrade      = "upgrade"       // becomes the main plan now
	QuoteActionDowngrade    = "downgrade"     // a cheaper main plan, at the next renewal or at once on a trial
	QuoteActionAddOn        = "add_on"        // goes on top of the main plan
)

// PlanQuoteLine is one plan on the monthly bill after the change.
type PlanQuoteLine struct {
	PlanCode  string  `json:"plan_code"`
	PlanName  string  `json:"plan_name"`
	FullPrice float64 `json:"full_price"` // list price a month
	Price     float64 `json:"price"`      // what this business pays a month
	IsMain    bool    `json:"is_main"`
}

// PlanQuoteLimit is a limit the plan raises. From is nil when the business has no such limit today;
// -1 is unlimited.
type PlanQuoteLimit struct {
	Key  string `json:"key"`
	From *int   `json:"from"`
	To   int    `json:"to"`
}

// PlanQuote is what one plan would do to the subscription and to the bill. Amounts are a month and
// before VAT, except DueNow and DueAtRenewal, which are the whole amount of their invoice before
// VAT. The purchase uses the same decision and the same prices (planStack.decide).
type PlanQuote struct {
	PlanCode string `json:"plan_code"`
	Action   string `json:"action"`
	// Reason is the add-on reason of an upgrade (same_service, superset, anchor), "resume" for an
	// add-on that was due to end, or the conflict reason of a plan that cannot be taken.
	Reason       string          `json:"reason,omitempty"`
	Message      string          `json:"message,omitempty"`
	MonthlyAfter float64         `json:"monthly_after"`
	Lines        []PlanQuoteLine `json:"lines,omitempty"`
	DueNow       float64         `json:"due_now"`
	// DueAtRenewal is billed on an extra invoice for the coming period, because the renewal invoice
	// is already out.
	DueAtRenewal float64 `json:"due_at_renewal"`
	// StartsAt is set when the change waits for the next renewal; nil means at once.
	StartsAt *time.Time `json:"starts_at,omitempty"`
	// IncludedItems of TotalItems features and limits of the plan are there already.
	IncludedItems int              `json:"included_items"`
	TotalItems    int              `json:"total_items"`
	NewFeatures   []string         `json:"new_features,omitempty"`
	NewLimits     []PlanQuoteLimit `json:"new_limits,omitempty"`
}

// PlanQuotes is every public recurring plan priced for one business.
type PlanQuotes struct {
	Currency          string      `json:"currency"`
	Status            string      `json:"status"`
	PlanCode          string      `json:"plan_code"`
	MonthlyNow        float64     `json:"monthly_now"`
	RenewalDate       *time.Time  `json:"renewal_date,omitempty"`
	RenewalInvoiceOut bool        `json:"renewal_invoice_out"`
	Quotes            []PlanQuote `json:"quotes"`
}

// QuotePlans prices every public recurring plan for the tenant as it stands today: what taking the
// plan would do, what the bill becomes and what is due now. A tenant without a subscription (and
// one that never has one) gets no quotes: it pays list prices at checkout.
func (s *Service) QuotePlans(ctx context.Context, tenantID uuid.UUID) (*PlanQuotes, error) {
	out := &PlanQuotes{Currency: "KES", Quotes: []PlanQuote{}}
	if s.IsExemptTenant(ctx, tenantID) {
		return out, nil
	}
	sub, err := s.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(tenantID)).Only(ctx)
	if ent.IsNotFound(err) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query subscription: %w", err)
	}
	st, err := loadPlanStack(ctx, s.client, sub, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	plans, err := s.client.SubscriptionPlan.Query().
		Where(
			subscriptionplan.IsActiveEQ(true),
			subscriptionplan.IsPublicEQ(true),
			subscriptionplan.BillingCycleNEQ("ONE_TIME"),
		).
		WithFeatures(func(q *ent.PlanFeatureQuery) { q.Where(planfeature.IsIncludedEQ(true)) }).
		Order(ent.Asc(subscriptionplan.FieldTierOrder), ent.Asc(subscriptionplan.FieldPlanCode)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query plans: %w", err)
	}
	if st.main.Currency != "" {
		out.Currency = st.main.Currency
	}
	out.Status, out.PlanCode = string(sub.Status), st.main.PlanCode
	out.RenewalInvoiceOut = RenewalInvoiceOut(sub)
	end := sub.CurrentPeriodEnd.UTC()
	out.RenewalDate = &end
	_, out.MonthlyNow = st.monthlyBill(st.main, EffectivePrice(sub, st.main), st.stacked("", nil))
	out.Quotes = make([]PlanQuote, 0, len(plans))
	for _, p := range plans {
		out.Quotes = append(out.Quotes, st.quote(p, out.MonthlyNow))
	}
	return out, nil
}

// stacked lists the live add-ons and overlays in purchase order, without the row of product
// replaced and with extra on top (a billed plan that is only being quoted). Add-ons due to end at
// the renewal are left out: the bill after it does not carry them.
func (st *planStack) stacked(replaced string, extra *ent.SubscriptionPlan) []pricedAddOn {
	var out []pricedAddOn
	for _, r := range inPurchaseOrder(st.rows) {
		if r.ProductCode == replaced || (IsBilledAddOn(r) && metaBool(r.Metadata, MetaAddOnCancelAtPeriodEnd)) {
			continue
		}
		out = append(out, pricedAddOn{Row: r, Plan: st.plans[*r.OverridePlanID], Billed: IsBilledAddOn(r)})
	}
	if extra != nil {
		out = append(out, pricedAddOn{Plan: extra, Billed: true})
	}
	return out
}

// monthlyBill is the monthly bill of a main plan with plans on top: one line for the main plan and
// one for each billed add-on that adds something, and their total.
func (st *planStack) monthlyBill(main *ent.SubscriptionPlan, mainPrice float64, stacked []pricedAddOn) ([]PlanQuoteLine, float64) {
	lines := []PlanQuoteLine{{PlanCode: main.PlanCode, PlanName: main.Name, FullPrice: main.BasePrice, Price: mainPrice, IsMain: true}}
	total := mainPrice
	for _, a := range priceStacked(main, stacked, st.shared, st.policy) {
		if !a.Billed || a.Plan.BillingCycle == "ONE_TIME" || a.Share.FullyCovered() {
			continue
		}
		lines = append(lines, PlanQuoteLine{PlanCode: a.Plan.PlanCode, PlanName: a.Plan.Name, FullPrice: a.Plan.BasePrice, Price: a.Share.ChargedPrice})
		total += a.Share.ChargedPrice
	}
	return lines, round2(total)
}

// quote prices one plan. now is the monthly bill today.
func (st *planStack) quote(plan *ent.SubscriptionPlan, now float64) PlanQuote {
	q := PlanQuote{PlanCode: plan.PlanCode, MonthlyAfter: now}
	st.compare(plan, &q)
	mv, err := st.decide(plan)
	if err != nil {
		q.Action, q.Message = QuoteActionUnavailable, err.Error()
		if ce, ok := AsConflictError(err); ok {
			q.Reason = ce.Reason
			switch ce.Reason {
			case "already_subscribed":
				q.Action = QuoteActionCurrent
			case "already_added":
				q.Action = QuoteActionAdded
			case ConflictReasonCovered:
				q.Action = QuoteActionCovered
			case ConflictReasonContactSales:
				q.Action = QuoteActionContactSales
			}
		}
		return q
	}

	q.Reason = mv.reason
	if mv.atRenewal {
		end := st.sub.CurrentPeriodEnd.UTC()
		q.StartsAt = &end
	}
	months := float64(addOnMonths(st.sub))
	renewalOut := RenewalInvoiceOut(st.sub)
	var nextAddOn float64 // monthly rise of the add-on part, billed at once for the coming period too
	if mv.outcome == AddOnOutcomeMainPlan {
		q.Action = QuoteActionUpgrade
		if mv.atRenewal || plan.BasePrice < EffectivePrice(st.sub, st.main) {
			q.Action = QuoteActionDowngrade
		}
		replaced, kept := "", (*ent.SubscriptionPlan)(nil)
		if mv.keep != nil {
			replaced, kept = mv.keep.product.Code, mv.keep.plan
			nextAddOn = mv.keep.share.ChargedPrice
			q.DueNow = mv.keep.charge.NetAmount
		}
		q.Lines, q.MonthlyAfter = st.monthlyBill(plan, plan.BasePrice, st.stacked(replaced, kept))
		if diff := plan.BasePrice - InvoicedPlanPrice(st.sub, st.main); renewalOut && !mv.atRenewal && diff > 0 {
			q.DueAtRenewal = round2(diff * float64(PaidMonths(string(st.sub.BillingCycle), plan.DiscountRules)))
		}
	} else {
		q.Action = QuoteActionAddOn
		if mv.resume {
			q.Reason = "resume"
		}
		q.Lines, q.MonthlyAfter = st.monthlyBill(st.main, EffectivePrice(st.sub, st.main), st.stacked(mv.product.Code, plan))
		if !mv.resume && !mv.atRenewal {
			nextAddOn = mv.share.ChargedPrice - mv.oldCharged
		}
	}
	q.DueNow += mv.charge.NetAmount
	if renewalOut && nextAddOn > 0 {
		q.DueNow += nextAddOn * months
	}
	q.DueNow = round2(q.DueNow)
	return q
}

// compare fills in what the plan adds to everything the business already has.
func (st *planStack) compare(plan *ent.SubscriptionPlan, q *PlanQuote) {
	cov := NewCoverage(st.main)
	for _, r := range st.rows {
		cov.Add(st.plans[*r.OverridePlanID])
	}
	share := computeAddOnShare(plan, cov, st.shared, st.policy)
	q.IncludedItems = share.CoveredFeatures + share.CoveredLimits
	q.TotalItems = q.IncludedItems + share.UniqueFeatures + share.UniqueLimits
	seen := map[string]bool{}
	for _, c := range planFeatureCodes(plan) {
		if !seen[c] && !st.shared[c] && !cov.Features[c] {
			q.NewFeatures = append(q.NewFeatures, c)
		}
		seen[c] = true
	}
	for k, v := range plan.TierLimitsJSON {
		to, ok := limitValue(v)
		if !ok || !isCapacityLimit(k) || cov.coversLimit(k, to) {
			continue
		}
		l := PlanQuoteLimit{Key: k, To: to}
		if from, has := cov.Limits[k]; has {
			l.From = &from
		}
		q.NewLimits = append(q.NewLimits, l)
	}
	sort.Slice(q.NewLimits, func(i, j int) bool { return q.NewLimits[i].Key < q.NewLimits[j].Key })
}
