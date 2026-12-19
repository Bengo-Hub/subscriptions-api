package main

import "testing"

// limitInt reads a numeric limit whatever type the builder stored.
func limitInt(l map[string]any, k string) (int, bool) {
	switch v := l[k].(type) {
	case int:
		return v, true
	case float64:
		return int(v), true
	}
	return 0, false
}

// Plus (owner, 2026-12-19) sits between Basic and Professional in price, features, limits and
// tier_order, in both families.
func TestPowerSuitePlusBetweenBasicAndPro(t *testing.T) {
	for _, fam := range useCaseFamilies {
		slots := useCaseSlots(fam)
		if len(slots) != useCaseTierCount+1 {
			t.Fatalf("%s: %d slots, want %d", fam.key, len(slots), useCaseTierCount+1)
		}
		for i := 1; i < len(slots); i++ {
			if slots[i].tierOrder <= slots[i-1].tierOrder || slots[i].monthly <= slots[i-1].monthly {
				t.Errorf("%s: %s must rank and price above %s", fam.key, slots[i].code, slots[i-1].code)
			}
		}
		basic, plus, pro := slots[1], slots[2], slots[3]
		if plus.code != "PLUS" || plus.monthly != 3000 || plus.tierOrder != 3 || pro.tierOrder != 4 {
			t.Fatalf("%s Plus slot = %+v", fam.key, plus)
		}
		for _, f := range basic.features {
			if !contains(plus.features, f) {
				t.Errorf("%s Plus lacks Basic's %s", fam.key, f)
			}
		}
		for _, f := range plus.features {
			if !contains(pro.features, f) {
				t.Errorf("%s Plus grants %s, which Professional lacks", fam.key, f)
			}
		}
		for _, f := range plusExtraFeatures() {
			if contains(basic.features, f) {
				t.Errorf("%s Basic already has Plus extra %s", fam.key, f)
			}
		}
		for k := range plusLimitOverrides(fam.key) {
			b, _ := limitInt(basic.limits, k)
			p, _ := limitInt(plus.limits, k)
			r, ok := limitInt(pro.limits, k)
			if p <= b || (ok && r != -1 && p > r) {
				t.Errorf("%s %s: Basic %d, Plus %d, Pro %d", fam.key, k, b, p, r)
			}
		}
		// sofain-limited hit Basic's 10 staff; Plus must lift it.
		if s, _ := limitInt(plus.limits, "max_staff"); s < 20 {
			t.Errorf("%s Plus max_staff = %d, want 20", fam.key, s)
		}
		if o, _ := limitInt(plus.limits, "max_outlets"); o != 1 {
			t.Errorf("%s Plus runs one branch, got %d", fam.key, o)
		}
		if isPowerSuiteTier1("POWERSUITE_" + fam.code + "_PLUS") {
			t.Errorf("%s Plus must get Paystack (it is not an entry tier)", fam.key)
		}
	}
	checkLimitKeysInCatalog(t, func(check func(string, map[string]any)) {
		for _, fam := range useCaseFamilies {
			check(fam.key+" plus", plusSuiteLimits(fam.key))
		}
	})
}

// checkLimitKeysInCatalog runs the catalog-linkage check on extra limit maps.
func checkLimitKeysInCatalog(t *testing.T, each func(func(string, map[string]any))) {
	if each == nil {
		return
	}
	each(func(name string, l map[string]any) {
		for k := range l {
			if _, ok := limitServiceTag(k); !ok {
				t.Errorf("%s limit %q is not in the feature catalog", name, k)
			}
		}
	})
}

// Treasury Lite (owner, 2026-12-19) is KES 2,500 with basic books and both gateways, and every
// higher treasury tier keeps everything it has.
func TestTreasuryLite(t *testing.T) {
	lite := treasuryTiers[0]
	if lite.code != "TREASURY_LITE" || lite.monthly != 2500 || lite.tier != treasuryLiteTier {
		t.Fatalf("first treasury tier = %+v", lite)
	}
	feats := treasuryPlanFeatures(treasuryLiteTier)
	for _, f := range []string{"invoice_generation", "payment_collection", "mpesa_integration", "paystack_integration", "contact_management", "etims_integration"} {
		if !contains(feats, f) {
			t.Errorf("Treasury Lite lacks %s", f)
		}
	}
	if contains(feats, "ledger_posting") || contains(feats, "escrow_management") {
		t.Error("Treasury Lite must not carry the accounting module or escrow")
	}
	for i := 1; i < len(treasuryTiers); i++ {
		lower, higher := treasuryPlanFeatures(treasuryTiers[i-1].tier), treasuryPlanFeatures(treasuryTiers[i].tier)
		for _, f := range lower {
			if !contains(higher, f) {
				t.Errorf("%s lacks %s from %s", treasuryTiers[i].code, f, treasuryTiers[i-1].code)
			}
		}
		if treasuryTiers[i].monthly <= treasuryTiers[i-1].monthly {
			t.Errorf("%s must cost more than %s", treasuryTiers[i].code, treasuryTiers[i-1].code)
		}
	}
	checkLimitKeysInCatalog(t, func(check func(string, map[string]any)) {
		check("treasury lite", treasuryPlanLimits(treasuryLiteTier))
	})
}

// Dedicated Platform plans are private, priced 6k/10k/18k/30k, and each holds its treasury tier,
// so Hadia moved off Treasury Growth onto Dedicated Growth loses nothing.
func TestDedicatedPlans(t *testing.T) {
	want := []float64{6000, 10000, 18000, 30000}
	if len(dedicatedTiers) != len(want) {
		t.Fatalf("%d dedicated tiers, want 4", len(dedicatedTiers))
	}
	for i, d := range dedicatedTiers {
		if d.monthly != want[i] || d.tierOrder != i+1 {
			t.Errorf("%s = %+v", d.code, d)
		}
		feats := dedicatedPlanFeatures(d)
		for _, f := range treasuryPlanFeatures(d.treasuryTier) {
			if !contains(feats, f) {
				t.Errorf("%s lacks treasury %s", d.code, f)
			}
		}
		if !contains(feats, "priority_support") {
			t.Errorf("%s lacks priority_support", d.code)
		}
		checkLimitKeysInCatalog(t, func(check func(string, map[string]any)) {
			check(d.code, dedicatedPlanLimits(d))
		})
	}
	if !contains(dedicatedPlanFeatures(dedicatedTiers[1]), "escrow_management") {
		t.Error("Dedicated Growth must hold escrow (Hadia)")
	}
	for _, c := range []string{"priority_support", "premium_support", "audit_trail"} {
		if !isInCatalog(c) {
			t.Errorf("%s is not in the feature catalog", c)
		}
	}
}
