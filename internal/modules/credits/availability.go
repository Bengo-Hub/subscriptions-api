package credits

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/billing"
)

// A credit channel can be switched off at platform level until its provider is fully set up, so
// nobody buys units that cannot be used (owner, 2026-12-04: "sms is not fully configured and should
// be off by default, the only fully active channels are whatsapp and email"). The setting is the
// service_configs row credits.channel_enabled.<channel> ("true" or "false"); the platform row
// (tenant_id NULL) applies to every business and a business's own row overrides it, as every
// other platform setting does. Without a row the channel's default applies.
//
// While a channel is off its units cannot be bought (InitiatePurchase, InitiateMixPurchase) or
// spent (Coverage refuses with ReasonServiceUnavailable), and the tenant's snapshot says
// available false with no bundles to buy. The platform's own tenant and platform-scope sends (OTP)
// are not affected: they write nothing to a wallet.

// ReasonServiceUnavailable is the refusal of a channel switched off at platform level.
const ReasonServiceUnavailable = "service_unavailable"

// ErrServiceUnavailable is returned by a purchase of a channel that is switched off.
var ErrServiceUnavailable = errors.New("this service is not available yet")

// ChannelConfigPrefix is the service_configs key prefix of the channel switches.
const ChannelConfigPrefix = "credits.channel_enabled."

// channelDefaults are the channels that can be switched and their state without a setting. SMS is
// off until an SMS provider is fully configured; WhatsApp and AI credits are live.
var channelDefaults = map[string]bool{
	billing.ServiceSMS:    false,
	billing.GroupWhatsApp: true,
	billing.ServiceAI:     true,
}

// channelOf is the switch a service belongs to: a WhatsApp category follows the WhatsApp switch.
func channelOf(spec billing.MeteredService) string {
	if spec.Group != "" {
		return spec.Group
	}
	return spec.Code
}

// availabilityTTL is how long a replica keeps a switch it read.
const availabilityTTL = time.Minute

type availEntry struct {
	on bool
	at time.Time
}

type availCache struct {
	mu sync.Mutex
	m  map[string]availEntry
}

func (c *availCache) get(key string) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || time.Since(e.at) > availabilityTTL {
		return false, false
	}
	return e.on, true
}

func (c *availCache) put(key string, on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]availEntry{}
	}
	c.m[key] = availEntry{on: on, at: time.Now()}
}

func (c *availCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m = nil
}

// Available reports whether the service's channel is on for the tenant. A read error keeps the
// channel's default, so a database hiccup never opens a channel that is off by default.
func (s *Service) Available(ctx context.Context, tenantID uuid.UUID, spec billing.MeteredService) bool {
	ch := channelOf(spec)
	def, switchable := channelDefaults[ch]
	if !switchable {
		return true
	}
	cacheKey := tenantID.String() + "|" + ch
	if on, ok := s.avail.get(cacheKey); ok {
		return on
	}
	on := def
	if v, ok := s.channelSetting(ctx, nil, ch); ok {
		on = v
	}
	if tenantID != uuid.Nil {
		if v, ok := s.channelSetting(ctx, &tenantID, ch); ok {
			on = v
		}
	}
	s.avail.put(cacheKey, on)
	return on
}

func (s *Service) channelSetting(ctx context.Context, tenantID *uuid.UUID, ch string) (bool, bool) {
	raw, found, err := s.configValue(ctx, tenantID, ChannelConfigPrefix+ch)
	if err != nil {
		s.log.Warn("read channel switch", zap.String("channel", ch), zap.Error(err))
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

// ChannelSetting is one channel switch as the platform settings show it.
type ChannelSetting struct {
	Channel string `json:"channel"`
	Enabled bool   `json:"enabled"`
	Default bool   `json:"default"`
}

// PlatformChannels returns every channel switch at platform level, sorted by channel.
func (s *Service) PlatformChannels(ctx context.Context) []ChannelSetting {
	out := make([]ChannelSetting, 0, len(channelDefaults))
	for ch, def := range channelDefaults {
		on := def
		if v, ok := s.channelSetting(ctx, nil, ch); ok {
			on = v
		}
		out = append(out, ChannelSetting{Channel: ch, Enabled: on, Default: def})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Channel < out[j].Channel })
	return out
}

// ValidateChannels checks the channel names of a settings change.
func ValidateChannels(in map[string]bool) error {
	for ch := range in {
		if _, ok := channelDefaults[ch]; !ok {
			return fmt.Errorf("unknown channel %q", ch)
		}
	}
	return nil
}

// SetPlatformChannels stores channel switches at platform level and drops this replica's cache;
// other replicas follow within availabilityTTL.
func (s *Service) SetPlatformChannels(ctx context.Context, in map[string]bool) error {
	if err := ValidateChannels(in); err != nil {
		return err
	}
	for ch, on := range in {
		if err := s.setConfigValue(ctx, nil, ChannelConfigPrefix+ch, strconv.FormatBool(on), "bool",
			"Whether "+ch+" credits can be bought and used. Off until the channel's provider is fully configured."); err != nil {
			return fmt.Errorf("store channel switch: %w", err)
		}
	}
	s.avail.clear()
	return nil
}

// PlatformCatalog is Catalog with each channel's platform switch: a channel switched off is listed
// with available false and nothing to buy, so a pricing page can show it greyed.
func (s *Service) PlatformCatalog(ctx context.Context) []CatalogEntry {
	out := Catalog()
	if s == nil {
		return out // no service wired (tests): the static list
	}
	for i := range out {
		spec, ok := billing.LookupMeteredService(out[i].Service)
		if ok && !s.Available(ctx, uuid.Nil, spec) {
			out[i].Available, out[i].Bundles, out[i].Tiers = false, []billing.CreditBundle{}, []billing.CreditTier{}
		}
	}
	return out
}
