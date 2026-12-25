//go:build integration

// late_cart_live_hold_integration_test.go — a cart of tickets and goods whose
// late payment finds the checkout on a live hold (hcheckout/recovered_payment.go).
// Tickets and goods are settled in one transaction: both are paid once, or the
// places and the stock are free again and the whole amount goes back once.
package httpserver

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// lcCart is a checkout of 2 places and 1 product (700, stock 4).
type lcCart struct {
	*lsGA
	variant uuid.UUID
}

func newLiveCart(t *testing.T) *lcCart {
	t.Helper()
	pool := integrationPool(t)
	base, done := lateFixture(t, t.Context(), pool, "lcl")
	t.Cleanup(done)
	c := &lcCart{lsGA: &lsGA{allpayFixture: base, stub: newStubAllPayServer(t, base)}}
	c.variant = installCheckoutShopFixture(t, pool, base.hostedOrgFixture)
	c.srv = allpayServer(t, pool, c.stub)
	st := lateStartCheckout(t, c.srv, base, map[string]any{
		"shop_items": []any{checkoutShopItem(base.sessionID, c.variant, 1)}, "age_confirmed": true,
	})
	c.token, c.cs = st.CheckoutToken, uuid.MustParse(st.CheckoutSession.ID)
	return c
}

// recovered: the hold and its goods ended, and the buyer took the places again.
// An open payment page keeps both from the sweep, so the page is out of the way
// while the hold ends: this is a payment that slipped past that guard.
func (c *lcCart) recovered(t *testing.T) {
	t.Helper()
	const page = `UPDATE payment_intents SET state = $2 WHERE checkout_session_id = $1`
	lsExec(t, c.allpayFixture, page, c.cs, "failed")
	expireHold(t, t.Context(), c.pool, c.cs)
	c.recover(t)
	lsExec(t, c.allpayFixture, page, c.cs, "created")
	if s, g := lsRead(t, c.allpayFixture, c.cs), c.goods(t); s.LiveHolds != 1 || s.PlacesHeld != 2 || g.Order != "expired" || g.Held != 0 {
		t.Fatalf("after recover: %+v, goods %+v; want one hold of 2 places and the goods given back", s, g)
	}
}

// paid delivers the paid notice of the first page twice.
func (c *lcCart) paid(t *testing.T) {
	t.Helper()
	hook := lsNotice(t, c.allpayFixture, c.stub, c.cs.String())
	for i := range 2 {
		if code, body := postAllPayWebhook(t, c.srv, c.configWebhookPath(), hook); code != http.StatusOK {
			t.Fatalf("paid notice %d = %d %s", i+1, code, body)
		}
	}
	runIssueJobs(t, t.Context(), c.srv, c.cs)
}

type lcGoods struct {
	Order string
	Stock int // on the shelf
	Held  int // reserved and not released by the stock journal
	Sold  int // sale moves
	// The stock journal of the order, in pieces. A closed order must have
	// released exactly what it reserved, a paid one keeps its last reserve.
	Reserved, Released int
}

func (c *lcCart) goods(t *testing.T) lcGoods {
	t.Helper()
	var s lcGoods
	if err := c.pool.QueryRow(context.Background(), `SELECT o.status, v.stock,
		(SELECT COALESCE(sum(i.qty), 0) FROM shop_order_items i JOIN shop_orders h ON h.id = i.order_id
		  WHERE i.variant_id = v.id AND (h.status = 'pending_payment'
		     OR (h.status = 'manual_review' AND h.review_reason = 'payment_unconfirmed'))),
		(SELECT count(*) FROM shop_stock_moves WHERE order_id = o.id AND reason = 'sale'),
		(SELECT COALESCE(-sum(delta), 0) FROM shop_stock_moves WHERE order_id = o.id AND reason = 'reserve'),
		(SELECT COALESCE(sum(delta), 0) FROM shop_stock_moves WHERE order_id = o.id AND reason = 'release')
		FROM shop_orders o, shop_variants v WHERE o.checkout_session_id = $1 AND v.id = $2`, c.cs, c.variant).
		Scan(&s.Order, &s.Stock, &s.Held, &s.Sold, &s.Reserved, &s.Released); err != nil {
		t.Fatalf("read the goods: %v", err)
	}
	return s
}

