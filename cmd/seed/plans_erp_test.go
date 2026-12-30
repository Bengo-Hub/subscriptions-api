package main

import (
	"slices"
	"testing"
)

// Every employee has a login, so each ERP tier allows as many users as employees.
func TestERPUsersMatchEmployees(t *testing.T) {
	for tier, want := range map[int]int{1: 25, 2: 75, 3: 200, 4: -1} {
		l := erpSuiteLimits(tier)
		if l["max_employees"] != want || l["max_users"] != want {
			t.Errorf("ERP tier %d: employees %v, users %v, want both %d", tier, l["max_employees"], l["max_users"], want)
		}
	}
}

// Owner, 9 December 2026: ERP Starter and Growth include PowerSuite Gold, Professional and
// Enterprise include PowerSuite Enterprise. Every feature and every limit of that plan must be in
// the ERP plan for each business type, or a company that moves up loses tools it uses and keeps
// paying for the old plan on top.
func TestERPPlansCoverTheirPowerSuiteTier(t *testing.T) {
	for tier, commerce := range map[int]int{1: goldTier, 2: goldTier, 3: enterpriseTier, 4: enterpriseTier} {
		if got := erpCommerceTier(tier); got != commerce {
			t.Fatalf("ERP tier %d includes PowerSuite tier %d, want %d", tier, got, commerce)
		}
		feats, limits := erpSuiteFeatures(tier), erpSuiteLimits(tier)
		for _, fam := range useCaseFamilies {
			for ps := basicTier; ps <= commerce; ps++ {
				for _, code := range fam.features(ps) {
					if !slices.Contains(feats, code) {
						t.Errorf("ERP tier %d lacks %s from %s tier %d", tier, code, fam.key, ps)
					}
				}
				for k, v := range useCaseSuiteLimits(fam.key, ps) {
					if _, isInt := v.(int); !isInt {
						continue // a price, not an allowance
					}
					if k == "overage_employee_price_per_month" {
						continue
					}
					if !limitAtLeast(limits[k], v) {
						t.Errorf("ERP tier %d limit %s = %v, below %v of %s tier %d", tier, k, limits[k], v, fam.key, ps)
					}
				}
			}
		}
	}
}

func TestHigherLimits(t *testing.T) {
	got := higherLimits(
		map[string]any{"a": 5, "b": -1, "c": 3, "x_price": 250.0},
		map[string]any{"a": 9, "b": 10, "c": -1, "d": 7, "x_price": 300.0},
	)
	for k, want := range map[string]any{"a": 9, "b": -1, "c": -1, "d": 7, "x_price": 250.0} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}
}
