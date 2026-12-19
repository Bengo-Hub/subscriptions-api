package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/subscriptionplan"
)

// ── Dedicated Platform plans (owner, 2026-12-19) ──────────────────────────────
//
// Private plans for a platform I build for one client, such as Hadia: the client's own app runs on
// Codevertex treasury (payments, books, escrow), with MarketFlow Starter, SSO and notifications like
// every tenant, plus priority support. Four tiers at KES 6,000, 10,000, 18,000 and 30,000 a month.
// They are never public (is_public=false): the platform owner assigns one, and a price agreed in the
// client's contract goes on the subscription as custom_base_price (Hadia: Growth at 8,000). The build
// itself is charged by contract, so the plans carry no setup fee.
//
// Each tier holds every feature of the standalone treasury tier it maps to, so a client moved here
// from a treasury plan loses nothing.

type dedicatedTier struct {
	code         string
	label        string
	tierOrder    int
	treasuryTier int // standalone treasury builder tier it includes
	monthly      float64
	users        int
	desc         string
}

var dedicatedTiers = []dedicatedTier{
	{code: "DEDICATED_ESSENTIAL", label: "Dedicated Platform Essential", tierOrder: 1, treasuryTier: 1, monthly: 6000, users: 5,
		desc: "A platform built for one client on Codevertex: payments, invoicing and the ledger, MarketFlow Starter and priority support, for up to 5 staff users."},
	{code: "DEDICATED_GROWTH", label: "Dedicated Platform Growth", tierOrder: 2, treasuryTier: 2, monthly: 10000, users: 15,
		desc: "Adds escrow wallets, bulk and scheduled payouts, reconciliation, approvals and audit trail, for up to 15 staff users."},
	{code: "DEDICATED_SCALE", label: "Dedicated Platform Scale", tierOrder: 3, treasuryTier: 3, monthly: 18000, users: 30,
		desc: "Adds multiple currencies, equity payouts, API access, webhooks, custom integrations and premium support with an SLA, for up to 30 staff users."},
	{code: "DEDICATED_ENTERPRISE", label: "Dedicated Platform Enterprise", tierOrder: 4, treasuryTier: 3, monthly: 30000, users: -1,
		desc: "Everything in Scale with unlimited staff users and currencies."},
}

// dedicatedPlanFeatures is the treasury tier's features plus support.
func dedicatedPlanFeatures(t dedicatedTier) []string {
	extra := []string{"priority_support", "audit_trail"}
	if t.tierOrder >= 3 {
		extra = append(extra, "premium_support")
	}
	return unionFeatures(treasuryPlanFeatures(t.treasuryTier), extra)
}

// dedicatedPlanLimits is the treasury tier's limits with the tier's own staff seats.
func dedicatedPlanLimits(t dedicatedTier) map[string]any {
	l := treasuryPlanLimits(t.treasuryTier)
	l["max_users"] = t.users
	if t.users == -1 {
		l["max_currencies"] = -1
	}
	return l
}

// seedDedicatedPlans upserts the four private Dedicated Platform plans.
func seedDedicatedPlans(ctx context.Context, tx *ent.Tx) error {
	now := time.Now()
	for _, t := range dedicatedTiers {
		id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("plan:"+t.code))
		feats := dedicatedPlanFeatures(t)
		limits := dedicatedPlanLimits(t)
		meta := map[string]any{"product": "dedicated", "dedicated_platform": true}

		existing, err := tx.SubscriptionPlan.Get(ctx, id)
		if err != nil && !ent.IsNotFound(err) {
			return fmt.Errorf("lookup dedicated plan %s: %w", t.code, err)
		}
		if existing != nil {
			_, err = tx.SubscriptionPlan.UpdateOneID(id).
				SetPlanCode(t.code).SetName(t.label).SetDescription(t.desc).
				SetBillingCycle("MONTHLY").SetPlanType(subscriptionplan.PlanTypeTIERED).
				SetBasePrice(t.monthly).SetSetupFee(0).SetCurrency("KES").
				SetIsActive(true).SetIsPublic(false).
				SetTierOrder(t.tierOrder).SetFreeTrialDays(0).ClearUseCase().
				SetTierLimitsJSON(limits).SetServiceTag("treasury").SetMetadata(meta).SetUpdatedAt(now).Save(ctx)
		} else {
			_, err = tx.SubscriptionPlan.Create().
				SetID(id).SetPlanCode(t.code).SetName(t.label).SetDescription(t.desc).
				SetBillingCycle("MONTHLY").SetPlanType(subscriptionplan.PlanTypeTIERED).
				SetBasePrice(t.monthly).SetSetupFee(0).SetCurrency("KES").
				SetIsActive(true).SetIsPublic(false).
				SetTierOrder(t.tierOrder).SetFreeTrialDays(0).
				SetTierLimitsJSON(limits).SetServiceTag("treasury").SetMetadata(meta).
				SetCreatedAt(now).SetUpdatedAt(now).Save(ctx)
		}
		if err != nil {
			return fmt.Errorf("upsert dedicated plan %s: %w", t.code, err)
		}
		if err := seedPlanFeatures(ctx, tx, id, feats); err != nil {
			return fmt.Errorf("seed features for %s: %w", t.code, err)
		}
		log.Printf("  dedicated plan: %s (MONTHLY, KES %.0f, private, %d features)", t.label, t.monthly, len(feats))
	}
	return nil
}
