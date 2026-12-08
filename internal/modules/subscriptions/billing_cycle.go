package subscriptions

import (
	"fmt"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent/predicate"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// Billing-period model (single source of truth — reuse these helpers everywhere a billing
// cycle is interpreted: create/renew/initiate, invoicing, coupons, UI-facing results).
//
// Every recurring plan is priced per month (subscription_plans.base_price) and offered at
// three billing periods chosen by the tenant at subscribe/renew time:
//   MONTHLY (1 mo) · SEMI_ANNUAL (6 mo) · ANNUAL (12 mo)   [QUARTERLY kept for legacy subs]
// The period price is PaidMonths × base_price: months × base_price, less any free months a
// plan's PREPAY_FREE_MONTHS discount rule gives (12 months pays 10 on the plans seeded with it).
// The other incentive is the one-time setup-fee waiver below; no other special discount may be
// applied to a subscription whose waiver is active (coupons are rejected for those).

// SetupFeeWaiverMonths is the default minimum billing-period length (in months) that waives the
// one-time setup/installation fee. Paying for 6 or 12 months up front waives it entirely. A plan
// can lower it through its metadata (MetaSetupFeeWaiverMinMonths): PowerSuite Lite waives its
// onboarding fee on 3 months (owner, 2026-12-09).
const SetupFeeWaiverMonths = 6

// MetaSetupFeeWaiverMinMonths is the plan metadata key that sets a plan's own waiver threshold.
// The subscription keeps a copy under the same key from the day it is created (or moved to the
// plan), so every later check reads the subscription alone.
const MetaSetupFeeWaiverMinMonths = "setup_fee_waiver_min_months"

// WaiverMonths reads the waiver threshold from plan or subscription metadata, falling back to
// SetupFeeWaiverMonths when the key is absent or not a positive number.
func WaiverMonths(meta map[string]any) int {
	n := intOf(meta[MetaSetupFeeWaiverMinMonths])
	if n <= 0 {
		return SetupFeeWaiverMonths
	}
	return n
}

// billingCycleMonths maps each recurring cycle to its period length in months.
// ONE_TIME is a perpetual licence (no recurring period) and maps to 0.
var billingCycleMonths = map[tenantsubscription.BillingCycle]int{
	tenantsubscription.BillingCycleMONTHLY:     1,
	tenantsubscription.BillingCycleQUARTERLY:   3,
	tenantsubscription.BillingCycleSEMI_ANNUAL: 6,
	tenantsubscription.BillingCycleANNUAL:      12,
	tenantsubscription.BillingCycleONE_TIME:    0,
}

// NormalizeBillingCycle canonicalizes a client-supplied billing cycle string
// (case-insensitive, accepts "SEMI-ANNUAL"/"semi_annual" etc.). Empty input returns
// empty with no error so callers can fall back to a default.
func NormalizeBillingCycle(s string) (tenantsubscription.BillingCycle, error) {
	if strings.TrimSpace(s) == "" {
		return "", nil
	}
	c := tenantsubscription.BillingCycle(strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), "-", "_")))
	if _, ok := billingCycleMonths[c]; !ok {
		return "", fmt.Errorf("invalid billing_cycle %q (want MONTHLY, QUARTERLY, SEMI_ANNUAL or ANNUAL)", s)
	}
	return c, nil
}

// BillingCycleMonths returns the period length in months for a cycle (0 for ONE_TIME or
// unknown values — callers treat 0 as "no recurring period").
func BillingCycleMonths(cycle string) int {
	return billingCycleMonths[tenantsubscription.BillingCycle(cycle)]
}

// DiscountRulePrepayFreeMonths is the plan discount rule for paying a long period up front:
// {"type": "PREPAY_FREE_MONTHS", "min_months": 12, "free_months": 2} means a 12-month period
// bills 10 months (owner, 2026-12-09: "pay 12 months upfront = 2 months free"). The values live
// on each plan row, so the platform owner can change or remove them in the plan builder.
const DiscountRulePrepayFreeMonths = "PREPAY_FREE_MONTHS"

// PaidMonths is how many months of the plan's base price a billing period bills: the period's
// months less the free months of the best PREPAY_FREE_MONTHS rule it qualifies for. It never
// drops below 1 for a recurring cycle, and add-ons are not covered (they bill every month).
func PaidMonths(cycle string, rules []map[string]any) int {
	months := BillingCycleMonths(cycle)
	if months <= 0 {
		return 1
	}
	free := 0
	for _, r := range rules {
		if t, _ := r["type"].(string); t != DiscountRulePrepayFreeMonths {
			continue
		}
		minMonths, f := intOf(r["min_months"]), intOf(r["free_months"])
		if minMonths > 0 && months >= minMonths && f > free {
			free = f
		}
	}
	if paid := months - free; paid >= 1 {
		return paid
	}
	return 1
}

// intOf reads a JSON number (float64 after decoding) or a Go int as an int.
func intOf(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}

// CycleWaivesSetupFee reports whether the chosen billing period is long enough to waive the
// one-time setup/installation fee, given the threshold from WaiverMonths (the plan's or the
// subscription's metadata). ONE_TIME (0 months) never waives.
func CycleWaivesSetupFee(cycle string, minMonths int) bool {
	if minMonths <= 0 {
		minMonths = SetupFeeWaiverMonths
	}
	m := BillingCycleMonths(cycle)
	return m > 0 && m >= minMonths
}

