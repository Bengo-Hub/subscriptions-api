package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/subscriptionplan"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// seedWebsitePlans seeds the client website pair: a site built for one client for a one-time price
// (WEBSITE_ONE_TIME), and its yearly domain, hosting and support fee (SUPPORT_WEBSITE, KES 7,000).
// The build price already holds the first year, so SUPPORT_WEBSITE carries
// MetaFirstPeriodIncluded and the first yearly charge falls due on the first anniversary.
//
// Neither unlocks a product: the tenant gets the core services every tenant has (auth,
// subscriptions, notifications), and buys message credits or a product such as MarketFlow on its
// own. Both are assigned by the platform owner, never sold on the pricing page. The build price is
// a list price; the price agreed with a client goes on its subscription.
func seedWebsitePlans(ctx context.Context, tx *ent.Tx) error {
	now := time.Now()
	plans := []struct {
		code, name, desc, cycle string
		price                   float64
		meta                    map[string]any
	}{
		{"WEBSITE_ONE_TIME", "Client Website", "A website built for one client, with the first year of domain, hosting and support.", "ONE_TIME", 45000, map[string]any{}},
		{"SUPPORT_WEBSITE", "Website Yearly Fee", "Domain, hosting and support of a client website for one year.", "ANNUAL", 7000,
			map[string]any{"support_plan": true, subscriptions.MetaFirstPeriodIncluded: true}},
	}
	for _, p := range plans {
		id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("plan:"+p.code))
		_, err := tx.SubscriptionPlan.Get(ctx, id)
		switch {
		case ent.IsNotFound(err):
			_, err = tx.SubscriptionPlan.Create().
				SetID(id).SetPlanCode(p.code).SetName(p.name).SetDescription(p.desc).
				SetBillingCycle(p.cycle).SetPlanType(subscriptionplan.PlanTypeTIERED).
				SetBasePrice(p.price).SetSetupFee(0).SetCurrency("KES").
				SetIsActive(true).SetIsPublic(false).SetTierOrder(1).SetFreeTrialDays(0).
				SetTierLimitsJSON(map[string]any{}).SetServiceTag("platform").SetMetadata(p.meta).
				SetCreatedAt(now).SetUpdatedAt(now).Save(ctx)
		case err == nil:
			_, err = tx.SubscriptionPlan.UpdateOneID(id).
				SetPlanCode(p.code).SetName(p.name).SetDescription(p.desc).
				SetBillingCycle(p.cycle).SetPlanType(subscriptionplan.PlanTypeTIERED).
				SetBasePrice(p.price).SetSetupFee(0).SetCurrency("KES").
				SetIsActive(true).SetIsPublic(false).SetTierOrder(1).SetFreeTrialDays(0).
				SetTierLimitsJSON(map[string]any{}).SetServiceTag("platform").SetMetadata(p.meta).
				SetUpdatedAt(now).Save(ctx)
		}
		if err != nil {
			return fmt.Errorf("upsert website plan %s: %w", p.code, err)
		}
		if err := seedPlanFeatures(ctx, tx, id, nil); err != nil {
			return fmt.Errorf("seed features for %s: %w", p.code, err)
		}
		log.Printf("  website plan: %s (%s, KES %.0f)", p.name, p.cycle, p.price)
	}
	return nil
}
