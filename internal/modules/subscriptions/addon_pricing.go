package subscriptions

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	entfeaturedefinition "github.com/bengobox/subscription-service/internal/ent/featuredefinition"
	"github.com/bengobox/subscription-service/internal/ent/planfeature"
	"github.com/bengobox/subscription-service/internal/ent/serviceconfig"
	"github.com/bengobox/subscription-service/internal/ent/subscriptionplan"
)

// Overlap pricing (owner, 27 November 2026): a tenant never pays twice for the same thing.
//
// What an add-on plan sells is a list of items: each of its feature codes (shared platform codes
// such as branding or M-Pesa sit on every plan and are left out) and each of its capacity limits
// (tier_limits keys; overage price keys are rates, not capacity, and are left out too). An item is
// covered when the tenant already has it:
//   - a feature code is covered when the main plan or an earlier add-on includes it;
//   - a limit is covered when the tenant's best value for the key is at least the add-on's
//     (-1, unlimited, beats every number). A higher limit is something new the add-on brings.
//
// The price follows from the items left uncovered:
//
//	weight(item)  = add-on plan metadata feature_weights[item], or 1 when the plan names none
//	charged_share = sum(weight of uncovered items) / sum(weight of all items)
//	covered_share = 1 - charged_share
//	charged_price = round(base_price x charged_share, 2)      (a month)
//
// So the full price is billed only when nothing overlaps. Every covered item gives an overlap:
// all items covered means the plan is refused as already covered; the add-on covering every item of
// the main plan means it becomes the main plan (PurchaseAddOn). The platform can set
// subscriptions.addon_overlap_pricing to full_price (any new item bills the full price) and
// subscriptions.addon_min_charged_share (a floor on a share above 0).

// Anchor rule (owner, 9 December 2026): a stack never costs less than its dearest plan. The
// dearest plan is the main plan and is billed in full; billed add-ons are priced dearest first,
// each paying only what is new against the main plan and the dearer add-ons, so the order they
// were bought in never changes the bill. Every charge is a whole shilling.
// subscriptions.addon_anchor_rule = off switches the ordering back to purchase order.

// AddOnPricingPolicy is the platform's overlap pricing setting.
type AddOnPricingPolicy struct {
	Mode     string
	MinShare float64
	Anchor   bool
}

func defaultAnchorPolicy() AddOnPricingPolicy {
	return AddOnPricingPolicy{Mode: AddOnPricingUniqueShare, Anchor: true}
}

// anchorOrder returns the indexes of plans dearest first; equal prices keep their order.
func anchorOrder(plans []*ent.SubscriptionPlan) []int {
	idx := make([]int, len(plans))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return plans[idx[a]].BasePrice > plans[idx[b]].BasePrice })
	return idx
}

// LoadAddOnPricingPolicy reads the platform level overlap pricing rows. A missing or unreadable
// value falls back to unique_share with no minimum.
func LoadAddOnPricingPolicy(ctx context.Context, client *ent.Client) AddOnPricingPolicy {
	p := defaultAnchorPolicy()
	rows, err := client.ServiceConfig.Query().
		Where(serviceconfig.TenantIDIsNil(), serviceconfig.ConfigKeyIn(AddOnPricingModeConfigKey, AddOnMinShareConfigKey, AddOnAnchorConfigKey)).
		Order(ent.Asc(serviceconfig.FieldUpdatedAt)).
		All(ctx)
	if err != nil {
		return p
	}
	for _, r := range rows {
		switch r.ConfigKey {
		case AddOnPricingModeConfigKey:
			if v := strings.ToLower(strings.TrimSpace(r.ConfigValue)); v == AddOnPricingUniqueShare || v == AddOnPricingFullPrice {
				p.Mode = v
			}
		case AddOnAnchorConfigKey:
			p.Anchor = strings.ToLower(strings.TrimSpace(r.ConfigValue)) != "off"
		case AddOnMinShareConfigKey:
			if v, err := strconv.ParseFloat(strings.TrimSpace(r.ConfigValue), 64); err == nil && v >= 0 && v <= 1 {
				p.MinShare = v
			}
		}
	}
	return p
}

// Coverage is what a tenant already has: feature codes and the best value of every capacity limit.
type Coverage struct {
	Features map[string]bool
	Limits   map[string]int
}

// NewCoverage builds the coverage of plans (loaded with their included features).
func NewCoverage(plans ...*ent.SubscriptionPlan) Coverage {
	c := Coverage{Features: map[string]bool{}, Limits: map[string]int{}}
	for _, p := range plans {
		c.Add(p)
	}
	return c
}

