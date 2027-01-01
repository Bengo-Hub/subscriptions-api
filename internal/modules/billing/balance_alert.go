package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	events "github.com/Bengo-Hub/shared-events"
	"github.com/Bengo-Hub/shared-events/balancealert"
	"github.com/google/uuid"
)

// Low-balance alerts for every metered service in credit_services.go.
//
// A spend through Consume that leaves a tenant at or below the low mark, or at zero, raises the
// central billing.balance.low event (shared-events balancealert), which notifications-api turns
// into an email and a WhatsApp message with a Buy credits button. The level, not the crossing,
// counts: a balance that starts below the mark (a small purchase spread over four WhatsApp kinds)
// never crosses it, and until 1 January 2027 its owner heard nothing before zero. The check, the
// event and the dedupe key are the shared helper's; this file only supplies the numbers the ledger
// knows:
//
//   - remaining is quota plus bundle for a service with a recurring allowance, the bundle
//     otherwise (prepaid-only services such as eTIMS API tokens). WhatsApp kinds that fill each
//     other (auto-convert) are one balance in KES (sharedWhatsAppBalance);
//   - the low mark is billing.low_balance_threshold (default 20%) of the period's total, which
//     is the allowance plus the bundle when the allowance was reset; a service without an
//     allowance uses billing.low_balance_units, else the bundle wallet's own
//     low_balance_threshold. Both keys have a platform default every tenant inherits and an
//     optional tenant override (lowMarksFor);
//   - "once" is per tenant, service, level and month, re-armed by any top-up (lifetime_granted of
//     the wallets that count is the epoch).
//
// The claim and the event are written in the spend's own transaction: the claim is a marker
// on the spend's ledger rows and the event goes to the outbox, so a rolled-back spend raises
// nothing and a committed one raises it exactly once. A new metered service needs only its
// registry entry.

// ConfigLowBalanceThreshold is the ServiceConfig key for the low mark ratio of a service with a
// recurring allowance. The platform row (tenant_id NULL) is the default every tenant inherits; a
// tenant row overrides it for that tenant.
const ConfigLowBalanceThreshold = "billing.low_balance_threshold"

// ConfigLowBalanceUnits is the ServiceConfig key for the low mark, in units, of a service with no
// recurring allowance (bought bundles only, such as WhatsApp credits). Platform row = default,
// tenant row = override; with neither, the wallet's own low_balance_threshold (50) applies.
const ConfigLowBalanceUnits = "billing.low_balance_units"

// ledgerAlertKey is the ledger metadata key that records an alert claim.
const ledgerAlertKey = "balance_alert"

var (
	buyCreditsMu   sync.RWMutex
	buyCreditsBase = "https://pricing.codevertexafrica.com"
)

// SetBuyCreditsBase sets the subscriptions UI base the alert's Buy credits link points at.
func SetBuyCreditsBase(base string) {
	if base = strings.TrimRight(strings.TrimSpace(base), "/"); base != "" {
		buyCreditsMu.Lock()
		buyCreditsBase = base
		buyCreditsMu.Unlock()
	}
}

func buyCreditsURL() string {
	buyCreditsMu.RLock()
	defer buyCreditsMu.RUnlock()
	return buyCreditsBase + "/billing"
}

// LowMarks are the low-balance alert lines that apply to one tenant.
type LowMarks struct {
	// Ratio of the period total, for a service with a recurring allowance.
	Ratio float64
	// Units for a bundle-only service; UnitsSet is false when nothing is configured, so the
	// wallet's own low_balance_threshold applies.
	Units    int64
	UnitsSet bool
}

// ParseLowRatio accepts a ratio strictly between 0 and 1.
func ParseLowRatio(raw string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	return f, err == nil && f > 0 && f < 1
}

// ParseLowUnits accepts a whole number of units from 0 (alert only when empty) up.
func ParseLowUnits(raw string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return n, err == nil && n >= 0
}

// lowMarksCache holds each tenant's resolved marks for a few minutes, so a spend never waits on
// the lookup. It is bounded, and a settings change drops the entry (InvalidateLowMarks).
var lowMarksCache = struct {
	sync.Mutex
	m map[uuid.UUID]cachedLowMarks
}{m: map[uuid.UUID]cachedLowMarks{}}

type cachedLowMarks struct {
	v  LowMarks
	at time.Time
}

