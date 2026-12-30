package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/productsubscription"
	"github.com/bengobox/subscription-service/internal/ent/subscriptioncredit"
	"github.com/bengobox/subscription-service/internal/ent/subscriptioncredittransaction"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// Add-ons (owner, 27 November 2026).
//
// An add-on is another service's plan on top of the main plan, kept on the ProductSubscription row
// of that service's product (override_plan_id = the add-on plan). Its state lives in the row's
// metadata, so no schema change was needed. The rules:
//   - Co-terminous: an add-on has no period of its own. It runs on the main subscription's
//     current period, renews with it and ends with it; the tenant gets one bill.
//   - Added during the main trial it is a trial too, ending when the main trial ends, and it is
//     billed with the main plan's first invoice. It never gets trial days of its own.
//   - Added to an ACTIVE main plan it is switched on at once (the same convention as an upgrade
//     made mid-period) and the rest of the period is billed pro rata on its own invoice.
//   - A KES 0 add-on (or one whose every new item is free) is switched on at once with no invoice.
//   - Overlap is never billed twice (addon_pricing.go): an add-on is charged only for the share of
//     its features and limits the tenant does not already have. A plan that covers every feature
//     and limit of the main plan becomes the main plan instead (PurchaseAddOn), and an add-on a new
//     main plan covers in full is retired with a credit for the unused days (retireCoveredAddOns).
//   - Add-ons follow the main status: off when it expires, is cancelled or suspended, back when it
//     is renewed or reactivated (SyncAddOnsWithMain).

// ProductSubscription metadata keys for add-ons.
const (
	// MetaAddOn marks a self-service add-on that is billed with the main plan. Rows assigned by a
	// platform admin (AssignProductPlan) do not carry it and stay unbilled, as they always were.
	MetaAddOn                  = "addon"
	MetaAddOnSource            = "addon_source"
	MetaAddOnAddedAt           = "addon_added_at"
	MetaAddOnAddedBy           = "addon_added_by"
	MetaAddOnCancelAtPeriodEnd = "cancel_at_period_end"
	MetaAddOnCancelRequestedAt = "cancel_requested_at"
	MetaAddOnCancelRequestedBy = "cancel_requested_by"
	// MetaAddOnScheduledPlanID / Code hold a cheaper add-on tier that starts at the next renewal.
	MetaAddOnScheduledPlanID   = "addon_scheduled_plan_id"
	MetaAddOnScheduledPlanCode = "addon_scheduled_plan_code"
	// MetaAddOnFollowedMain is the main status that switched the add-on off; only rows carrying it
	// are switched back on when the main subscription comes back.
	MetaAddOnFollowedMain = "addon_followed_main"
	// MetaAddOnRetired records why an add-on ended (cancelled at period end, covered by the main plan).
	MetaAddOnRetired       = "addon_retired"
	MetaAddOnRetiredAt     = "addon_retired_at"
	MetaAddOnChargedShare  = "addon_charged_share"
	AddOnSourceSelfService = "self_service"

	addOnRetiredCancelled = "cancelled_at_period_end"
	addOnRetiredCovered   = "covered_by_main_plan"
)

// Overlap pricing configuration (platform level service_configs rows, plus an optional plan
// metadata key on the add-on plan). See addon_pricing.go.
const (
	// AddOnPricingModeConfigKey: "unique_share" (default) charges only the share of the add-on the
	// tenant does not already have; "full_price" charges the full price whenever anything is new.
	AddOnPricingModeConfigKey = "subscriptions.addon_overlap_pricing"
	// AddOnMinShareConfigKey is the lowest share (0 to 1) charged for an add-on that adds anything.
	AddOnMinShareConfigKey  = "subscriptions.addon_min_charged_share"
	// AddOnAnchorConfigKey switches the anchor rule (dearest plan in full, add-ons dearest first) off with "off".
	AddOnAnchorConfigKey = "subscriptions.addon_anchor_rule"
	AddOnPricingUniqueShare = "unique_share"
	AddOnPricingFullPrice   = "full_price"
	// PlanMetaFeatureWeights on an add-on plan maps feature codes and limit keys to value weights,
	// so the share is a value share instead of a count share. Items it does not name weigh 1.
	PlanMetaFeatureWeights = "feature_weights"
)