// Add merges a plan in: union of features, the better value of each limit (overlayPlanEntitlements'
// rule, so pricing and the composite token agree).
func (c Coverage) Add(p *ent.SubscriptionPlan) {
	if p == nil {
		return
	}
	for _, f := range p.Edges.Features {
		c.Features[f.FeatureCode] = true
	}
	for k, v := range p.TierLimitsJSON {
		iv, ok := limitValue(v)
		if !ok || !isCapacityLimit(k) {
			continue
		}
		if cur, ok := c.Limits[k]; ok {
			c.Limits[k] = maxLimit(cur, iv)
		} else {
			c.Limits[k] = iv
		}
	}
}

func (c Coverage) coversLimit(key string, v int) bool {
	cur, ok := c.Limits[key]
	return ok && maxLimit(cur, v) == cur
}

// isCapacityLimit leaves out overage rate keys (..._price_...), which say what extra usage costs.
func isCapacityLimit(key string) bool { return !strings.Contains(key, "price") }

// AddOnShare is the priced overlap of one add-on plan against what the tenant already has.
type AddOnShare struct {
	Method          string   `json:"method"` // item_count, item_weights or full_price
	FullPrice       float64  `json:"full_price"`
	CoveredShare    float64  `json:"covered_share"`
	ChargedShare    float64  `json:"charged_share"`
	ChargedPrice    float64  `json:"charged_price"`
	CoveredFeatures int      `json:"covered_features"`
	UniqueFeatures  int      `json:"unique_features"`
	CoveredLimits   int      `json:"covered_limits"`
	UniqueLimits    int      `json:"unique_limits"`
	UniqueItems     []string `json:"unique_items,omitempty"`
}

// Overlaps reports whether the tenant already has any item of the add-on.
func (a AddOnShare) Overlaps() bool { return a.CoveredFeatures+a.CoveredLimits > 0 }

// FullyCovered reports whether the tenant already has every item of the add-on.
func (a AddOnShare) FullyCovered() bool { return a.UniqueFeatures+a.UniqueLimits == 0 && a.Overlaps() }

func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }

// computeAddOnShare prices addOn (loaded with features) against cov.
func computeAddOnShare(addOn *ent.SubscriptionPlan, cov Coverage, shared map[string]bool, policy AddOnPricingPolicy) AddOnShare {
	weights := planFeatureWeights(addOn)
	out := AddOnShare{Method: "item_count", FullPrice: addOn.BasePrice}
	if len(weights) > 0 {
		out.Method = "item_weights"
	}
	weight := func(item string) float64 {
		if v, ok := weights[item]; ok && v >= 0 {
			return v
		}
		return 1
	}
	var total, unique float64
	seen := map[string]bool{}
	for _, c := range planFeatureCodes(addOn) {
		if seen[c] || shared[c] {
			continue
		}
		seen[c] = true
		w := weight(c)
		total += w
		if cov.Features[c] {
			out.CoveredFeatures++
		} else {
			out.UniqueFeatures++
			unique += w
			out.UniqueItems = append(out.UniqueItems, c)
		}
	}
	keys := make([]string, 0, len(addOn.TierLimitsJSON))
	for k := range addOn.TierLimitsJSON {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v, ok := limitValue(addOn.TierLimitsJSON[k])
		if !ok || !isCapacityLimit(k) {
			continue
		}
		w := weight(k)
		total += w
		if cov.coversLimit(k, v) {
			out.CoveredLimits++
		} else {
			out.UniqueLimits++
			unique += w
			out.UniqueItems = append(out.UniqueItems, fmt.Sprintf("%s=%d", k, v))
		}
	}
	charged := 1.0
	if total > 0 && out.Overlaps() {
		charged = unique / total
	}
	out.CoveredShare = round4(1 - charged)
	if policy.Mode == AddOnPricingFullPrice && charged > 0 {
		out.Method = AddOnPricingFullPrice
		charged = 1
	}
	if charged > 0 && charged < policy.MinShare {
		charged = policy.MinShare
	}
	out.ChargedShare = round4(charged)
	out.ChargedPrice = math.Round(addOn.BasePrice * charged)
	return out
}

// IsSupersetPlan reports whether plan a holds every feature of b (shared codes aside) and every
// capacity limit of b at least as high. Both plans must be loaded with their features.
func IsSupersetPlan(a, b *ent.SubscriptionPlan, shared map[string]bool) bool {
	return computeAddOnShare(b, NewCoverage(a), shared, AddOnPricingPolicy{Mode: AddOnPricingUniqueShare}).FullyCovered()
}