const (
	lowMarksTTL     = 5 * time.Minute
	lowMarksMaxKeys = 10000
)

// InvalidateLowMarks drops the cached marks of one tenant, or of every tenant when tenantID is nil
// (a platform default changed). Other replicas pick a change up within lowMarksTTL.
func InvalidateLowMarks(tenantID *uuid.UUID) {
	lowMarksCache.Lock()
	defer lowMarksCache.Unlock()
	if tenantID == nil {
		lowMarksCache.m = map[uuid.UUID]cachedLowMarks{}
		return
	}
	delete(lowMarksCache.m, *tenantID)
}

// lowMarksFor resolves the tenant's marks: the tenant's own rows override the platform rows,
// which override the built-in defaults. One indexed query, cached per tenant.
func (s *TokenWalletService) lowMarksFor(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID) LowMarks {
	now := time.Now()
	lowMarksCache.Lock()
	if c, ok := lowMarksCache.m[tenantID]; ok && now.Sub(c.at) < lowMarksTTL {
		lowMarksCache.Unlock()
		return c.v
	}
	lowMarksCache.Unlock()

	marks := LowMarks{Ratio: balancealert.DefaultLowRatio}
	rows, err := tx.QueryContext(ctx, `
		SELECT config_key, config_value, tenant_id IS NOT NULL FROM service_configs
		WHERE config_key IN ($1, $2) AND (tenant_id IS NULL OR tenant_id = $3)
		ORDER BY (tenant_id IS NOT NULL)`, ConfigLowBalanceThreshold, ConfigLowBalanceUnits, tenantID)
	if err != nil {
		return marks // the defaults; an alert line must never fail a spend
	}
	for rows.Next() {
		var key, raw string
		var own bool
		if rows.Scan(&key, &raw, &own) != nil {
			continue
		}
		switch key {
		case ConfigLowBalanceThreshold:
			if f, ok := ParseLowRatio(raw); ok {
				marks.Ratio = f
			}
		case ConfigLowBalanceUnits:
			if n, ok := ParseLowUnits(raw); ok {
				marks.Units, marks.UnitsSet = n, true
			}
		}
	}
	_ = rows.Close()

	lowMarksCache.Lock()
	if len(lowMarksCache.m) >= lowMarksMaxKeys {
		for k, c := range lowMarksCache.m {
			if now.Sub(c.at) >= lowMarksTTL {
				delete(lowMarksCache.m, k)
			}
		}
		if len(lowMarksCache.m) >= lowMarksMaxKeys {
			lowMarksCache.m = map[uuid.UUID]cachedLowMarks{}
		}
	}
	lowMarksCache.m[tenantID] = cachedLowMarks{v: marks, at: now}
	lowMarksCache.Unlock()
	return marks
}

// alertBalance is what a spend leaves, as its owner sees it.
type alertBalance struct {
	resource, label, unit string
	after                 float64
	// bought is the credits ever bought for the wallets that count.
	bought int64
	// tags are the wallets whose ledger rows can hold an earlier claim.
	tags []string
}

// serviceBalance is the balance of one service: its allowance plus its bundle.
func serviceBalance(spec MeteredService, bundle, quota *walletRow, spent int64) alertBalance {
	label := spec.Label
	if label == "" {
		label = spec.Code
	}
	return alertBalance{resource: spec.Code, label: label, unit: spec.unit(),
		after: float64(bundle.balance + balanceOf(quota) - spent), bought: bundle.lifetime,
		tags: []string{spec.BundleTag, nonEmpty(spec.QuotaTag, spec.BundleTag)}}
}

// sharedWhatsAppBalance is every WhatsApp kind together, in KES: with auto-convert they fill each
// other and a send stops only when all are used up, so the owner has one balance and gets one
// warning. The low mark in credits reads as KES here, one message at the lowest price.
func sharedWhatsAppBalance(spec MeteredService, wallets map[string]*walletRow, quota *walletRow, fromQuota, fromBundle int64) alertBalance {
	b := alertBalance{resource: GroupWhatsApp, label: "WhatsApp credits", unit: "KES", tags: []string{spec.BundleTag}}
	left := map[string]int64{}
	for tag, w := range wallets {
		if w == nil || !IsWhatsAppCategory(tag) {
			continue
		}
		left[tag] = w.balance
		b.bought += w.lifetime
		b.tags = append(b.tags, tag)
	}
	left[spec.BundleTag] -= fromBundle
	b.after, _ = totalWhatsAppValue(left).Float64()
	b.after += float64(balanceOf(quota) - fromQuota)
	if quota != nil {
		b.tags = append(b.tags, quota.tag)
	}
	return b
}

