package credits

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// A mixed purchase buys credits for several services of one group (the four WhatsApp kinds) in
// one payment (owner, 3 December 2026). WhatsApp charges each kind from its own balance, so a
// single bundle on one kind left Hadia's sign-in codes at zero while another kind sat unused; the
// buy screen now proposes a split across the kinds the tenant actually sends and the tenant can
// change it before paying. Each line is units at the service's own unit price; prices never come
// from the client.

// KindMix is a mixed purchase.
const KindMix PurchaseKind = "mix"

// MixLine is one service and the units bought for it.
type MixLine struct {
	Service string `json:"service"`
	Units   int64  `json:"units"`
}

const (
	// MixMinLineUnits is the smallest line, so a split never makes dust.
	MixMinLineUnits int64 = 10
	// MixMaxLineUnits bounds one line.
	MixMaxLineUnits int64 = 100_000
	// MixMaxLines bounds a purchase.
	MixMaxLines = 8
)

// ResolveMix prices every line from the registry and checks they belong to one group. It returns
// one bundle offer per line and the total before VAT.
func ResolveMix(lines []MixLine) ([]PurchaseOffer, float64, error) {
	if len(lines) == 0 || len(lines) > MixMaxLines {
		return nil, 0, fmt.Errorf("a split purchase needs 1 to %d lines", MixMaxLines)
	}
	var (
		offers []PurchaseOffer
		total  float64
		group  string
		seen   = map[string]bool{}
	)
	for _, l := range lines {
		spec, ok := billing.LookupMeteredService(strings.TrimSpace(l.Service))
		if !ok {
			return nil, 0, fmt.Errorf("unknown credit service %q", l.Service)
		}
		if spec.Group == "" || spec.UnitPriceKES <= 0 || len(spec.OfferedBundles()) == 0 {
			return nil, 0, fmt.Errorf("%s credits cannot be bought in a split purchase", spec.Label)
		}
		if group == "" {
			group = spec.Group
		} else if spec.Group != group {
			return nil, 0, fmt.Errorf("a split purchase covers one kind of credits only")
		}
		if seen[spec.Code] {
			return nil, 0, fmt.Errorf("%s appears twice", spec.Label)
		}
		seen[spec.Code] = true
		if l.Units < MixMinLineUnits || l.Units > MixMaxLineUnits {
			return nil, 0, fmt.Errorf("%s: buy between %d and %d credits", spec.Label, MixMinLineUnits, MixMaxLineUnits)
		}
		price := math.Round(float64(l.Units)*spec.UnitPriceKES*100) / 100
		offers = append(offers, PurchaseOffer{Service: spec, Kind: KindBundle, Code: string(KindMix), Units: l.Units, PriceKES: price,
			Label: fmt.Sprintf("%s: %d credits", spec.Label, l.Units)})
		total += price
	}
	return offers, math.Round(total*100) / 100, nil
}

// mixLabel describes the whole purchase for the payment page and receipt.
func mixLabel(offers []PurchaseOffer) string {
	parts := make([]string, 0, len(offers))
	for _, o := range offers {
		parts = append(parts, fmt.Sprintf("%d %s", o.Units, o.Service.Label))
	}
	return "Credits: " + strings.Join(parts, ", ")
}

// InitiateMixPurchase creates one Treasury intent for a split purchase. Units are granted per
// line once payment succeeds (FulfilIntent).
func (s *Service) InitiateMixPurchase(ctx context.Context, tenantID uuid.UUID, lines []MixLine, returnURL string) (map[string]any, error) {
	offers, net, err := ResolveMix(lines)
	if err != nil {
		return nil, err
	}
	first := offers[0].Service
	if s.subs.IsExemptTenant(ctx, tenantID) && (!aiService(first) || s.subs.IsPlatformTenant(ctx, tenantID)) {
		return nil, fmt.Errorf("tenant is exempt from subscriptions and needs no purchase")
	}
	for _, o := range offers {
		if !s.Available(ctx, tenantID, o.Service) {
			return nil, fmt.Errorf("%w: %s", ErrServiceUnavailable, o.Service.Label)
		}
	}
	cov, err := s.Coverage(ctx, tenantID, first)
	if err != nil {
		return nil, err
	}
	if cov.Sub == nil {
		return nil, fmt.Errorf("an active subscription is required")
	}
	rate := 0.0
	if s.vatRate != nil {
		rate = s.vatRate(ctx)
	}
	total, vat := withVAT(net, rate)
	mix := make([]map[string]any, 0, len(offers))
	for _, o := range offers {
		mix = append(mix, map[string]any{"service": o.Service.Code, "units": o.Units, "price_kes": o.PriceKES})
	}
	meta := map[string]any{
		"tenant_id": tenantID.String(), "purchase_kind": string(KindMix), "credit_group": first.Group, "mix": mix,
		"price_kes": net, "net_kes": net, "vat_rate": rate, "vat_kes": vat,
	}
	return s.subs.CreatePaymentIntent(ctx, tenantID, map[string]any{
		"amount": total, "currency": billing.CreditCurrency, "payment_method": "pending",
		"reference_id":   subscriptions.NewPurchaseReference("CRED", tenantID, first.Group+"_mix"),
		"reference_type": RefTypeCreditPurchase, "source_service": "subscriptions",
		"description": mixLabel(offers), "callback_url": returnURL, "metadata": meta,
	})
}

// mixLinesFromMetadata reads the lines stored on a paid intent.
func mixLinesFromMetadata(meta map[string]any) []MixLine {
	raw, _ := meta["mix"].([]any)
	lines := make([]MixLine, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		svc, _ := m["service"].(string)
		units, _ := m["units"].(float64)
		lines = append(lines, MixLine{Service: svc, Units: int64(units)})
	}
	return lines
}

// fulfilMix grants every line of a paid split purchase, each once (its own key).
func (s *Service) fulfilMix(ctx context.Context, tenantID, intentID uuid.UUID, paidAmount float64, meta map[string]any) error {
	offers, net, err := ResolveMix(mixLinesFromMetadata(meta))
	if err != nil {
		return fmt.Errorf("payment intent %s: %w", intentID, err)
	}
	if paidAmount+0.005 < net {
		return fmt.Errorf("payment intent %s paid KES %.2f, less than the KES %.2f split purchase", intentID, paidAmount, net)
	}
	for _, o := range offers {
		if err := s.Grant(ctx, tenantID, o, 1, "intent:"+intentID.String()+":"+o.Service.Code, intentID); err != nil {
			return err
		}
	}
	return nil
}
