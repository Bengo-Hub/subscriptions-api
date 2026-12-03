package credits

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/ent"
	"github.com/bengobox/subscription-service/internal/ent/serviceconfig"
	"github.com/bengobox/subscription-service/internal/modules/billing"
)

// Low-balance alert lines (owner, 3 December 2026). The platform sets a default every tenant
// inherits; a tenant may set its own. Both live in service_configs under the keys the ledger
// reads at spend time (billing.lowMarksFor), so nothing is copied into tenant rows until a tenant
// customises (platform templates are inherited, never copied).
//
//   - ratio: share of a recurring allowance left when the "running low" notice goes (AI credits,
//     plan SMS allowances). Default 0.20.
//   - units: credits left on a bought bundle when the notice goes (WhatsApp and SMS bundles).
//     Default 50, the wallet's own line.

// DefaultLowBalanceUnits is the bundle line when no platform value is stored.
const DefaultLowBalanceUnits int64 = 50

// MaxLowBalanceUnits bounds a configured bundle line.
const MaxLowBalanceUnits int64 = 1_000_000

// ErrAlertSettings marks a rejected alert setting (a 400 for the handler).
var ErrAlertSettings = errors.New("invalid alert setting")

// AlertLine is one alert line with where its value comes from.
type AlertLine struct {
	Ratio float64 `json:"low_balance_ratio"`
	Units int64   `json:"low_balance_units"`
}

// AlertSettings is what the tenant settings screen shows.
type AlertSettings struct {
	// Effective is what the tenant's alerts use now.
	Effective AlertLine `json:"effective"`
	// Platform is the default the tenant inherits.
	Platform AlertLine `json:"platform"`
	// RatioCustom and UnitsCustom are true when the tenant has its own value.
	RatioCustom bool `json:"ratio_custom"`
	UnitsCustom bool `json:"units_custom"`
}

// AlertSettingsInput changes a tenant's lines. A nil value leaves that line as it is; Inherit
// drops both of the tenant's own values so the platform default applies again.
type AlertSettingsInput struct {
	Ratio   *float64 `json:"low_balance_ratio"`
	Units   *int64   `json:"low_balance_units"`
	Inherit bool     `json:"inherit"`
}

// ValidateAlertLine checks a ratio and a unit count before they are stored.
func ValidateAlertLine(ratio *float64, units *int64) error {
	if ratio != nil {
		if _, ok := billing.ParseLowRatio(strconv.FormatFloat(*ratio, 'f', -1, 64)); !ok || *ratio > 0.9 || *ratio < 0.01 {
			return fmt.Errorf("%w: low_balance_ratio must be between 0.01 and 0.9", ErrAlertSettings)
		}
	}
	if units != nil && (*units < 0 || *units > MaxLowBalanceUnits) {
		return fmt.Errorf("%w: low_balance_units must be between 0 and %d", ErrAlertSettings, MaxLowBalanceUnits)
	}
	return nil
}

// configValue reads one row: tenantID nil is the platform row.
func (s *Service) configValue(ctx context.Context, tenantID *uuid.UUID, key string) (string, bool, error) {
	q := s.orm.ServiceConfig.Query().Where(serviceconfig.ConfigKeyEQ(key))
	if tenantID == nil {
		q = q.Where(serviceconfig.TenantIDIsNil())
	} else {
		q = q.Where(serviceconfig.TenantIDEQ(*tenantID))
	}
	cfg, err := q.Only(ctx)
	if ent.IsNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", key, err)
	}
	return cfg.ConfigValue, true, nil
}

// setConfigValue upserts one row: tenantID nil is the platform row.
func (s *Service) setConfigValue(ctx context.Context, tenantID *uuid.UUID, key, value, typ, description string) error {
	q := s.orm.ServiceConfig.Query().Where(serviceconfig.ConfigKeyEQ(key))
	if tenantID == nil {
		q = q.Where(serviceconfig.TenantIDIsNil())
	} else {
		q = q.Where(serviceconfig.TenantIDEQ(*tenantID))
	}
	cfg, err := q.Only(ctx)
	switch {
	case err == nil:
		return s.orm.ServiceConfig.UpdateOne(cfg).SetConfigValue(value).SetConfigType(typ).Exec(ctx)
	case ent.IsNotFound(err):
		c := s.orm.ServiceConfig.Create().SetConfigKey(key).SetConfigValue(value).SetConfigType(typ).SetDescription(description)
		if tenantID != nil {
			c = c.SetTenantID(*tenantID)
		}
		return c.Exec(ctx)
	default:
		return err
	}
}

