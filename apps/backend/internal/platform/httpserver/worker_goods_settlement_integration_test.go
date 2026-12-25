//go:build integration

// worker_goods_settlement_integration_test.go — a cart "tickets + goods" whose
// payment is settled without the provider's webhook, and a cart whose goods
// were closed before the payment that succeeded. The job under test is the one
// arena-worker runs (NewPaymentRecoverer).
package httpserver

import (
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
)

// goodsFootprint is everything the settlement of a mixed cart leaves behind.
type goodsFootprint struct {
	Intent, Checkout, Tickets, Goods string
	GoodsPaid, GoodsBound            bool
	Stock, Available                 int
	Moves                            string // "reason:sum(delta)" per reason
	Events                           string // the goods order's outbox events
	IssueJobs, LateLetters           int
	Refunds, RefundSum               int
}

func goodsFootprintOf(t *testing.T, pool *pgxpool.Pool, csID, variant uuid.UUID) goodsFootprint {
	t.Helper()
	var f goodsFootprint
	if err := pool.QueryRow(t.Context(), `
		SELECT pi.state, cs.state, o.status, so.status, so.paid_at IS NOT NULL,
		       so.payment_intent_id IS NOT DISTINCT FROM pi.id, v.stock,
		       v.stock - COALESCE((SELECT sum(i.qty) FROM shop_order_items i JOIN shop_orders h ON h.id = i.order_id
		                           WHERE i.variant_id = v.id AND h.status IN ('pending_payment', 'manual_review')), 0)::int,
		       COALESCE((SELECT string_agg(m.reason || ':' || m.delta, ' ' ORDER BY m.reason)
		                 FROM (SELECT reason, sum(delta) AS delta FROM shop_stock_moves
		                       WHERE order_id = so.id AND variant_id = v.id GROUP BY reason) m), ''),
		       COALESCE((SELECT string_agg(e.event_type, ' ' ORDER BY e.event_type) FROM outbox_events e
		                 WHERE e.aggregate_id = so.id::text), ''),
		       (SELECT count(*) FROM worker_jobs WHERE job_type = 'checkout.issue_tickets'
		          AND payload->>'checkout_session_id' = cs.id::text),
		       (SELECT count(*) FROM worker_jobs WHERE job_type = $3 AND payload->>'payment_intent_id' = pi.id::text),
		       (SELECT count(*) FROM refunds WHERE payment_intent_id = pi.id),
		       (SELECT COALESCE(sum(amount), 0) FROM refunds WHERE payment_intent_id = pi.id)
		FROM checkout_sessions cs
		JOIN payment_intents pi ON pi.checkout_session_id = cs.id
		JOIN orders o ON o.checkout_session_id = cs.id
		JOIN shop_orders so ON so.checkout_session_id = cs.id AND so.origin = 'ticket_cart'
		JOIN shop_variants v ON v.id = $2
		WHERE cs.id = $1`, csID, variant, latepayment.JobTypeEmail).
		Scan(&f.Intent, &f.Checkout, &f.Tickets, &f.Goods, &f.GoodsPaid, &f.GoodsBound, &f.Stock, &f.Available,
			&f.Moves, &f.Events, &f.IssueJobs, &f.LateLetters, &f.Refunds, &f.RefundSum); err != nil {
		t.Fatalf("footprint of %s: %v", csID, err)
	}
	return f
}

// goodsCart is a mixed AllPay cart on its own organization: two pieces of a
// product with a price (700) or of one priced 0, four on the shelf.
type goodsCart struct {
	f       *allpayFixture
	stub    *stubAllPayServer
	srv     *Server
	variant uuid.UUID
}

func newGoodsCart(t *testing.T, pool *pgxpool.Pool, free bool) goodsCart {
	t.Helper()
	f, cleanup := lateFixture(t, t.Context(), pool, "worker-goods")
	t.Cleanup(cleanup)
	c := goodsCart{f: f, variant: installCheckoutShopFixture(t, pool, f.hostedOrgFixture)}
	if free {
		c.variant = addFreeCartProduct(t, pool, f.orgID, f.eventID)
	}
	c.stub = newStubAllPayServer(t, f)
	c.srv = allpayServer(t, pool, c.stub)
	return c
}

