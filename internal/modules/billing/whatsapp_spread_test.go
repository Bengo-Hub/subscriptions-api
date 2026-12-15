package billing

import (
	"math/rand"
	"testing"
)

const (
	waM = ServiceWhatsAppMarketing      // KES 4
	waU = ServiceWhatsAppUtility        // KES 1
	waA = ServiceWhatsAppAuthentication // KES 1
	waS = ServiceWhatsAppService        // KES 1
)

func TestConversionRatioFollowsCategoryPrices(t *testing.T) {
	if a, b, err := conversionRatio(waM, waU); err != nil || a != 4 || b != 1 {
		t.Fatalf("marketing to utility: %d:%d %v", a, b, err)
	}
	if a, b, err := conversionRatio(waU, waM); err != nil || a != 1 || b != 4 {
		t.Fatalf("utility to marketing: %d:%d %v", a, b, err)
	}
	if _, _, err := conversionRatio(waU, "sms"); err == nil {
		t.Fatal("a non WhatsApp wallet must be refused")
	}
}

// Rounding is down on the destination and the remainder stays in the source.
func TestRoundDownMoveLeavesRemainderInSource(t *testing.T) {
	mv, ok, err := roundDownMove(waU, waM, 7, -1)
	if err != nil || !ok || mv.FromUnits != 4 || mv.ToUnits != 1 || mv.ValueKES != "4.00" {
		t.Fatalf("7 utility to marketing: %+v %v %v", mv, ok, err)
	}
	if _, ok, _ := roundDownMove(waU, waM, 3, -1); ok {
		t.Fatal("3 utility credits do not make one promotion credit")
	}
	mv, ok, _ = roundDownMove(waM, waU, 10, 9)
	if !ok || mv.FromUnits != 2 || mv.ToUnits != 8 {
		t.Fatalf("capped at 9 utility credits: %+v", mv)
	}
}

func TestPlanAutoConvertTakesMinimalFromFullest(t *testing.T) {
	// Marketing holds KES 8, utility KES 5: marketing is fuller, so one promotion credit pays a reply.
	moves, ok, err := planAutoConvert(waS, 1, map[string]int64{waM: 2, waU: 5, waS: 0})
	if err != nil || !ok || len(moves) != 1 || moves[0].From != waM || moves[0].FromUnits != 1 || moves[0].ToUnits != 4 {
		t.Fatalf("moves %+v ok %v err %v", moves, ok, err)
	}
	// Two promotion credits need 8 utility credits; only 5 exist and nothing else holds value.
	if moves, ok, _ := planAutoConvert(waM, 2, map[string]int64{waU: 5}); ok || moves != nil {
		t.Fatalf("no source must plan nothing: %+v", moves)
	}
	// The fullest is not enough alone, so the next one adds the rest.
	moves, ok, _ = planAutoConvert(waM, 2, map[string]int64{waU: 5, waA: 4})
	if !ok || len(moves) != 2 || moves[0].From != waU || moves[1].From != waA {
		t.Fatalf("two sources: %+v %v", moves, ok)
	}
}

func valueOf(bal map[string]int64) string { return WhatsAppTotalValueKES(bal) }

func TestSpreadUrbanLoftShapeKeepsValueAndFloors(t *testing.T) {
	before := map[string]int64{waM: 0, waU: 485, waA: 0, waS: 0}
	used := map[string]int64{waU: 120, waS: 30, waM: 50}
	pol := SpreadPolicy{Floors: map[string]int64{waS: 20, waA: 20, waM: 50}}
	moves, target, err := PlanWhatsAppSpread(before, used, pol)
	if err != nil {
		t.Fatal(err)
	}
	after := ApplyWhatsAppMoves(before, moves)
	if valueOf(after) != valueOf(before) || valueOf(before) != "485.00" {
		t.Fatalf("value changed: %s to %s", valueOf(before), valueOf(after))
	}
	if after[waS] < 20 || after[waA] < 20 || after[waM] < 50 {
		t.Fatalf("floors not kept: %+v", after)
	}
	// A category that received credits never gets more than its target (rounded down).
	for c, n := range after {
		if n < 0 || (n > before[c] && n > target[c]) {
			t.Fatalf("%s: %d against target %d", c, n, target[c])
		}
	}
}

func TestSpreadWithoutUseKeepsTheRestWhereItIs(t *testing.T) {
	before := map[string]int64{waM: 485}
	moves, _, err := PlanWhatsAppSpread(before, nil, SpreadPolicy{Floors: map[string]int64{waS: 20, waA: 20, waM: 50}})
	if err != nil {
		t.Fatal(err)
	}
	after := ApplyWhatsAppMoves(before, moves)
	if after[waS] != 20 || after[waA] != 20 || after[waM] != 475 || after[waU] != 0 {
		t.Fatalf("after %+v", after)
	}
	if valueOf(after) != "1940.00" {
		t.Fatalf("value %s", valueOf(after))
	}
}

// Value is preserved exactly and no wallet goes negative, whatever the balances and use.
func TestSpreadPreservesValueOnRandomInputs(t *testing.T) {
	r := rand.New(rand.NewSource(42))
	cats := []string{waM, waU, waA, waS}
	for i := 0; i < 2000; i++ {
		before, used := map[string]int64{}, map[string]int64{}
		for _, c := range cats {
			if r.Intn(3) > 0 {
				before[c] = r.Int63n(2000)
			}
			if r.Intn(2) == 0 {
				used[c] = r.Int63n(500)
			}
		}
		pol := SpreadPolicy{Floors: map[string]int64{waS: r.Int63n(40), waA: r.Int63n(40), waM: r.Int63n(100)}}
		moves, _, err := PlanWhatsAppSpread(before, used, pol)
		if err != nil {
			t.Fatal(err)
		}
		after := ApplyWhatsAppMoves(before, moves)
		if valueOf(after) != valueOf(before) {
			t.Fatalf("case %d: value %s became %s (%+v to %+v)", i, valueOf(before), valueOf(after), before, after)
		}
		for c, n := range after {
			if n < 0 {
				t.Fatalf("case %d: %s negative %d", i, c, n)
			}
		}
		for _, m := range moves {
			if whatsAppValue(m.From, m.FromUnits).Cmp(whatsAppValue(m.To, m.ToUnits)) != 0 {
				t.Fatalf("case %d: inexact move %+v", i, m)
			}
		}
	}
}
