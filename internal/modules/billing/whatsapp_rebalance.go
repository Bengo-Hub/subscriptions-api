package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/google/uuid"
)

// WhatsApp credits are held per Meta category (whatsapp_categories.go), so a tenant can hold
// credits in one kind while a send in another kind is refused. This file moves KES value between
// the category wallets at the price ratio of whatsapp_categories.json (owner, 2026-12-15, "value
// split + auto"):
//
//   - RebalanceWhatsApp applies a set of moves under one idempotency key (the one-off spread and
//     any later admin rebalance).
//   - Consume, when the target kind is short and ConsumeRequest.AutoConvert is set, converts the
//     smallest amount that covers the send from the fullest other kind, in the same transaction.
//
// Every move is exact: b source credits are worth exactly a destination credits (the price ratio
// in lowest terms), only whole blocks of b move, and what does not make a whole block stays in the
// source. Value is therefore never created or lost. Each move writes two ledger rows, a
// rebalance_out row on the source wallet and a rebalance_in row on the destination wallet; neither
// counts as use, a purchase or a grant in any report.

// Ledger actions of a move between WhatsApp category wallets.
const (
	ledgerRebalanceOut = "rebalance_out"
	ledgerRebalanceIn  = "rebalance_in"
)

// Why credits moved, written to the rows' metadata.reason.
const (
	RebalanceReasonAutoConvert = "auto_convert"
	RebalanceReasonSpread      = "spread"
	RebalanceReasonManual      = "rebalance"
)

// rebalanceRefType is the ref_type of both rows of a move.
const rebalanceRefType = "whatsapp_rebalance"

// WhatsAppMove is one exact move of value between two category wallets.
type WhatsAppMove struct {
	From      string `json:"from"`
	To        string `json:"to"`
	FromUnits int64  `json:"from_units"`
	ToUnits   int64  `json:"to_units"`
	// ValueKES is the value moved, exact to the cent (FromUnits times the source price).
	ValueKES string `json:"value_kes"`
}

// conversionRatio returns a and b such that b credits of from are worth exactly a credits of to,
// in lowest terms.
func conversionRatio(from, to string) (a, b int64, err error) {
	pf, ok := whatsAppPrice(from)
	if !ok {
		return 0, 0, fmt.Errorf("unknown whatsapp category %q", from)
	}
	pt, ok := whatsAppPrice(to)
	if !ok {
		return 0, 0, fmt.Errorf("unknown whatsapp category %q", to)
	}
	r := new(big.Rat).Quo(pf, pt)
	if !r.Num().IsInt64() || !r.Denom().IsInt64() {
		return 0, 0, fmt.Errorf("price ratio of %s to %s is out of range", from, to)
	}
	return r.Num().Int64(), r.Denom().Int64(), nil
}

// whatsAppValue is units of a category in KES, exact.
func whatsAppValue(code string, units int64) *big.Rat {
	p, ok := whatsAppPrice(code)
	if !ok {
		return new(big.Rat)
	}
	return p.Mul(p, new(big.Rat).SetInt64(units))
}

// WhatsAppValueKES is the KES value of units of a category as a two decimal string.
func WhatsAppValueKES(code string, units int64) string {
	return whatsAppValue(code, units).FloatString(2)
}

// totalWhatsAppValue sums the KES value of category balances.
func totalWhatsAppValue(balances map[string]int64) *big.Rat {
	sum := new(big.Rat)
	for code, units := range balances {
		if IsWhatsAppCategory(code) {
			sum.Add(sum, whatsAppValue(code, units))
		}
	}
	return sum
}

// blockMove builds the move of k whole blocks of the from:to ratio.
func blockMove(from, to string, k, a, b int64) WhatsAppMove {
	return WhatsAppMove{From: from, To: to, FromUnits: k * b, ToUnits: k * a, ValueKES: WhatsAppValueKES(from, k*b)}
}

// roundDownMove is the largest exact move that takes at most maxFrom source credits and gives at
// most maxTo destination credits (maxTo < 0 means no limit). ok is false when not even one block
// fits.
func roundDownMove(from, to string, maxFrom, maxTo int64) (WhatsAppMove, bool, error) {
	a, b, err := conversionRatio(from, to)
	if err != nil {
		return WhatsAppMove{}, false, err
	}
	k := maxFrom / b
	if maxTo >= 0 && maxTo/a < k {
		k = maxTo / a
	}
	if k <= 0 {
		return WhatsAppMove{}, false, nil
	}
	return blockMove(from, to, k, a, b), true, nil
}

