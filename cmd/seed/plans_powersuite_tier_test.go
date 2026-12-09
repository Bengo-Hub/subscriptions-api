package main

import "testing"

func contains(list []string, code string) bool {
	for _, c := range list {
		if c == code {
			return true
		}
	}
	return false
}

// suiteServices works out the services a feature list opens the way the live resolver does: each
// code's catalog tag, leaving out the shared tag, plus the plan's own "pos" tag.
func suiteServices(feats []string) map[string]bool {
	tags := map[string]string{}
	for _, e := range featureCatalog {
		tags[e.code] = e.service
	}
	out := map[string]bool{"pos": true}
	for _, code := range append(feats, serviceIntegrationFeatures["pos"]...) {
		if tag := tags[code]; tag != "" && tag != sharedServiceTag {
			out[tag] = true
		}
	}
	return out
}

// What each PowerSuite tier opens, worked out from the real catalog. Tier 1 is POS, Inventory,
// Books and MarketFlow Starter (owner, 27 November 2026) and nothing else, in all three families.
func TestPowerSuiteTierServices(t *testing.T) {
	want := map[int][]string{
		// Lite opens marketflow for customer records only (contact_management).
		liteTier: {"pos", "inventory", "treasury", "marketflow"},
		1:        {"pos", "inventory", "treasury", "marketflow"},
		2: {"pos", "inventory", "treasury", "ordering", "logistics", "marketflow"},
		3: {"pos", "inventory", "treasury", "ordering", "logistics", "marketflow"},
		4: {"pos", "inventory", "treasury", "ordering", "logistics", "marketflow", "erp", "projects"},
	}
	for _, fam := range useCaseFamilies {
		for tier, services := range want {
			got := suiteServices(fam.features(tier))
			wanted := map[string]bool{}
			for _, s := range services {
				wanted[s] = true
				if !got[s] {
					t.Errorf("%s tier %d does not open %s", fam.key, tier, s)
				}
			}
			for s := range got {
				if !wanted[s] {
					t.Errorf("%s tier %d must not open %s", fam.key, tier, s)
				}
			}
		}
	}
}

// Every tier keeps everything the tier below has, which the tier-aware unlock logic relies on.
func TestPowerSuiteTiersAreSupersets(t *testing.T) {
	for _, fam := range useCaseFamilies {
		for tier := liteTier + 1; tier <= 3; tier++ {
			higher := fam.features(tier)
			for _, code := range fam.features(tier - 1) {
				if !contains(higher, code) {
					t.Errorf("%s tier %d lost %s from the tier below", fam.key, tier, code)
				}
			}
		}
	}
}

func TestPowerSuiteTier1DropsPaidModules(t *testing.T) {
	for _, fam := range useCaseFamilies {
		feats := fam.features(1)
		// bulk_import stays paid; credit notes, approvals and recurring invoices stay tier 2+
		// even though invoices themselves open at tier 1 (owner decision 2026-11-12).
		for _, code := range []string{
			"online_ordering", "loyalty_program", "paystack_integration", "rider_management", "basic_logistics_access",
			// MarketFlow Starter is included, the paid CRM is not.
			"basic_campaigns", "landing_pages", "ai_chat_agent",
			"bulk_import", "credit_notes", "treasury_approvals", "recurring_invoices",
		} {
			if contains(feats, code) {
				t.Errorf("%s tier 1 must not include %s", fam.key, code)
			}
		}
		limits := useCaseSuiteLimits(fam.key, 1)
		if _, ok := limits["max_riders"]; ok {
			t.Errorf("%s tier 1 must not carry the max_riders limit", fam.key)
		}
		// The CRM limits tier 1 has are MarketFlow Starter's.
		starter := marketflowPlanLimits(marketflowStarterTier())
		for _, key := range []string{"max_contacts", "max_leads", "max_campaigns"} {
			if limits[key] != starter[key] {
				t.Errorf("%s tier 1 %s = %v, want Starter's %v", fam.key, key, limits[key], starter[key])
			}
		}
		if _, ok := limits["inventory_max_sku"]; !ok {
			t.Errorf("%s tier 1 lost its product limit", fam.key)
		}
	}
}

