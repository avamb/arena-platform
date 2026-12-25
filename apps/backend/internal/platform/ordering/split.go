package ordering

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// SplitMoney spreads an order's discount and service charge over its lines.
// eligible names the lines the discount was calculated on; nil means all.
//
// A discount on the whole cart is spread by price, and so is the charge. A
// discount limited to some lines is spread by price over those lines only.
// The charge is a percentage of what is left after the discount, so in that
// case it is spread by each line's price less its own discount: a line the
// code made free carries no charge.
//
// Both splits use the largest remainder with ties on the lower index, so the
// shares always add up to the amounts and a line's discount never exceeds its
// price. A limited discount larger than its lines' prices (the code was
// edited between the calculation and the order) is spread over the whole
// cart: the order total is already fixed and no line may fall below zero.
func SplitMoney(prices []int64, eligible []bool, discount, charge int64) (discounts, charges []int64) {
	weights, limited := make([]int64, len(prices)), false
	var sum int64
	for i, p := range prices {
		if eligible == nil || eligible[i] {
			weights[i] = p
			sum += max(p, 0)
		} else {
			limited = true
		}
	}
	if !limited || discount <= 0 || sum < discount {
		return prorate(discount, prices), prorate(charge, prices)
	}
	discounts = prorate(discount, weights)
	net := make([]int64, len(prices))
	var netSum int64
	for i, p := range prices {
		net[i] = p - discounts[i]
		netSum += max(net[i], 0)
	}
	if netSum == 0 {
		net = prices
	}
	return discounts, prorate(charge, net)
}

// discountLines names the units the order's code applies to; nil means every
// unit. An order sells one session in one currency, so of a code's limits
// only its categories can tell the units of one order apart.
func discountLines(ctx context.Context, q CreateStore, cs gen.CheckoutSessionRow, units []unit, discount int64) ([]bool, error) {
	if cs.PromoCodeID == nil || discount == 0 {
		return nil, nil
	}
	code, err := q.GetPromoCodeByID(ctx, *cs.PromoCodeID, cs.OrgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ordering: load promo code: %w", err)
	}
	if len(code.AppliesToTierIDs) == 0 {
		return nil, nil
	}
	tiers := make(map[uuid.UUID]bool, len(code.AppliesToTierIDs))
	for _, raw := range code.AppliesToTierIDs {
		if id, perr := uuid.Parse(raw); perr == nil {
			tiers[id] = true
		}
	}
	out := make([]bool, len(units))
	for i, u := range units {
		out[i] = tiers[u.tierID]
	}
	return out, nil
}

// itemMoney is the discount and the charge of each unit, in unit order.
type itemMoney struct{ discounts, charges []int64 }

func splitItems(ctx context.Context, q CreateStore, cs gen.CheckoutSessionRow, units []unit, discount, charge int64) (itemMoney, error) {
	eligible, err := discountLines(ctx, q, cs, units, discount)
	if err != nil {
		return itemMoney{}, err
	}
	prices := make([]int64, len(units))
	for i, u := range units {
		prices[i] = u.unitPrice
	}
	d, c := SplitMoney(prices, eligible, discount, charge)
	return itemMoney{discounts: d, charges: c}, nil
}

// keepItemMoney carries the stored split of an order over to the same places
// taken again: the buyer paid those lines, and the code may have been edited
// since. ok=false when the units, the discount or the charge are not the ones
// the stored lines describe.
func keepItemMoney(old []gen.OrderItemRow, units []unit, discount, charge int64) (itemMoney, bool) {
	if len(old) != len(units) {
		return itemMoney{}, false
	}
	type lineKey struct {
		tier  uuid.UUID
		price int64
	}
	bySeat, byLine := map[uuid.UUID]int{}, map[lineKey][]int{}
	for i, it := range old {
		discount -= it.Discount
		charge -= it.Charge
		if it.SessionSeatID != nil {
			bySeat[*it.SessionSeatID] = i
		}
	}
	if discount != 0 || charge != 0 {
		return itemMoney{}, false
	}
	out := itemMoney{discounts: make([]int64, len(units)), charges: make([]int64, len(units))}
	used, done := make([]bool, len(old)), make([]bool, len(units))
	take := func(unitIdx, oldIdx int) {
		out.discounts[unitIdx], out.charges[unitIdx] = old[oldIdx].Discount, old[oldIdx].Charge
		used[oldIdx], done[unitIdx] = true, true
	}
	// The same seat keeps its own line; a general admission place taken
	// again may be another place of the same category at the same price.
	for i, u := range units {
		if u.sessionSeatID == nil {
			continue
		}
		if j, ok := bySeat[*u.sessionSeatID]; ok && old[j].TierID == u.tierID && old[j].UnitPrice == u.unitPrice {
			take(i, j)
		}
	}
	for j, it := range old {
		if !used[j] {
			k := lineKey{it.TierID, it.UnitPrice}
			byLine[k] = append(byLine[k], j)
		}
	}
	for i, u := range units {
		if done[i] {
			continue
		}
		k := lineKey{u.tierID, u.unitPrice}
		if len(byLine[k]) == 0 {
			return itemMoney{}, false
		}
		take(i, byLine[k][0])
		byLine[k] = byLine[k][1:]
	}
	return out, true
}
