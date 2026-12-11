package subscriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

// Seat overage (C35). Some plans cap seats, employees today, and bill each seat above the cap
// per month instead of refusing it: payroll is never blocked (owner, 2026-12-09). The service
// that owns the seats (erp-api for employees) reports its current count; subscriptions keeps
// the peak since the last charge in the subscription's metadata and bills the seats above the
// plan limit on the next invoice. After the invoice the peak drops to the current count.

// SeatMetric links a reported seat count to the plan limit and price that apply to it.
type SeatMetric struct {
	Metric   string // reported metric, e.g. "employees"
	LimitKey string // tier limit key holding the included seats
	PriceKey string // tier limit key holding the KES price per extra seat per month
	Label    string // invoice wording
}

var seatMetrics = map[string]SeatMetric{
	"employees": {Metric: "employees", LimitKey: "max_employees", PriceKey: "overage_employee_price_per_month", Label: "employees"},
}

// SeatMetricByName returns the registry entry for a reported seat metric.
func SeatMetricByName(metric string) (SeatMetric, bool) {
	m, ok := seatMetrics[metric]
	return m, ok
}

// MetaSeatCounts is the subscription metadata key holding the reported seat counts.
const MetaSeatCounts = "seat_counts"

// SeatCount is one metric's reported state.
type SeatCount struct {
	Count         int    `json:"count"`
	Peak          int    `json:"peak"`
	ReportedAt    string `json:"reported_at"`
	LastChargedAt string `json:"last_charged_at,omitempty"`
}

// SeatOverage is the extra-seat charge for one metric.
type SeatOverage struct {
	Metric    SeatMetric
	Peak      int
	Included  int
	Extra     int
	UnitPrice float64
	Total     float64
}

func seatCounts(meta map[string]any) map[string]SeatCount {
	out := map[string]SeatCount{}
	raw, ok := meta[MetaSeatCounts]
	if !ok || raw == nil {
		return out
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return out
	}
	_ = json.Unmarshal(b, &out)
	return out
}

func withSeatCounts(meta map[string]any, counts map[string]SeatCount) map[string]any {
	out := make(map[string]any, len(meta)+1)
	for k, v := range meta {
		out[k] = v
	}
	asMap := map[string]any{}
	b, _ := json.Marshal(counts)
	_ = json.Unmarshal(b, &asMap)
	out[MetaSeatCounts] = asMap
	return out
}

// nextSeatCount records a new count, keeping the highest count seen since the last charge.
func nextSeatCount(prev SeatCount, count int, now time.Time) SeatCount {
	next := prev
	next.Count = count
	if count > next.Peak {
		next.Peak = count
	}
	next.ReportedAt = now.UTC().Format(time.RFC3339)
	return next
}

func limitFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	}
	return 0, false
}

// seatOverageFor prices one metric. No charge when the plan has no limit for the metric, the
// limit is unlimited (-1), no price is set, or the peak is within the limit.
func seatOverageFor(m SeatMetric, c SeatCount, limits map[string]any) *SeatOverage {
	included, ok := limitValue(limits[m.LimitKey])
	if !ok || included < 0 {
		return nil
	}
	price, ok := limitFloat(limits[m.PriceKey])
	if !ok || price <= 0 {
		return nil
	}
	extra := c.Peak - included
	if extra <= 0 {
		return nil
	}
	return &SeatOverage{Metric: m, Peak: c.Peak, Included: included, Extra: extra, UnitPrice: price, Total: math.Round(float64(extra) * price)}
}

// ReportSeatCount stores the owning service's current count for a seat metric.
func (s *Service) ReportSeatCount(ctx context.Context, tenantID uuid.UUID, metric string, count int) (*SeatCount, error) {
	if _, ok := SeatMetricByName(metric); !ok {
		return nil, fmt.Errorf("unknown seat metric %q", metric)
	}
	if count < 0 {
		return nil, fmt.Errorf("count must not be negative")
	}
	sub, err := s.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(tenantID)).Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("load subscription: %w", err)
	}
	counts := seatCounts(sub.Metadata)
	next := nextSeatCount(counts[metric], count, time.Now())
	counts[metric] = next
	if _, err := s.client.TenantSubscription.UpdateOneID(sub.ID).SetMetadata(withSeatCounts(sub.Metadata, counts)).Save(ctx); err != nil {
		return nil, fmt.Errorf("save seat count: %w", err)
	}
	return &next, nil
}

// SeatOveragesDue returns the extra-seat charges for the next invoice, priced from the same
// composite limits the token carries (plan in force plus product overlays).
func (s *Service) SeatOveragesDue(ctx context.Context, sub *ent.TenantSubscription) []SeatOverage {
	counts := seatCounts(sub.Metadata)
	if len(counts) == 0 {
		return nil
	}
	limits, _ := EntitlementLimits(ctx, s.client, sub)
	var out []SeatOverage
	for name, c := range counts {
		m, ok := SeatMetricByName(name)
		if !ok {
			continue
		}
		if o := seatOverageFor(m, c, limits); o != nil {
			out = append(out, *o)
		}
	}
	return out
}

// MarkSeatOveragesCharged starts a new peak window from the current counts once an invoice
// carrying the extra seats has been created.
func (s *Service) MarkSeatOveragesCharged(ctx context.Context, sub *ent.TenantSubscription, at time.Time) error {
	counts := seatCounts(sub.Metadata)
	if len(counts) == 0 {
		return nil
	}
	for k, c := range counts {
		c.Peak = c.Count
		c.LastChargedAt = at.UTC().Format(time.RFC3339)
		counts[k] = c
	}
	meta := withSeatCounts(sub.Metadata, counts)
	if _, err := s.client.TenantSubscription.UpdateOneID(sub.ID).SetMetadata(meta).Save(ctx); err != nil {
		return fmt.Errorf("mark seat overages charged: %w", err)
	}
	sub.Metadata = meta
	return nil
}
