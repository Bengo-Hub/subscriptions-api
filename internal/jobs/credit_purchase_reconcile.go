package jobs

import (
	"context"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/credits"
)

// purchaseReconcileInterval is how often the queue of failed credit purchase grants is checked.
// Each purchase carries its own backoff (credits.ReconcileSettings), so the interval only bounds
// how late a due retry runs.
const (
	purchaseReconcileInterval = 10 * time.Minute
	purchaseReconcileTimeout  = 5 * time.Minute
	purchaseReconcileLockKey  = "subscriptions:credit-purchase-reconcile"
)

// StartPurchaseReconcileJob retries paid credit purchases whose grant failed
// (credits.RunPurchaseReconcile). Every replica runs the ticker; ClaimPeriod lets one of them run
// each interval.
func StartPurchaseReconcileJob(ctx context.Context, log *zap.Logger, svc *credits.Service) {
	log = log.Named("credit_purchase_reconcile.job")
	go func() {
		ticker := time.NewTicker(purchaseReconcileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runPurchaseReconcile(ctx, log, svc)
			}
		}
	}()
	log.Info("credit purchase reconcile job started")
}

func runPurchaseReconcile(ctx context.Context, log *zap.Logger, svc *credits.Service) {
	if !sharedcache.ClaimPeriod(ctx, purchaseReconcileLockKey, purchaseReconcileInterval-time.Minute) {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, purchaseReconcileTimeout)
	defer cancel()
	res, err := svc.RunPurchaseReconcile(rctx, time.Now().UTC())
	if err != nil {
		log.Error("credit purchase reconcile run failed", zap.Error(err))
		return
	}
	if res.Tried > 0 {
		log.Info("credit purchase reconcile run", zap.Int("tried", res.Tried), zap.Int("granted", res.Granted),
			zap.Int("retrying", res.Retrying), zap.Int("failed", res.Failed))
	}
}
