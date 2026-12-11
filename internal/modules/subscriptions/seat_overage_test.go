package subscriptions

import (
	"testing"
	"time"
)

func TestNextSeatCountKeepsPeakSinceLastCharge(t *testing.T) {
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	c := nextSeatCount(SeatCount{}, 27, now)
	c = nextSeatCount(c, 30, now)
	c = nextSeatCount(c, 24, now)
	if c.Count != 24 || c.Peak != 30 {
		t.Fatalf("count %d peak %d, want 24 and 30", c.Count, c.Peak)
	}
}

func TestSeatOverageFor(t *testing.T) {
	emp, _ := SeatMetricByName("employees")
	limits := map[string]any{"max_employees": float64(25), "overage_employee_price_per_month": float64(250)}

	o := seatOverageFor(emp, SeatCount{Count: 28, Peak: 30}, limits)
	if o == nil || o.Extra != 5 || o.Included != 25 || o.Total != 1250 {
		t.Fatalf("got %+v, want 5 extra at 250 = 1250", o)
	}
	if seatOverageFor(emp, SeatCount{Count: 25, Peak: 25}, limits) != nil {
		t.Fatal("a peak at the limit must not be charged")
	}
	if seatOverageFor(emp, SeatCount{Peak: 500}, map[string]any{"max_employees": float64(-1), "overage_employee_price_per_month": float64(250)}) != nil {
		t.Fatal("unlimited employees must not be charged")
	}
	if seatOverageFor(emp, SeatCount{Peak: 40}, map[string]any{"max_employees": float64(25)}) != nil {
		t.Fatal("no price means no charge")
	}
	if seatOverageFor(emp, SeatCount{Peak: 40}, map[string]any{"overage_employee_price_per_month": float64(250)}) != nil {
		t.Fatal("a plan without the limit must not be charged")
	}
}

func TestSeatCountsRoundTripThroughMetadata(t *testing.T) {
	meta := map[string]any{"other": "kept"}
	meta = withSeatCounts(meta, map[string]SeatCount{"employees": {Count: 3, Peak: 5}})
	got := seatCounts(meta)
	if got["employees"].Peak != 5 || meta["other"] != "kept" {
		t.Fatalf("round trip lost data: %+v %+v", got, meta)
	}
}
