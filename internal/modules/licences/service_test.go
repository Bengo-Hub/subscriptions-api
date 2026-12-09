package licences

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
	"github.com/bengobox/subscription-service/pkg/licence"
)

type fakeEnts struct {
	res *subscriptions.SubscriptionResult
}

func (f fakeEnts) GetSubscriptionResult(context.Context, uuid.UUID) (*subscriptions.SubscriptionResult, error) {
	return f.res, nil
}

type memStore struct{ b *Binding }

func (m *memStore) Get(context.Context, uuid.UUID) (*Binding, error) { return m.b, nil }
func (m *memStore) Put(_ context.Context, _ uuid.UUID, b Binding) error {
	m.b = &b
	return nil
}

func newSvc(t *testing.T, res *subscriptions.SubscriptionResult) (*Service, *memStore) {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	st := &memStore{}
	s, err := New(Config{SigningKey: base64.StdEncoding.EncodeToString(seed), KeyID: "k1"}, fakeEnts{res}, st)
	if err != nil || s == nil {
		t.Fatalf("new: %v", err)
	}
	return s, st
}

func TestNewDisabledWithoutKey(t *testing.T) {
	s, err := New(Config{}, nil, nil)
	if s != nil || err != nil {
		t.Fatalf("want nil service, got %v %v", s, err)
	}
	if _, err := s.Activate(context.Background(), uuid.New(), "fp"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("nil service: %v", err)
	}
}

func TestActivateRefreshAndRebind(t *testing.T) {
	tenant := uuid.New()
	end := time.Now().Add(30 * 24 * time.Hour)
	res := &subscriptions.SubscriptionResult{
		TenantID: tenant, PlanCode: "POWERSUITE_DUKA_LITE", BillingMode: "recurring",
		AccessStatus: "active", CurrentPeriodEnd: end,
		Features: []string{"pos_sales"}, Limits: map[string]int{"products": 300},
	}
	s, st := newSvc(t, res)
	ctx := context.Background()

	got, err := s.Activate(ctx, tenant, "fp-1")
	if err != nil {
		t.Fatal(err)
	}
	kid, pub := s.PublicKey()
	c, err := licence.Verify(got.Token, map[string]ed25519.PublicKey{kid: pub})
	if err != nil || c.MachineFP != "fp-1" || c.ExpiresAt != end.UTC().Unix() || c.Limits["products"] != 300 {
		t.Fatalf("claims: %+v %v", c, err)
	}
	if got.Status.State != licence.StateValid || st.b.MachineFP != "fp-1" {
		t.Fatalf("status %s binding %+v", got.Status.State, st.b)
	}

	if _, err := s.Refresh(ctx, tenant, got.Token); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if _, err := s.Refresh(ctx, uuid.New(), got.Token); !errors.Is(err, ErrInvalidLicence) {
		t.Fatalf("other tenant refresh: %v", err)
	}

	// Moving to a new machine leaves the first one unable to refresh.
	if _, err := s.Activate(ctx, tenant, "fp-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Refresh(ctx, tenant, got.Token); !errors.Is(err, ErrOtherMachine) {
		t.Fatalf("old machine refresh: %v", err)
	}
	if _, err := s.Activate(ctx, tenant, " "); !errors.Is(err, ErrMachineRequired) {
		t.Fatalf("blank fp: %v", err)
	}
}

func TestBlockedAndPerpetual(t *testing.T) {
	tenant := uuid.New()
	res := &subscriptions.SubscriptionResult{TenantID: tenant, AccessStatus: "blocked"}
	s, _ := newSvc(t, res)
	if _, err := s.Activate(context.Background(), tenant, "fp"); !errors.Is(err, ErrNotEntitled) {
		t.Fatalf("blocked: %v", err)
	}

	due := time.Now().Add(365 * 24 * time.Hour)
	res.IsPerpetual, res.BillingMode, res.SupportFeeDueAt = true, "one_time", &due
	got, err := s.Activate(context.Background(), tenant, "fp")
	if err != nil {
		t.Fatal(err)
	}
	if got.Claims.ExpiresAt != 0 || got.Claims.MaintenanceUntil != due.UTC().Unix() || got.Status.State != licence.StatePerpetual {
		t.Fatalf("perpetual claims: %+v state %s", got.Claims, got.Status.State)
	}
}

func TestDecodeBinding(t *testing.T) {
	b, err := decodeBinding(map[string]any{"licence_id": "l", "machine_fp": "fp", "issued_at": "2027-01-01T00:00:00Z"})
	if err != nil || b.MachineFP != "fp" || b.IssuedAt.Year() != 2027 {
		t.Fatalf("%+v %v", b, err)
	}
}