func TestLateCart_LiveHoldIsPaidOnce(t *testing.T) {
	for _, tc := range []struct {
		name               string
		prepare            func(*testing.T, *lcCart)
		reserved, released int
	}{
		{"the order expired first", func(t *testing.T, c *lcCart) {
			lsExec(t, c.allpayFixture, `UPDATE orders SET status = 'expired' WHERE checkout_session_id = $1`, c.cs)
		}, 1, 0},
		// Given back with the first hold and reserved again for the payment.
		{"after recover", func(t *testing.T, c *lcCart) { c.recovered(t) }, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newLiveCart(t)
			tc.prepare(t, c)
			c.paid(t)
			s := lsRead(t, c.allpayFixture, c.cs)
			lsWantPaid(t, s, 2)
			if s.Outcome != "reacquired" || s.PlacesSold != 2 {
				t.Errorf("%+v; want a reacquired late payment of 2 places", s)
			}
			if g := c.goods(t); g != (lcGoods{Order: "paid", Stock: 3, Sold: 1, Reserved: tc.reserved, Released: tc.released}) {
				t.Errorf("goods = %+v; want one paid sale of one piece", g)
			}
		})
	}
}

func TestLateCart_RefusedOnALiveHoldIsRefundedOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *lcCart)
		held    int // places another checkout of the hold still owns
	}{
		{"after recover at another price", func(t *testing.T, c *lcCart) {
			lsExec(t, c.allpayFixture, `UPDATE ticket_tiers SET price_amount = price_amount + 1000 WHERE id = $1`, c.tierID)
			c.recovered(t)
		}, 0},
		{"another ticket total", func(t *testing.T, c *lcCart) {
			lsExec(t, c.allpayFixture, `UPDATE orders SET status = 'expired' WHERE checkout_session_id = $1`, c.cs)
			lsExec(t, c.allpayFixture, `UPDATE checkout_sessions SET total = total + 1000 WHERE id = $1`, c.cs)
		}, 0},
		{"another checkout uses the hold", func(t *testing.T, c *lcCart) {
			lsExec(t, c.allpayFixture, `UPDATE orders SET status = 'expired' WHERE checkout_session_id = $1`, c.cs)
			lsExec(t, c.allpayFixture, `INSERT INTO checkout_sessions (org_id, channel_id, reservation_id, state)
				SELECT org_id, channel_id, reservation_id, 'pricing_confirmed' FROM checkout_sessions WHERE id = $1`, c.cs)
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newLiveCart(t)
			tc.prepare(t, c)
			c.paid(t)
			s := lsRead(t, c.allpayFixture, c.cs)
			if s.Checkout != "expired" || s.Order != "expired" || s.Outcome != "refund_requested" || s.Late != 1 || s.Letters != 1 || s.Tickets != 0 {
				t.Errorf("%+v; want an expired order with one refunded late payment", s)
			}
			// One part for the tickets and one for the goods, the whole payment.
			if s.Refunds != 2 || s.Refunded != s.Paid || s.Paid == 0 {
				t.Errorf("%d refund parts of %d for a payment of %d", s.Refunds, s.Refunded, s.Paid)
			}
			if s.PlacesHeld != tc.held || s.PlacesSold != 0 {
				t.Errorf("places held = %d, sold = %d; want %d and 0", s.PlacesHeld, s.PlacesSold, tc.held)
			}
			if g := c.goods(t); g != (lcGoods{Order: "cancelled", Stock: 4, Reserved: 1, Released: 1}) {
				t.Errorf("goods = %+v; want a cancelled order that holds nothing, released once", g)
			}
		})
	}
}
