package credits

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/productsubscription"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// RenewTiers extends every auto-renewing tier of the tenant after a subscription invoice was
// paid. The invoice carried one line per tier for the whole billing period, so each tier is
// extended by that many months. A tier already granted by this same payment (a checkout add-on)
// is skipped, and each grant is keyed by payment and tier, so redeliveries change nothing. Retired
// tiers (WhatsApp, since 2026-11-12) are never renewed: they run to the end of the paid period.
func (s *Service) RenewTiers(ctx context.Context, tenantID uuid.UUID, paymentID string) error {
	sub, err := s.subs.SubscriptionByTenant(ctx, tenantID)
	if err != nil {
		return nil //nolint:nilerr // no subscription, nothing to renew
	}
	months := subscriptions.BillingCycleMonths(string(sub.BillingCycle))
	if months <= 0 {
		months = 1
	}
	seen := map[string]bool{}
	for _, code := range billing.MeteredServiceCodes() {
		spec, _ := billing.LookupMeteredService(code)
		if len(spec.OfferedTiers()) == 0 || spec.ProductCode == "" || seen[spec.ProductCode] {
			continue
		}
		seen[spec.ProductCode] = true
		ps, err := s.orm.ProductSubscription.Query().
			Where(
				productsubscription.TenantSubscriptionIDEQ(sub.ID),
				productsubscription.ProductCodeEQ(spec.ProductCode),
				productsubscription.StatusEQ(productsubscription.StatusActive),
			).Only(ctx)
		if err != nil {
			if ent.IsNotFound(err) {
				continue
			}
			return err
		}
		if renew, ok := ps.Metadata[MetaTierAutoRenew].(bool); ok && !renew {
			continue
		}
		tierCode, _ := ps.Metadata[MetaTierCode].(string)
		tier, ok := spec.Tier(tierCode)
		if !ok || tier.Retired {
			continue
		}
		if last, _ := ps.Metadata["last_grant_key"].(string); strings.HasPrefix(last, "intent:"+paymentID) {
			continue
		}
		offer := PurchaseOffer{Service: spec, Kind: KindTier, Code: tier.Code, Units: tier.MonthlyUnit, PriceKES: tier.PriceKES,
			Label: fmt.Sprintf("%s %s monthly plan", spec.Label, tier.Name)}
		if err := s.Grant(ctx, tenantID, offer, months, "renew:"+paymentID+":"+tier.Code, uuid.Nil); err != nil {
			return err
		}
	}
	return nil
}

// SetTierAutoRenew switches renewal of a tiered service on or off. Access continues to the end
// of the paid period either way.
func (s *Service) SetTierAutoRenew(ctx context.Context, tenantID uuid.UUID, service string, on bool) error {
	spec, ok := billing.LookupMeteredService(service)
	if !ok || len(spec.Tiers) == 0 {
		return fmt.Errorf("%q has no recurring plan", service)
	}
	if on && len(spec.OfferedTiers()) == 0 {
		return errors.New("this monthly plan is no longer sold and cannot renew; it runs to the end of its paid period, then buy credits instead")
	}
	sub, err := s.subs.SubscriptionByTenant(ctx, tenantID)
	if err != nil {
		return err
	}
	ps, err := s.orm.ProductSubscription.Query().
		Where(productsubscription.TenantSubscriptionIDEQ(sub.ID), productsubscription.ProductCodeEQ(spec.ProductCode)).
		Only(ctx)
	if err != nil {
		return fmt.Errorf("no %s plan to change: %w", spec.Label, err)
	}
	meta := map[string]any{}
	for k, v := range ps.Metadata {
		meta[k] = v
	}
	meta[MetaTierAutoRenew] = on
	_, err = s.orm.ProductSubscription.UpdateOneID(ps.ID).SetMetadata(meta).Save(ctx)
	return err
}

