package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/overagecharge"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/ent/usageevent"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// OverageService calculates and accumulates daily overage charges for tenants
// that have exceeded their plan limits. Charges are rolled into the renewal invoice.
type OverageService struct {
	log *zap.Logger
	orm *ent.Client
}

// NewOverageService creates a new OverageService.
func NewOverageService(log *zap.Logger, orm *ent.Client) *OverageService {
	return &OverageService{
		log: log.Named("billing.overage"),
		orm: orm,
	}
}

// CalculateDailyOverages calculates overages for all active subscriptions for the given date.
// Should be called once per day, typically at 00:05 UTC.
func (s *OverageService) CalculateDailyOverages(ctx context.Context, date time.Time) error {
	periodDate := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC)
	periodStart := periodDate
	periodEnd := periodDate.Add(24 * time.Hour)

	subs, err := s.orm.TenantSubscription.Query().
		Where(tenantsubscription.StatusIn(
			tenantsubscription.StatusACTIVE,
			tenantsubscription.StatusTRIAL,
		)).
		WithPlan().
		All(ctx)
	if err != nil {
		return fmt.Errorf("list active subscriptions: %w", err)
	}

	for _, sub := range subs {
		if sub.Edges.Plan == nil || sub.Edges.Plan.TierLimitsJSON == nil {
			continue
		}
		if err := s.processSubscriptionOverages(ctx, sub, periodDate, periodStart, periodEnd); err != nil {
			s.log.Error("overage calculation failed for tenant",
				zap.String("tenant_id", sub.TenantID.String()),
				zap.Error(err),
			)
		}
	}
	return nil
}

func (s *OverageService) processSubscriptionOverages(
	ctx context.Context,
	sub *ent.TenantSubscription,
	periodDate, periodStart, periodEnd time.Time,
) error {
	// Overage is accrued for the canonical metered throughput metrics (structural caps hard-block
	// instead): every metric when the tenant opted in to extra usage, otherwise only the core-work
	// metrics that are never refused (NeverBlocks: sales), since those went through over the limit.
	if !sub.AllowOverage && !hasNeverBlocksMetric() {
		return nil
	}
	// Overage counts only beyond the limits the tenant is entitled to: an upgrade trial's plan
	// and product overlays raise them, exactly as on the token.
	limits, err := subscriptions.EntitlementLimits(ctx, s.orm, sub)
	if err != nil {
		return err
	}

	for metricType, meta := range meteredMetrics {
		if !sub.AllowOverage && !meta.NeverBlocks {
			continue // not opted in: this metric hard-blocked at the limit, so nothing ran over
		}
		rawLimit, ok := limits[meta.PlanLimitKey]
		if !ok {
			continue
		}
		var planLimit int
		switch v := rawLimit.(type) {
		case float64:
			planLimit = int(v)
		case int:
			planLimit = v
		}
		if planLimit <= 0 { // -1 = unlimited
			continue
		}

		// Sum usage_events for this tenant+metric in the period, in the database (the
		// (tenant_id, created_at) index serves the range).
		var sums []struct {
			Sum *float64 `json:"sum"`
		}
		if err := s.orm.UsageEvent.Query().
			Where(
				usageevent.TenantIDEQ(sub.TenantID),
				usageevent.MetricTypeEQ(metricType),
				usageevent.CreatedAtGTE(periodStart),
				usageevent.CreatedAtLT(periodEnd),
			).
			Aggregate(ent.Sum(usageevent.FieldValue)).
			Scan(ctx, &sums); err != nil {
			return fmt.Errorf("sum usage_events for %s: %w", metricType, err)
		}
		var totalUsage float64
		if len(sums) > 0 && sums[0].Sum != nil {
			totalUsage = *sums[0].Sum
		}

		if totalUsage <= float64(planLimit) {
			continue
		}

		unitsOver := totalUsage - float64(planLimit)

		// Determine unit price (price is quoted per PriceQuantum units, e.g. per 100 orders).
		var unitPriceKes float64
		if meta.OveragePriceKey != "" {
			if v, ok := limits[meta.OveragePriceKey]; ok {
				switch pv := v.(type) {
				case float64:
					unitPriceKes = pv
				case int:
					unitPriceKes = float64(pv)
				}
			}
		}
		if unitPriceKes <= 0 {
			// No price seeded for this metered metric → cannot bill overage; skip
			// (the soft-cap path hard-blocks these instead of silently allowing free usage).
			continue
		}

		quantum := meta.PriceQuantum
		if quantum <= 0 {
			quantum = 1
		}
		totalChargeKes := (unitsOver / quantum) * unitPriceKes

		// Upsert the overage charge (unique index: sub_id + metric_type + period_date)
		existing, err := s.orm.OverageCharge.Query().
			Where(
				overagecharge.TenantSubscriptionIDEQ(sub.ID),
				overagecharge.MetricTypeEQ(metricType),
				overagecharge.PeriodDateEQ(periodDate),
			).
			Only(ctx)
		if err == nil {
			// Update existing record with latest usage values
			if _, err := s.orm.OverageCharge.UpdateOneID(existing.ID).
				SetUnitsUsed(totalUsage).
				SetUnitsOver(unitsOver).
				SetTotalChargeKes(totalChargeKes).
				Save(ctx); err != nil {
				return fmt.Errorf("update overage charge %s: %w", metricType, err)
			}
		} else if ent.IsNotFound(err) {
			if _, err := s.orm.OverageCharge.Create().
				SetTenantSubscriptionID(sub.ID).
				SetTenantID(sub.TenantID).
				SetMetricType(metricType).
				SetPeriodDate(periodDate).
				SetUnitsUsed(totalUsage).
				SetPlanLimit(planLimit).
				SetUnitsOver(unitsOver).
				SetUnitPriceKes(unitPriceKes).
				SetTotalChargeKes(totalChargeKes).
				SetStatus(overagecharge.StatusPending).
				Save(ctx); err != nil {
				return fmt.Errorf("create overage charge %s: %w", metricType, err)
			}
			s.log.Info("overage charge created",
				zap.String("tenant_id", sub.TenantID.String()),
				zap.String("metric", metricType),
				zap.Float64("units_over", unitsOver),
				zap.Float64("total_kes", totalChargeKes),
			)
		} else {
			return fmt.Errorf("query overage charge %s: %w", metricType, err)
		}
	}
	return nil
}