// periodTotal is the allowance plus the bundle recorded when the allowance was last reset
// (SetQuota), or 0 when the service has no allowance this period. The WhatsApp allowance belongs to
// retired plan tiers: at zero its reset row still records one kind's leftover, which says nothing
// about what is low.
func periodTotal(ctx context.Context, tx *sql.Tx, quota *walletRow) (int64, error) {
	if quota == nil {
		return 0, nil
	}
	var (
		target int64
		meta   []byte
	)
	err := tx.QueryRowContext(ctx, `
		SELECT new_balance, COALESCE(metadata, '{}'::jsonb) FROM api_token_transactions
		WHERE wallet_id = $1 AND ref_type = 'quota_reset'
		ORDER BY created_at DESC LIMIT 1`, quota.id).Scan(&target, &meta)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read period total: %w", err)
	}
	if target == 0 && quota.tag == whatsAppQuotaTag {
		return 0, nil
	}
	var m struct {
		PeriodTotal int64 `json:"period_total"`
	}
	_ = json.Unmarshal(meta, &m)
	if m.PeriodTotal > 0 {
		return m.PeriodTotal, nil
	}
	return target, nil
}

// balanceAlertFor raises the alert for a spend that leaves b, inside tx. It returns the claim key to
// stamp on the spend's ledger rows, or "" when the balance is above the mark or the alert was already
// raised this period.
func (s *TokenWalletService) balanceAlertFor(ctx context.Context, tx *sql.Tx, req ConsumeRequest, bundle, quota *walletRow, b alertBalance) (string, error) {
	marks := s.lowMarksFor(ctx, tx, req.TenantID)
	mark := float64(bundle.lowThreshold)
	if marks.UnitsSet {
		mark = float64(marks.Units)
	}
	total, err := periodTotal(ctx, tx, quota)
	if err != nil {
		return "", err
	}
	if total > 0 {
		mark = balancealert.LowMark(float64(total), marks.Ratio)
	}
	level, low := balancealert.LevelOf(b.after, mark)
	if !low {
		return "", nil
	}
	a := balancealert.Alert{
		Scope: balancealert.ScopeTenant, TenantID: req.TenantID.String(), Resource: b.resource, ResourceLabel: b.label,
		Level: level, Remaining: max(b.after, 0), Unit: b.unit, Threshold: mark,
		Period: time.Now().UTC().Format("2006-01"), BuyURL: buyCreditsURL(), OccurredAt: time.Now().UTC(),
		Epoch: strconv.FormatInt(b.bought, 10),
	}
	key := a.DedupeKey()
	claim := func(ctx context.Context, key string, _ time.Duration) bool {
		var n int
		err := tx.QueryRowContext(ctx, `
			SELECT count(*) FROM api_token_transactions
			WHERE tenant_id = $1 AND service_tag = ANY(string_to_array($2::text, ',')) AND created_at >= date_trunc('month', now())
			  AND metadata->>'`+ledgerAlertKey+`' = $3`,
			req.TenantID, strings.Join(b.tags, ","), key).Scan(&n)
		return err == nil && n == 0
	}
	sent, err := balancealert.Notify(ctx, claim, 0, a, func(ctx context.Context, evt *events.Event) error {
		return insertOutboxEvent(ctx, tx, evt)
	})
	if err != nil || !sent {
		return "", err
	}
	return key, nil
}

// insertOutboxEvent writes the full shared-events envelope to the outbox inside tx; the
// poller publishes it to the event's own subject.
func insertOutboxEvent(ctx context.Context, tx *sql.Tx, evt *events.Event) error {
	env, err := evt.ToJSON()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO outbox_events (id, tenant_id, aggregate_type, aggregate_id, event_type, payload, status, attempts, created_at)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, 'PENDING', 0, now())`,
		evt.ID, evt.TenantID, evt.AggregateType, evt.AggregateID, evt.EventType, string(env)); err != nil {
		return fmt.Errorf("write %s to the outbox: %w", evt.Subject(), err)
	}
	return nil
}

// unit names what the service counts, for the alert text.
func (s MeteredService) unit() string {
	if s.Unit != "" {
		return s.Unit
	}
	return "units"
}
