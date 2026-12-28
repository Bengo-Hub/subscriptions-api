package credits

import (
	"context"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent/overagecharge"
	"github.com/bengobox/subscription-service/internal/modules/billing"
)

// ServiceSnapshot is the tenant-facing state of one credit service.
type ServiceSnapshot struct {
	Service string `json:"service"`
	Label   string `json:"label"`
	// Group, Name, MetaCategory and Explainer describe a WhatsApp category in plain words.
	Group        string `json:"group,omitempty"`
	Name         string `json:"name,omitempty"`
	MetaCategory string `json:"meta_category,omitempty"`
	Explainer    string `json:"explainer,omitempty"`
	Exempt       bool   `json:"exempt"`
	Covered      bool   `json:"covered"`
	// Available is false while the channel is switched off at platform level (availability.go):
	// nothing can be bought or spent, and Bundles and Tiers are empty.
	Available     bool                   `json:"available"`
	Reason        string                 `json:"reason,omitempty"`
	BundleBalance int64                  `json:"bundle_balance"`
	QuotaBalance  int64                  `json:"quota_balance"`
	Unlimited     bool                   `json:"unlimited"`
	TierCode      string                 `json:"tier_code,omitempty"`
	TierName      string                 `json:"tier_name,omitempty"`
	TierPeriodEnd *time.Time             `json:"tier_period_end,omitempty"`
	AutoRenew     bool                   `json:"auto_renew"`
	OverageKES    float64                `json:"overage_pending_kes"`
	OverageCapKES float64                `json:"overage_cap_kes"`
	UnitPriceKES  float64                `json:"unit_price_kes"`
	Bundles       []billing.CreditBundle `json:"bundles"`
	Tiers         []billing.CreditTier   `json:"tiers"`
	// AutoTopup is the tenant's auto top-up setting, present once the service is activated and it
	// sells bundles.
	AutoTopup *AutoTopup `json:"auto_topup,omitempty"`
	// PeriodStart, UsedThisPeriod and AddedThisPeriod are the current UTC month read by the same
	// ledger sums as the admin "used this month" column (TenantPeriodUse): used is spends minus
	// refunds, added is purchases, grants and positive adjustments.
	PeriodStart     time.Time `json:"period_start"`
	UsedThisPeriod  int64     `json:"used_this_period"`
	AddedThisPeriod int64     `json:"added_this_period"`
	// OwedUnits is what finished work cost beyond the balance (the short balance rule, decision
	// 267); the next purchase or grant pays it first. Always 0 for services that cannot be owed.
	OwedUnits int64 `json:"owed_units"`
	// StartingUnits is what a purchase of another WhatsApp kind fills this kind up to
	// (spreadPurchase). Absent for other services and for a tenant with auto-convert off.
	StartingUnits int64 `json:"starting_units,omitempty"`
}

// CatalogEntry is the public price list of one credit service.
type CatalogEntry struct {
	Service      string                 `json:"service"`
	Label        string                 `json:"label"`
	Group        string                 `json:"group,omitempty"`
	Name         string                 `json:"name,omitempty"`
	MetaCategory string                 `json:"meta_category,omitempty"`
	Explainer    string                 `json:"explainer,omitempty"`
	UnitPriceKES float64                `json:"unit_price_kes"`
	Bundles      []billing.CreditBundle `json:"bundles"`
	Tiers        []billing.CreditTier   `json:"tiers"`
	// Available is false while the channel is switched off at platform level (availability.go).
	Available bool `json:"available"`
}

