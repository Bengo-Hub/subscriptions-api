package consumers

import (
	"context"
	"errors"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/tenantmerge"
)

// AuthTenantMergeRequestedSubject is auth-api's request to each service to run its step of a
// tenant merge (auth-api docs/integrations.md, "Merge events").
const AuthTenantMergeRequestedSubject = "auth.tenant.merge.requested"

// mergeHandler is tenantmerge.Service.
type mergeHandler interface {
	Handle(ctx context.Context, req tenantmerge.Request) (tenantmerge.Result, error)
	Fail(ctx context.Context, req tenantmerge.Request, reason string) error
}

// TenantMergeConsumer runs this service's merge step when auth asks.
type TenantMergeConsumer struct {
	log    *zap.Logger
	merges mergeHandler
}

func NewTenantMergeConsumer(log *zap.Logger, merges mergeHandler) *TenantMergeConsumer {
	return &TenantMergeConsumer{log: log.Named("consumers.tenant_merge"), merges: merges}
}

// Start subscribes through a durable JetStream consumer on the auth stream. Blocks until ctx is
// cancelled, like OutletCreatedConsumer.Start.
func (c *TenantMergeConsumer) Start(ctx context.Context, js nats.JetStreamContext) error {
	eventslib.SubscribeQueueWithRebind(
		c.log,
		js,
		"auth",
		AuthTenantMergeRequestedSubject,
		"subscription-service-tenant-merge",
		func(msg *nats.Msg) {
			hctx, cancel := context.WithTimeout(ctx, consumerHandleTimeout)
			err := c.handle(hctx, msg.Data, deliveries(msg))
			cancel()
			settleMsg(c.log, msg, AuthTenantMergeRequestedSubject, msgEventID(msg), err)
		},
		nats.Durable("subscription-service-tenant-merge"),
		nats.AckExplicit(),
		nats.DeliverNew(),
		nats.MaxDeliver(consumerMaxDeliver),
		nats.AckWait(30*time.Second),
		nats.ManualAck(),
	)
	c.log.Info("tenant merge consumer started", zap.String("subject", AuthTenantMergeRequestedSubject))
	<-ctx.Done()
	return nil
}

func deliveries(msg *nats.Msg) int {
	if md, err := msg.Metadata(); err == nil && md.NumDelivered > 0 {
		return int(md.NumDelivered)
	}
	return 1
}

// handle returns an error only for a failure worth retrying. A reason the platform owner must act
// on, or a last delivery that still failed, is answered as failed so the merge shows it at once.
func (c *TenantMergeConsumer) handle(ctx context.Context, data []byte, delivery int) error {
	req, err := tenantmerge.ParseRequest(data)
	if err != nil {
		c.log.Warn("dropping a malformed merge request", zap.Error(err))
		return nil
	}
	res, err := c.merges.Handle(ctx, req)
	switch {
	case err == nil:
		if !res.Skipped {
			c.log.Info("merge step done", zap.String("merge_id", req.MergeID.String()),
				zap.Int("rows", res.Rows), zap.Bool("already", res.Already))
		}
		return nil
	case errors.Is(err, tenantmerge.ErrCannotMerge) || delivery >= consumerMaxDeliver:
		if ferr := c.merges.Fail(ctx, req, err.Error()); ferr != nil {
			return ferr
		}
		c.log.Warn("merge step failed", zap.String("merge_id", req.MergeID.String()), zap.Error(err))
		return nil
	default:
		return err
	}
}
