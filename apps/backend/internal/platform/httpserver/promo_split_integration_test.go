//go:build integration

package httpserver

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/orderexport"
)

type splitLine struct{ Price, Discount, Charge, Total int64 }

// orderSplit reads an order's lines by category and checks that they add up
// to the order and that none is below zero.
func orderSplit(t *testing.T, ctx context.Context, pool *pgxpool.Pool, csID uuid.UUID) map[uuid.UUID][]splitLine {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT i.tier_id, i.unit_price, i.discount, i.charge, i.total FROM order_items i
		JOIN orders o ON o.id = i.order_id WHERE o.checkout_session_id = $1 ORDER BY i.ordinal`, csID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out, sum := map[uuid.UUID][]splitLine{}, splitLine{}
	for rows.Next() {
		var tier uuid.UUID
		var l splitLine
		if err := rows.Scan(&tier, &l.Price, &l.Discount, &l.Charge, &l.Total); err != nil {
			t.Fatal(err)
		}
		if l.Total != l.Price-l.Discount+l.Charge || l.Total < 0 || l.Discount < 0 || l.Charge < 0 {
			t.Fatalf("line %+v", l)
		}
		sum = splitLine{sum.Price + l.Price, sum.Discount + l.Discount, sum.Charge + l.Charge, sum.Total + l.Total}
		out[tier] = append(out[tier], l)
	}
	var ord splitLine
	if err := pool.QueryRow(ctx, `SELECT subtotal, discount, charge, total FROM orders WHERE checkout_session_id = $1`, csID).
		Scan(&ord.Price, &ord.Discount, &ord.Charge, &ord.Total); err != nil {
		t.Fatal(err)
	}
	if ord != sum {
		t.Fatalf("lines add up to %+v, the order is %+v", sum, ord)
	}
	return out
}

// A code limited to a category discounts its lines only, and a payment that
// comes after the hold ended keeps the lines the buyer paid for, even when the
// code was edited meanwhile.
func TestPromoSplit_LimitedCodeDiscountsItsOwnLines(t *testing.T) {
	pool, ctx := integrationPool(t), t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "split")
	t.Cleanup(f.cleanup)
	t.Cleanup(f.cleanupPromos)
	hs, seatTier, gaTier := f.addHybridSession(t, ctx)
	t.Cleanup(moneyChecksCleanup(pool, f.orgID))
	t.Cleanup(func() { f.cleanupTickets(hs) })
	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	f.insertPromo(t, ctx, "GAFREE", "percent", 100, ", applies_to_tier_ids", ", ARRAY[$6::uuid]", gaTier.String())
	limited := f.insertPromo(t, ctx, "GAFIX", "fixed_amount", 700, ", currency, applies_to_tier_ids", ", 'EUR', ARRAY[$6::uuid]", gaTier.String())
	f.insertPromo(t, ctx, "ALL10", "percent", 10, "", "")

	plainTier := uuid.New()
	mustExec(t, ctx, pool, `INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, price_amount, currency, sort_order)
		VALUES ($1, $2, 'Plain', 'fixed', 4000, 'EUR', 2)`, plainTier, hs)
	if _, err := gen.New(pool).InsertGAUnits(ctx, hs, "ga|t3", 0, &plainTier, 5); err != nil {
		t.Fatal(err)
	}

	start := func(promo string, seats []string, ga int) uuid.UUID {
		t.Helper()
		id, items := uuid.New(), []map[string]any{{"tier_id": gaTier.String(), "quantity": ga}}
		if seats == nil {
			items = append(items, map[string]any{"tier_id": plainTier.String(), "quantity": 2})
		}
		code, body := f.postJSON(t, srv, f.feedToken, "/checkout/start", map[string]any{
			"session_id": hs.String(), "seats": seats, "promo_code": promo, "ga_items": items,
			"buyer": map[string]any{"email": id.String()[:8] + "-" + f.buyerMail, "name": "Split Buyer", "phone": f.buyerPhone},
		})
		if code != http.StatusCreated {
			t.Fatalf("start with %s = %d %s", promo, code, body)
		}
		var s hostedStartResponse
		_ = json.Unmarshal(body, &s)
		return uuid.MustParse(s.CheckoutSession.ID)
	}

	free := orderSplit(t, ctx, pool, start("GAFREE", []string{"A|1|1"}, 2))
	if s := free[seatTier][0]; s.Discount != 0 || s.Charge != 50 || s.Total != 4050 {
		t.Errorf("seat line = %+v; want the full price and the whole charge", s)
	}
	for _, l := range free[gaTier] {
		if l != (splitLine{Price: 1599, Discount: 1599}) {
			t.Errorf("free line = %+v; want 0", l)
		}
	}
	// A code for the whole cart is spread by price, as before.
	whole := orderSplit(t, ctx, pool, start("ALL10", []string{"A|1|2"}, 1))
	if whole[seatTier][0].Discount != 399 || whole[gaTier][0].Discount != 160 {
		t.Errorf("whole-cart split = %+v; want 399 and 160", whole)
	}

	csID := start("GAFIX", nil, 3)
	before := orderSplit(t, ctx, pool, csID)
	if before[plainTier][0].Discount != 0 || before[plainTier][1].Discount != 0 ||
		before[gaTier][0].Discount != 234 || before[gaTier][1].Discount != 233 || before[gaTier][2].Discount != 233 {
		t.Fatalf("limited fixed code = %+v; want 234, 233, 233 on the limited lines", before)
	}
	expireHold(t, ctx, pool, csID)
	mustExec(t, ctx, pool, `UPDATE promo_codes SET applies_to_tier_ids = ARRAY[$2::uuid], discount_value = 100 WHERE id = $1`, limited, plainTier)
	var providerID string
	var total int64
	if err := pool.QueryRow(ctx, `SELECT provider_payment_id, amount FROM payment_intents WHERE checkout_session_id = $1`, csID).Scan(&providerID, &total); err != nil {
		t.Fatal(err)
	}
	if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(),
		stripeSessionCompletedWithAmount(providerID, "pi_split_"+uuid.NewString()[:8], total, "eur"), f.webhookSecret); code != http.StatusOK {
		t.Fatalf("late payment = %d %s", code, body)
	}
	if m := moneyFootprintOf(t, ctx, pool, csID, providerID); m.Order != "paid" {
		t.Fatalf("late payment: %+v; want the order paid", m)
	}
	after := orderSplit(t, ctx, pool, csID)
	if !maps.EqualFunc(before, after, func(a, b []splitLine) bool {
		count := map[splitLine]int{}
		for i := range a {
			count[a[i]]++
			count[b[i]]--
		}
		for _, n := range count {
			if n != 0 {
				return false
			}
		}
		return len(a) == len(b)
	}) {
		t.Fatalf("the late payment moved the split: %+v -> %+v", before, after)
	}

	// The sales export says what the order's lines say.
	runIssueJobs(t, ctx, srv, csID)
	mustExec(t, ctx, pool, `UPDATE promo_codes SET applies_to_tier_ids = ARRAY[$2::uuid] WHERE id = $1`, limited, gaTier)
	orders, err := orderexport.QuerySession(ctx, pool, hs)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, o := range orders {
		for _, tk := range o.Tickets {
			seen++
			if want := map[bool]int64{true: 0, false: 233}[tk.TierName == "Plain"]; tk.Discount != want && (want == 0 || tk.Discount != 234) {
				t.Errorf("export: %s discount %d", tk.TierName, tk.Discount)
			}
		}
	}
	if seen != 5 {
		t.Fatalf("exported tickets = %d; want 5", seen)
	}
}

// cleanupTickets removes the tickets and jobs of one more session, before the
// cleanup of that session.
func (f *hostedOrgFixture) cleanupTickets(session uuid.UUID) {
	bg := context.Background()
	_, _ = f.pool.Exec(bg, `DELETE FROM checkout_consents WHERE org_id = $1`, f.orgID)
	_, _ = f.pool.Exec(bg, `UPDATE order_items SET ticket_id = NULL WHERE order_id IN (SELECT id FROM orders WHERE org_id = $1)`, f.orgID)
	_, _ = f.pool.Exec(bg, `DELETE FROM worker_jobs WHERE payload->>'ticket_id' IN (SELECT id::text FROM tickets WHERE session_id = $1)
		OR payload->>'checkout_session_id' IN (SELECT id::text FROM checkout_sessions WHERE org_id = $2)
		OR payload->>'reservation_id' IN (SELECT id::text FROM reservations WHERE session_id = $1)`, session, f.orgID)
	for _, table := range []string{"barcodes", "delivery_jobs"} {
		_, _ = f.pool.Exec(bg, `DELETE FROM `+table+` WHERE ticket_id IN (SELECT id FROM tickets WHERE session_id = $1)`, session)
	}
	_, _ = f.pool.Exec(bg, `DELETE FROM tickets WHERE session_id = $1`, session)
}
