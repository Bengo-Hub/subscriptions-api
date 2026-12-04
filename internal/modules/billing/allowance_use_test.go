package billing

import "testing"

// The usage page reads included AI credits from the allowance wallet (allowance_use.go).
func TestAICreditsAllowanceIsFoundByItsPlanKey(t *testing.T) {
	s, ok := ServiceByPlanQuotaKey("ai_credits_monthly")
	if !ok || s.Code != ServiceAI || s.QuotaTag != "ai_credits_quota" {
		t.Fatalf("ai_credits_monthly: %+v %v", s, ok)
	}
	if _, ok := ServiceByPlanQuotaKey("max_contacts"); ok {
		t.Fatal("a plain limit is no credit allowance")
	}
}
