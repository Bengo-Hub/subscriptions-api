package licence

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"time"
)

// State is where the licence stands on this machine.
type State string

const (
	StateUnactivated       State = "UNACTIVATED"
	StateValid             State = "VALID"
	StateGrace             State = "GRACE"
	StateExpiredBlocked    State = "EXPIRED_BLOCKED"
	StatePerpetual         State = "PERPETUAL"
	StateMaintenanceLapsed State = "MAINTENANCE_LAPSED"
	StateTamper            State = "TAMPER"
)

// Defaults used when Policy leaves a value at zero.
const (
	DefaultGraceDays      = 7
	DefaultClockTolerance = 10 * time.Minute
)

// Policy holds the configurable parts of the evaluation.
type Policy struct {
	// GraceDays applies when the licence itself carries none.
	GraceDays int
	// ClockTolerance is how far the clock may run behind the high-water mark
	// or the newest order before the licence is treated as tampered.
	ClockTolerance time.Duration
}

func (p Policy) graceDays(c *Claims) int {
	if c != nil && c.GraceDays > 0 {
		return c.GraceDays
	}
	if p.GraceDays > 0 {
		return p.GraceDays
	}
	return DefaultGraceDays
}

func (p Policy) tolerance() time.Duration {
	if p.ClockTolerance > 0 {
		return p.ClockTolerance
	}
	return DefaultClockTolerance
}

// Input is what the machine knows when it evaluates the licence.
type Input struct {
	Claims      *Claims // nil when no licence is installed or it failed to verify
	VerifyErr   error   // the error from Verify, if any
	MachineFP   string  // this machine's fingerprint
	Now         time.Time
	HighWater   time.Time // latest trusted time seen (see HighWater)
	NewestOrder time.Time // newest order time in the local database
}

// Status is the result of Evaluate.
type Status struct {
	State State
	// Blocked means only Renew, the read-only export and closing an open
	// drawer or Z-report may run. A perpetual licence is never blocked.
	Blocked bool
	// Reason explains a TAMPER or EXPIRED_BLOCKED state for logs and support.
	Reason string
	// GraceEnds is set in GRACE.
	GraceEnds time.Time
}

// Evaluate works out the licence state. It never touches the network.
func Evaluate(p Policy, in Input) Status {
	if in.VerifyErr != nil {
		// The claims can't be trusted, so perpetual can't be honoured either.
		return Status{State: StateTamper, Blocked: true, Reason: in.VerifyErr.Error()}
	}
	c := in.Claims
	if c == nil {
		return Status{State: StateUnactivated, Blocked: true, Reason: "no licence installed"}
	}
	if c.MachineFP != "" && c.MachineFP != in.MachineFP {
		return Status{State: StateTamper, Blocked: true, Reason: "licence belongs to another machine"}
	}

	now := in.Now.UTC()
	floor := in.HighWater
	if in.NewestOrder.After(floor) {
		floor = in.NewestOrder
	}
	if !floor.IsZero() && now.Before(floor.Add(-p.tolerance())) {
		// Clock rolled back. Going online once clears it. A perpetual
		// licence reports TAMPER but keeps trading.
		return Status{State: StateTamper, Blocked: !c.IsPerpetual, Reason: "system clock is behind the last trusted time"}
	}

	if c.IsPerpetual {
		if m := c.Maintenance(); !m.IsZero() && now.After(m) {
			return Status{State: StateMaintenanceLapsed}
		}
		return Status{State: StatePerpetual}
	}

	exp := c.Expires()
	if exp.IsZero() || !now.After(exp) {
		return Status{State: StateValid}
	}
	graceEnds := exp.AddDate(0, 0, p.graceDays(c))
	if !now.After(graceEnds) {
		return Status{State: StateGrace, GraceEnds: graceEnds}
	}
	return Status{State: StateExpiredBlocked, Blocked: true, Reason: "licence expired and grace has ended"}
}

// ReleaseAllowed reports whether an update published at released may be
// installed. Perpetual licences only take releases from before the end of
// maintenance; subscriptions take any release while they are not blocked.
func ReleaseAllowed(c *Claims, s Status, released time.Time) bool {
	if c == nil || s.State == StateTamper || s.State == StateUnactivated {
		return false
	}
	if c.IsPerpetual {
		m := c.Maintenance()
		return m.IsZero() || !released.After(m)
	}
	return !s.Blocked
}

// HighWater is the latest trusted time, stored with an HMAC so a user can't
// wind it back by editing the file.
type HighWater struct {
	Unix int64  `json:"t"`
	MAC  string `json:"mac"`
}

// SealHighWater returns a HighWater for t signed with key.
func SealHighWater(key []byte, t time.Time) HighWater {
	u := t.UTC().Unix()
	return HighWater{Unix: u, MAC: hwMAC(key, u)}
}

// Open returns the stored time, or ok=false when the MAC doesn't match.
func (h HighWater) Open(key []byte) (time.Time, bool) {
	if !hmac.Equal([]byte(h.MAC), []byte(hwMAC(key, h.Unix))) {
		return time.Time{}, false
	}
	return time.Unix(h.Unix, 0).UTC(), true
}

// Advance moves the mark forward to now and never backward.
func (h HighWater) Advance(key []byte, now time.Time) HighWater {
	if t, ok := h.Open(key); ok && !now.After(t) {
		return h
	}
	return SealHighWater(key, now)
}

func hwMAC(key []byte, u int64) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("cv-licence-hw:" + strconv.FormatInt(u, 10)))
	return hex.EncodeToString(m.Sum(nil))
}