// RefillAllowances brings every recurring allowance wallet in line: live tiers get their monthly
// units each calendar month, lapsed tiers drop to zero, and plans that grant an allowance (AI
// credits) refill it at the start of the tenant's own billing period. Each reset is keyed by its
// month or period, so running the job any number of times a day, on any number of replicas,
// changes nothing after the first run.
func (s *Service) RefillAllowances(ctx context.Context, now time.Time) (int, error) {
	window := now.UTC().Format("2006-01")
	applied := 0
	const page = 500
	last := uuid.Nil
	for {
		subs, err := s.orm.TenantSubscription.Query().
			Where(
				tenantsubscription.StatusIn(tenantsubscription.StatusACTIVE, tenantsubscription.StatusTRIAL),
				tenantsubscription.IDGT(last),
			).
			WithPlan().
			Order(ent.Asc(tenantsubscription.FieldID)).
			Limit(page).
			All(ctx)
		if err != nil {
			return applied, err
		}
		if len(subs) == 0 {
			return applied, nil
		}
		for _, sub := range subs {
			last = sub.ID
			n, err := s.refillOne(ctx, sub, window, now)
			if err != nil {
				s.log.Warn("allowance refill failed", zap.String("tenant_id", sub.TenantID.String()), zap.Error(err))
				continue
			}
			applied += n
		}
	}
}

// periodKey keys a plan allowance's refill by the subscription's current period start, so it
// runs once per billing period; a subscription without a period falls back to the month.
func periodKey(sub *ent.TenantSubscription, month string) string {
	if sub.CurrentPeriodStart.IsZero() {
		return "w:" + month
	}
	return "p:" + sub.CurrentPeriodStart.UTC().Format("2006-01-02T15")
}

func (s *Service) refillOne(ctx context.Context, sub *ent.TenantSubscription, window string, now time.Time) (int, error) {
	n := 0
	// The WhatsApp categories share one allowance wallet: it is set once.
	seen := map[string]bool{}
	for _, code := range billing.MeteredServiceCodes() {
		spec, _ := billing.LookupMeteredService(code)
		if spec.QuotaTag == "" || seen[spec.QuotaTag] {
			continue
		}
		seen[spec.QuotaTag] = true
		target := int64(-1)
		key := "w:" + window
		switch {
		case len(spec.Tiers) > 0:
			ps, err := s.orm.ProductSubscription.Query().
				Where(productsubscription.TenantSubscriptionIDEQ(sub.ID), productsubscription.ProductCodeEQ(spec.ProductCode)).
				Only(ctx)
			if err != nil {
				if ent.IsNotFound(err) {
					continue
				}
				return n, err
			}
			target = 0
			if tier, live := liveTier(spec, ps, now); live && tier.MonthlyUnit > 0 {
				target = tier.MonthlyUnit
			}
		case spec.PlanQuotaKey != "":
			// A plan's included allowance refills at the tenant's own billing period start, not
			// on the 1st of the month (owner, 2026-12-02): one grant per period.
			key = periodKey(sub, window)
			// A paid trial gets no included allowance (allowanceLimit). Its own key keeps the
			// period's real grant free for the first payment later the same period.
			limit, trial, err := s.allowance(ctx, sub, spec.PlanQuotaKey)
			if err != nil {
				return n, err
			}
			if trial {
				key += ":trial"
			}
			if limit > 0 {
				target = limit
				// Cut over from the monthly key: a grant made under this month's old key since
				// the period started is this period's grant, so the switch refills nobody twice.
				legacy := "w:" + window
				if strings.HasSuffix(key, ":trial") {
					legacy += ":trial"
				}
				if strings.HasPrefix(key, "p:") {
					if done, err := s.wallets.QuotaKeySince(ctx, sub.TenantID, spec.QuotaTag, legacy, sub.CurrentPeriodStart); err != nil {
						return n, err
					} else if done {
						continue
					}
				}
			} else if limit == 0 {
				// The plan grants no allowance (any more): clear what an earlier plan left behind,
				// without writing an empty wallet for every tenant.
				if bal, err := s.wallets.GetBalance(ctx, sub.TenantID, spec.QuotaTag); err == nil && bal.Balance > 0 {
					target = 0
				}
			}
		}
		if target < 0 {
			continue
		}
		label := spec.Label
		if spec.Group == billing.GroupWhatsApp {
			label = "WhatsApp" // the allowance is shared by every category
		}
		ok, err := s.wallets.SetQuota(ctx, sub.TenantID, spec.QuotaTag, target, key, label+" monthly allowance")
		if err != nil {
			return n, err
		}
		if ok {
			n++
		}
	}
	return n, nil
}
