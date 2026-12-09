package licences

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/tenantsubscription"
)

const bindingKey = "offline_licence"

// EntStore keeps the binding in tenant_subscriptions.metadata. Exempt tenants have no
// subscription row; for them Get returns nil and Put records nothing.
type EntStore struct{ client *ent.Client }

// NewEntStore returns a BindingStore backed by the subscriptions database.
func NewEntStore(client *ent.Client) *EntStore { return &EntStore{client: client} }

func (s *EntStore) sub(ctx context.Context, tenantID uuid.UUID) (*ent.TenantSubscription, error) {
	sub, err := s.client.TenantSubscription.Query().Where(tenantsubscription.TenantIDEQ(tenantID)).Only(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	return sub, err
}

// Get returns the recorded binding, or nil.
func (s *EntStore) Get(ctx context.Context, tenantID uuid.UUID) (*Binding, error) {
	sub, err := s.sub(ctx, tenantID)
	if err != nil || sub == nil {
		return nil, err
	}
	raw, ok := sub.Metadata[bindingKey]
	if !ok {
		return nil, nil
	}
	b, err := decodeBinding(raw)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", bindingKey, err)
	}
	return b, nil
}

// Put records b, replacing any earlier binding.
func (s *EntStore) Put(ctx context.Context, tenantID uuid.UUID, b Binding) error {
	sub, err := s.sub(ctx, tenantID)
	if err != nil || sub == nil {
		return err
	}
	meta := make(map[string]any, len(sub.Metadata)+1)
	for k, v := range sub.Metadata {
		meta[k] = v
	}
	meta[bindingKey] = map[string]any{
		"licence_id": b.LicenceID,
		"machine_fp": b.MachineFP,
		"issued_at":  b.IssuedAt.UTC().Format(time.RFC3339),
	}
	return s.client.TenantSubscription.UpdateOneID(sub.ID).SetMetadata(meta).Exec(ctx)
}

// decodeBinding reads the JSON-decoded metadata value back into a Binding.
func decodeBinding(raw any) (*Binding, error) {
	buf, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var b Binding
	if err := json.Unmarshal(buf, &b); err != nil {
		return nil, err
	}
	return &b, nil
}