// planAutoConvert finds the smallest exact moves that give target at least need credits, taking
// from the fullest other category first and only reaching the next one when the fullest cannot
// cover the rest. ok is false, and nothing should move, when all of them together fall short.
func planAutoConvert(target string, need int64, balances map[string]int64) ([]WhatsAppMove, bool, error) {
	if need <= 0 || !IsWhatsAppCategory(target) {
		return nil, false, nil
	}
	others := map[string]int64{}
	for code, units := range balances {
		if code != target && IsWhatsAppCategory(code) {
			others[code] = units
		}
	}
	var moves []WhatsAppMove
	// Fullest (by KES value) first, ties by code so the order is stable.
	for _, src := range sortedByValue(others) {
		a, b, err := conversionRatio(src, target)
		if err != nil {
			return nil, false, err
		}
		k := (need + a - 1) / a
		if most := balances[src] / b; most < k {
			k = most
		}
		if k <= 0 {
			continue
		}
		mv := blockMove(src, target, k, a, b)
		moves = append(moves, mv)
		need -= mv.ToUnits
		if need <= 0 {
			return moves, true, nil
		}
	}
	return nil, false, nil
}

// CanAutoConvert reports whether the other categories' balances could cover need credits of
// target, for a check that must answer like Consume would.
func CanAutoConvert(target string, need int64, balances map[string]int64) bool {
	_, ok, err := planAutoConvert(target, need, balances)
	return ok && err == nil
}

func plural(n int64) string {
	if n == 1 || n == -1 {
		return "1 credit"
	}
	return fmt.Sprintf("%d credits", n)
}

func whatsAppCategoryName(code string) string {
	for _, c := range whatsAppConfig.Categories {
		if c.Code == code {
			return c.Name
		}
	}
	return code
}

// applyWhatsAppMove moves value between two locked wallets and writes both ledger rows. keyBase,
// when set, makes the rows idempotent as keyBase|out and keyBase|in.
func applyWhatsAppMove(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, src, dst *walletRow, mv WhatsAppMove, keyBase, reason string, extra map[string]any) error {
	if mv.FromUnits <= 0 || mv.ToUnits <= 0 {
		return errors.New("a move needs positive units on both sides")
	}
	if src.balance < mv.FromUnits {
		return fmt.Errorf("wallet %s holds %d, cannot move %d", src.tag, src.balance, mv.FromUnits)
	}
	meta := map[string]any{
		"reason": reason, "from": mv.From, "to": mv.To,
		"from_units": mv.FromUnits, "to_units": mv.ToUnits, "value_kes": mv.ValueKES,
	}
	for k, v := range extra {
		meta[k] = v
	}
	if err := applyBalance(ctx, tx, src, -mv.FromUnits, false); err != nil {
		return err
	}
	ok, err := insertLedger(ctx, tx, ledgerRow{
		tenantID: tenantID, wallet: src, action: ledgerRebalanceOut, tokens: -mv.FromUnits, newBalance: src.balance,
		refType: rebalanceRefType, key: legKeyIf(keyBase, "out"), metadata: meta,
		description: fmt.Sprintf("Moved %s to %s (KES %s)", plural(mv.FromUnits), whatsAppCategoryName(mv.To), mv.ValueKES),
	})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("move key %q already used on wallet %s", keyBase, src.tag)
	}
	if err := applyBalance(ctx, tx, dst, mv.ToUnits, false); err != nil {
		return err
	}
	ok, err = insertLedger(ctx, tx, ledgerRow{
		tenantID: tenantID, wallet: dst, action: ledgerRebalanceIn, tokens: mv.ToUnits, newBalance: dst.balance,
		refType: rebalanceRefType, key: legKeyIf(keyBase, "in"), metadata: meta,
		description: fmt.Sprintf("Moved %s from %s (KES %s)", plural(mv.FromUnits), whatsAppCategoryName(mv.From), mv.ValueKES),
	})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("move key %q already used on wallet %s", keyBase, dst.tag)
	}
	return nil
}

