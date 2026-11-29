package jobs

import (
	"context"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"

	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/predicate"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/modules/billing"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// InvoiceLeadDays is how many days before period end a subscription invoice is generated
// and emailed, so tenants can pay early (the next cycle then stacks onto the current end).
const InvoiceLeadDays = 7

// invoiceDue matches subscriptions to invoice now: a paid period ending within the lead window,
// and a trial only once it is over (owner 2026-11-29: no invoice during a trial). Every trial path
// keeps current_period_end equal to trial_ends_at, so an ended trial is invoiced in the next hourly
// run, while the expiry job's grace days give the tenant time to pay.
func invoiceDue(now, windowEnd time.Time) predicate.TenantSubscription {
	return tenantsubscription.Or(
		tenantsubscription.And(
			tenantsubscription.StatusEQ(tenantsubscription.StatusACTIVE),
			tenantsubscription.CurrentPeriodEndLTE(windowEnd),
		),
		tenantsubscription.And(
			tenantsubscription.StatusEQ(tenantsubscription.StatusTRIAL),
			tenantsubscription.CurrentPeriodEndLTE(now),
		),
	)
}

// StartInvoiceJob generates subscription invoices ~InvoiceLeadDays before expiry for paid
// plans. Runs hourly (offset 45m to avoid contending with the expiry/renewal jobs).
// Idempotent: GenerateAndSend skips a period that already has an invoice.
func StartInvoiceJob(ctx context.Context, log *zap.Logger, orm *ent.Client, invSvc *billing.InvoiceService) {
	log = log.Named("invoice.job")
	if invSvc == nil {
		log.Warn("invoice job: invoice service not configured, skipping")
		return
	}

	select {
	case <-ctx.Done():
		return
	case <-time.After(45 * time.Minute):
	}

	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	generateUpcomingInvoices(ctx, log, orm, invSvc)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			generateUpcomingInvoices(ctx, log, orm, invSvc)
		}
	}
}

func generateUpcomingInvoices(ctx context.Context, log *zap.Logger, orm *ent.Client, invSvc *billing.InvoiceService) {
	// Runs on every replica's ticker; only the first replica in each period does the work.
	if !sharedcache.ClaimPeriod(ctx, "subscriptions:upcoming-invoices", time.Hour) {
		return
	}
	now := time.Now().UTC()
	// No lower bound (was `now+(InvoiceLeadDays-1)`, a ~24h eligibility slot): a subscription
	// whose lead-time window was missed — pod downtime, a late plan/period change that landed
	// period_end inside a week out after the window already closed, etc. — would otherwise
	// never be invoiced again, including tenants already past period_end and sitting in grace
	// with no invoice on file at all (grace reminders then go out with an empty pay link/amount,
	// see graceEventPayload). GenerateAndSend's per-period idempotency (keyed on the exact
	// current_period_end timestamp) makes this catch-up window safe: a tenant already invoiced
	// for its current period is skipped, never double-invoiced.
	windowEnd := now.AddDate(0, 0, InvoiceLeadDays)

	upcoming, err := orm.TenantSubscription.Query().
		Where(
			invoiceDue(now, windowEnd),
			notPerpetual(), // one-time/perpetual licenses are invoiced once at purchase, never recurring
		).
		WithPlan().
		WithTenant().
		All(ctx)
	if err != nil {
		log.Error("invoice job: query failed", zap.Error(err))
		return
	}

	generated := 0
	for _, sub := range upcoming {
		// Defensive: demo + platform-owner tenants are exempt and should never be invoiced.
		// They normally carry no subscription row at all, but skip by slug just in case.
		if sub.Edges.Tenant != nil && exemptTenantSlug(sub.Edges.Tenant.Slug) {
			continue
		}
		if sub.Edges.Plan == nil {
			continue
		}
		if subscriptions.EffectivePrice(sub, sub.Edges.Plan) == 0 && !subscriptions.HasBilledAddOns(ctx, orm, sub) {
			continue // free plans (or a custom price waived to 0) with no paid add-on are extended directly by the renewal job
		}
		res, err := invSvc.GenerateAndSend(ctx, sub, false)
		if err != nil {
			log.Error("invoice job: generation failed", zap.String("tenant_id", sub.TenantID.String()), zap.Error(err))
			continue
		}
		if res != nil && !res.Skipped {
			generated++
		}
	}

	if generated > 0 {
		log.Info("invoice job: generated", zap.Int("count", generated))
	}
}
