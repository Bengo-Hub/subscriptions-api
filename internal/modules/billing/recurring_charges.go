package billing

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/customaddon"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// RecurringCharge is one line every renewal invoice of a subscription carries.
type RecurringCharge struct {
	Name string
	// UnitPrice is the price of one month (or of one item for an extra); Quantity is how many of
	// them one invoice bills.
	UnitPrice float64
	Quantity  int
	Total     float64
	Currency  string
	// Plan is set on the main plan and on plan add-ons.
	Plan *ent.SubscriptionPlan
	// Share is set on a plan add-on that costs less than its list price, because the main plan
	// already includes a part of it.
	Share *subscriptions.AddOnShare
}

// RecurringCharges lists what each renewal of sub on plan bills before VAT, wallet credit and usage:
// the plan at its agreed price, the message plans on auto-renew, the plan add-ons and the extras
// agreed with the company. It reads the same functions as the invoice (InvoiceService.buildLines),
// so an agreement never shows another price than the bill. The first line is always the main plan.
func RecurringCharges(ctx context.Context, orm *ent.Client, sub *ent.TenantSubscription, plan *ent.SubscriptionPlan) ([]RecurringCharge, error) {
	currency := plan.Currency
	if currency == "" {
		currency = "KES"
	}
	price, paid := subscriptions.EffectivePrice(sub, plan), subscriptions.PaidMonths(string(sub.BillingCycle), plan.DiscountRules)
	out := []RecurringCharge{{
		Name: plan.Name, UnitPrice: price, Quantity: paid, Total: money(price * float64(paid)), Currency: currency, Plan: plan,
	}}

	tiers, _, err := tierRenewalLines(ctx, orm, sub, subscriptions.BillingCycleMonths(string(sub.BillingCycle)), 0)
	if err != nil {
		return nil, err
	}
	for _, l := range tiers {
		name, _ := l["description"].(string)
		qty, _ := l["quantity"].(int)
		unit, _ := l["unit_price"].(float64)
		out = append(out, RecurringCharge{Name: name, UnitPrice: unit, Quantity: qty, Total: money(unit * float64(qty)), Currency: currency})
	}

	addOns, err := subscriptions.AddOnRenewalLines(ctx, orm, sub)
	if err != nil {
		return nil, fmt.Errorf("add-ons of the subscription: %w", err)
	}
	for _, l := range addOns {
		c := RecurringCharge{Name: l.Plan.Name, UnitPrice: l.Share.ChargedPrice, Quantity: l.Months, Total: l.Total, Currency: l.Currency, Plan: l.Plan}
		if l.Share.ChargedShare < 1 {
			share := l.Share
			c.Share = &share
		}
		out = append(out, c)
	}

	extras, err := orm.CustomAddon.Query().
		Where(customaddon.TenantIDEQ(sub.TenantID), customaddon.StatusEQ(customaddon.StatusActive)).
		Order(ent.Asc(customaddon.FieldCreatedAt), ent.Asc(customaddon.FieldID)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("extras of the subscription: %w", err)
	}
	for _, a := range extras {
		out = append(out, RecurringCharge{
			Name: a.Name, UnitPrice: float64(a.UnitPriceKes), Quantity: a.Quantity,
			Total: float64(a.UnitPriceKes * a.Quantity), Currency: "KES",
		})
	}
	return out, nil
}

// OpenInvoice is a renewal invoice that is issued and not paid yet.
type OpenInvoice struct {
	Number   string
	Total    float64 // the invoice total: VAT, usage and credits included
	Currency string
}

// OpenRenewalInvoice returns the unpaid invoice for the period after the current one. The invoice
// job leaves its number and total on the subscription, and a payment moves the period end on, so an
// invoice raised for this period end is still open.
func OpenRenewalInvoice(sub *ent.TenantSubscription) (OpenInvoice, bool) {
	inv := OpenInvoice{Number: stringMeta(sub.Metadata, "last_invoice_number"), Currency: stringMeta(sub.Metadata, "last_invoice_currency")}
	total, ok := sub.Metadata["last_invoice_total"].(float64)
	if !ok || inv.Number == "" ||
		stringMeta(sub.Metadata, "last_invoice_period_end") != sub.CurrentPeriodEnd.UTC().Format(time.RFC3339) {
		return OpenInvoice{}, false
	}
	inv.Total = total
	if inv.Currency == "" {
		inv.Currency = "KES"
	}
	return inv, true
}

func money(v float64) float64 { return math.Round(v*100) / 100 }