// RebalanceRequest moves value between one tenant's WhatsApp category wallets.
type RebalanceRequest struct {
	TenantID uuid.UUID
	// Key is required: a second call with the same key moves nothing and reports Replayed.
	Key    string
	Reason string
	// Plan returns the moves to make from the balances read under the wallet locks, so a plan is
	// always computed from the balances it is applied to. Each move is rounded down to whole
	// blocks of the price ratio; ToUnits is recomputed and the rest stays in the source.
	Plan func(balances map[string]int64) ([]WhatsAppMove, error)
}

// RebalanceResult reports what moved.
type RebalanceResult struct {
	Replayed bool             `json:"replayed,omitempty"`
	Moves    []WhatsAppMove   `json:"moves"`
	Before   map[string]int64 `json:"before"`
	After    map[string]int64 `json:"after"`
	// ValueKES is the tenant's total WhatsApp credit value, the same before and after.
	ValueKES string `json:"value_kes"`
}

// likeEscape escapes LIKE wildcards in s for a pattern with ESCAPE '\'.
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// RebalanceWhatsApp applies the moves of req.Plan in one transaction with every category wallet
// of the tenant locked. Total value is checked to be unchanged before commit.
func (s *TokenWalletService) RebalanceWhatsApp(ctx context.Context, req RebalanceRequest) (RebalanceResult, error) {
	if err := s.requireDB(); err != nil {
		return RebalanceResult{}, err
	}
	if req.Key == "" {
		return RebalanceResult{}, errors.New("a rebalance needs an idempotency key")
	}
	if req.Plan == nil {
		return RebalanceResult{}, errors.New("a rebalance needs a plan")
	}
	reason := nonEmpty(req.Reason, RebalanceReasonManual)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RebalanceResult{}, fmt.Errorf("begin rebalance tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	tags := make([]string, 0, len(whatsAppConfig.Categories))
	for _, c := range whatsAppConfig.Categories {
		tags = append(tags, c.Code)
	}
	wallets, err := s.lockWallets(ctx, tx, req.TenantID, tags)
	if err != nil {
		return RebalanceResult{}, err
	}
	balances := func() map[string]int64 {
		m := make(map[string]int64, len(wallets))
		for tag, w := range wallets {
			m[tag] = w.balance
		}
		return m
	}
	before := balances()
	res := RebalanceResult{Before: before, Moves: []WhatsAppMove{}, ValueKES: totalWhatsAppValue(before).FloatString(2)}

	var done int
	if err := tx.QueryRowContext(ctx, `
		SELECT count(*) FROM api_token_transactions
		WHERE tenant_id = $1 AND service_tag = ANY(string_to_array($2::text, ','))
		  AND idempotency_key LIKE $3 ESCAPE '\'`,
		req.TenantID, strings.Join(tags, ","), likeEscape(req.Key)+"|rebalance|%").Scan(&done); err != nil {
		return RebalanceResult{}, fmt.Errorf("rebalance replay lookup: %w", err)
	}
	if done > 0 {
		res.Replayed, res.After = true, before
		return res, nil
	}

	plan, err := req.Plan(balances())
	if err != nil {
		return RebalanceResult{}, err
	}
	for i, p := range plan {
		src, dst := wallets[p.From], wallets[p.To]
		if src == nil || dst == nil || p.From == p.To {
			return RebalanceResult{}, fmt.Errorf("move %d: %q to %q is not a move between two WhatsApp categories", i, p.From, p.To)
		}
		if p.FromUnits <= 0 {
			continue
		}
		mv, ok, err := roundDownMove(p.From, p.To, p.FromUnits, -1)
		if err != nil {
			return RebalanceResult{}, err
		}
		if !ok {
			continue
		}
		if err := applyWhatsAppMove(ctx, tx, req.TenantID, src, dst, mv, fmt.Sprintf("%s|rebalance|%d", req.Key, i), reason, nil); err != nil {
			return RebalanceResult{}, err
		}
		res.Moves = append(res.Moves, mv)
	}
	res.After = balances()
	if totalWhatsAppValue(before).Cmp(totalWhatsAppValue(res.After)) != 0 {
		return RebalanceResult{}, fmt.Errorf("rebalance changed the total value from KES %s to KES %s",
			totalWhatsAppValue(before).FloatString(2), totalWhatsAppValue(res.After).FloatString(2))
	}
	if err := tx.Commit(); err != nil {
		return RebalanceResult{}, fmt.Errorf("commit rebalance tx: %w", err)
	}
	return res, nil
}