// runWorker runs the job once, as if the attempt were ten minutes old and had
// not been asked about yet.
func (c goodsCart) runWorker(t *testing.T, pool *pgxpool.Pool, csID uuid.UUID) (failed int) {
	t.Helper()
	// The hold ages with its attempt: an attempt older than the hold means
	// that /recover replaced the hold.
	shopCartExec(t, pool, `UPDATE reservations SET created_at = now() - interval '11 minutes'
		WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, csID)
	shopCartExec(t, pool, `UPDATE payment_intents SET created_at = now() - interval '10 minutes', provider_checked_at = NULL
		WHERE checkout_session_id = $1`, csID)
	r := testPaymentRecoverer(pool, c.srv, c.stub)
	first, err := r.RecoverStalledPayments(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.ReconcileUnsettledPayments(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	return first.Failed + second.Failed
}

func (c goodsCart) postPaid(t *testing.T, pool *pgxpool.Pool, csID uuid.UUID) {
	t.Helper()
	pis, err := gen.New(pool).ListPaymentIntentsByCheckout(t.Context(), csID)
	if err != nil || len(pis) != 1 {
		t.Fatalf("payments of the checkout = %d, err %v", len(pis), err)
	}
	if code, body := postAllPayWebhook(t, c.srv, c.f.configWebhookPath(),
		c.f.webhook(t, *pis[0].ProviderPaymentID, 1, pis[0].Amount, c.f.apiKey)); code != http.StatusOK {
		t.Fatalf("webhook = %d %s", code, body)
	}
}

func goodsKind(free bool) string {
	if free {
		return "free"
	}
	return "priced"
}

// The notification is lost and the worker reads the payment back: the cart
// ends exactly as the webhook in arena-api leaves it, whatever comes later.
func TestCheckoutPaymentRecover_GoodsSettleLikeTheWebhook(t *testing.T) {
	want := goodsFootprint{
		Intent: "succeeded", Checkout: "completed", Tickets: "paid", Goods: "paid", GoodsPaid: true, GoodsBound: true,
		Stock: 2, Available: 2, Moves: "reserve:-2 sale:-2", Events: "v1.shop.order.paid", IssueJobs: 1,
	}
	for _, free := range []bool{false, true} {
		for _, path := range []string{"webhook", "worker"} {
			t.Run(goodsKind(free)+"/"+path, func(t *testing.T) {
				pool := integrationPool(t)
				c := newGoodsCart(t, pool, free)
				csID, _ := startLinkedShopForCloseTest(t, c.f, c.srv, c.variant, 2)
				c.stub.markPaid(t, csID.String())
				if path == "webhook" {
					c.postPaid(t, pool, csID)
				} else if failed := c.runWorker(t, pool, csID); failed != 0 {
					t.Errorf("the worker could not apply %d payment(s): %+v", failed, goodsFootprintOf(t, pool, csID, c.variant))
				}
				if got := goodsFootprintOf(t, pool, csID, c.variant); got != want {
					t.Fatalf("settled cart\n got %+v\nwant %+v", got, want)
				}
				// A second run and a late notification change nothing.
				if failed := c.runWorker(t, pool, csID); failed != 0 {
					t.Fatalf("second run failed %d", failed)
				}
				c.postPaid(t, pool, csID)
				if got := goodsFootprintOf(t, pool, csID, c.variant); got != want {
					t.Fatalf("after a second run and a late webhook\n got %+v\nwant %+v", got, want)
				}
			})
		}
	}
}

// The buyer cancelled, the money came all the same and only the worker learned
// of it: it goes back once and the goods return to the shelf.
func TestCheckoutPaymentRecover_LateGoodsPaymentIsRefundedOnce(t *testing.T) {
	for _, free := range []bool{false, true} {
		t.Run(goodsKind(free), func(t *testing.T) {
			pool := integrationPool(t)
			c := newGoodsCart(t, pool, free)
			csID, _ := startLinkedShopForCloseTest(t, c.f, c.srv, c.variant, 2)
			var token string
			var amount, shopAmount int
			if err := pool.QueryRow(t.Context(), `SELECT cs.checkout_token, pi.amount, pi.shop_amount FROM checkout_sessions cs
				JOIN payment_intents pi ON pi.checkout_session_id = cs.id WHERE cs.id = $1`, csID).Scan(&token, &amount, &shopAmount); err != nil {
				t.Fatal(err)
			}
			if code, body := postCancel(t, c.srv, token); code != http.StatusOK || body["cancelled"] != true {
				t.Fatalf("cancel = %d %v", code, body)
			}
			c.stub.markPaid(t, csID.String())
			want := goodsFootprint{
				Intent: "succeeded", Checkout: "abandoned", Tickets: "cancelled", Goods: "cancelled",
				Stock: 4, Available: 4, Moves: "release:2 reserve:-2", LateLetters: 1, Refunds: 1, RefundSum: amount,
			}
			if shopAmount > 0 {
				want.Refunds = 2 // one for the tickets, one for the goods
			}
			check := func(when string) {
				t.Helper()
				got := goodsFootprintOf(t, pool, csID, c.variant)
				got.GoodsBound = false // the attempt was bound when it was made
				if got != want {
					t.Fatalf("%s\n got %+v\nwant %+v", when, got, want)
				}
			}
			if failed := c.runWorker(t, pool, csID); failed != 0 {
				t.Fatalf("the worker failed %d payment(s)", failed)
			}
			check("late payment")
			if failed := c.runWorker(t, pool, csID); failed != 0 {
				t.Fatalf("second run failed %d", failed)
			}
			c.postPaid(t, pool, csID)
			check("after a second run and a late webhook")
		})
	}
}

// The goods closed with the first hold, /recover took the places again and the
// buyer paid the new, tickets-only amount. The payment must be processed:
// goods that cost nothing are restored, goods nobody paid for stay closed.
func TestSharedCartPaymentAfterRecoverWithClosedGoods(t *testing.T) {
	for _, tc := range []struct {
		name          string
		free, soldOut bool
		released      bool // the hold was released, not expired
		path          string
	}{
		{name: "priced/expired/webhook", path: "webhook"},
		{name: "priced/expired/worker", path: "worker"},
		{name: "priced/cancelled/webhook", released: true, path: "webhook"},
		{name: "free/expired/webhook", free: true, path: "webhook"},
		{name: "free/expired/worker", free: true, path: "worker"},
		{name: "free/sold_out/webhook", free: true, soldOut: true, path: "webhook"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := integrationPool(t)
			ctx := t.Context()
			c := newGoodsCart(t, pool, tc.free)
			q := gen.New(pool)
			body := c.f.gaCart(1, "", "")
			body["prepare"] = true
			body["capabilities"] = []string{"stripe_elements"}
			body["shop_items"] = []any{checkoutShopItem(c.f.sessionID, c.variant, 2)}
			body["age_confirmed"] = true
			code, started, _ := postJSON(t, c.srv, "/v1/public/feeds/"+c.f.feedToken+"/checkout/start", body)
			token, _ := started["checkout_token"].(string)
			if code != http.StatusCreated || token == "" {
				t.Fatalf("prepare = %d %v", code, started)
			}
			cs, err := q.GetCheckoutSessionByToken(ctx, token)
			if err != nil {
				t.Fatal(err)
			}
			closed := "expired"
			if tc.released {
				closed = "cancelled"
				if _, err := hcheckout.ReleaseHold(ctx, pool, q, cs.ReservationID); err != nil {
					t.Fatal(err)
				}
			} else {
				shopCartExec(t, pool, `UPDATE reservations SET expires_at = now() - interval '1 minute' WHERE id = $1`, cs.ReservationID)
				if _, err := hcheckout.NewReservationProcessor(pool, q, slog.New(slog.NewTextHandler(io.Discard, nil))).
					WithCheckoutQueries(q).ProcessExpiredReservations(ctx, 200); err != nil {
					t.Fatal(err)
				}
			}
			assertLinkedShopHold(t, pool, cs.ID, closed, 1)

			if code, out, _ := postJSON(t, c.srv, "/v1/public/checkout/"+token+"/recover", map[string]any{}); code != http.StatusOK {
				t.Fatalf("recover = %d %v", code, out)
			}
			buyer := map[string]any{"email": c.f.buyerMail, "name": "Cart Buyer", "phone": c.f.buyerPhone}
			if code, out := attachBuyer(t, c.srv, token, buyer, nil); code != http.StatusOK {
				t.Fatalf("attach buyer = %d %v", code, out)
			}
			// The new payment asks for what the recovered checkout owes: the
			// tickets alone. It is recorded as the payment start records it.
			if cs, err = q.GetCheckoutSessionByID(ctx, cs.ID); err != nil {
				t.Fatal(err)
			}
			tickets, goods, err := hcheckout.PayableTotal(ctx, pool, cs)
			if err != nil || tickets <= 0 || goods != 0 {
				t.Fatalf("payable after recover: tickets %d, goods %d, err %v", tickets, goods, err)
			}
			reference := uuid.NewString()
			shopCartExec(t, pool, `INSERT INTO payment_intents
				(checkout_session_id, org_id, provider, provider_payment_id, amount, shop_amount, currency, state,
				 hosted_checkout_url, provider_config_id, provider_mode)
				SELECT $1, org_id, provider, $3, $4, 0, 'ILS', 'created', 'https://pay.example.test/page', id, mode
				FROM payment_provider_configs WHERE id = $2`, cs.ID, c.f.configID, reference, tickets)
			if tc.soldOut {
				shopCartExec(t, pool, `UPDATE shop_variants SET stock = 1 WHERE id = $1`, c.variant)
			}

			c.stub.paidOrder(c.f.login, reference, tickets, "ILS")
			pay := func() {
				t.Helper()
				if tc.path == "worker" {
					if failed := c.runWorker(t, pool, cs.ID); failed != 0 {
						t.Fatalf("the worker failed %d payment(s)", failed)
					}
					return
				}
				c.postPaid(t, pool, cs.ID)
			}
			want := goodsFootprint{
				Intent: "succeeded", Checkout: "completed", Tickets: "paid", Goods: closed,
				Stock: 4, Available: 4, Moves: "release:2 reserve:-2", IssueJobs: 1,
			}
			switch {
			case tc.soldOut:
				want.Goods, want.GoodsPaid, want.GoodsBound = "manual_review", true, true
				want.Stock, want.Available, want.Moves = 1, -1, "release:2 reserve:-4"
			case tc.free:
				want.Goods, want.GoodsPaid, want.GoodsBound = "paid", true, true
				want.Stock, want.Available = 2, 2
				want.Moves, want.Events = "release:2 reserve:-4 sale:-2", "v1.shop.order.paid"
			}
			pay()
			if got := goodsFootprintOf(t, pool, cs.ID, c.variant); got != want {
				t.Fatalf("paid after recover\n got %+v\nwant %+v", got, want)
			}
			pay()
			c.postPaid(t, pool, cs.ID)
			if got := goodsFootprintOf(t, pool, cs.ID, c.variant); got != want {
				t.Fatalf("repeated delivery\n got %+v\nwant %+v", got, want)
			}
		})
	}
}

// A payment handler built without the shop must not complete the tickets of a
// cart with free goods and forget the goods: it fails and writes nothing.
func TestCheckoutPaymentRecover_HandlerWithoutShopRefusesFreeGoods(t *testing.T) {
	pool := integrationPool(t)
	c := newGoodsCart(t, pool, true)
	csID, _ := startLinkedShopForCloseTest(t, c.f, c.srv, c.variant, 2)
	c.stub.markPaid(t, csID.String())
	before := goodsFootprintOf(t, pool, csID, c.variant)

	q := gen.New(pool)
	pi, err := q.GetPaymentIntentByProviderID(t.Context(), csID.String())
	if err != nil {
		t.Fatal(err)
	}
	lookup, err := testPaymentRecoverer(pool, c.srv, c.stub).Provider.LookupHostedPayment(t.Context(), pi.OrgID, pi.Provider, csID.String())
	if err != nil {
		t.Fatal(err)
	}
	h := hcheckout.New(q, q, q, q, nil, nil, nil, nil, nil, nil, pool, slog.New(slog.NewTextHandler(io.Discard, nil)),
		hcheckout.PricingRules{}, "", "", nil, nil, nil).WithLatePaymentHold(time.Hour, time.Minute)
	_, _, err = h.ApplyProviderConfirmedPayment(t.Context(),
		hcheckout.ConfirmedPaymentSource{OrgID: pi.OrgID, ConfigID: lookup.ConfigID, Provider: lookup.Provider}, lookup.Result.Event)
	if err == nil {
		t.Error("a handler without the shop accepted the payment")
	}
	if got := goodsFootprintOf(t, pool, csID, c.variant); got != before {
		t.Fatalf("the refused payment wrote\n got %+v\nwant %+v", got, before)
	}
}
