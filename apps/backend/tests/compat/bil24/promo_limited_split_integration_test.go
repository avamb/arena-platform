//go:build integration

package compat_bil24_test

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/google/uuid"
)

// A code limited to one category discounts that category's lines only, and
// the quote, the cart and the order say the same.
func TestCompatBil24_LimitedPromoCodeDiscountsItsOwnLines(t *testing.T) {
	ctx := context.Background()
	st := setupHarness(t)
	base := startHarnessServer(t, st)
	early := sc2EarlyBirdTierID(t, st)
	var std string
	if err := st.Pool.QueryRow(ctx, `SELECT id::text FROM ticket_tiers WHERE session_id = $1 AND name = 'Standard'`, st.GAsessID).Scan(&std); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE promo_codes SET discount_value = 50, applies_to_tier_ids = ARRAY[$1]::uuid[]
		WHERE code = 'WAVE1' AND org_id = $2`, early, st.OrgID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = st.Pool.Exec(context.Background(), `UPDATE promo_codes SET discount_value = 10, applies_to_tier_ids = NULL
			WHERE code = 'WAVE1' AND org_id = $1`, st.OrgID)
	})
	ae := mustActionEventID(t, st, st.GAsessID)
	earlyWire, stdWire := sc6TierWireID(t, st, early), sc6TierWireID(t, st, std)
	line := func(id int64, qty int) map[string]any {
		return map[string]any{"categoryPriceId": strconv.FormatInt(id, 10), "quantity": qty, "tariffPlanId": nil}
	}
	lines := []any{line(earlyWire, 2), line(stdWire, 1)}
	mail := "limited-" + uuid.NewString()[:8] + "@example.test"
	sess, user := createGatewayUser(t, base, st, mail)
	post := func(command string, extra map[string]any) map[string]any {
		t.Helper()
		body := map[string]any{"command": command, "fid": st.ChannelFID, "token": st.ChannelToken, "userId": user, "sessionId": sess}
		for k, v := range extra {
			body[k] = v
		}
		out := postBil24(t, base, body)
		sc2RequireOK(t, command, out)
		return out
	}
	// split adds up the discount per category of every row of an answer.
	split := func(rows any) map[int64]float64 {
		out := map[int64]float64{}
		var walk func(any)
		walk = func(v any) {
			switch x := v.(type) {
			case []any:
				for _, e := range x {
					walk(e)
				}
			case map[string]any:
				d, hasD := x["discount"].(float64)
				if id := x["categoryPriceId"]; hasD && id != nil {
					raw, _ := json.Marshal(id)
					n, _ := strconv.ParseInt(string(trimQuotes(raw)), 10, 64)
					out[n] += d
					return
				}
				for _, e := range x {
					walk(e)
				}
			}
		}
		walk(rows)
		return out
	}

	quote := post("CHECK_KDP", map[string]any{"promoCode": "WAVE1", "actionEventId": ae, "lines": lines})
	reserve := addonCartCommand(st, "RESERVE", sess, user, ae)
	reserve["categoryList"] = lines
	sc2RequireOK(t, "RESERVE", postBil24(t, base, reserve))
	post("ADD_PROMO_CODES", map[string]any{"promoCodeList": []any{"WAVE1"}})
	cart := post("GET_CART", nil)
	total := numberField(t, cart, "discountAmount")
	if total <= 0 || numberField(t, quote, "discountAmount") != total {
		t.Fatalf("discount: quote %v, cart %v", quote["discountAmount"], total)
	}
	for what, rows := range map[string]any{"quote": quote["lines"], "cart": cart["actionEventList"]} {
		if got := split(rows); got[earlyWire] != total || got[stdWire] != 0 {
			t.Errorf("%s split = %v; want %v on the limited category only", what, got, total)
		}
	}

	orderID := addonCreateOrder(t, base, st, sess, user, ae, "EUR", mail, "limited-"+uuid.NewString()[:8], lines)
	rows, err := st.Pool.Query(ctx, `SELECT i.tier_id::text, i.discount, i.total, o.discount, o.total,
		sum(i.total) OVER () FROM order_items i JOIN orders o ON o.id = i.order_id WHERE o.id = $1`, orderID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]int64{}
	var orderDiscount int64
	for rows.Next() {
		var tier string
		var d, itemTotal, orderTotal, sum int64
		if err := rows.Scan(&tier, &d, &itemTotal, &orderDiscount, &orderTotal, &sum); err != nil {
			t.Fatal(err)
		}
		if sum != orderTotal || itemTotal < 0 {
			t.Fatalf("lines add up to %d, the order is %d (line %d)", sum, orderTotal, itemTotal)
		}
		got[tier] += d
	}
	if got[std] != 0 || got[early] != orderDiscount || orderDiscount != int64(total*100+0.5) {
		t.Errorf("order split = %v, discount %d; want all of %v on the limited category", got, orderDiscount, total)
	}
}

func trimQuotes(b []byte) []byte {
	if len(b) > 1 && b[0] == '"' {
		return b[1 : len(b)-1]
	}
	return b
}
