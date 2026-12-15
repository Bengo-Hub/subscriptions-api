package credits

import (
	"context"
	"strconv"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// AutoConvertConfigKey is the service_configs switch for WhatsApp auto-convert ("true" or
// "false"): when a send's own category is empty, the shortfall is moved from the fullest other
// category at the price ratio in the same transaction (billing/whatsapp_rebalance.go). The
// platform row (tenant_id NULL) applies to every business and a business's own row overrides it,
// like the channel switches. Without a row it is on (owner, 2026-12-15).
const AutoConvertConfigKey = "credits.whatsapp_auto_convert"

// DefaultAutoConvert applies when no setting is stored.
const DefaultAutoConvert = true

// autoConvertCacheSuffix keeps the switch apart from the channel switches in the shared cache.
const autoConvertCacheSuffix = "|whatsapp_auto_convert"

// AutoConvertEnabled reports whether WhatsApp auto-convert is on for the tenant. A read error
// keeps the default.
func (s *Service) AutoConvertEnabled(ctx context.Context, tenantID uuid.UUID) bool {
	cacheKey := tenantID.String() + autoConvertCacheSuffix
	if on, ok := s.avail.get(cacheKey); ok {
		return on
	}
	on := DefaultAutoConvert
	if v, ok := s.boolSetting(ctx, nil, AutoConvertConfigKey); ok {
		on = v
	}
	if tenantID != uuid.Nil {
		if v, ok := s.boolSetting(ctx, &tenantID, AutoConvertConfigKey); ok {
			on = v
		}
	}
	s.avail.put(cacheKey, on)
	return on
}

// PlatformAutoConvert is the platform-level switch as the settings page shows it.
func (s *Service) PlatformAutoConvert(ctx context.Context) bool {
	if v, ok := s.boolSetting(ctx, nil, AutoConvertConfigKey); ok {
		return v
	}
	return DefaultAutoConvert
}

// SetPlatformAutoConvert stores the platform switch and drops this replica's cache; other
// replicas follow within availabilityTTL.
func (s *Service) SetPlatformAutoConvert(ctx context.Context, on bool) error {
	if err := s.setConfigValue(ctx, nil, AutoConvertConfigKey, strconv.FormatBool(on), "bool",
		"Whether a WhatsApp send whose own category is empty may take credits from the fullest other category at the price ratio."); err != nil {
		return err
	}
	s.avail.clear()
	return nil
}

func (s *Service) boolSetting(ctx context.Context, tenantID *uuid.UUID, key string) (bool, bool) {
	raw, found, err := s.configValue(ctx, tenantID, key)
	if err != nil {
		s.log.Warn("read setting", zap.String("key", key), zap.Error(err))
		return false, false
	}
	if !found {
		return false, false
	}
	v, perr := strconv.ParseBool(raw)
	if perr != nil {
		return false, false
	}
	return v, true
}
