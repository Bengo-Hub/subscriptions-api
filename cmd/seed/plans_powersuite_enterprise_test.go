package main

import "testing"

// Owner, 9 December 2026: Gold runs up to 10 branches with no payroll; Enterprise is unlimited
// with payroll for 20 employees and KES 250 for each extra employee; ERP Starter and Growth
// include Gold, Professional and Enterprise include PowerSuite Enterprise; no plan with ERP
// features costs under 8,000.
func TestEnterpriseTierAndGoldCaps(t *testing.T) {
	for _, fam := range useCaseFamilies {
		gold := useCaseSuiteLimits(fam.key, goldTier)
		if gold["max_outlets"] != goldBranchLimit || gold["inventory_max_warehouses"] != goldBranchLimit {
			t.Errorf("%s Gold branches = %v / %v, want %d", fam.key, gold["max_outlets"], gold["inventory_max_warehouses"], goldBranchLimit)
		}
		for tier := liteTier; tier < enterpriseTier; tier++ {
			for _, k := range []string{"max_employees", "max_departments"} {
				if _, ok := useCaseSuiteLimits(fam.key, tier)[k]; ok {
					t.Errorf("%s tier %d must carry no %s (HR and payroll start at Enterprise)", fam.key, tier, k)
				}
			}
		}
		ent := useCaseSuiteLimits(fam.key, enterpriseTier)
		if ent["max_outlets"] != -1 || ent["max_employees"] != enterpriseEmployeesIncl || ent["overage_employee_price_per_month"] != extraEmployeePriceMonthly {
			t.Errorf("%s Enterprise limits = %v", fam.key, ent)
		}
		for tier := 0; tier < useCaseTierCount; tier++ {
			if contains(fam.features(tier), "payroll") && fam.monthly[tier] < 8000 {
				t.Errorf("%s tier %d has payroll at %.0f, under 8,000", fam.key, tier, fam.monthly[tier])
			}
		}
	}
	for tier := 1; tier <= 4; tier++ {
		l := erpSuiteLimits(tier)
		if l["overage_employee_price_per_month"] != extraEmployeePriceMonthly {
			t.Errorf("ERP tier %d must bill extra employees", tier)
		}
		wantOutlets := -1
		if tier <= 2 {
			wantOutlets = goldBranchLimit
		}
		if l["max_outlets"] != wantOutlets {
			t.Errorf("ERP tier %d branches = %v, want %d", tier, l["max_outlets"], wantOutlets)
		}
		if !contains(erpSuiteFeatures(tier), "reconciliation") || !contains(erpSuiteFeatures(tier), "treasury_budgets") && !contains(erpSuiteFeatures(tier), "budgeting") {
			t.Errorf("ERP tier %d must include Gold's books", tier)
		}
	}
	if legacyTierNamespace[goldTier] == legacyTierNamespace[enterpriseTier] {
		t.Fatal("Enterprise must not reuse Gold's plan id namespace")
	}
}

// Every limit key a PowerSuite or ERP plan carries must be in the feature catalog: the seed's
// validateCatalogLinkage refuses to commit otherwise (it caught overage_employee_price_per_month
// on prod, 9 December 2026). This runs the same check without a database.
func TestPlanLimitKeysAreInCatalog(t *testing.T) {
	check := func(name string, l map[string]any) {
		for k := range l {
			if _, ok := limitServiceTag(k); !ok {
				t.Errorf("%s limit %q is not in the feature catalog", name, k)
			}
		}
	}
	for _, fam := range useCaseFamilies {
		for tier := 0; tier < useCaseTierCount; tier++ {
			check(fam.key+" tier", useCaseSuiteLimits(fam.key, tier))
		}
	}
	for tier := 1; tier <= 4; tier++ {
		check("erp tier", erpSuiteLimits(tier))
	}
}
