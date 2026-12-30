package subscriptions

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/emaillicense"
)

// Billing cycles of an email seat. The cycle is chosen at purchase and kept in the licence's
// metadata.billing_cycle; a seat without one is monthly.
const (
	EmailBillingMonthly = "monthly"
	EmailBillingYearly  = "yearly"

	metaEmailBillingCycle = "billing_cycle"
)

var (
	ErrEmailBillingCycle = errors.New("billing_cycle must be monthly or yearly")
	ErrEmailNoYearly     = errors.New("this plan has no yearly price")
)

// ParseEmailBillingCycle reads a requested cycle; empty means monthly.
func ParseEmailBillingCycle(raw string) (string, error) {
	switch c := strings.ToLower(strings.TrimSpace(raw)); c {
	case "", EmailBillingMonthly:
		return EmailBillingMonthly, nil
	case EmailBillingYearly:
		return EmailBillingYearly, nil
	default:
		return "", fmt.Errorf("%w, got %q", ErrEmailBillingCycle, raw)
	}
}

// emailBillingCycle reads the cycle stored on a licence, a purchase intent or a renewal line.
func emailBillingCycle(meta map[string]any) string {
	if c, _ := meta[metaEmailBillingCycle].(string); c == EmailBillingYearly {
		return EmailBillingYearly
	}
	return EmailBillingMonthly
}

func emailCycleMonths(cycle string) int {
	if cycle == EmailBillingYearly {
		return 12
	}
	return 1
}

func emailCycleNoun(cycle string) string {
	if cycle == EmailBillingYearly {
		return "year"
	}
	return "month"
}

// EmailLicensePeriodEnd is the end of the period of one cycle that starts at from.
func EmailLicensePeriodEnd(from time.Time, cycle string) time.Time {
	return from.UTC().AddDate(0, emailCycleMonths(cycle), 0)
}

// emailPlanPrice is the price of one seat for one cycle. A yearly seat on a plan without a yearly
// price (possible after a plan change) costs twelve months, so it is never billed as free.
func emailPlanPrice(p *ent.EmailPlan, cycle string) float64 {
	if cycle != EmailBillingYearly {
		return p.PricePerUserMonthly
	}
	if hasYearlyPrice(p) {
		return *p.PricePerUserYearly
	}
	return p.PricePerUserMonthly * 12
}

func hasYearlyPrice(p *ent.EmailPlan) bool {
	return p.PricePerUserYearly != nil && *p.PricePerUserYearly > 0
}

// emailPurchasePrice is the price of one new seat; yearly is only sold where a yearly price is set.
func emailPurchasePrice(p *ent.EmailPlan, cycle string) (float64, error) {
	if cycle == EmailBillingYearly && !hasYearlyPrice(p) && p.PricePerUserMonthly > 0 {
		return 0, ErrEmailNoYearly
	}
	return emailPlanPrice(p, cycle), nil
}

// EmailSeatCharge is a group of mailboxes of one email plan that renew at the same price.
type EmailSeatCharge struct {
	PlanName string
	Cycle    string // EmailBillingMonthly or EmailBillingYearly
	Seats    int
	Price    float64 // one seat for one cycle, KES
}

// EmailSeatCharges lists the mailboxes a subscription keeps renewing. Ended seats and seats whose
// renewal is switched off are left out.
func EmailSeatCharges(ctx context.Context, client *ent.Client, subID uuid.UUID) ([]EmailSeatCharge, error) {
	lics, err := client.EmailLicense.Query().
		Where(
			emaillicense.TenantSubscriptionIDEQ(subID),
			emaillicense.StatusNotIn(emaillicense.StatusEXPIRED, emaillicense.StatusDELETED),
		).
		WithEmailPlan().
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query email seats: %w", err)
	}
	groups := map[EmailSeatCharge]int{}
	for _, lic := range lics {
		if on, ok := lic.Metadata[metaEmailAutoRenew].(bool); (ok && !on) || lic.Edges.EmailPlan == nil {
			continue
		}
		cycle := emailBillingCycle(lic.Metadata)
		groups[EmailSeatCharge{PlanName: lic.Edges.EmailPlan.Name, Cycle: cycle, Price: emailPlanPrice(lic.Edges.EmailPlan, cycle)}]++
	}
	out := make([]EmailSeatCharge, 0, len(groups))
	for g, n := range groups {
		g.Seats = n
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].PlanName != out[j].PlanName {
			return out[i].PlanName < out[j].PlanName
		}
		return out[i].Cycle < out[j].Cycle
	})
	return out, nil
}

// emailRenewalPeriodLabel words the period of a renewal payment, which may mix both cycles.
func emailRenewalPeriodLabel(lics []*ent.EmailLicense) string {
	yearly := 0
	for _, lic := range lics {
		if emailBillingCycle(lic.Metadata) == EmailBillingYearly {
			yearly++
		}
	}
	switch yearly {
	case 0:
		return "for one month"
	case len(lics):
		return "for one year"
	default:
		return fmt.Sprintf("(%d for one month, %d for one year)", len(lics)-yearly, yearly)
	}
}
