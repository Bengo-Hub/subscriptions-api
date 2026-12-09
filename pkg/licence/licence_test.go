package licence

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func keypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

var base = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

func sample() Claims {
	return Claims{
		ID: "lic-1", TenantID: "t-1", PlanCode: "POWERSUITE_DUKA_LITE", BillingMode: "MONTHLY",
		IssuedAt: base.Unix(), ExpiresAt: base.AddDate(0, 1, 0).Unix(),
		Features: []string{"pos_sales"}, Limits: map[string]int64{"products": 300}, MachineFP: "fp-1",
	}
}

func TestSignVerifyRoundTrip(t *testing.T) {
	pub, priv := keypair(t)
	tok, err := Sign(priv, "k1", sample())
	if err != nil {
		t.Fatal(err)
	}
	c, err := Verify(tok, map[string]ed25519.PublicKey{"k1": pub})
	if err != nil {
		t.Fatal(err)
	}
	if c.PlanCode != "POWERSUITE_DUKA_LITE" || c.Limits["products"] != 300 || !c.HasFeature("pos_sales") {
		t.Fatalf("claims lost in round trip: %+v", c)
	}
}

func TestVerifyRejects(t *testing.T) {
	pub, priv := keypair(t)
	other, _ := keypair(t)
	tok, _ := Sign(priv, "k1", sample())
	parts := strings.Split(tok, ".")

	forged := sample()
	forged.PlanCode = "POWERSUITE_DUKA_GOLD"
	forgedTok, _ := Sign(priv, "k1", forged)
	swapped := parts[0] + "." + strings.Split(forgedTok, ".")[1] + "." + parts[2]

	noneHeader := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","kid":"k1"}`))

	cases := []struct {
		name string
		tok  string
		keys map[string]ed25519.PublicKey
		want error
	}{
		{"wrong key", tok, map[string]ed25519.PublicKey{"k1": other}, ErrBadSignature},
		{"unknown kid", tok, map[string]ed25519.PublicKey{"k2": pub}, ErrUnknownKey},
		{"payload swapped", swapped, map[string]ed25519.PublicKey{"k1": pub}, ErrBadSignature},
		{"alg none", noneHeader + "." + parts[1] + ".", map[string]ed25519.PublicKey{"k1": pub}, ErrAlgorithm},
		{"two segments", parts[0] + "." + parts[1], map[string]ed25519.PublicKey{"k1": pub}, ErrMalformed},
	}
	for _, tc := range cases {
		if _, err := Verify(tc.tok, tc.keys); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestEvaluateStates(t *testing.T) {
	sub := sample()
	perp := sample()
	perp.IsPerpetual, perp.ExpiresAt = true, 0
	perp.MaintenanceUntil = base.AddDate(1, 0, 0).Unix()
	exp := sub.Expires()

	cases := []struct {
		name    string
		in      Input
		want    State
		blocked bool
	}{
		{"none", Input{Now: base}, StateUnactivated, true},
		{"bad signature", Input{VerifyErr: ErrBadSignature, Now: base}, StateTamper, true},
		{"valid", Input{Claims: &sub, MachineFP: "fp-1", Now: base}, StateValid, false},
		{"other machine", Input{Claims: &sub, MachineFP: "fp-2", Now: base}, StateTamper, true},
		{"grace day 3", Input{Claims: &sub, MachineFP: "fp-1", Now: exp.AddDate(0, 0, 3)}, StateGrace, false},
		{"grace over", Input{Claims: &sub, MachineFP: "fp-1", Now: exp.AddDate(0, 0, 8)}, StateExpiredBlocked, true},
		{"clock rolled back", Input{Claims: &sub, MachineFP: "fp-1", Now: base, HighWater: base.Add(time.Hour)}, StateTamper, true},
		{"clock behind newest order", Input{Claims: &sub, MachineFP: "fp-1", Now: base, NewestOrder: base.Add(11 * time.Minute)}, StateTamper, true},
		{"clock within tolerance", Input{Claims: &sub, MachineFP: "fp-1", Now: base, HighWater: base.Add(9 * time.Minute)}, StateValid, false},
		{"perpetual", Input{Claims: &perp, MachineFP: "fp-1", Now: base}, StatePerpetual, false},
		{"perpetual years later", Input{Claims: &perp, MachineFP: "fp-1", Now: base.AddDate(5, 0, 0)}, StateMaintenanceLapsed, false},
		{"perpetual clock rolled back", Input{Claims: &perp, MachineFP: "fp-1", Now: base, HighWater: base.AddDate(0, 1, 0)}, StateTamper, false},
	}
	for _, tc := range cases {
		s := Evaluate(Policy{}, tc.in)
		if s.State != tc.want || s.Blocked != tc.blocked {
			t.Errorf("%s: got %s blocked=%v, want %s blocked=%v", tc.name, s.State, s.Blocked, tc.want, tc.blocked)
		}
	}
}

func TestGraceDaysFromPolicy(t *testing.T) {
	c := sample()
	now := c.Expires().AddDate(0, 0, 10)
	if s := Evaluate(Policy{GraceDays: 14}, Input{Claims: &c, MachineFP: "fp-1", Now: now}); s.State != StateGrace {
		t.Fatalf("policy grace 14 days: got %s", s.State)
	}
	c.GraceDays = 3
	if s := Evaluate(Policy{GraceDays: 14}, Input{Claims: &c, MachineFP: "fp-1", Now: now}); s.State != StateExpiredBlocked {
		t.Fatalf("licence grace wins over policy: got %s", s.State)
	}
}

// A perpetual licence must never reach EXPIRED_BLOCKED, whatever the date.
func TestPerpetualNeverExpires(t *testing.T) {
	c := sample()
	c.IsPerpetual, c.ExpiresAt = true, base.Unix() // a stray expiry must be ignored
	for _, years := range []int{0, 1, 10, 50} {
		s := Evaluate(Policy{}, Input{Claims: &c, MachineFP: "fp-1", Now: base.AddDate(years, 0, 1)})
		if s.State == StateExpiredBlocked || s.Blocked {
			t.Fatalf("perpetual after %d years: %s blocked=%v", years, s.State, s.Blocked)
		}
	}
}

func TestReleaseAllowed(t *testing.T) {
	perp := sample()
	perp.IsPerpetual, perp.MaintenanceUntil = true, base.Unix()
	ps := Evaluate(Policy{}, Input{Claims: &perp, MachineFP: "fp-1", Now: base.AddDate(1, 0, 0)})
	if !ReleaseAllowed(&perp, ps, base.Add(-time.Hour)) || ReleaseAllowed(&perp, ps, base.Add(time.Hour)) {
		t.Fatal("perpetual must take releases up to maintenance end only")
	}
	sub := sample()
	blocked := Evaluate(Policy{}, Input{Claims: &sub, MachineFP: "fp-1", Now: sub.Expires().AddDate(0, 1, 0)})
	if ReleaseAllowed(&sub, blocked, base) {
		t.Fatal("blocked subscription must not update")
	}
}

func TestHighWater(t *testing.T) {
	key := []byte("test-key")
	h := SealHighWater(key, base)
	if got, ok := h.Open(key); !ok || !got.Equal(base) {
		t.Fatalf("open: %v %v", got, ok)
	}
	if h2 := h.Advance(key, base.Add(-time.Hour)); h2.Unix != h.Unix {
		t.Fatal("advance must never move backward")
	}
	if h3 := h.Advance(key, base.Add(time.Hour)); h3.Unix != base.Add(time.Hour).Unix() {
		t.Fatal("advance must move forward")
	}
	h.Unix -= 3600
	if _, ok := h.Open(key); ok {
		t.Fatal("edited mark must fail its MAC")
	}
}
