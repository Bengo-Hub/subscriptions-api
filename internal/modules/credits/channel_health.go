package credits

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

// Channel health from notifications-api (owner, 2026-12-05): a passing test send of the platform
// SMS provider switches SMS credits on, and a run of failed sends switches them off again. The
// event only moves the platform switch (availability.go); a platform admin can still set it by
// hand in Platform, Messaging, and the next event moves it again.

// channelHealthSubject is notifications-api's channelhealth.Subject.
const channelHealthSubject = "notifications.channel.health"

type channelHealthPayload struct {
	Channel string `json:"channel"`
	Healthy bool   `json:"healthy"`
	Reason  string `json:"reason"`
}

// SubscribeChannelHealth wires the consumer; one replica of the queue group handles each event.
func (s *Service) SubscribeChannelHealth(nc *nats.Conn) error {
	if _, err := eventslib.QueueSubscribe(s.log, nc, channelHealthSubject, "subscriptions-channel-health", s.handleChannelHealth); err != nil {
		return fmt.Errorf("subscribe %s: %w", channelHealthSubject, err)
	}
	return nil
}

func (s *Service) handleChannelHealth(msg *nats.Msg) {
	ev, err := eventslib.FromJSON(msg.Data)
	if err != nil {
		s.log.Warn("channel health: unreadable event", zap.Error(err))
		return
	}
	var p channelHealthPayload
	if b, err := json.Marshal(ev.Payload); err == nil {
		_ = json.Unmarshal(b, &p)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.applyChannelHealth(ctx, p); err != nil {
		s.log.Warn("channel health not applied", zap.String("channel", p.Channel), zap.Error(err))
	}
}

// applyChannelHealth moves the platform switch of a known channel to the reported state when it
// differs; anything else is ignored.
func (s *Service) applyChannelHealth(ctx context.Context, p channelHealthPayload) error {
	ch := strings.ToLower(strings.TrimSpace(p.Channel))
	if _, known := channelDefaults[ch]; !known {
		return nil
	}
	on, set := s.channelSetting(ctx, nil, ch)
	if !set {
		on = channelDefaults[ch]
	}
	if on == p.Healthy {
		return nil
	}
	if err := s.SetPlatformChannels(ctx, map[string]bool{ch: p.Healthy}); err != nil {
		return err
	}
	s.log.Info("channel switched by its provider's health", zap.String("channel", ch), zap.Bool("on", p.Healthy), zap.String("reason", p.Reason))
	return nil
}