// ErrPlanNotFound is returned when the requested plan does not exist, is inactive or is not public.
var ErrPlanNotFound = errors.New("plan not found")

// ErrAddOnNotFound is returned when the tenant has no add-on for the product.
var ErrAddOnNotFound = errors.New("add-on not found")

// ConflictError is a request that cannot be applied to the subscription as it stands (HTTP 409).
type ConflictError struct {
	Reason  string
	Message string
}

func (e *ConflictError) Error() string { return e.Message }

// AsConflictError unwraps a ConflictError.
func AsConflictError(err error) (*ConflictError, bool) {
	var ce *ConflictError
	if errors.As(err, &ce) {
		return ce, true
	}
	return nil, false
}

func conflictErr(reason, msg string) error { return &ConflictError{Reason: reason, Message: msg} }

// addOnMonths is the main billing cycle in months (at least 1).
func addOnMonths(sub *ent.TenantSubscription) int {
	if m := BillingCycleMonths(string(sub.BillingCycle)); m > 0 {
		return m
	}
	return 1
}

// IsBilledAddOn reports whether a product row is a self-service add-on billed with the main plan.
func IsBilledAddOn(ps *ent.ProductSubscription) bool {
	b, _ := ps.Metadata[MetaAddOn].(bool)
	return b && ps.OverridePlanID != nil
}

func metaBool(m map[string]any, key string) bool {
	b, _ := m[key].(bool)
	return b
}

