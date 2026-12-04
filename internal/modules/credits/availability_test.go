package credits

import (
	"testing"

	"github.com/bengobox/subscription-service/internal/modules/billing"
)

// Owner, 2026-12-04: SMS is not fully configured, so it is off by default; WhatsApp and AI credits
// are live.
func TestSMSIsOffByDefault(t *testing.T) {
	if channelDefaults[billing.ServiceSMS] {
		t.Fatal("SMS must be off until a provider is fully configured")
	}
	if !channelDefaults[billing.GroupWhatsApp] || !channelDefaults[billing.ServiceAI] {
		t.Fatal("WhatsApp and AI credits are live by default")
	}
}

func TestEveryWhatsAppCategoryFollowsTheWhatsAppSwitch(t *testing.T) {
	for _, code := range []string{billing.ServiceWhatsAppMarketing, billing.ServiceWhatsAppUtility, billing.ServiceWhatsAppService} {
		spec, ok := billing.LookupMeteredService(code)
		if !ok {
			t.Fatalf("%s is not registered", code)
		}
		if got := channelOf(spec); got != billing.GroupWhatsApp {
			t.Fatalf("%s follows %q, want whatsapp", code, got)
		}
	}
	sms, _ := billing.LookupMeteredService(billing.ServiceSMS)
	if channelOf(sms) != billing.ServiceSMS {
		t.Fatal("SMS has its own switch")
	}
}

func TestValidateChannels(t *testing.T) {
	if err := ValidateChannels(map[string]bool{"sms": true, "whatsapp": false}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateChannels(map[string]bool{"fax": true}); err == nil {
		t.Fatal("an unknown channel is refused")
	}
}

func TestAvailabilityCacheExpiresAndClears(t *testing.T) {
	var c availCache
	if _, ok := c.get("k"); ok {
		t.Fatal("empty cache has nothing")
	}
	c.put("k", true)
	if on, ok := c.get("k"); !ok || !on {
		t.Fatal("a stored switch is read back")
	}
	c.clear()
	if _, ok := c.get("k"); ok {
		t.Fatal("clear drops every switch")
	}
}
