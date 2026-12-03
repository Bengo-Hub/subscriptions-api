package credits

import (
	"math"
	"strings"
	"testing"

	"github.com/bengobox/subscription-service/internal/modules/billing"
)

// A split purchase prices each line at its own unit price, stays inside one group and refuses
// dust, duplicates and unknown services.
func TestResolveMix(t *testing.T) {
	util, _ := billing.LookupMeteredService("whatsapp_utility")
	mkt, _ := billing.LookupMeteredService("whatsapp_marketing")
	offers, total, err := ResolveMix([]MixLine{{"whatsapp_utility", 752}, {"whatsapp_authentication", 100}, {"whatsapp_marketing", 12}})
	if err != nil {
		t.Fatal(err)
	}
	if len(offers) != 3 || offers[0].Units != 752 || offers[0].Kind != KindBundle || offers[0].Code != string(KindMix) {
		t.Fatalf("offers: %+v", offers)
	}
	auth, _ := billing.LookupMeteredService("whatsapp_authentication")
	want := math.Round((752*util.UnitPriceKES+100*auth.UnitPriceKES+12*mkt.UnitPriceKES)*100) / 100
	if math.Abs(total-want) > 0.001 {
		t.Fatalf("total %.2f, want %.2f", total, want)
	}
	if !strings.Contains(mixLabel(offers), "752") {
		t.Fatalf("label: %s", mixLabel(offers))
	}

	bad := map[string][]MixLine{
		"empty":          nil,
		"dust":           {{"whatsapp_utility", 5}},
		"duplicate":      {{"whatsapp_utility", 100}, {"whatsapp_utility", 100}},
		"unknown":        {{"nope", 100}},
		"mixed groups":   {{"whatsapp_utility", 100}, {"sms", 100}},
		"too many units": {{"whatsapp_utility", MixMaxLineUnits + 1}},
	}
	for name, lines := range bad {
		if _, _, err := ResolveMix(lines); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The lines stored on an intent come back from the JSON Treasury returns.
func TestMixLinesFromMetadata(t *testing.T) {
	meta := map[string]any{"mix": []any{
		map[string]any{"service": "whatsapp_utility", "units": float64(752)},
		map[string]any{"service": "whatsapp_authentication", "units": float64(100)},
		"junk",
	}}
	got := mixLinesFromMetadata(meta)
	if len(got) != 2 || got[0] != (MixLine{"whatsapp_utility", 752}) || got[1].Units != 100 {
		t.Fatalf("lines: %+v", got)
	}
}

func TestValidateAlertLine(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	n := func(v int64) *int64 { return &v }
	ok := []struct {
		r *float64
		u *int64
	}{{f(0.2), nil}, {nil, n(0)}, {nil, n(50)}, {f(0.01), n(MaxLowBalanceUnits)}, {nil, nil}}
	for _, c := range ok {
		if err := ValidateAlertLine(c.r, c.u); err != nil {
			t.Errorf("rejected %v %v: %v", c.r, c.u, err)
		}
	}
	bad := []struct {
		r *float64
		u *int64
	}{{f(0), nil}, {f(0.95), nil}, {f(-1), nil}, {nil, n(-1)}, {nil, n(MaxLowBalanceUnits + 1)}}
	for _, c := range bad {
		if err := ValidateAlertLine(c.r, c.u); err == nil {
			t.Errorf("accepted %v %v", c.r, c.u)
		}
	}
}
