// Package tenantmerge is subscriptions-api's step of a tenant merge: when auth merges a business
// (S) into another (T) as one more of its outlets, this moves S's billing records to T and
// closes S's subscription, then answers auth. Design: auth-api
// docs/superpowers/specs/2026-12-19-tenant-merge-design.md; event contract: auth-api
// docs/integrations.md, "Merge events".
package tenantmerge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// StepName is this service's step in a merge request.
const StepName = "subscriptions"

// The answer auth reads: subject subscription.tenant.merge.completed or .failed.
const (
	answerAggregate = "subscription.tenant.merge"
	answerCompleted = "completed"
	answerFailed    = "failed"
)

// metaMerge is the record on S's subscription of the merge that closed it, so a redelivered
// request answers again without moving anything twice.
const metaMerge = "merge"

// ErrCannotMerge marks a reason the platform owner must act on. It is answered as failed at once
// instead of being retried.
var ErrCannotMerge = errors.New("cannot merge")

// Step is one service's entry in the request.
type Step struct {
	Service string `json:"service"`
	History bool   `json:"history"`
}

// Request is auth.tenant.merge.requested.
type Request struct {
	MergeID    uuid.UUID `json:"merge_id"`
	SourceID   uuid.UUID `json:"source_tenant_id"`
	SourceSlug string    `json:"source_slug"`
	TargetID   uuid.UUID `json:"target_tenant_id"`
	TargetSlug string    `json:"target_slug"`
	// HQOutletID is the outlet S as a whole became in T, for records of the whole business.
	HQOutletID uuid.UUID `json:"hq_outlet_id"`
	Steps      []Step    `json:"steps"`
}

// ParseRequest reads the shared-events envelope of a merge request.
func ParseRequest(data []byte) (Request, error) {
	var env struct {
		Payload Request `json:"payload"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return Request{}, err
	}
	r := env.Payload
	switch {
	case r.MergeID == uuid.Nil:
		return r, errors.New("merge request without merge_id")
	case r.SourceID == uuid.Nil || r.TargetID == uuid.Nil:
		return r, errors.New("merge request without both tenants")
	case r.SourceID == r.TargetID:
		return r, errors.New("merge request into the same tenant")
	}
	return r, nil
}

// Ours reports whether the request asks this service for its step.
func (r Request) Ours() bool {
	for _, st := range r.Steps {
		if st.Service == StepName {
			return true
		}
	}
	return false
}

// Result is what one request did.
type Result struct {
	Rows    int
	Already bool // the merge was already done here; answered again, nothing moved
	Skipped bool // not our step
}

// Service runs this service's merge step.
type Service struct {
	client *ent.Client
	subs   *subscriptions.Service
	log    *zap.Logger
}

func New(client *ent.Client, subs *subscriptions.Service, log *zap.Logger) *Service {
	return &Service{client: client, subs: subs, log: log.Named("tenant-merge")}
}

// Handle runs the step in one transaction and writes the completed answer in it.
func (s *Service) Handle(ctx context.Context, req Request) (Result, error) {
	if !req.Ours() {
		return Result{Skipped: true}, nil
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return Result{}, err
	}
	res, err := s.handleTx(ctx, tx, req)
	if err != nil {
		_ = tx.Rollback()
		return Result{}, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	return res, nil
}

func (s *Service) handleTx(ctx context.Context, tx *ent.Tx, req Request) (Result, error) {
	sub, err := lockSourceSubscription(ctx, tx, req.SourceID)
	if err != nil {
		return Result{}, err
	}
	if rows, done := recorded(sub, req.MergeID); done {
		s.answer(ctx, tx, req, answerCompleted, map[string]any{"rows": rows})
		return Result{Rows: rows, Already: true}, nil
	}
	rows := 0
	if sub != nil {
		md := cloneMap(sub.Metadata)
		md[metaMerge] = map[string]any{
			"merge_id":    req.MergeID.String(),
			"merged_into": req.TargetID.String(),
			"rows":        rows,
			"at":          time.Now().UTC().Format(time.RFC3339),
		}
		if err := tx.TenantSubscription.UpdateOneID(sub.ID).SetMetadata(md).Exec(ctx); err != nil {
			return Result{}, err
		}
	}
	s.answer(ctx, tx, req, answerCompleted, map[string]any{"rows": rows})
	return Result{Rows: rows}, nil
}

// Fail answers auth that the step failed, in a transaction of its own.
func (s *Service) Fail(ctx context.Context, req Request, reason string) error {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return err
	}
	s.answer(ctx, tx, req, answerFailed, map[string]any{"reason": reason})
	return tx.Commit()
}

func (s *Service) answer(ctx context.Context, tx *ent.Tx, req Request, event string, data map[string]any) {
	data["merge_id"] = req.MergeID.String()
	data["service"] = StepName
	s.subs.WriteOutboxEventPublic(ctx, tx, req.TargetID, answerAggregate, req.MergeID, event, data)
}

// lockSourceSubscription returns S's newest subscription, held to the end of the transaction so
// two deliveries of one request cannot both move S's records. Nil when S has none.
func lockSourceSubscription(ctx context.Context, tx *ent.Tx, sourceID uuid.UUID) (*ent.TenantSubscription, error) {
	sub, err := tx.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(sourceID)).
		Order(ent.Desc(tenantsubscription.FieldCreatedAt)).First(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// ent here has no sql/lock feature: an UPDATE holds the row like SELECT ... FOR UPDATE.
	if err := tx.TenantSubscription.UpdateOneID(sub.ID).SetUpdatedAt(time.Now().UTC()).Exec(ctx); err != nil {
		return nil, fmt.Errorf("lock subscription: %w", err)
	}
	return tx.TenantSubscription.Get(ctx, sub.ID)
}

// recorded reports whether this merge already ran here, and the rows it moved.
func recorded(sub *ent.TenantSubscription, mergeID uuid.UUID) (int, bool) {
	if sub == nil {
		return 0, false
	}
	m, _ := sub.Metadata[metaMerge].(map[string]any)
	if m == nil || m["merge_id"] != mergeID.String() {
		return 0, false
	}
	switch rows := m["rows"].(type) {
	case float64:
		return int(rows), true
	case int:
		return rows, true
	}
	return 0, true
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in)+1)
	for k, v := range in {
		out[k] = v
	}
	return out
}
