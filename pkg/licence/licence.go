// Package licence signs and verifies the offline edition's licence: a compact
// Ed25519 JWS. subscriptions-api issues it and the edge subs-shim verifies it
// with the network unplugged. The algorithm is fixed in code (EdDSA only, never
// read from the header), and the header's kid selects the public key.
package licence

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const alg = "EdDSA"

// Errors returned by Verify. Any of them puts the licence in the TAMPER state.
var (
	ErrMalformed    = errors.New("licence: malformed token")
	ErrAlgorithm    = errors.New("licence: unsupported algorithm")
	ErrUnknownKey   = errors.New("licence: unknown key id")
	ErrBadSignature = errors.New("licence: bad signature")
)

// Claims are the licence contents. Times are Unix seconds so the token stays
// stable across languages and time zones.
type Claims struct {
	ID               string           `json:"jti"`
	TenantID         string           `json:"tenant_id"`
	TenantSlug       string           `json:"tenant_slug,omitempty"`
	PlanCode         string           `json:"plan"`
	BillingMode      string           `json:"billing_mode"`
	IsPerpetual      bool             `json:"is_perpetual"`
	IssuedAt         int64            `json:"iat"`
	ExpiresAt        int64            `json:"expires_at,omitempty"`
	GraceDays        int              `json:"grace_days"`
	MaintenanceUntil int64            `json:"maintenance_until,omitempty"`
	RefreshAfter     int64            `json:"refresh_after,omitempty"`
	Features         []string         `json:"features,omitempty"`
	Limits           map[string]int64 `json:"limits,omitempty"`
	ServiceTags      []string         `json:"service_tags,omitempty"`
	MachineFP        string           `json:"machine_fp"`
}

type header struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
	Kid string `json:"kid"`
}

var b64 = base64.RawURLEncoding

// Sign returns the compact JWS for claims, signed with key under kid.
func Sign(key ed25519.PrivateKey, kid string, c Claims) (string, error) {
	if len(key) != ed25519.PrivateKeySize {
		return "", errors.New("licence: invalid private key")
	}
	if kid == "" {
		return "", errors.New("licence: kid is required")
	}
	h, err := json.Marshal(header{Alg: alg, Typ: "JWT", Kid: kid})
	if err != nil {
		return "", err
	}
	p, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	signing := b64.EncodeToString(h) + "." + b64.EncodeToString(p)
	sig := ed25519.Sign(key, []byte(signing))
	return signing + "." + b64.EncodeToString(sig), nil
}

// Verify checks token against the public key its kid names and returns the
// claims. It does not judge expiry: Evaluate does that, so an expired but
// genuine licence still yields its claims for the Renew screen.
func Verify(token string, keys map[string]ed25519.PublicKey) (*Claims, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return nil, ErrMalformed
	}
	hb, err := b64.DecodeString(parts[0])
	if err != nil {
		return nil, ErrMalformed
	}
	var h header
	if err := json.Unmarshal(hb, &h); err != nil {
		return nil, ErrMalformed
	}
	if h.Alg != alg {
		return nil, ErrAlgorithm
	}
	pub, ok := keys[h.Kid]
	if !ok || len(pub) != ed25519.PublicKeySize {
		return nil, ErrUnknownKey
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil {
		return nil, ErrMalformed
	}
	if !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		return nil, ErrBadSignature
	}
	pb, err := b64.DecodeString(parts[1])
	if err != nil {
		return nil, ErrMalformed
	}
	var c Claims
	if err := json.Unmarshal(pb, &c); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	return &c, nil
}

// Expires returns the expiry as a time, zero when the licence has none.
func (c *Claims) Expires() time.Time { return unix(c.ExpiresAt) }

// Maintenance returns the end of maintenance, zero when unset.
func (c *Claims) Maintenance() time.Time { return unix(c.MaintenanceUntil) }

// HasFeature reports whether the licence grants code.
func (c *Claims) HasFeature(code string) bool {
	for _, f := range c.Features {
		if f == code {
			return true
		}
	}
	return false
}

func unix(s int64) time.Time {
	if s <= 0 {
		return time.Time{}
	}
	return time.Unix(s, 0).UTC()
}