func metaString(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// liveAddOnStatuses are the statuses of an add-on that still belongs to the subscription.
var liveAddOnStatuses = []productsubscription.Status{
	productsubscription.StatusActive, productsubscription.StatusTrial, productsubscription.StatusSuspended,
}

// addOnRows returns the subscription's overlay rows (override_plan_id set) in the given statuses.
func addOnRows(ctx context.Context, client *ent.Client, subID uuid.UUID, statuses ...productsubscription.Status) ([]*ent.ProductSubscription, error) {
	rows, err := client.ProductSubscription.Query().
		Where(
			productsubscription.TenantSubscriptionIDEQ(subID),
			productsubscription.OverridePlanIDNotNil(),
			productsubscription.StatusIn(statuses...),
		).
		Order(ent.Asc(productsubscription.FieldProductCode)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query add-on rows: %w", err)
	}
	return rows, nil
}

func overridePlanOf(ps *ent.ProductSubscription) uuid.UUID { return *ps.OverridePlanID }

// addOnBillingPlanID is the plan an add-on bills from the next renewal (a scheduled cheaper tier).
func addOnBillingPlanID(ps *ent.ProductSubscription) uuid.UUID {
	if id, err := uuid.Parse(metaString(ps.Metadata, MetaAddOnScheduledPlanID)); err == nil {
		return id
	}
	return *ps.OverridePlanID
}

// AddOnRenewalLine is one add-on on the renewal bill.
type AddOnRenewalLine struct {
	ProductCode string
	Plan        *ent.SubscriptionPlan
	Share       AddOnShare
	Months      int
	Total       float64 // Share.ChargedPrice x Months, before VAT
	Currency    string
}

// AddOnRenewalLines lists what the coming renewal bills for add-ons: every billed add-on that is
// active, on trial (billed with the main plan's first invoice) or switched off with the main plan,
// minus those cancelled at period end, priced at its unique share (addon_pricing.go) against the
// plan the renewal bills (BillingPlanFor), for every month of the main billing cycle. The share is
// worked out again at each renewal, so a main plan change reprices every add-on. A plan with no
// recurring price (ONE_TIME) and a share charged at 0 add nothing.
func AddOnRenewalLines(ctx context.Context, client *ent.Client, sub *ent.TenantSubscription) ([]AddOnRenewalLine, error) {
	rows, err := addOnRows(ctx, client, sub.ID, liveAddOnStatuses...)
	if err != nil {
		return nil, err
	}
	kept := make([]*ent.ProductSubscription, 0, len(rows))
	anyBilled := false
	for _, r := range rows {
		if r.Status == productsubscription.StatusSuspended && metaString(r.Metadata, MetaAddOnFollowedMain) == "" {
			continue
		}
		if IsBilledAddOn(r) {
			if metaBool(r.Metadata, MetaAddOnCancelAtPeriodEnd) {
				continue
			}
			anyBilled = true
		}
		kept = append(kept, r)
	}
	if !anyBilled {
		return nil, nil
	}
	mainRef, err := BillingPlanFor(ctx, client, sub)
	if err != nil {
		return nil, err
	}
	main, err := planWithFeatures(ctx, client, mainRef.ID)
	if err != nil {
		return nil, err
	}
	shared, err := sharedFeatureCodes(ctx, client)
	if err != nil {
		return nil, err
	}
	priced, err := priceAddOns(ctx, client, main, kept, addOnBillingPlanID, shared, LoadAddOnPricingPolicy(ctx, client))
	if err != nil {
		return nil, err
	}
	months := addOnMonths(sub)
	out := make([]AddOnRenewalLine, 0, len(priced))
	for _, p := range priced {
		if !IsBilledAddOn(p.Row) || p.Plan.BillingCycle == "ONE_TIME" || p.Share.ChargedPrice <= 0 {
			continue
		}
		currency := p.Plan.Currency
		if currency == "" {
			currency = "KES"
		}
		out = append(out, AddOnRenewalLine{
			ProductCode: p.Row.ProductCode, Plan: p.Plan, Share: p.Share, Months: months,
			Total: round2(p.Share.ChargedPrice * float64(months)), Currency: currency,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProductCode < out[j].ProductCode })
	return out, nil
}

// AddOnLineDescription is the renewal invoice text for an add-on line.
func AddOnLineDescription(l AddOnRenewalLine, cycle string) string {
	if l.Share.ChargedShare < 1 {
		return fmt.Sprintf("%s add-on (%s, %d month(s) x %s %.2f: %.0f%% of the %s %.2f list price, the part your plan does not already include)",
			l.Plan.Name, cycle, l.Months, l.Currency, l.Share.ChargedPrice, l.Share.ChargedShare*100, l.Currency, l.Share.FullPrice)
	}
	return fmt.Sprintf("%s add-on (%s, %d month(s) x %s %.2f)", l.Plan.Name, cycle, l.Months, l.Currency, l.Share.ChargedPrice)
}

// HasBilledAddOns reports whether the coming renewal bills any add-on, so a free main plan with a
// paid add-on is invoiced instead of being extended for nothing.
func HasBilledAddOns(ctx context.Context, client *ent.Client, sub *ent.TenantSubscription) bool {
	lines, err := AddOnRenewalLines(ctx, client, sub)
	return err == nil && len(lines) > 0
}

// AddOnInfo is one add-on as GET /subscription shows it.
type AddOnInfo struct {
	ProductCode string `json:"product_code"`
	PlanCode    string `json:"plan_code"`
	PlanName    string `json:"plan_name"`
	ServiceTag  string `json:"service_tag"`
	Status      string `json:"status"`
	// Price is what the add-on adds to each bill of the main billing cycle (0 when it is not
	// billed); FullPrice is its list price for the same cycle and CoveredShare the share the tenant
	// already had before it.
	Price             float64    `json:"price"`
	FullPrice         float64    `json:"full_price"`
	CoveredShare      float64    `json:"covered_share"`
	Currency          string     `json:"currency"`
	BillingCycle      string     `json:"billing_cycle"`
	TrialEndsAt       *time.Time `json:"trial_ends_at"`
	CurrentPeriodEnd  time.Time  `json:"current_period_end"`
	ActivatedAt       *time.Time `json:"activated_at"`
	CancelAtPeriodEnd bool       `json:"cancel_at_period_end"`
	ScheduledPlanCode string     `json:"scheduled_plan_code,omitempty"`
	Billed            bool       `json:"billed"`
}

func addOnInfoOf(p pricedAddOn, sub *ent.TenantSubscription) AddOnInfo {
	months := float64(addOnMonths(sub))
	r, plan := p.Row, p.Plan
	info := AddOnInfo{
		ProductCode:       r.ProductCode,
		PlanCode:          plan.PlanCode,
		PlanName:          plan.Name,
		Status:            string(r.Status),
		FullPrice:         round2(plan.BasePrice * months),
		CoveredShare:      p.Share.CoveredShare,
		Currency:          plan.Currency,
		BillingCycle:      string(sub.BillingCycle),
		TrialEndsAt:       r.TrialEndsAt,
		CurrentPeriodEnd:  sub.CurrentPeriodEnd,
		ActivatedAt:       r.ActivatedAt,
		CancelAtPeriodEnd: metaBool(r.Metadata, MetaAddOnCancelAtPeriodEnd),
		ScheduledPlanCode: metaString(r.Metadata, MetaAddOnScheduledPlanCode),
		Billed:            IsBilledAddOn(r),
	}
	if plan.ServiceTag != nil {
		info.ServiceTag = *plan.ServiceTag
	}
	if info.Currency == "" {
		info.Currency = "KES"
	}
	if info.Billed && plan.BillingCycle != "ONE_TIME" {
		info.Price = round2(p.Share.ChargedPrice * months)
	}
	return info
}

// addOnInfos lists the subscription's add-ons (active, trial, or switched off with the main plan),
// priced against the paid main plan.
func (s *Service) addOnInfos(ctx context.Context, sub *ent.TenantSubscription) ([]AddOnInfo, error) {
	rows, err := addOnRows(ctx, s.client, sub.ID, liveAddOnStatuses...)
	if err != nil {
		return nil, err
	}
	out := make([]AddOnInfo, 0, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	main, err := planWithFeatures(ctx, s.client, sub.PlanID)
	if err != nil {
		return nil, err
	}
	shared, err := sharedFeatureCodes(ctx, s.client)
	if err != nil {
		return nil, err
	}
	priced, err := priceAddOns(ctx, s.client, main, rows, overridePlanOf, shared, LoadAddOnPricingPolicy(ctx, s.client))
	if err != nil {
		return nil, err
	}
	for _, p := range priced {
		out = append(out, addOnInfoOf(p, sub))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProductCode < out[j].ProductCode })
	return out, nil
}

// SyncAddOnsWithMain puts the subscription's add-ons in step with its status and returns how many
// rows changed. client may be tx.Client().
//   - Main not ACTIVE or TRIAL (expired, cancelled, suspended, dormant): active and trial add-ons
//     are suspended, deactivated_at set, and marked with the main status.
//   - Main ACTIVE or TRIAL: add-ons it suspended come back (an add-on cancelled at period end is
//     retired instead), on trial to the main trial end while the main plan is on trial.
//   - Main ACTIVE: trial add-ons convert with it.
func SyncAddOnsWithMain(ctx context.Context, client *ent.Client, sub *ent.TenantSubscription, now time.Time) (int, error) {
	rows, err := addOnRows(ctx, client, sub.ID, liveAddOnStatuses...)
	if err != nil {
		return 0, err
	}
	trialEnd := sub.CurrentPeriodEnd
	if sub.TrialEndsAt != nil {
		trialEnd = *sub.TrialEndsAt
	}
	inMain := mainPlanProducts(ctx, client, sub.PlanID)
	changed := 0
	for _, r := range rows {
		meta := cloneMetadata(r.Metadata)
		followed := metaString(meta, MetaAddOnFollowedMain) != ""
		upd := client.ProductSubscription.UpdateOneID(r.ID).SetUpdatedAt(now)
		switch {
		case !grantsAccess(sub.Status):
			if r.Status == productsubscription.StatusSuspended {
				continue
			}
			meta[MetaAddOnFollowedMain] = string(sub.Status)
			upd.SetStatus(productsubscription.StatusSuspended).SetDeactivatedAt(now)
		case r.Status == productsubscription.StatusSuspended && followed:
			delete(meta, MetaAddOnFollowedMain)
			switch {
			case metaBool(meta, MetaAddOnCancelAtPeriodEnd):
				included, err := inMain(r.ProductCode)
				if err != nil {
					return changed, err
				}
				endAddOnRow(upd, meta, addOnRetiredCancelled, included, now)
			case sub.Status == tenantsubscription.StatusTRIAL:
				upd.ClearDeactivatedAt().SetStatus(productsubscription.StatusTrial).SetTrialEndsAt(trialEnd)
			default:
				upd.ClearDeactivatedAt().SetStatus(productsubscription.StatusActive).ClearTrialEndsAt()
			}
		case sub.Status == tenantsubscription.StatusACTIVE && r.Status == productsubscription.StatusTrial:
			upd.SetStatus(productsubscription.StatusActive).ClearTrialEndsAt()
		case sub.Status == tenantsubscription.StatusTRIAL && r.Status == productsubscription.StatusTrial &&
			(r.TrialEndsAt == nil || !r.TrialEndsAt.Equal(trialEnd)):
			// The main trial was moved: the add-on trial moves with it.
			upd.SetTrialEndsAt(trialEnd)
		default:
			continue
		}
		if err := upd.SetMetadata(meta).Exec(ctx); err != nil {
			return changed, fmt.Errorf("sync add-on %s: %w", r.ProductCode, err)
		}
		changed++
	}
	return changed, nil
}

// SyncAddOnsWithMainTx runs SyncAddOnsWithMain inside tx and, when anything changed, emits
// tenant.subscription.updated so tokens and caches refresh. Every path that changes the main
// status calls it (service lifecycle methods, the expiry job, dormancy, the treasury webhook and
// the platform admin status edits).
func (s *Service) SyncAddOnsWithMainTx(ctx context.Context, tx *ent.Tx, sub *ent.TenantSubscription) error {
	n, err := SyncAddOnsWithMain(ctx, tx.Client(), sub, time.Now().UTC())
	if err != nil {
		return err
	}
	if n > 0 {
		s.emitSubscriptionUpdatedTx(ctx, tx, sub, "addons_followed_main")
	}
	return nil
}

// SyncAddOnsWithMainNow is SyncAddOnsWithMainTx in a transaction of its own, for writers that
// change the main status outside one (the platform admin status edits).
func (s *Service) SyncAddOnsWithMainNow(ctx context.Context, sub *ent.TenantSubscription) error {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("start transaction: %w", err)
	}
	if err := s.SyncAddOnsWithMainTx(ctx, tx, sub); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// endAddOnRow puts an ended add-on in its final state. When the main plan itself includes the
// product (inMain), the row loses its add-on plan and stays on as a plain product row: the company
// keeps the app at the level of its main plan. Otherwise it is switched off.
func endAddOnRow(upd *ent.ProductSubscriptionUpdateOne, meta map[string]any, reason string, inMain bool, now time.Time) {
	delete(meta, MetaAddOnFollowedMain)
	meta[MetaAddOnRetired] = reason
	meta[MetaAddOnRetiredAt] = now.Format(time.RFC3339)
	if inMain {
		clearAddOnMeta(meta)
		upd.ClearOverridePlanID().ClearTrialEndsAt().SetStatus(productsubscription.StatusActive).ClearDeactivatedAt()
		return
	}
	upd.SetStatus(productsubscription.StatusInactive).SetDeactivatedAt(now)
}

// clearAddOnMeta makes a product row a plain one: not billed and with no pending change.
func clearAddOnMeta(meta map[string]any) {
	for _, k := range []string{MetaAddOn, MetaAddOnCancelAtPeriodEnd, MetaAddOnScheduledPlanID, MetaAddOnScheduledPlanCode} {
		delete(meta, k)
	}
}

// mainPlanProducts returns a lookup of the products the plan includes, read on the first call only.
func mainPlanProducts(ctx context.Context, client *ent.Client, planID uuid.UUID) func(productCode string) (bool, error) {
	var codes map[string]bool
	return func(productCode string) (bool, error) {
		if codes == nil {
			list, err := PlanDefaultProductCodes(ctx, client, planID)
			if err != nil {
				return false, err
			}
			codes = codeSet(list)
		}
		return codes[productCode], nil
	}
}

// applyAddOnsAtRenewal runs when a renewal is paid: add-ons cancelled at period end are retired
// (the renewal invoice already left them out) and a scheduled cheaper add-on tier takes over.
func applyAddOnsAtRenewal(ctx context.Context, client *ent.Client, sub *ent.TenantSubscription, now time.Time) (int, error) {
	rows, err := addOnRows(ctx, client, sub.ID, liveAddOnStatuses...)
	if err != nil {
		return 0, err
	}
	inMain := mainPlanProducts(ctx, client, sub.PlanID)
	changed := 0
	for _, r := range rows {
		meta := cloneMetadata(r.Metadata)
		upd := client.ProductSubscription.UpdateOneID(r.ID).SetUpdatedAt(now)
		switch {
		case metaBool(meta, MetaAddOnCancelAtPeriodEnd):
			included, err := inMain(r.ProductCode)
			if err != nil {
				return changed, err
			}
			endAddOnRow(upd, meta, addOnRetiredCancelled, included, now)
		case metaString(meta, MetaAddOnScheduledPlanID) != "":
			id, perr := uuid.Parse(metaString(meta, MetaAddOnScheduledPlanID))
			delete(meta, MetaAddOnScheduledPlanID)
			delete(meta, MetaAddOnScheduledPlanCode)
			if perr == nil {
				upd.SetOverridePlanID(id)
			}
		default:
			continue
		}
		if err := upd.SetMetadata(meta).Exec(ctx); err != nil {
			return changed, fmt.Errorf("renew add-on %s: %w", r.ProductCode, err)
		}
		changed++
	}
	return changed, nil
}

// retireCoveredAddOns ends every billed add-on the new main plan now covers in full (every feature
// and every limit at least as high), after a main plan change. A retired row drops its override
// plan and its billing: it stays active as a plain product row when the new main plan's own
// products include it, and is switched off otherwise. With credit set (the change applied
// mid-period on an ACTIVE subscription) the unused part of the current period is credited to the
// tenant's wallet, at what the add-on was charged against the old main plan:
//
//	credit = floor(charged_price_vs_old_main x months x (period_end - now) / (period_end - period_start))
//
// The wallet credit comes off the next invoice. Without credit (a change applied at renewal) the
// renewal invoice was already priced against the new plan and billed nothing for the add-on.
func retireCoveredAddOns(ctx context.Context, client *ent.Client, sub *ent.TenantSubscription, newMainID uuid.UUID, oldMain *ent.SubscriptionPlan, credit bool, now time.Time) ([]string, error) {
	rows, err := addOnRows(ctx, client, sub.ID, liveAddOnStatuses...)
	if err != nil {
		return nil, err
	}
	anyBilled := false
	for _, r := range rows {
		anyBilled = anyBilled || IsBilledAddOn(r)
	}
	if !anyBilled {
		return nil, nil
	}
	newMain, err := planWithFeatures(ctx, client, newMainID)
	if err != nil {
		return nil, err
	}
	shared, err := sharedFeatureCodes(ctx, client)
	if err != nil {
		return nil, err
	}
	policy := LoadAddOnPricingPolicy(ctx, client)
	// What each add-on was charged against the old main plan, for the credit.
	chargedBefore := map[uuid.UUID]float64{}
	if credit && oldMain != nil {
		old, err := planWithFeatures(ctx, client, oldMain.ID)
		if err != nil {
			return nil, err
		}
		before, err := priceAddOns(ctx, client, old, rows, overridePlanOf, shared, policy)
		if err != nil {
			return nil, err
		}
		for _, p := range before {
			chargedBefore[p.Row.ID] = p.Share.ChargedPrice
		}
	}
	inMain := mainPlanProducts(ctx, client, newMainID)
	newCov := NewCoverage(newMain)
	var retired []string
	for _, r := range rows {
		if !IsBilledAddOn(r) {
			continue
		}
		plan, err := planWithFeatures(ctx, client, *r.OverridePlanID)
		if err != nil {
			return retired, err
		}
		if !computeAddOnShare(plan, newCov, shared, policy).FullyCovered() {
			continue
		}
		included, err := inMain(r.ProductCode)
		if err != nil {
			return retired, err
		}
		meta := cloneMetadata(r.Metadata)
		clearAddOnMeta(meta)
		meta["addon_retired_into_plan"] = newMain.PlanCode
		upd := client.ProductSubscription.UpdateOneID(r.ID).SetUpdatedAt(now)
		endAddOnRow(upd, meta, addOnRetiredCovered, included && grantsAccess(sub.Status), now)
		upd.ClearOverridePlanID().ClearTrialEndsAt()
		if err := upd.SetMetadata(meta).Exec(ctx); err != nil {
			return retired, fmt.Errorf("retire add-on %s: %w", r.ProductCode, err)
		}
		retired = append(retired, r.ProductCode)
		if credit && r.Status == productsubscription.StatusActive &&
			sub.Status == tenantsubscription.StatusACTIVE && sub.CurrentPeriodEnd.After(now) {
			amount := int(math.Floor(ProratedUpgradeCharge(sub, 0, chargedBefore[r.ID], now).NetAmount))
			desc := fmt.Sprintf("Unused %s add-on to %s, now part of %s", plan.Name, sub.CurrentPeriodEnd.UTC().Format("02 Jan 2006"), newMain.Name)
			if err := addWalletCredit(ctx, client, sub.TenantID, amount, "addon_retired", desc); err != nil {
				return retired, err
			}
		}
	}
	return retired, nil
}

// addWalletCredit adds amount KES to the tenant's subscription credit wallet (created when
// missing), recorded as a manual adjustment. The next invoice applies it.
func addWalletCredit(ctx context.Context, client *ent.Client, tenantID uuid.UUID, amount int, refType, desc string) error {
	if amount <= 0 {
		return nil
	}
	w, err := client.SubscriptionCredit.Query().Where(subscriptioncredit.TenantIDEQ(tenantID)).Only(ctx)
	if ent.IsNotFound(err) {
		w, err = client.SubscriptionCredit.Create().SetTenantID(tenantID).Save(ctx)
	}
	if err != nil {
		return fmt.Errorf("load credit wallet: %w", err)
	}
	if _, err := client.SubscriptionCredit.UpdateOneID(w.ID).SetBalanceKes(w.BalanceKes + amount).Save(ctx); err != nil {
		return fmt.Errorf("credit wallet: %w", err)
	}
	if len(desc) > 255 {
		desc = desc[:255]
	}
	if _, err := client.SubscriptionCreditTransaction.Create().
		SetTenantID(tenantID).
		SetCreditID(w.ID).
		SetType(subscriptioncredittransaction.TypeManualAdjusted).
		SetAmountKes(amount).
		SetRefType(refType).
		SetDescription(desc).
		Save(ctx); err != nil {
		return fmt.Errorf("record wallet credit: %w", err)
	}
	return nil
}
