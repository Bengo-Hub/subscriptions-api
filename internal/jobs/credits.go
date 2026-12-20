package jobs

import (
	"context"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/credits"
)

// StartCreditsJob refills recurring credit allowances (WhatsApp tiers each calendar month, plan AI
// credits at each tenant's billing period start) and zeroes the allowance of lapsed tiers.
// RefillAllowances is idempotent per month or period, so the hourly cadence only bounds how late a
// refill lands.
func StartCreditsJob(ctx context.Context, log *zap.Logger, svc *credits.Service) {
	log = log.Named("credits.job")
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		runCredits(ctx, log, svc)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runCredits(ctx, log, svc)
			}
		}
	}()
	log.Info("credits job started")
}

func runCredits(ctx context.Context, log *zap.Logger, svc *credits.Service) {
	if !sharedcache.ClaimPeriod(ctx, "subscriptions:credits-refill", 50*time.Minute) {
		return
	}
	// Auto top-up runs after the refill so a fresh month's allowance is counted first. It buys at most
	// one bundle per service per day, so the hourly cadence only bounds how late a top-up lands.
	defer func() {
		res, err := svc.RunAutoTopups(ctx, time.Now().UTC())
		if err != nil {
			log.Error("auto top-up run failed", zap.Error(err))
			return
		}
		if res.Charged > 0 || res.Failed > 0 {
			log.Info("auto top-up run", zap.Int("checked", res.Checked), zap.Int("charged", res.Charged), zap.Int("failed", res.Failed))
		}
	}()
	n, err := svc.RefillAllowances(ctx, time.Now().UTC())
	if err != nil {
		log.Error("credit allowance refill failed", zap.Error(err))
		return
	}
	if n > 0 {
		log.Info("credit allowances refilled", zap.Int("wallets", n))
	}
}
