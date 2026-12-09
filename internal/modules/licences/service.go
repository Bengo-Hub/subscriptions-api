// Package licences issues the offline edition's signed licence (pkg/licence) from a tenant's
// composite entitlements. The machine that activates is recorded in the subscription's
// metadata under "offline_licence", so one subscription runs on one machine at a time.
package licences

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
	"github.com/bengobox/subscription-service/pkg/licence"
)

// Errors the handler maps to HTTP answers.
var (
	ErrDisabled        = errors.New("offline licences are not configured")
	ErrNotEntitled     = errors.New("subscription is not active")
	ErrMachineRequired = errors.New("machine fingerprint is required")
	ErrOtherMachine    = errors.New("licence is bound to another machine")
	ErrInvalidLicence  = errors.New("licence is not valid for this tenant")
)

// Config is filled from config.LicenceConfig (LICENCE_* variables). The key never lives in code.
type Config struct {
	// SigningKey is the base64 Ed25519 seed (32 bytes) or full private key (64 bytes).
	SigningKey string
	KeyID      string
	GraceDays  int
	// RefreshHours is how often an online machine should refresh its licence.
	RefreshHours int
}

// Entitlements is the part of the subscriptions service the issuer reads.
type Entitlements interface {
	GetSubscriptionResult(ctx context.Context, tenantID uuid.UUID) (*subscriptions.SubscriptionResult, error)
}

// Binding is the activated machine recorded against a subscription.
type Binding struct {
	LicenceID string    `json:"licence_id"`
	MachineFP string    `json:"machine_fp"`
	IssuedAt  time.Time `json:"issued_at"`
}

// BindingStore reads and writes the binding. Get returns nil when there is none.
type BindingStore interface {
	Get(ctx context.Context, tenantID uuid.UUID) (*Binding, error)
	Put(ctx context.Context, tenantID uuid.UUID, b Binding) error
}

// Service issues licences.
type Service struct {
	ents  Entitlements
	store BindingStore
	cfg   Config
	key   ed25519.PrivateKey
	now   func() time.Time
}

// New returns nil, nil when no signing key is configured, so the routes stay off.
func New(cfg Config, ents Entitlements, store BindingStore) (*Service, error) {
	if strings.TrimSpace(cfg.SigningKey) == "" {
		return nil, nil
	}
	key, err := parseKey(cfg.SigningKey)
	if err != nil {
		return nil, err
	}
	if cfg.KeyID == "" {
		cfg.KeyID = "lic-1"
	}
	if cfg.GraceDays <= 0 {
		cfg.GraceDays = licence.DefaultGraceDays
	}
	if cfg.RefreshHours <= 0 {
		cfg.RefreshHours = 24
	}
	return &Service{ents: ents, store: store, cfg: cfg, key: key, now: time.Now}, nil
}

func parseKey(s string) (ed25519.PrivateKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("LICENCE_SIGNING_KEY: not base64: %w", err)
	}
	switch len(raw) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(raw), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(raw), nil
	}
	return nil, fmt.Errorf("LICENCE_SIGNING_KEY: want %d or %d bytes, got %d", ed25519.SeedSize, ed25519.PrivateKeySize, len(raw))
}

// PublicKey is what the edge build embeds, published under KeyID.
func (s *Service) PublicKey() (string, ed25519.PublicKey) {
	return s.cfg.KeyID, s.key.Public().(ed25519.PublicKey)
}

// Issued is a signed licence and its claims.
type Issued struct {
	Token  string         `json:"licence"`
	Claims licence.Claims `json:"claims"`
	Status licence.Status `json:"status"`
}

// Activate binds the tenant's subscription to machineFP and issues a licence. Activating on a
// new machine moves the binding; the old machine's licence then fails on its next refresh.
func (s *Service) Activate(ctx context.Context, tenantID uuid.UUID, machineFP string) (*Issued, error) {
	return s.issue(ctx, tenantID, machineFP, false)
}

// Refresh reissues a licence the machine already holds, keeping the same binding.
func (s *Service) Refresh(ctx context.Context, tenantID uuid.UUID, current string) (*Issued, error) {
	if s == nil {
		return nil, ErrDisabled
	}
	id, pub := s.PublicKey()
	c, err := licence.Verify(current, map[string]ed25519.PublicKey{id: pub})
	if err != nil || c.TenantID != tenantID.String() {
		return nil, ErrInvalidLicence
	}
	return s.issue(ctx, tenantID, c.MachineFP, true)
}

func (s *Service) issue(ctx context.Context, tenantID uuid.UUID, machineFP string, refresh bool) (*Issued, error) {
	if s == nil {
		return nil, ErrDisabled
	}
	machineFP = strings.TrimSpace(machineFP)
	if machineFP == "" {
		return nil, ErrMachineRequired
	}
	res, err := s.ents.GetSubscriptionResult(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if res.AccessStatus == "blocked" && !res.IsPerpetual {
		return nil, ErrNotEntitled
	}

	if refresh {
		b, err := s.store.Get(ctx, tenantID)
		if err != nil {
			return nil, err
		}
		if b != nil && b.MachineFP != machineFP {
			return nil, ErrOtherMachine
		}
	}

	now := s.now().UTC()
	c := buildClaims(res, machineFP, now, s.cfg)
	tok, err := licence.Sign(s.key, s.cfg.KeyID, c)
	if err != nil {
		return nil, err
	}
	if err := s.store.Put(ctx, tenantID, Binding{LicenceID: c.ID, MachineFP: machineFP, IssuedAt: now}); err != nil {
		return nil, fmt.Errorf("record licence binding: %w", err)
	}
	st := licence.Evaluate(licence.Policy{GraceDays: s.cfg.GraceDays}, licence.Input{Claims: &c, MachineFP: machineFP, Now: now})
	return &Issued{Token: tok, Claims: c, Status: st}, nil
}

// buildClaims maps the composite entitlement view onto licence claims.
func buildClaims(res *subscriptions.SubscriptionResult, machineFP string, now time.Time, cfg Config) licence.Claims {
	c := licence.Claims{
		ID:           uuid.NewString(),
		TenantID:     res.TenantID.String(),
		PlanCode:     res.PlanCode,
		BillingMode:  res.BillingMode,
		IsPerpetual:  res.IsPerpetual,
		IssuedAt:     now.Unix(),
		GraceDays:    cfg.GraceDays,
		RefreshAfter: now.Add(time.Duration(cfg.RefreshHours) * time.Hour).Unix(),
		Features:     append([]string(nil), res.Features...),
		ServiceTags:  append([]string(nil), res.ActiveServiceTags...),
		MachineFP:    machineFP,
	}
	if len(res.Limits) > 0 {
		c.Limits = make(map[string]int64, len(res.Limits))
		for k, v := range res.Limits {
			c.Limits[k] = int64(v)
		}
	}
	if res.IsPerpetual {
		// Maintenance runs to the next support-fee due date; none means no end yet.
		if res.SupportFeeDueAt != nil {
			c.MaintenanceUntil = res.SupportFeeDueAt.UTC().Unix()
		}
	} else if !res.CurrentPeriodEnd.IsZero() {
		c.ExpiresAt = res.CurrentPeriodEnd.UTC().Unix()
	}
	return c
}