// platformAlertLine is the platform default, with the built-in values when nothing is stored.
func (s *Service) platformAlertLine(ctx context.Context) (AlertLine, error) {
	line := AlertLine{Ratio: 0.20, Units: DefaultLowBalanceUnits}
	if raw, ok, err := s.configValue(ctx, nil, billing.ConfigLowBalanceThreshold); err != nil {
		return line, err
	} else if f, valid := billing.ParseLowRatio(raw); ok && valid {
		line.Ratio = f
	}
	if raw, ok, err := s.configValue(ctx, nil, billing.ConfigLowBalanceUnits); err != nil {
		return line, err
	} else if n, valid := billing.ParseLowUnits(raw); ok && valid {
		line.Units = n
	}
	return line, nil
}

// TenantAlertSettings returns the tenant's lines and the platform default they inherit.
func (s *Service) TenantAlertSettings(ctx context.Context, tenantID uuid.UUID) (AlertSettings, error) {
	platform, err := s.platformAlertLine(ctx)
	if err != nil {
		return AlertSettings{}, err
	}
	out := AlertSettings{Platform: platform, Effective: platform}
	if raw, ok, err := s.configValue(ctx, &tenantID, billing.ConfigLowBalanceThreshold); err != nil {
		return AlertSettings{}, err
	} else if f, valid := billing.ParseLowRatio(raw); ok && valid {
		out.Effective.Ratio, out.RatioCustom = f, true
	}
	if raw, ok, err := s.configValue(ctx, &tenantID, billing.ConfigLowBalanceUnits); err != nil {
		return AlertSettings{}, err
	} else if n, valid := billing.ParseLowUnits(raw); ok && valid {
		out.Effective.Units, out.UnitsCustom = n, true
	}
	return out, nil
}

// SetTenantAlertSettings stores the tenant's own lines, or drops them with Inherit.
func (s *Service) SetTenantAlertSettings(ctx context.Context, tenantID uuid.UUID, in AlertSettingsInput) (AlertSettings, error) {
	if in.Inherit {
		if _, err := s.orm.ServiceConfig.Delete().Where(serviceconfig.TenantIDEQ(tenantID),
			serviceconfig.ConfigKeyIn(billing.ConfigLowBalanceThreshold, billing.ConfigLowBalanceUnits)).Exec(ctx); err != nil {
			return AlertSettings{}, fmt.Errorf("reset alert settings: %w", err)
		}
	} else {
		if in.Ratio == nil && in.Units == nil {
			return AlertSettings{}, fmt.Errorf("%w: set low_balance_ratio, low_balance_units or inherit", ErrAlertSettings)
		}
		if err := s.storeAlertLine(ctx, &tenantID, in.Ratio, in.Units); err != nil {
			return AlertSettings{}, err
		}
	}
	billing.InvalidateLowMarks(&tenantID)
	return s.TenantAlertSettings(ctx, tenantID)
}

// SetPlatformAlertLine stores the platform default every tenant inherits.
func (s *Service) SetPlatformAlertLine(ctx context.Context, ratio *float64, units *int64) error {
	if err := s.storeAlertLine(ctx, nil, ratio, units); err != nil {
		return err
	}
	billing.InvalidateLowMarks(nil)
	return nil
}

func (s *Service) storeAlertLine(ctx context.Context, tenantID *uuid.UUID, ratio *float64, units *int64) error {
	if err := ValidateAlertLine(ratio, units); err != nil {
		return err
	}
	if ratio != nil {
		if err := s.setConfigValue(ctx, tenantID, billing.ConfigLowBalanceThreshold, strconv.FormatFloat(*ratio, 'f', -1, 64), "float",
			"Share of a recurring credit allowance left when the running-low notice goes."); err != nil {
			return fmt.Errorf("store low balance ratio: %w", err)
		}
	}
	if units != nil {
		if err := s.setConfigValue(ctx, tenantID, billing.ConfigLowBalanceUnits, strconv.FormatInt(*units, 10), "int",
			"Credits left on a bought bundle when the running-low notice goes (0 = only when empty)."); err != nil {
			return fmt.Errorf("store low balance units: %w", err)
		}
	}
	return nil
}