// planFeatureWeights reads PlanMetaFeatureWeights (feature code or limit key to weight) from a plan.
func planFeatureWeights(plan *ent.SubscriptionPlan) map[string]float64 {
	raw, ok := plan.Metadata[PlanMetaFeatureWeights].(map[string]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make(map[string]float64, len(raw))
	for k, v := range raw {
		switch n := v.(type) {
		case float64:
			out[k] = n
		case int:
			out[k] = float64(n)
		}
	}
	return out
}

// universalPlanCodes are on every plan whatever their catalog tag (cmd/seed universalFeatures).
var universalPlanCodes = []string{"custom_branding"}

// sharedFeatureCodes is every catalog code tagged with the shared platform tag, plus the codes
// every plan carries.
func sharedFeatureCodes(ctx context.Context, client *ent.Client) (map[string]bool, error) {
	codes, err := client.FeatureDefinition.Query().
		Where(entfeaturedefinition.ServiceTagEQ(sharedServiceTag)).
		Select(entfeaturedefinition.FieldFeatureCode).
		Strings(ctx)
	if err != nil {
		return nil, fmt.Errorf("query shared feature codes: %w", err)
	}
	out := make(map[string]bool, len(codes)+len(universalPlanCodes))
	for _, c := range codes {
		out[c] = true
	}
	for _, c := range universalPlanCodes {
		out[c] = true
	}
	return out, nil
}

// planWithFeatures loads a plan with its included features through client (may be tx.Client()).
func planWithFeatures(ctx context.Context, client *ent.Client, id uuid.UUID) (*ent.SubscriptionPlan, error) {
	p, err := client.SubscriptionPlan.Query().
		Where(subscriptionplan.IDEQ(id)).
		WithFeatures(func(q *ent.PlanFeatureQuery) { q.Where(planfeature.IsIncludedEQ(true)) }).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("load plan %s: %w", id, err)
	}
	return p, nil
}

func codeSet(codes []string) map[string]bool {
	out := make(map[string]bool, len(codes))
	for _, c := range codes {
		out[c] = true
	}
	return out
}

// pricedAddOn is one plan on top of the main plan with its priced share. Row is nil for a plan that
// is only being quoted.
type pricedAddOn struct {
	Row    *ent.ProductSubscription
	Plan   *ent.SubscriptionPlan
	Billed bool
	Share  AddOnShare
}

// priceStacked prices the plans on top of main, given in the order they were taken. Unbilled
// overlays (assigned by a platform admin) count as already owned. Billed add-ons are priced dearest
// first (anchor rule; in purchase order when it is off), each one against the main plan, the
// overlays and the add-ons priced before it, so an overlap between two add-ons is paid for once.
// Overlays come back too, priced against the main plan alone, for display.
func priceStacked(main *ent.SubscriptionPlan, stacked []pricedAddOn, shared map[string]bool, policy AddOnPricingPolicy) []pricedAddOn {
	mainOnly, cov := NewCoverage(main), NewCoverage(main)
	out := make([]pricedAddOn, 0, len(stacked))
	var billed []pricedAddOn
	var billedPlans []*ent.SubscriptionPlan
	for _, a := range stacked {
		if a.Billed {
			billed, billedPlans = append(billed, a), append(billedPlans, a.Plan)
			continue
		}
		cov.Add(a.Plan)
		a.Share = computeAddOnShare(a.Plan, mainOnly, shared, policy)
		out = append(out, a)
	}
	order := make([]int, len(billed))
	for i := range order {
		order[i] = i
	}
	if policy.Anchor {
		order = anchorOrder(billedPlans)
	}
	for _, i := range order {
		a := billed[i]
		a.Share = computeAddOnShare(a.Plan, cov, shared, policy)
		cov.Add(a.Plan)
		out = append(out, a)
	}
	return out
}

// priceAddOns prices a subscription's overlay rows against main (priceStacked). planIDFor picks the
// plan a row is priced at: its override plan, or the cheaper tier scheduled for the next renewal.
func priceAddOns(ctx context.Context, client *ent.Client, main *ent.SubscriptionPlan, rows []*ent.ProductSubscription,
	planIDFor func(*ent.ProductSubscription) uuid.UUID, shared map[string]bool, policy AddOnPricingPolicy) ([]pricedAddOn, error) {
	cache := map[uuid.UUID]*ent.SubscriptionPlan{}
	stacked := make([]pricedAddOn, 0, len(rows))
	for _, r := range inPurchaseOrder(rows) {
		if r.OverridePlanID == nil {
			continue
		}
		id := *r.OverridePlanID
		if IsBilledAddOn(r) {
			id = planIDFor(r)
		}
		if cache[id] == nil {
			p, err := planWithFeatures(ctx, client, id)
			if err != nil {
				return nil, err
			}
			cache[id] = p
		}
		stacked = append(stacked, pricedAddOn{Row: r, Plan: cache[id], Billed: IsBilledAddOn(r)})
	}
	return priceStacked(main, stacked, shared, policy), nil
}

func inPurchaseOrder(rows []*ent.ProductSubscription) []*ent.ProductSubscription {
	sorted := append([]*ent.ProductSubscription(nil), rows...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].CreatedAt.Equal(sorted[j].CreatedAt) {
			return sorted[i].CreatedAt.Before(sorted[j].CreatedAt)
		}
		return sorted[i].ProductCode < sorted[j].ProductCode
	})
	return sorted
}
