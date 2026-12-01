package jobs

import (
	"context"
	"math/rand/v2"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
	"github.com/bengobox/subscription-service/internal/platform/backoff"
)

// expirySchedule is how the email-license expiry sweep is paced: once per period with jitter,
// and after a failed sweep a bounded number of retries the same day instead of waiting a full
// period.
type expirySchedule struct {
	period       time.Duration // between daily runs
	startupDelay time.Duration // upper bound of the random wait before the first run
	retryBase    time.Duration
	retryCap     time.Duration
	maxRetries   int
	sweepTimeout time.Duration
}

var emailLicenseExpirySchedule = expirySchedule{
	period:       24 * time.Hour,
	startupDelay: 5 * time.Minute,
	retryBase:    15 * time.Minute,
	retryCap:     2 * time.Hour,
	maxRetries:   4, // at most about 4 h of retries, well inside the day
	sweepTimeout: 10 * time.Minute,
}

const emailLicenseExpiryJobKey = "job:subscriptions:email-license-expiry"

// StartEmailLicenseExpiryJob runs a daily background sweep that transitions
// any EmailLicense past its expires_at to EXPIRED — plan Part 5's T5.
// ExpireEmailLicense (the HTTP handler) only ever ran on an explicit admin
// call; without this job a license with a real expires_at set never
// actually expired on its own, matching every other lifecycle sweep in this
// package's own convention (dormancy.go, grace.go).
//
// Every replica runs the loop; sharedcache.RunOnce lets one replica sweep per UTC day and, unlike
// ClaimPeriod, releases the day's key when the sweep fails, so the same-day retries can run.
// A nil rdb (no Redis, local development) runs the sweep directly.
func StartEmailLicenseExpiryJob(ctx context.Context, log *zap.Logger, svc *subscriptions.Service, rdb *redis.Client) {
	log = log.Named("email_license_expiry.job")
	sched := emailLicenseExpirySchedule
	attempt := func(ctx context.Context) error {
		sweep := func(ctx context.Context) error {
			sctx, cancel := context.WithTimeout(ctx, sched.sweepTimeout)
			defer cancel()
			n, err := svc.ExpireDueLicenses(sctx, log)
			if n > 0 || err != nil {
				log.Info("email license expiry sweep finished", zap.Int("expired", n), zap.Bool("partial_failure", err != nil))
			}
			return err
		}
		if rdb == nil {
			return sweep(ctx)
		}
		_, err := sharedcache.RunOnce(ctx, rdb, log, sharedcache.PeriodKey(emailLicenseExpiryJobKey, sched.period), sched.period, sweep)
		return err
	}
	log.Info("email license expiry job started")
	runExpiryLoop(ctx, log, sched, attempt, sleepCtx)
}

// runExpiryLoop runs attempt once per period (jittered) until ctx ends. A failed attempt is
// retried with exponential backoff and jitter up to sched.maxRetries times; after that the
// failure is logged as an error and the loop waits for the next period.
func runExpiryLoop(ctx context.Context, log *zap.Logger, sched expirySchedule, attempt func(context.Context) error, sleep func(context.Context, time.Duration) bool) {
	wait := jitter(sched.startupDelay)
	for {
		if !sleep(ctx, wait) {
			return
		}
		err := attempt(ctx)
		for retry := 1; err != nil && retry <= sched.maxRetries; retry++ {
			delay := backoff.Delay(retry, sched.retryBase, sched.retryCap)
			log.Warn("email license expiry sweep failed, retrying later today",
				zap.Int("retry", retry), zap.Int("max_retries", sched.maxRetries), zap.Duration("retry_in", delay), zap.Error(err))
			if !sleep(ctx, delay) {
				return
			}
			err = attempt(ctx)
		}
		if err != nil {
			log.Error("email license expiry sweep still failing after all retries; licenses past expiry stay active until the next daily run",
				zap.Int("retries", sched.maxRetries), zap.Error(err))
		}
		// Next run one period later, with up to 10% jitter so replicas and restarts spread out.
		wait = sched.period + jitter(sched.period/10)
	}
}

// jitter returns a random duration in [0, limit].
func jitter(limit time.Duration) time.Duration {
	if limit <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(limit) + 1))
}

// sleepCtx waits d or until ctx ends, reporting whether the full wait elapsed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