// GetAccumulatedOverage returns the sum of pending overage charges for a tenant in the current period.
func (s *OverageService) GetAccumulatedOverage(ctx context.Context, tenantID uuid.UUID) (float64, error) {
	charges, err := s.orm.OverageCharge.Query().
		Where(
			overagecharge.TenantIDEQ(tenantID),
			overagecharge.StatusEQ(overagecharge.StatusPending),
		).
		All(ctx)
	if err != nil {
		return 0, fmt.Errorf("query overage charges: %w", err)
	}

	var total float64
	for _, c := range charges {
		total += c.TotalChargeKes
	}
	return total, nil
}

// MarkInvoiced marks overage charges as invoiced after a renewal payment succeeds.
func (s *OverageService) MarkInvoiced(ctx context.Context, tenantID uuid.UUID) error {
	now := time.Now()
	if err := s.orm.OverageCharge.Update().
		Where(
			overagecharge.TenantIDEQ(tenantID),
			overagecharge.StatusEQ(overagecharge.StatusPending),
		).
		SetStatus(overagecharge.StatusInvoiced).
		SetNillableInvoicedAt(&now).
		Exec(ctx); err != nil {
		return fmt.Errorf("mark overages invoiced: %w", err)
	}
	return nil
}

// WaiveOverage allows a platform admin to waive a specific overage charge.
func (s *OverageService) WaiveOverage(ctx context.Context, overageID uuid.UUID) error {
	if err := s.orm.OverageCharge.UpdateOneID(overageID).
		SetStatus(overagecharge.StatusWaived).
		Exec(ctx); err != nil {
		return fmt.Errorf("waive overage %s: %w", overageID, err)
	}
	return nil
}

// ListPendingByTenant lists pending overage charges for a tenant with breakdown.
func (s *OverageService) ListPendingByTenant(ctx context.Context, tenantID uuid.UUID) ([]*ent.OverageCharge, error) {
	return s.orm.OverageCharge.Query().
		Where(
			overagecharge.TenantIDEQ(tenantID),
			overagecharge.StatusEQ(overagecharge.StatusPending),
		).
		Order(ent.Asc("period_date")).
		All(ctx)
}