// AddBillingCycle advances t by one billing period of the given cycle.
// ONE_TIME/unknown cycles advance by one month (legacy behaviour for the stored period).
func AddBillingCycle(t time.Time, cycle string) time.Time {
	months := BillingCycleMonths(cycle)
	if months <= 0 {
		months = 1
	}
	return t.AddDate(0, months, 0)
}

// PerpetualYears is how far out a ONE_TIME (perpetual) licence's current_period_end is placed so
// it never appears "expiring" and never trips a period-window check. Matches the exempt-tenant
// sentinel (exemption.go). The renewal/invoicing jobs additionally exclude ONE_TIME via
// notPerpetual(), so this is belt-and-suspenders — but storing a real far-future date keeps the
// stored row self-consistent instead of showing a finite ~1-month expiry on a perpetual licence.
const PerpetualYears = 100

// ResolvePeriodEnd returns the current_period_end for a freshly (re)started period: a far-future
// perpetual date for a ONE_TIME licence, otherwise `now` advanced by one billing period. Use this
// everywhere a subscription period is (re)started so a ONE_TIME plan never gets a finite,
// soon-to-expire period.
func ResolvePeriodEnd(now time.Time, cycle string) time.Time {
	if tenantsubscription.BillingCycle(cycle) == tenantsubscription.BillingCycleONE_TIME {
		return now.AddDate(PerpetualYears, 0, 0)
	}
	return AddBillingCycle(now, cycle)
}

// ResolveAssignedCycle picks the billing cycle to store on a subscription when a plan is assigned:
// the admin's explicit request wins; otherwise inherit the PLAN's own cycle (so a ONE_TIME plan is
// never silently stored as MONTHLY); falling back to MONTHLY only when neither is set/valid.
func ResolveAssignedCycle(requested, planCycle string) tenantsubscription.BillingCycle {
	if c, err := NormalizeBillingCycle(requested); err == nil && c != "" {
		return c
	}
	if c, err := NormalizeBillingCycle(planCycle); err == nil && c != "" {
		return c
	}
	return tenantsubscription.BillingCycleMONTHLY
}

// Metadata keys for the setup-fee waiver audit trail and for the intent-scoped pending
// billing-period choice recorded at checkout (consumed by RenewSubscription when the
// matching payment.succeeded event arrives).
const (
	MetaSetupFeeWaived       = "setup_fee_waived"        // bool — waiver applied
	MetaSetupFeeWaivedAmount = "setup_fee_waived_amount" // float64 — the fee that was waived
	MetaSetupFeeWaiverReason = "setup_fee_waiver_reason" // string

	MetaPendingBillingCycle = "pending_billing_cycle" // string — cycle chosen at checkout
	MetaPendingPlanCode     = "pending_plan_code"     // string — plan chosen at checkout
	MetaPendingIntentID     = "pending_intent_id"     // string — treasury intent the choice is bound to
	// MetaRenewedIntents: the most recent payment ids (treasury intent or invoice) that renewed
	// the subscription, so the same payment never renews it twice (RenewSubscription).
	MetaRenewedIntents  = "renewed_intents"
	MetaPendingSetupFee = "pending_setup_fee_included" // bool — checkout amount included the setup fee
	// MetaPendingCreditAddons holds {intent_id, addons} for credit add-ons bought with the plan.
	// It survives RenewSubscription (which only drops the pending_* keys it consumes) and is
	// cleared by the credits module once granted.
	MetaPendingCreditAddons = "pending_credit_addons"
)

// SetupFeeWaiverReason is the human-readable audit reason stamped when the waiver applies.
func SetupFeeWaiverReason(cycle string, minMonths int) string {
	if minMonths <= 0 {
		minMonths = SetupFeeWaiverMonths
	}
	return fmt.Sprintf("waived: %d-month billing period (>= %d months)", BillingCycleMonths(cycle), minMonths)
}

// renewedIntentsKept bounds MetaRenewedIntents; a redelivery or a second report of a payment
// arrives within days, never a dozen renewals later.
const renewedIntentsKept = 12

// notRenewedFor matches a subscription whose MetaRenewedIntents does not hold id yet. Payment ids
// are UUIDs; the id is written as a literal only after it parses as one (anything else is quoted),
// since a raw expression's own placeholders would be misnumbered inside the update.
func notRenewedFor(id string) predicate.TenantSubscription {
	lit := strings.ReplaceAll(id, "'", "''")
	if u, err := uuid.Parse(id); err == nil {
		lit = u.String()
	}
	return func(s *entsql.Selector) {
		s.Where(entsql.ExprP("NOT jsonb_exists(COALESCE(" + s.C("metadata") + "->'" + MetaRenewedIntents + "', '[]'::jsonb), '" + lit + "')"))
	}
}

// appendRenewedIntent returns MetaRenewedIntents with id added, keeping the newest entries.
func appendRenewedIntent(meta map[string]any, id string) []any {
	list, _ := meta[MetaRenewedIntents].([]any)
	out := append(append(make([]any, 0, len(list)+1), list...), id)
	if len(out) > renewedIntentsKept {
		out = out[len(out)-renewedIntentsKept:]
	}
	return out
}
