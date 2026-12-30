package jobs

import (
	"context"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/agreements"
)

// StartAgreementMailJob sends the copies of accepted plan agreements that could not be sent right
// after the acceptance. The service stops after a few tries.
func StartAgreementMailJob(ctx context.Context, log *zap.Logger, svc *agreements.Service) {
	log = log.Named("agreement.mail.job")
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// Runs on every replica's ticker; only the first replica in each period does the work.
		if !sharedcache.ClaimPeriod(ctx, "subscriptions:agreement-mail", 15*time.Minute) {
			continue
		}
		runCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		sent, err := svc.SendDue(runCtx)
		cancel()
		if err != nil {
			log.Warn("some agreement copies were not sent", zap.Error(err))
		}
		if sent > 0 {
			log.Info("agreement copies sent", zap.Int("agreements", sent))
		}
	}
}