// Catalog returns what can be bought, with no tenant state, for pricing pages and docs. Retired
// tiers and bundles are left out.
func Catalog() []CatalogEntry {
	var out []CatalogEntry
	for _, code := range billing.MeteredServiceCodes() {
		spec, _ := billing.LookupMeteredService(code)
		if spec.ProductCode == "" && spec.PlanQuotaKey == "" {
			continue
		}
		out = append(out, CatalogEntry{
			Service: spec.Code, Label: spec.Label, Group: spec.Group, Name: spec.Name, MetaCategory: spec.MetaCategory,
			Explainer: spec.Explainer, UnitPriceKES: spec.UnitPriceKES, Bundles: spec.OfferedBundles(), Tiers: spec.OfferedTiers(), Available: true,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out
}

// Snapshots returns the state of every tenant-purchasable credit service (those with a product
// activation or plan allowance, so the eTIMS token wallet is excluded).
func (s *Service) Snapshots(ctx context.Context, tenantID uuid.UUID) ([]ServiceSnapshot, error) {
	var out []ServiceSnapshot
	for _, code := range billing.MeteredServiceCodes() {
		spec, _ := billing.LookupMeteredService(code)
		if spec.ProductCode == "" && spec.PlanQuotaKey == "" {
			continue
		}
		snap, err := s.Snapshot(ctx, tenantID, spec)
		if err != nil {
			return nil, err
		}
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out, nil
}

// Snapshot returns the state of one credit service for a tenant.
func (s *Service) Snapshot(ctx context.Context, tenantID uuid.UUID, spec billing.MeteredService) (ServiceSnapshot, error) {
	cov, err := s.Coverage(ctx, tenantID, spec)
	if err != nil {
		return ServiceSnapshot{}, err
	}
	snap := ServiceSnapshot{
		Service: spec.Code, Label: spec.Label, Group: spec.Group, Name: spec.Name, MetaCategory: spec.MetaCategory,
		Explainer: spec.Explainer, Exempt: cov.Exempt, Covered: cov.Covered, Reason: cov.Reason, Available: true,
		Unlimited: cov.Unlimited, UnitPriceKES: spec.UnitPriceKES, Bundles: spec.OfferedBundles(), Tiers: spec.OfferedTiers(),
	}
	if spec.Group == billing.GroupWhatsApp && s.AutoConvertEnabled(ctx, tenantID) {
		snap.StartingUnits = purchaseSpreadPolicy.Floors[spec.Code]
	}
	if cov.Reason == ReasonServiceUnavailable {
		// Switched off at platform level: shown greyed, with nothing to buy.
		snap.Available, snap.Bundles, snap.Tiers = false, []billing.CreditBundle{}, []billing.CreditTier{}
	}
	if bal, err := s.wallets.GetBalance(ctx, tenantID, spec.BundleTag); err == nil {
		snap.BundleBalance = bal.Balance
	}
	if spec.QuotaTag != "" {
		if bal, err := s.wallets.GetBalance(ctx, tenantID, spec.QuotaTag); err == nil {
			snap.QuotaBalance = bal.Balance
		}
	}
	if cov.Product != nil {
		if tier, live := liveTier(spec, cov.Product, time.Now()); live {
			snap.TierCode, snap.TierName = tier.Code, tier.Name
		}
		if end, _ := cov.Product.Metadata[MetaTierPeriodEnd].(string); end != "" {
			if t, err := time.Parse(time.RFC3339, end); err == nil {
				snap.TierPeriodEnd = &t
			}
		}
		snap.AutoRenew, _ = cov.Product.Metadata[MetaTierAutoRenew].(bool)
		if len(spec.OfferedTiers()) == 0 {
			snap.AutoRenew = false // a retired tier never renews, whatever the old setting says
		}
		if len(spec.Bundles) > 0 {
			at := readAutoTopup(cov.Product.Metadata, autoTopupKey(spec))
			snap.AutoTopup = &at
		}
	}
	if spec.AllowsOverage() {
		snap.OverageCapKES = s.overageCap(ctx)
		kes, err := s.pendingOverageKES(ctx, tenantID, spec.OverageMetric)
		if err != nil {
			return ServiceSnapshot{}, err
		}
		snap.OverageKES = kes
	}
	period, err := s.TenantPeriodUse(ctx, tenantID, spec, time.Now())
	if err != nil {
		return ServiceSnapshot{}, err
	}
	snap.PeriodStart, snap.UsedThisPeriod, snap.AddedThisPeriod = period.Start, period.Used, period.Added
	owed, err := s.wallets.OwedUnits(ctx, tenantID, spec)
	if err != nil {
		return ServiceSnapshot{}, err
	}
	snap.OwedUnits = owed
	return snap, nil
}

// pendingOverageKES sums the tenant's not yet invoiced overage for a metric. Messaging overage
// accumulates in one open row per subscription, so the set is tiny.
func (s *Service) pendingOverageKES(ctx context.Context, tenantID uuid.UUID, metric string) (float64, error) {
	rows, err := s.orm.OverageCharge.Query().
		Where(overagecharge.TenantIDEQ(tenantID), overagecharge.MetricTypeEQ(metric), overagecharge.StatusEQ(overagecharge.StatusPending)).
		All(ctx)
	if err != nil {
		return 0, err
	}
	var kes float64
	for _, r := range rows {
		kes += r.TotalChargeKes
	}
	return kes, nil
}
