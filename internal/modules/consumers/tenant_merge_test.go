package consumers

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/tenantmerge"
)

type fakeMerges struct {
	err     error
	handled int
	failed  []string
}

func (f *fakeMerges) Handle(context.Context, tenantmerge.Request) (tenantmerge.Result, error) {
	f.handled++
	return tenantmerge.Result{}, f.err
}

func (f *fakeMerges) Fail(_ context.Context, _ tenantmerge.Request, reason string) error {
	f.failed = append(f.failed, reason)
	return nil
}

func mergeRequestData() []byte {
	return []byte(fmt.Sprintf(`{"payload":{"merge_id":"%s","source_tenant_id":"%s","target_tenant_id":"%s","steps":[{"service":"subscriptions"}]}}`,
		uuid.New(), uuid.New(), uuid.New()))
}

func TestTenantMergeConsumerHandle(t *testing.T) {
	ctx := context.Background()

	ok := &fakeMerges{}
	c := NewTenantMergeConsumer(zap.NewNop(), ok)
	if err := c.handle(ctx, []byte(`{`), 1); err != nil || ok.handled != 0 {
		t.Fatalf("a malformed request is dropped: %v", err)
	}
	if err := c.handle(ctx, mergeRequestData(), 1); err != nil || ok.handled != 1 || len(ok.failed) != 0 {
		t.Fatalf("a handled request is acked: %v", err)
	}

	transient := &fakeMerges{err: errors.New("db down")}
	c = NewTenantMergeConsumer(zap.NewNop(), transient)
	if err := c.handle(ctx, mergeRequestData(), 1); err == nil || len(transient.failed) != 0 {
		t.Fatal("a transient failure is retried, not answered")
	}
	if err := c.handle(ctx, mergeRequestData(), consumerMaxDeliver); err != nil || len(transient.failed) != 1 {
		t.Fatalf("the last delivery answers failed: %v %v", err, transient.failed)
	}

	blocked := &fakeMerges{err: fmt.Errorf("%w: urban-loft has no subscription", tenantmerge.ErrCannotMerge)}
	c = NewTenantMergeConsumer(zap.NewNop(), blocked)
	if err := c.handle(ctx, mergeRequestData(), 1); err != nil || len(blocked.failed) != 1 {
		t.Fatalf("a reason to act on is answered at once: %v %v", err, blocked.failed)
	}
}
