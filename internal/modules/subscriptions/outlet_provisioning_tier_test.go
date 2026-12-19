package subscriptions

import "testing"

// The overlay tier comes from the plan code, so adding a tier (Lite, then Plus) never maps a
// tenant to the wrong one.
func TestPowerSuiteTierSegment(t *testing.T) {
	cases := map[string]string{
		"POWERSUITE_DUKA_PLUS":                "PLUS",
		"POWERSUITE_HOSP_LITE":                "LITE",
		"POWERSUITE_HOSP_PRO_ONE_TIME":        "PRO",
		"POWERSUITE_DUKA_ENTERPRISE":          "ENTERPRISE",
		"POWERSUITE_HOSP_ENTERPRISE_ONE_TIME": "ENTERPRISE",
		"TREASURY_GROWTH":                     "",
		"POWERSUITE_HOSP":                     "",
	}
	for code, want := range cases {
		if got := powerSuiteTierSegment(code); got != want {
			t.Errorf("powerSuiteTierSegment(%q) = %q, want %q", code, got, want)
		}
	}
}
