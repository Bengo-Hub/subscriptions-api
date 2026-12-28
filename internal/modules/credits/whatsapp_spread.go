package credits

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/subscription-service/internal/modules/billing"
)

// The one-off WhatsApp spread (owner, 2026-12-15): tenants bought credits in one category while
// sends in the others were refused. Per tenant, the total KES value of its WhatsApp credits is
// split again by recent use, with floors first (replies, sign-in codes, enough promotions for a
// broadcast), through billing.PlanWhatsAppSpread and TokenWalletService.RebalanceWhatsApp. The
// dry run (the default) only reads and returns the plan; apply writes the moves under one key per
// tenant, so running it again moves nothing twice.

// Spread defaults.
const (
	DefaultSpreadDays           = 90
	DefaultSpreadServiceFloor   = 20
	DefaultSpreadAuthFloor      = 20
	DefaultSpreadMarketingFloor = 50
	// DefaultSpreadUtilityFloor applies to a purchase only: the one-off spread was made when
	// every tenant already held order updates.
	DefaultSpreadUtilityFloor = 20
	DefaultSpreadKey          = "whatsapp-spread-2026-12"
	maxSpreadDays             = 366
)

// SpreadParams are the inputs of SpreadWhatsApp. Zero values take the defaults.
type SpreadParams struct {
	// TenantID limits the run to one tenant; uuid.Nil means every tenant holding WhatsApp credits.
	TenantID uuid.UUID `json:"tenant_id"`
	// Apply writes the moves; false (the default) is a dry run that writes nothing.
	Apply bool   `json:"apply"`
	Key   string `json:"key"`
	Days  int    `json:"days"`
	// Floors in credits. Promotions keep the larger of MarketingFloor and the busiest single day
	// of promotions in the window, so the next broadcast can go out.
	ServiceFloor   int64 `json:"service_floor"`
	AuthFloor      int64 `json:"authentication_floor"`
	MarketingFloor int64 `json:"marketing_floor"`
}

func (p *SpreadParams) defaults() error {
	if p.Days == 0 {
		p.Days = DefaultSpreadDays
	}
	if p.Days < 1 || p.Days > maxSpreadDays {
		return fmt.Errorf("%w: days must be 1 to %d", ErrInvalidAdminQuery, maxSpreadDays)
	}
	if p.ServiceFloor == 0 {
		p.ServiceFloor = DefaultSpreadServiceFloor
	}
	if p.AuthFloor == 0 {
		p.AuthFloor = DefaultSpreadAuthFloor
	}
	if p.MarketingFloor == 0 {
		p.MarketingFloor = DefaultSpreadMarketingFloor
	}
	if p.ServiceFloor < 0 || p.AuthFloor < 0 || p.MarketingFloor < 0 {
		return fmt.Errorf("%w: floors cannot be negative", ErrInvalidAdminQuery)
	}
	p.Key = strings.TrimSpace(p.Key)
	if p.Key == "" {
		p.Key = DefaultSpreadKey
	}
	return nil
}

// SpreadTenantPlan is one tenant's plan and, when applied, its outcome.
type SpreadTenantPlan struct {
	TenantID uuid.UUID        `json:"tenant_id"`
	Slug     string           `json:"slug"`
	Name     string           `json:"name"`
	Before   map[string]int64 `json:"before"`
	Used     map[string]int64 `json:"used"`
	// MarketingPeakDay is the most promotions sent on one day in the window.
	MarketingPeakDay int64                  `json:"marketing_peak_day"`
	Floors           map[string]int64       `json:"floors"`
	Target           map[string]int64       `json:"target"`
	After            map[string]int64       `json:"after"`
	Moves            []billing.WhatsAppMove `json:"moves"`
	// ValueKES is the total value, the same before and after.
	ValueKES string `json:"value_kes"`
	Applied  bool   `json:"applied"`
	Replayed bool   `json:"replayed,omitempty"`
	Error    string `json:"error,omitempty"`
}

// SpreadReport is the answer of SpreadWhatsApp.
type SpreadReport struct {
	DryRun  bool               `json:"dry_run"`
	Key     string             `json:"key"`
	Days    int                `json:"days"`
	Since   time.Time          `json:"since"`
	Tenants []SpreadTenantPlan `json:"tenants"`
}

