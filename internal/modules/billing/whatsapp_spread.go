package billing

import (
	"math/big"
	"sort"
)

// SpreadPolicy says how PlanWhatsAppSpread divides a tenant's WhatsApp credit value between the
// category wallets (owner, 2026-12-15): floors first, in FloorOrder, while value lasts; the rest
// by each category's share of recent use (in KES). A tenant with no recent use keeps the rest in
// proportion to what each category holds now.
type SpreadPolicy struct {
	// Floors are credits per category reserved first, e.g. 20 replies and 20 sign-in codes, and
	// enough promotions for one broadcast.
	Floors map[string]int64
	// FloorOrder is who gets a floor first when the value cannot cover them all.
	FloorOrder []string
}

// DefaultSpreadFloorOrder: replies and sign-in codes first (a customer is waiting), then
// promotions, then order updates.
var DefaultSpreadFloorOrder = []string{
	ServiceWhatsAppService, ServiceWhatsAppAuthentication, ServiceWhatsAppMarketing, ServiceWhatsAppUtility,
}

// PlanWhatsAppSpread returns the exact moves that bring balances to the policy's split, and the
// target credits per category. Targets are rounded down to whole credits and moves to whole
// blocks of the price ratio, so what cannot move exactly stays where it is: the total value
// never changes. used is credits spent per category in the look-back window.
func PlanWhatsAppSpread(balances, used map[string]int64, pol SpreadPolicy) ([]WhatsAppMove, map[string]int64, error) {
	cats := make([]string, 0, len(whatsAppConfig.Categories))
	for _, c := range whatsAppConfig.Categories {
		cats = append(cats, c.Code)
	}
	remaining := totalWhatsAppValue(balances)
	target := make(map[string]*big.Rat, len(cats))
	for _, c := range cats {
		target[c] = new(big.Rat)
	}

	order := pol.FloorOrder
	if len(order) == 0 {
		order = DefaultSpreadFloorOrder
	}
	for _, c := range order {
		if _, ok := target[c]; !ok || pol.Floors[c] <= 0 || remaining.Sign() <= 0 {
			continue
		}
		take := whatsAppValue(c, pol.Floors[c])
		if take.Cmp(remaining) > 0 {
			take = new(big.Rat).Set(remaining)
		}
		target[c].Add(target[c], take)
		remaining.Sub(remaining, take)
	}

	if remaining.Sign() > 0 {
		weights := make(map[string]*big.Rat, len(cats))
		sum := new(big.Rat)
		for _, c := range cats {
			if used[c] > 0 {
				weights[c] = whatsAppValue(c, used[c])
				sum.Add(sum, weights[c])
			}
		}
		if sum.Sign() == 0 {
			for _, c := range cats {
				if balances[c] > 0 {
					weights[c] = whatsAppValue(c, balances[c])
					sum.Add(sum, weights[c])
				}
			}
		}
		if sum.Sign() > 0 {
			for c, w := range weights {
				share := new(big.Rat).Mul(remaining, w)
				target[c].Add(target[c], share.Quo(share, sum))
			}
		}
	}

	targetUnits := make(map[string]int64, len(cats))
	surplus := map[string]int64{}
	deficit := map[string]int64{}
	for _, c := range cats {
		p, _ := whatsAppPrice(c)
		q := new(big.Rat).Quo(target[c], p)
		targetUnits[c] = new(big.Int).Quo(q.Num(), q.Denom()).Int64()
		switch d := targetUnits[c] - balances[c]; {
		case d > 0:
			deficit[c] = d
		case d < 0:
			surplus[c] = -d
		}
	}

	sinks := sortedByValue(deficit)
	var moves []WhatsAppMove
	for _, dst := range sinks {
		for _, src := range sortedByValue(surplus) {
			if deficit[dst] <= 0 {
				break
			}
			mv, ok, err := roundDownMove(src, dst, surplus[src], deficit[dst])
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				continue
			}
			moves = append(moves, mv)
			surplus[src] -= mv.FromUnits
			deficit[dst] -= mv.ToUnits
		}
	}
	return moves, targetUnits, nil
}

// PlanPurchaseSpread returns the moves that share a bundle just bought in one category with the
// others: each category below its floor is filled up to it, in the policy's order. At most half of
// the bought credits move, so the category the buyer chose always keeps the larger part, and a
// category at or above its floor gets nothing. balances already include the bought units.
func PlanPurchaseSpread(balances map[string]int64, bought string, units int64, pol SpreadPolicy) ([]WhatsAppMove, error) {
	order := pol.FloorOrder
	if len(order) == 0 {
		order = DefaultSpreadFloorOrder
	}
	budget := min(units, balances[bought]) / 2
	var moves []WhatsAppMove
	for _, c := range order {
		missing := pol.Floors[c] - balances[c]
		if c == bought || missing <= 0 {
			continue
		}
		mv, ok, err := roundDownMove(bought, c, budget, missing)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		moves = append(moves, mv)
		budget -= mv.FromUnits
	}
	return moves, nil
}

// sortedByValue lists the categories with positive units, largest KES value first.
func sortedByValue(units map[string]int64) []string {
	out := make([]string, 0, len(units))
	for c, n := range units {
		if n > 0 {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if c := whatsAppValue(out[i], units[out[i]]).Cmp(whatsAppValue(out[j], units[out[j]])); c != 0 {
			return c > 0
		}
		return out[i] < out[j]
	})
	return out
}

// ApplyWhatsAppMoves returns balances after moves, for a dry run's printout.
func ApplyWhatsAppMoves(balances map[string]int64, moves []WhatsAppMove) map[string]int64 {
	out := make(map[string]int64, len(balances))
	for k, v := range balances {
		out[k] = v
	}
	for _, m := range moves {
		out[m.From] -= m.FromUnits
		out[m.To] += m.ToUnits
	}
	return out
}

// WhatsAppTotalValueKES is the KES value of category balances as a two decimal string.
func WhatsAppTotalValueKES(balances map[string]int64) string {
	return totalWhatsAppValue(balances).FloatString(2)
}