// Basic was blocking core work (owner decision 2026-11-12): every family's tier 1 now invoices,
// counts stock and takes M-Pesa on the PayHero platform rail, and so does every tier above it.
func TestPowerSuiteTier1GrantsCoreWork(t *testing.T) {
	core := []string{"invoice_generation", "stock_take", "mpesa_integration", "mpesa_pos"}
	for _, fam := range useCaseFamilies {
		for tier := 1; tier <= 3; tier++ {
			feats := fam.features(tier)
			for _, code := range core {
				if !contains(feats, code) {
					t.Errorf("%s tier %d must include %s", fam.key, tier, code)
				}
			}
		}
	}
	// Credit notes and approvals still open at tier 2.
	for _, fam := range useCaseFamilies {
		feats := fam.features(2)
		for _, code := range []string{"credit_notes", "treasury_approvals"} {
			if !contains(feats, code) {
				t.Errorf("%s tier 2 must include %s", fam.key, code)
			}
		}
	}
	// The new tier 1 codes are shared or treasury/inventory codes, so they open no new service.
	tags := map[string]string{}
	for _, e := range featureCatalog {
		tags[e.code] = e.service
	}
	for _, code := range []string{"invoice_generation", "mpesa_integration", "stock_take"} {
		switch tags[code] {
		case sharedServiceTag, "treasury", "inventory":
		default:
			t.Errorf("%s is tagged %q; tier 1 would open that service", code, tags[code])
		}
	}
}

// Treasury refuses Paystack without the code, so every plan keeps it except tier 1 PowerSuite, and
// holding it opens no service.
func TestPaystackOnEveryPlanExceptPowerSuiteTier1(t *testing.T) {
	pos, library := "pos", "library"
	for _, code := range []string{"POWERSUITE_DUKA_BASIC", "POWERSUITE_HOSP_BASIC_ONE_TIME", "POWERSUITE_DUKA_LITE", "POWERSUITE_HOSP_LITE_ONE_TIME"} {
		if contains(planIntegrationFeatures(code, &pos), paystackFeature) {
			t.Errorf("%s must not get Paystack", code)
		}
	}
	if !contains(planIntegrationFeatures("POWERSUITE_DUKA_PRO", &pos), paystackFeature) ||
		!contains(planIntegrationFeatures("LIBRARY_STARTER", &library), paystackFeature) ||
		!contains(planIntegrationFeatures("BUNDLE_X", nil), paystackFeature) {
		t.Error("other plans must keep Paystack")
	}
	for _, e := range featureCatalog {
		if e.code == paystackFeature && e.service != sharedServiceTag {
			t.Errorf("%s is tagged %s; it would open that service on every plan", e.code, e.service)
		}
	}
}

// One entry per code, and a code two services list grants neither.
func TestCatalogHasOneEntryPerCode(t *testing.T) {
	seen := map[string]bool{}
	for _, e := range featureCatalog {
		if seen[e.code] {
			t.Errorf("%s is listed twice", e.code)
		}
		seen[e.code] = true
		if e.code == "customer_management" && e.service != sharedServiceTag {
			t.Errorf("customer_management is tagged %s, the bug that showed ISP billing on every plan", e.service)
		}
	}
}

// PowerSuite plans open ERP and Projects only at Enterprise (owner, 9 December 2026: no plan with
// ERP under 8,000); the standalone ERP family keeps its own tiers.
func TestPowerSuiteErpAndProjectsStartAtEnterprise(t *testing.T) {
	erpCodes := []string{"hr_management", "leave_management", "attendance", "project_management", "task_tracking"}
	suites := map[string]func(int) []string{
		"hospitality": hospSuiteFeatures,
		"retail":      dukaSuiteFeatures,
	}
	for name, suite := range suites {
		for _, tier := range []int{1, 2, goldTier} {
			feats := suite(tier)
			for _, code := range erpCodes {
				if contains(feats, code) {
					t.Errorf("%s tier %d must not include %s", name, tier, code)
				}
			}
		}
		feats := suite(enterpriseTier)
		for _, code := range []string{"hr_management", "payroll", "project_management", "gantt_chart"} {
			if !contains(feats, code) {
				t.Errorf("%s Enterprise must include %s", name, code)
			}
		}
		// Gold keeps budgets through treasury_budgets once the ERP block left it.
		if !contains(suite(goldTier), "treasury_budgets") {
			t.Errorf("%s Gold must keep treasury budgets", name)
		}
	}
	if !contains(erpFeatures(2), "project_management") {
		t.Error("standalone ERP tier 2 keeps projects")
	}
	// Workload planning and automations are tier 3 Projects codes (decided 2026-11-16).
	for _, code := range []string{"workload_planning", "project_automation"} {
		if contains(psProjectsBlock(2), code) {
			t.Errorf("projects tier 2 must not include %s", code)
		}
		if !contains(psProjectsBlock(3), code) {
			t.Errorf("projects tier 3 must include %s", code)
		}
	}
}