// SpreadWhatsApp plans (and with Apply, makes) the spread for one or every tenant holding
// WhatsApp credits.
func (s *Service) SpreadWhatsApp(ctx context.Context, p SpreadParams) (SpreadReport, error) {
	if err := p.defaults(); err != nil {
		return SpreadReport{}, err
	}
	db := s.wallets.DB()
	if db == nil {
		return SpreadReport{}, errors.New("credit ledger database not configured")
	}
	var tags []string
	for _, c := range billing.WhatsAppCategories() {
		tags = append(tags, c.Code)
	}
	tagList := strings.Join(tags, ",")
	since := time.Now().UTC().AddDate(0, 0, -p.Days)
	rep := SpreadReport{DryRun: !p.Apply, Key: p.Key, Days: p.Days, Since: since, Tenants: []SpreadTenantPlan{}}

	rows, err := db.QueryContext(ctx, `
		SELECT w.tenant_id, COALESCE(t.slug, ''), COALESCE(t.name, ''), w.service_tag, w.balance
		FROM api_token_wallets w
		LEFT JOIN tenants t ON t.id = w.tenant_id
		WHERE w.service_tag = ANY(string_to_array($1::text, ','))
		  AND ($2::uuid = '00000000-0000-0000-0000-000000000000'::uuid OR w.tenant_id = $2::uuid)
		ORDER BY t.slug, w.tenant_id, w.service_tag`, tagList, p.TenantID)
	if err != nil {
		return SpreadReport{}, fmt.Errorf("spread balances: %w", err)
	}
	index := map[uuid.UUID]int{}
	for rows.Next() {
		var (
			id         uuid.UUID
			slug, name string
			tag        string
			bal        int64
		)
		if err := rows.Scan(&id, &slug, &name, &tag, &bal); err != nil {
			rows.Close()
			return SpreadReport{}, fmt.Errorf("spread balances scan: %w", err)
		}
		i, ok := index[id]
		if !ok {
			i = len(rep.Tenants)
			index[id] = i
			rep.Tenants = append(rep.Tenants, SpreadTenantPlan{TenantID: id, Slug: slug, Name: name,
				Before: map[string]int64{}, Used: map[string]int64{}})
		}
		rep.Tenants[i].Before[tag] = bal
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return SpreadReport{}, fmt.Errorf("spread balances rows: %w", err)
	}

	used, err := db.QueryContext(ctx, `
		SELECT tenant_id, service_tag,
			GREATEST(0, COALESCE(SUM(CASE WHEN action IN ('deduction', 'overage', 'refund') THEN -tokens ELSE 0 END), 0))::bigint
		FROM api_token_transactions
		WHERE service_tag = ANY(string_to_array($1::text, ',')) AND created_at >= $2
		  AND ($3::uuid = '00000000-0000-0000-0000-000000000000'::uuid OR tenant_id = $3::uuid)
		GROUP BY tenant_id, service_tag`, tagList, since, p.TenantID)
	if err != nil {
		return SpreadReport{}, fmt.Errorf("spread usage: %w", err)
	}
	for used.Next() {
		var (
			id  uuid.UUID
			tag string
			n   int64
		)
		if err := used.Scan(&id, &tag, &n); err != nil {
			used.Close()
			return SpreadReport{}, fmt.Errorf("spread usage scan: %w", err)
		}
		if i, ok := index[id]; ok {
			rep.Tenants[i].Used[tag] = n
		}
	}
	used.Close()
	// A read cut short would plan from partial use, so it stops the run.
	if err := used.Err(); err != nil {
		return SpreadReport{}, fmt.Errorf("spread usage rows: %w", err)
	}

	peak, err := db.QueryContext(ctx, `
		SELECT tenant_id, MAX(n)::bigint FROM (
			SELECT tenant_id, date_trunc('day', created_at) AS d, SUM(-tokens) AS n
			FROM api_token_transactions
			WHERE service_tag = $1 AND action IN ('deduction', 'overage') AND created_at >= $2
			  AND ($3::uuid = '00000000-0000-0000-0000-000000000000'::uuid OR tenant_id = $3::uuid)
			GROUP BY tenant_id, d) x
		GROUP BY tenant_id`, billing.ServiceWhatsAppMarketing, since, p.TenantID)
	if err != nil {
		return SpreadReport{}, fmt.Errorf("spread marketing peak: %w", err)
	}
	for peak.Next() {
		var (
			id uuid.UUID
			n  int64
		)
		if err := peak.Scan(&id, &n); err != nil {
			peak.Close()
			return SpreadReport{}, fmt.Errorf("spread marketing peak scan: %w", err)
		}
		if i, ok := index[id]; ok {
			rep.Tenants[i].MarketingPeakDay = n
		}
	}
	peak.Close()
	if err := peak.Err(); err != nil {
		return SpreadReport{}, fmt.Errorf("spread marketing peak rows: %w", err)
	}

	kept := rep.Tenants[:0]
	for _, t := range rep.Tenants {
		if billing.WhatsAppTotalValueKES(t.Before) == "0.00" {
			continue // nothing to spread
		}
		marketing := p.MarketingFloor
		if t.MarketingPeakDay > marketing {
			marketing = t.MarketingPeakDay
		}
		t.Floors = map[string]int64{
			billing.ServiceWhatsAppService:        p.ServiceFloor,
			billing.ServiceWhatsAppAuthentication: p.AuthFloor,
			billing.ServiceWhatsAppMarketing:      marketing,
		}
		policy := billing.SpreadPolicy{Floors: t.Floors}
		t.ValueKES = billing.WhatsAppTotalValueKES(t.Before)
		moves, target, err := billing.PlanWhatsAppSpread(t.Before, t.Used, policy)
		if err != nil {
			t.Error = err.Error()
			kept = append(kept, t)
			continue
		}
		t.Moves, t.Target = moves, target
		if t.Moves == nil {
			t.Moves = []billing.WhatsAppMove{}
		}
		t.After = billing.ApplyWhatsAppMoves(t.Before, moves)

		if p.Apply {
			usedNow := t.Used
			res, err := s.wallets.RebalanceWhatsApp(ctx, billing.RebalanceRequest{
				TenantID: t.TenantID, Key: p.Key + ":" + t.TenantID.String(), Reason: billing.RebalanceReasonSpread,
				// Planned again on the locked balances, so a send between the read and the
				// write cannot make a move overdraw a wallet.
				Plan: func(bal map[string]int64) ([]billing.WhatsAppMove, error) {
					mv, tgt, err := billing.PlanWhatsAppSpread(bal, usedNow, policy)
					t.Target = tgt
					return mv, err
				},
			})
			if err != nil {
				t.Error = err.Error()
			} else {
				t.Applied, t.Replayed = !res.Replayed, res.Replayed
				t.Before, t.After, t.Moves, t.ValueKES = res.Before, res.After, res.Moves, res.ValueKES
			}
		}
		kept = append(kept, t)
	}
	rep.Tenants = kept
	return rep, nil
}
