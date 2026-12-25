//go:build integration

// worker_goods_settlement_integration_test.go — a cart "tickets + goods" whose
// payment is settled without the provider's webhook, and a cart whose goods
// were closed before the payment that succeeded. The job under test is the one
// arena-worker runs (NewPaymentRecoverer).
package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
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

// age makes the attempt ten minutes old and not asked about yet.
func (c goodsCart) age(t *testing.T, pool *pgxpool.Pool, csID uuid.UUID) {
	t.Helper()
	// The hold ages with its attempt: an attempt older than the hold means
	// that /recover replaced the hold.
	shopCartExec(t, pool, `UPDATE reservations SET created_at = now() - interval '11 minutes'
		WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, csID)
	shopCartExec(t, pool, `UPDATE payment_intents SET created_at = now() - interval '10 minutes', provider_checked_at = NULL
		WHERE checkout_session_id = $1`, csID)
}

// runWorker runs the job once, as if the attempt were ten minutes old and had
// not been asked about yet.
func (c goodsCart) runWorker(t *testing.T, pool *pgxpool.Pool, csID uuid.UUID) (failed int) {
	t.Helper()
	c.age(t, pool, csID)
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

// recoverTicketsOnly prepares a cart, ends its hold (expired, or released), takes
// the places again with /recover and records the new payment as the payment
// start does: for what the checkout owes now, the tickets alone.
func (c goodsCart) recoverTicketsOnly(t *testing.T, pool *pgxpool.Pool, released bool) (csID uuid.UUID, tickets int64) {
	t.Helper()
	ctx, q := t.Context(), gen.New(pool)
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
	if released {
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
	if cs, err = q.GetCheckoutSessionByID(ctx, cs.ID); err != nil {
		t.Fatal(err)
	}
	tickets, goods, err := hcheckout.PayableTotal(ctx, pool, cs)
	if err != nil || tickets <= 0 || goods != 0 {
		t.Fatalf("payable after recover: tickets %d, goods %d, err %v", tickets, goods, err)
	}
	shopCartExec(t, pool, `INSERT INTO payment_intents
		(checkout_session_id, org_id, provider, provider_payment_id, amount, shop_amount, currency, state,
		 hosted_checkout_url, provider_config_id, provider_mode)
		SELECT $1, org_id, provider, $3, $4, 0, 'ILS', 'created', 'https://pay.example.test/page', id, mode
		FROM payment_provider_configs WHERE id = $2`, cs.ID, c.f.configID, uuid.NewString(), tickets)
	return cs.ID, tickets
}

// arrive makes the provider report the checkout's payment paid with amount.
func (c goodsCart) arrive(t *testing.T, pool *pgxpool.Pool, csID uuid.UUID, amount int64) {
	t.Helper()
	pis, err := gen.New(pool).ListPaymentIntentsByCheckout(t.Context(), csID)
	if err != nil || len(pis) != 1 {
		t.Fatalf("payments of the checkout = %d, err %v", len(pis), err)
	}
	c.stub.paidOrder(c.f.login, *pis[0].ProviderPaymentID, amount, "ILS")
}

// cancel is the buyer's cancel. It needs AllPay to know the page and to say that
// nobody paid.
func (c goodsCart) cancel(t *testing.T, pool *pgxpool.Pool, csID uuid.UUID) {
	t.Helper()
	pis, err := gen.New(pool).ListPaymentIntentsByCheckout(t.Context(), csID)
	if err != nil || len(pis) != 1 {
		t.Fatalf("payments of the checkout = %d, err %v", len(pis), err)
	}
	ref := *pis[0].ProviderPaymentID
	c.stub.paidOrder(c.f.login, ref, pis[0].Amount, "ILS")
	c.stub.set(func(s *stubAllPayServer) { s.ledger[ref].status = 0 })
	var token string
	if err := pool.QueryRow(t.Context(), `SELECT checkout_token FROM checkout_sessions WHERE id = $1`, csID).Scan(&token); err != nil {
		t.Fatal(err)
	}
	if code, body := postCancel(t, c.srv, token); code != http.StatusOK || body["cancelled"] != true {
		t.Fatalf("cancel = %d %v", code, body)
	}
}

// ticketsOnlyRefunded is a recovered cart whose tickets-only payment came after
// the buyer's cancel: all of it goes back once, the closed goods are untouched.
func ticketsOnlyRefunded(tickets int64) goodsFootprint {
	return goodsFootprint{
		Intent: "succeeded", Checkout: "abandoned", Tickets: "cancelled", Goods: "expired",
		Stock: 4, Available: 4, Moves: "release:2 reserve:-2", LateLetters: 1, Refunds: 1, RefundSum: int(tickets),
	}
}

func TestSharedCartLateTicketsPaymentAfterRecoverIsRefundedOnce(t *testing.T) {
	for _, tc := range []struct {
		path string
		free bool
	}{{"webhook", false}, {"worker", false}, {"webhook", true}, {"worker", true}} {
		t.Run(goodsKind(tc.free)+"/"+tc.path, func(t *testing.T) {
			pool := integrationPool(t)
			c := newGoodsCart(t, pool, tc.free)
			csID, tickets := c.recoverTicketsOnly(t, pool, false)
			c.cancel(t, pool, csID)
			c.arrive(t, pool, csID, tickets)
			want := ticketsOnlyRefunded(tickets)
			if tc.free {
				want.Goods = "cancelled" // part of the payment: closed with its refund
			}
			for _, when := range []string{"late payment", "repeated"} {
				if tc.path == "webhook" {
					c.postPaid(t, pool, csID)
				} else if failed := c.runWorker(t, pool, csID); failed != 0 {
					t.Fatalf("%s: the worker failed %d payment(s)", when, failed)
				}
				if got := goodsFootprintOf(t, pool, csID, c.variant); got != want {
					t.Fatalf("%s\n got %+v\nwant %+v", when, got, want)
				}
			}
		})
	}
}

// An operator decides a tickets-only payment parked after /recover. It is an
// ordinary ticket payment: "succeeded" is never answered without the tickets, and
// the goods closed before it are neither held again nor in the way.
func TestSharedCartOperatorDecidesTicketsPaymentAfterRecover(t *testing.T) {
	for _, tc := range []struct {
		name, outcome string
		short         int64 // what the provider charged less
		code          int
		answer        string
		want          func(*goodsFootprint)
	}{
		{"another amount is not sold", "succeeded", 100, http.StatusConflict, "payment_intent.refund_only", func(*goodsFootprint) {}},
		{"another amount is closed", "failed", 100, http.StatusOK, "", func(f *goodsFootprint) {
			f.Intent, f.Checkout, f.Tickets = "failed", "abandoned", "cancelled"
		}},
		{"the whole amount is sold", "succeeded", 0, http.StatusOK, "", func(f *goodsFootprint) {
			f.Intent, f.Checkout, f.Tickets, f.IssueJobs = "succeeded", "completed", "paid", 1
		}},
		{"the whole amount is closed", "failed", 0, http.StatusOK, "", func(f *goodsFootprint) {
			f.Intent, f.Checkout, f.Tickets = "failed", "abandoned", "cancelled"
		}},
		{"the whole amount is returned", "refund", 0, http.StatusOK, "", func(f *goodsFootprint) {
			f.Intent, f.Checkout, f.Tickets, f.Refunds = "succeeded", "abandoned", "cancelled", 1
		}},
		{"sold, then returned before the tickets are issued", "succeeded", 0, http.StatusOK, "", func(f *goodsFootprint) {
			f.Intent, f.Checkout, f.Tickets, f.IssueJobs = "succeeded", "completed", "paid", 1
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := integrationPool(t)
			c := newGoodsCart(t, pool, false)
			csID, tickets := c.recoverTicketsOnly(t, pool, false)
			if tc.short == 0 {
				// Reported failed first, then paid: parked as well.
				shopCartExec(t, pool, `UPDATE payment_intents SET state = 'failed' WHERE checkout_session_id = $1`, csID)
			}
			c.arrive(t, pool, csID, tickets-tc.short)
			c.postPaid(t, pool, csID)
			want := goodsFootprint{
				Intent: "manual_review", Checkout: "pricing_confirmed", Tickets: "pending_payment", Goods: "expired",
				Stock: 4, Available: 4, Moves: "release:2 reserve:-2",
			}
			if tc.short == 0 {
				want.Checkout, want.Tickets = "manual_review", "manual_review"
			}
			if got := goodsFootprintOf(t, pool, csID, c.variant); got != want {
				t.Errorf("parked\n got %+v\nwant %+v", got, want)
			}
			q := gen.New(pool)
			pis, err := q.ListPaymentIntentsByCheckout(t.Context(), csID)
			if err != nil {
				t.Fatal(err)
			}
			h := hcheckout.New(q, q, q, q, q, q, q, q, q, q, pool, slog.New(slog.NewTextHandler(io.Discard, nil)),
				hcheckout.PricingRules{}, "", "", nil, nil, nil).WithShopPayments(shop.New(pool, nil)).
				WithRowOrgAccess(func(_ http.ResponseWriter, _ *http.Request, id uuid.UUID, write bool, _, _ string) bool {
					return id == c.f.orgID && write
				})
			h.WithRefundEngine(c.srv.refundEngine())
			r := chi.NewRouter()
			r.Post("/{id}", h.HandleTransitionPaymentIntent)
			r.Post("/refunds", h.HandleCreateRefund)
			r.Post("/refunds/{id}/approve", h.HandleApproveRefund)
			post := func(path, body string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, httptest.NewRequestWithContext(auth.WithActor(t.Context(), auth.Actor{ID: uuid.NewString()}),
					http.MethodPost, path, strings.NewReader(body)))
				return w
			}
			refund := func() *httptest.ResponseRecorder {
				w := post("/refunds", fmt.Sprintf(`{"payment_intent_id":%q,"amount":%d,"currency":"ILS"}`, pis[0].ID, tickets))
				var out struct {
					Refund struct {
						ID string `json:"id"`
					} `json:"refund"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusCreated {
					t.Fatalf("refund = %d %s", w.Code, w.Body)
				}
				return post("/refunds/"+out.Refund.ID+"/approve", "{}")
			}
			var w *httptest.ResponseRecorder
			if tc.outcome == "refund" {
				w, want.RefundSum = refund(), int(tickets)
			} else {
				w = post("/"+pis[0].ID.String(), `{"state":"`+tc.outcome+`"}`)
			}
			if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.answer) {
				t.Fatalf("decision = %d %s; want %d %s", w.Code, w.Body, tc.code, tc.answer)
			}
			tc.want(&want)
			if got := goodsFootprintOf(t, pool, csID, c.variant); got != want {
				t.Fatalf("decided\n got %+v\nwant %+v", got, want)
			}
			if !strings.HasPrefix(tc.name, "sold, then") {
				return
			}
			// The issuance is given up and closes the hold: the conversion job
			// has nothing to do, for this hold and for the one that ended.
			if w := refund(); w.Code != http.StatusOK {
				t.Fatalf("refund of the sold payment = %d %s", w.Code, w.Body)
			}
			if err := issueJobHandler(c.srv)(t.Context(), []byte(fmt.Sprintf(`{"checkout_session_id":%q}`, csID))); err != nil {
				t.Fatalf("issue job: %v", err)
			}
			rows, err := pool.Query(t.Context(), `SELECT id FROM reservations WHERE session_id = $1`, c.f.sessionID)
			if err != nil {
				t.Fatal(err)
			}
			holds, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
			if err != nil || len(holds) != 2 {
				t.Fatalf("holds = %d, err %v", len(holds), err)
			}
			for _, id := range holds {
				if err := c.srv.checkoutHandler().ConvertReservationTx(t.Context(), id); err != nil {
					t.Fatalf("convert job: %v", err)
				}
			}
			want.Tickets, want.Refunds, want.RefundSum = "refunded", 1, int(tickets)
			if got := goodsFootprintOf(t, pool, csID, c.variant); got != want {
				t.Fatalf("returned before the issuance\n got %+v\nwant %+v", got, want)
			}
			if held, sold := placesOf(t, t.Context(), pool, c.f.sessionID); held != 0 || sold != 0 {
				t.Fatalf("held %d sold %d; want the places on sale", held, sold)
			}
		})
	}
}

