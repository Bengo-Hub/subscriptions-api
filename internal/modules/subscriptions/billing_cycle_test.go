package subscriptions

import "testing"

// Pay 12 months, get 2 free (owner, 2026-12-09), on plans that carry the rule only.
func TestPaidMonths(t *testing.T) {
	rule := []map[string]any{{"type": DiscountRulePrepayFreeMonths, "min_months": float64(12), "free_months": float64(2)}}
	cases := []struct {
		cycle string
		rules []map[string]any
		want  int
	}{
		{"MONTHLY", rule, 1},
		{"SEMI_ANNUAL", rule, 6},
		{"ANNUAL", rule, 10},
		{"ANNUAL", nil, 12},
		{"ANNUAL", []map[string]any{{"type": "YEARLY", "percentage": float64(10)}}, 12},
		{"ONE_TIME", rule, 1},
		// A rule that would leave nothing to pay still bills one month.
		{"ANNUAL", []map[string]any{{"type": DiscountRulePrepayFreeMonths, "min_months": 12, "free_months": 20}}, 1},
	}
	for _, c := range cases {
		if got := PaidMonths(c.cycle, c.rules); got != c.want {
			t.Errorf("PaidMonths(%s, %v) = %d, want %d", c.cycle, c.rules, got, c.want)
		}
	}
}

// Lite waives onboarding on 3 months; everything else on 6.
func TestSetupFeeWaiverThreshold(t *testing.T) {
	lite := map[string]any{MetaSetupFeeWaiverMinMonths: float64(3)}
	if WaiverMonths(nil) != 6 || WaiverMonths(map[string]any{}) != 6 || WaiverMonths(lite) != 3 {
		t.Fatal("WaiverMonths must default to 6 and read the plan's value")
	}
	if CycleWaivesSetupFee("QUARTERLY", 6) || !CycleWaivesSetupFee("QUARTERLY", 3) {
		t.Error("3 months waives only on a 3-month plan")
	}
	if !CycleWaivesSetupFee("SEMI_ANNUAL", 6) || CycleWaivesSetupFee("MONTHLY", 3) {
		t.Error("6 months waives on default plans; 1 month never does")
	}
	if CycleWaivesSetupFee("ONE_TIME", 1) {
		t.Error("a licence never waives its fee through the period")
	}
}
