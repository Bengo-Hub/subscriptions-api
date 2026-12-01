package subscriptions

import "testing"

func TestSendingLimitsFromFeatures(t *testing.T) {
	cases := []struct {
		name string
		in   map[string]any
		want EmailSendingLimits
	}{
		{"nil map", nil, EmailSendingLimits{}},
		{"seeded lite plan (JSON numbers)", map[string]any{
			"max_per_minute_sends": float64(10), "max_hourly_sends": float64(30),
			"max_daily_sends": float64(200), "max_recipients_per_day": float64(500), "calendar": true,
		}, EmailSendingLimits{PerMinute: 10, PerHour: 30, PerDay: 200, RecipientsPerDay: 500}},
		{"ints and numeric strings", map[string]any{
			"max_hourly_sends": 60, "max_daily_sends": "500",
		}, EmailSendingLimits{PerHour: 60, PerDay: 500}},
		{"unusable values mean no limit", map[string]any{
			"max_per_minute_sends": float64(-1), "max_hourly_sends": 2.5, "max_daily_sends": "lots",
			"max_recipients_per_day": float64(2_000_000),
		}, EmailSendingLimits{}},
		{"null and booleans", map[string]any{"max_daily_sends": nil, "max_hourly_sends": true}, EmailSendingLimits{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := SendingLimitsFromFeatures(c.in); got != c.want {
				t.Fatalf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestEmailSendingLimitsIsZero(t *testing.T) {
	if !(EmailSendingLimits{}).IsZero() {
		t.Fatal("empty limits should be zero")
	}
	if (EmailSendingLimits{RecipientsPerDay: 1}).IsZero() {
		t.Fatal("a recipients cap is a limit")
	}
}