// The webhook and the worker apply one payment at the same moment: both have
// made their plan and wait for the payment row when it is let go.
func TestCheckoutPaymentRecover_WebhookAndWorkerAtOnce(t *testing.T) {
	pool := integrationPool(t)
	paid := goodsFootprint{
		Intent: "succeeded", Checkout: "completed", Tickets: "paid", Goods: "paid", GoodsPaid: true, GoodsBound: true,
		Stock: 2, Available: 2, Moves: "reserve:-2 sale:-2", Events: "v1.shop.order.paid", IssueJobs: 1,
	}
	for round := range 20 {
		kind := []string{"priced", "free", "tickets after recover", "cancelled after recover"}[round%4]
		workerFirst := round/4%2 == 0
		t.Run(fmt.Sprintf("%02d %s worker first %t", round, kind, workerFirst), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			c := newGoodsCart(t, pool, kind == "free")
			var csID uuid.UUID
			want := paid
			if strings.HasSuffix(kind, "after recover") {
				var tickets int64
				csID, tickets = c.recoverTicketsOnly(t, pool, false)
				want = goodsFootprint{
					Intent: "succeeded", Checkout: "completed", Tickets: "paid", Goods: "expired",
					Stock: 4, Available: 4, Moves: "release:2 reserve:-2", IssueJobs: 1,
				}
				if kind == "cancelled after recover" {
					c.cancel(t, pool, csID)
					want = ticketsOnlyRefunded(tickets)
				}
				c.arrive(t, pool, csID, tickets)
			} else {
				csID, _ = startLinkedShopForCloseTest(t, c.f, c.srv, c.variant, 2)
				c.stub.markPaid(t, csID.String())
			}
			pis, err := gen.New(pool).ListPaymentIntentsByCheckout(ctx, csID)
			if err != nil || len(pis) != 1 {
				t.Fatalf("payments = %d, err %v", len(pis), err)
			}
			hook := c.f.webhook(t, *pis[0].ProviderPaymentID, 1, pis[0].Amount, c.f.apiKey)
			c.age(t, pool, csID)

			// The worker stops with the provider's answer in hand, so that its
			// own bookkeeping writes are done before the row is locked.
			r := testPaymentRecoverer(pool, c.srv, c.stub)
			apply, atApply, letGo := r.Apply, make(chan struct{}), make(chan struct{})
			r.Apply = func(ctx context.Context, src hcheckout.ConfirmedPaymentSource, ev payments.NormalizedEvent) error {
				close(atApply)
				<-letGo
				return apply(ctx, src, ev)
			}
			workerDone, hookDone := make(chan error, 1), make(chan int, 1)
			go func() {
				_, err := r.ReconcileUnsettledPayments(ctx, 100)
				workerDone <- err
			}()
			select {
			case <-atApply:
			case <-ctx.Done():
				t.Fatal("the worker did not reach the payment")
			}
			blocker, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
			if _, err := blocker.Exec(ctx, `SELECT 1 FROM payment_intents WHERE id = $1 FOR UPDATE`, pis[0].ID); err != nil {
				t.Fatal(err)
			}
			waiting := func(n int) {
				t.Helper()
				for {
					var got int
					if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
						WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&got); err != nil {
						t.Fatalf("waiting for %d at the payment row: %v", n, err)
					}
					if got == n {
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			startHook := func() {
				go func() {
					code, _ := postAllPayWebhook(t, c.srv, c.f.configWebhookPath(), hook)
					hookDone <- code
				}()
			}
			if workerFirst {
				close(letGo)
				waiting(1)
				startHook()
			} else {
				startHook()
				waiting(1)
				close(letGo)
			}
			waiting(2)
			if err := blocker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-workerDone; err != nil {
				t.Fatal(err)
			}
			if code := <-hookDone; code != http.StatusOK {
				t.Errorf("webhook = %d", code)
			}
			if got := goodsFootprintOf(t, pool, csID, c.variant); got != want {
				t.Fatalf("after the race\n got %+v\nwant %+v", got, want)
			}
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
			c := newGoodsCart(t, pool, tc.free)
			csID, tickets := c.recoverTicketsOnly(t, pool, tc.released)
			closed := "expired"
			if tc.released {
				closed = "cancelled"
			}
			if tc.soldOut {
				shopCartExec(t, pool, `UPDATE shop_variants SET stock = 1 WHERE id = $1`, c.variant)
			}

			c.arrive(t, pool, csID, tickets)
			pay := func() {
				t.Helper()
				if tc.path == "worker" {
					if failed := c.runWorker(t, pool, csID); failed != 0 {
						t.Fatalf("the worker failed %d payment(s)", failed)
					}
					return
				}
				c.postPaid(t, pool, csID)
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
			if got := goodsFootprintOf(t, pool, csID, c.variant); got != want {
				t.Fatalf("paid after recover\n got %+v\nwant %+v", got, want)
			}
			pay()
			c.postPaid(t, pool, csID)
			if got := goodsFootprintOf(t, pool, csID, c.variant); got != want {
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
