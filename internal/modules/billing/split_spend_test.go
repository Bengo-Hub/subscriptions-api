package billing

import "testing"

// Decision 240 (owner, 2026-12-05): bought credits pay for media first, so a trial's starter
// credits never pay for paid providers while bought credits are there. Without the flag the
// allowance is spent first, as before.
func TestSplitSpend(t *testing.T) {
	cases := []struct {
		name                 string
		units, quota, bundle int64
		hasQuota, unlimited  bool
		boughtFirst          bool
		q, b, over           int64
	}{
		{"allowance first by default", 3, 15, 150, true, false, false, 3, 0, 0},
		{"bought first", 3, 15, 150, true, false, true, 0, 3, 0},
		{"bought first falls back to the allowance", 10, 15, 4, true, false, true, 6, 4, 0},
		{"default falls back to bought", 20, 15, 150, true, false, false, 15, 5, 0},
		{"neither covers it", 30, 5, 10, true, false, true, 5, 10, 15},
		{"no allowance wallet", 3, 0, 150, false, false, false, 0, 3, 0},
		{"unlimited allowance keeps bought units", 3, 0, 150, true, true, true, 3, 0, 0},
	}
	for _, c := range cases {
		q, b, over := splitSpend(c.units, c.hasQuota, c.quota, c.bundle, c.unlimited, c.boughtFirst)
		if q != c.q || b != c.b || over != c.over {
			t.Errorf("%s: quota %d bundle %d over %d, want %d %d %d", c.name, q, b, over, c.q, c.b, c.over)
		}
	}
}
