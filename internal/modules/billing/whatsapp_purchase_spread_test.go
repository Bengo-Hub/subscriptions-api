package billing

import (
	"math/rand"
	"testing"
)

var purchaseFloors = SpreadPolicy{Floors: map[string]int64{waS: 20, waA: 20, waM: 50, waU: 20}}

func TestPurchaseSpreadFillsTheEmptyKinds(t *testing.T) {
	cases := []struct {
		name          string
		before, after map[string]int64
		bought        string
		units         int64
	}{
		{"500 order updates on an empty account", map[string]int64{waU: 500},
			map[string]int64{waU: 260, waS: 20, waA: 20, waM: 50}, waU, 500},
		{"a small bundle keeps at least half of what was bought", map[string]int64{waU: 100},
			map[string]int64{waU: 52, waS: 20, waA: 20, waM: 2}, waU, 100},
		{"promotions cost four times as much, so few of them fill the rest", map[string]int64{waM: 100},
			map[string]int64{waM: 85, waS: 20, waA: 20, waU: 20}, waM, 100},
		{"kinds that already have credits are left alone", map[string]int64{waU: 500, waS: 300, waA: 20, waM: 60},
			map[string]int64{waU: 500, waS: 300, waA: 20, waM: 60}, waU, 500},
		{"only what is missing moves", map[string]int64{waU: 500, waS: 15, waA: 40, waM: 48},
			map[string]int64{waU: 487, waS: 20, waA: 40, waM: 50}, waU, 500},
		{"credits spent before the spread are not overdrawn", map[string]int64{waU: 10},
			map[string]int64{waU: 5, waS: 5}, waU, 500},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			moves, err := PlanPurchaseSpread(c.before, c.bought, c.units, purchaseFloors)
			if err != nil {
				t.Fatal(err)
			}
			got := ApplyWhatsAppMoves(c.before, moves)
			for _, k := range []string{waM, waU, waA, waS} {
				if got[k] != c.after[k] {
					t.Errorf("%s: %d, want %d (all: %v)", k, got[k], c.after[k], got)
				}
			}
			if valueOf(got) != valueOf(c.before) {
				t.Errorf("value changed: %s to %s", valueOf(c.before), valueOf(got))
			}
		})
	}
}

func TestPurchaseSpreadKeepsValueAndHalfOnRandomInputs(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	cats := []string{waM, waU, waA, waS}
	for i := 0; i < 2000; i++ {
		bought, units := cats[r.Intn(4)], 1+r.Int63n(1000)
		before := map[string]int64{}
		for _, c := range cats {
			before[c] = r.Int63n(80)
		}
		before[bought] += units
		moves, err := PlanPurchaseSpread(before, bought, units, purchaseFloors)
		if err != nil {
			t.Fatal(err)
		}
		after := ApplyWhatsAppMoves(before, moves)
		if valueOf(after) != valueOf(before) {
			t.Fatalf("case %d: value %s became %s", i, valueOf(before), valueOf(after))
		}
		if before[bought]-after[bought] > units/2 {
			t.Fatalf("case %d: %d of %d bought units moved", i, before[bought]-after[bought], units)
		}
	}
}
