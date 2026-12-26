//go:build integration

// allpay_paid_closed_order_integration_test.go — a buyer paid at AllPay, the
// notification was lost and nobody could ask until the order was closed. The
// job payment.allpay_cancel_links finds the payment and settles it once:
// tickets and goods when they are still there, else the whole money goes back.
//
// Run with:
//
//	go test -tags integration ./apps/backend/internal/platform/httpserver/ \
//	    -run 'TestAllPayPaidClosed|TestCancelAsks_SecondBuyer'
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hfeed"
)

// closedOrder is an order of 2 places, with goods a cart of 2 places and 1
// product (stock 4), that ended unpaid as far as arena knows.
type closedOrder struct {
	*allpayFixture
	stub *stubAllPayServer
	srv  *Server
	cs   uuid.UUID
	cart *lcCart
	// seats are the numbered seats of the order, if it has any.
	seats []string
	r     *hfeed.PaymentRecoverer
}

func newClosedOrder(t *testing.T, goods bool) *closedOrder {
	t.Helper()
	o := &closedOrder{}
	if goods {
		o.cart = newLiveCart(t)
		o.allpayFixture, o.stub, o.srv, o.cs = o.cart.allpayFixture, o.cart.stub, o.cart.srv, o.cart.cs
	} else {
		base, done := lateFixture(t, t.Context(), integrationPool(t), "apc")
		t.Cleanup(done)
		o.allpayFixture, o.stub = base, newStubAllPayServer(t, base)
		o.srv = allpayServer(t, base.pool, o.stub)
		o.cs = uuid.MustParse(lateStartCheckout(t, o.srv, base, nil).CheckoutSession.ID)
	}
	o.r = testPaymentRecoverer(o.pool, o.srv, o.stub)
	return o
}

// close ends the order through the sweeps. A question that failed before is
// stamped as asked: the stamp is no answer.
func (o *closedOrder) close(t *testing.T) {
	t.Helper()
	if o.cart != nil {
		o.cart.pageEnded(t, true, 16)
		sweepHolds(t, t.Context(), o.pool)
	} else {
		endHold(t, t.Context(), o.pool, o.cs)
	}
	lsExec(t, o.allpayFixture, `UPDATE payment_intents SET provider_checked_at = now() WHERE checkout_session_id = $1`, o.cs)
	if s := lsRead(t, o.allpayFixture, o.cs); s.Checkout != "expired" || s.Order != "expired" || s.LiveHolds != 0 {
		t.Fatalf("%+v; want a closed order", s)
	}
}

func (o *closedOrder) placesGone(t *testing.T) {
	t.Helper()
	lsExec(t, o.allpayFixture, `UPDATE session_seats SET status = 'sold' WHERE session_id = $1 AND kind = 'ga_unit'`, o.sessionID)
	lsExec(t, o.allpayFixture, `UPDATE inventory_ledger SET capacity_sold = (SELECT count(*) FROM session_seats WHERE session_id = $1 AND status = 'sold')
		WHERE session_id = $1 AND tier_id IS NULL`, o.sessionID)
}

func (o *closedOrder) pass(t *testing.T) {
	t.Helper()
	retryNow(t, o.pool, o.cs.String())
	runLinksPass(t, o.pool, o.orgID, o.r)
}

// settledOnce: exactly one issue of tickets and goods, or exactly one refund of
// the whole payment. Nothing that comes later changes it.
func (o *closedOrder) settledOnce(t *testing.T, refunded bool, hook []byte) {
	t.Helper()
	read := func() (lsState, lcGoods, int) {
		var g lcGoods
		if o.cart != nil {
			g = o.cart.goods(t)
		}
		var issues int
		if err := o.pool.QueryRow(context.Background(), `SELECT count(*) FROM worker_jobs
			WHERE job_type = 'checkout.issue_tickets' AND payload->>'checkout_session_id' = $1`, o.cs.String()).Scan(&issues); err != nil {
			t.Fatal(err)
		}
		return lsRead(t, o.allpayFixture, o.cs), g, issues
	}
	_, _, issues := read()
	runIssueJobs(t, t.Context(), o.srv, o.cs)
	s, g, _ := read()
	if refunded {
		parts := int64(1)
		if o.cart != nil {
			parts = 2 // tickets and goods
		}
		if s.Outcome != "refund_requested" || s.Late != 1 || s.Letters != 1 || s.Refunds != parts || s.Refunded != s.Paid || s.Paid == 0 ||
			s.Tickets != 0 || issues != 0 || s.PlacesHeld != 0 {
			t.Errorf("%+v, %d ticket jobs; want one full refund", s, issues)
		}
		if o.cart != nil && (g.Sold != 0 || g.Held != 0 || g.Stock != 4) {
			t.Errorf("goods = %+v; want all 4 on the shelf", g)
		}
	} else {
		lsWantPaid(t, s, 2, o.seats...)
		if s.Outcome != "reacquired" || s.Late != 1 || issues != 1 || s.PlacesSold != 2 {
			t.Errorf("%+v, %d ticket jobs; want one issue of 2 tickets", s, issues)
		}
		if o.cart != nil && g.shelf() != (lcGoods{Order: "paid", Stock: 3, Sold: 1}) {
			t.Errorf("goods = %+v; want one sale", g)
		}
	}
	wantLink := ""
	_ = o.pool.QueryRow(t.Context(), `SELECT COALESCE((SELECT outcome FROM payment_link_cancellations k JOIN payment_intents p ON p.id = k.payment_intent_id
		WHERE p.checkout_session_id = $1), '')`, o.cs).Scan(&wantLink)
	if wantLink == "pending" {
		o.pass(t) // a pass that lost the race: there is nothing left to do
	}
	if code, body := postAllPayWebhook(t, o.srv, o.configWebhookPath(), hook); code != http.StatusOK {
		t.Fatalf("a notice after it = %d %s", code, body)
	}
	o.pass(t)
	runIssueJobs(t, t.Context(), o.srv, o.cs)
	if s2, g2, _ := read(); !reflect.DeepEqual(s, s2) || g != g2 {
		t.Errorf("a late notice and another pass changed\n%+v %+v to\n%+v %+v", s, g, s2, g2)
	}
}

func newClosedSeatsOrder(t *testing.T) *closedOrder {
	t.Helper()
	f := newLateSeatsFixture(t, "aps", 4, false)
	o := &closedOrder{allpayFixture: f.allpayFixture, stub: f.stub, srv: f.srv, seats: []string{"A|1|1", "A|1|2"}}
	_, o.cs = f.start(t, f.cart("", 0, o.seats...))
	o.r = testPaymentRecoverer(o.pool, o.srv, o.stub)
	return o
}

func forTicketsAndCart(t *testing.T, run func(*testing.T, bool)) {
	for _, goods := range []bool{false, true} {
		t.Run(map[bool]string{false: "tickets", true: "cart"}[goods], func(t *testing.T) { run(t, goods) })
	}
}

func TestAllPayPaidClosed_SilentUntilClosed(t *testing.T) {
	forTicketsAndCart(t, func(t *testing.T, goods bool) {
		for _, gone := range []bool{false, true} {
			t.Run(map[bool]string{false: "places_free", true: "places_gone"}[gone], func(t *testing.T) {
				o := newClosedOrder(t, goods)
				hook := lsNotice(t, o.allpayFixture, o.stub, o.cs.String())
				o.stub.set(func(s *stubAllPayServer) { s.down = true })
				o.close(t)
				if gone {
					o.placesGone(t)
				}
				for range 2 {
					o.pass(t)
				}
				wantLink(t, o.pool, o.cs.String(), "pending", 2)
				o.stub.set(func(s *stubAllPayServer) { s.down = false })
				o.pass(t)
				wantLink(t, o.pool, o.cs.String(), "already_paid", 3)
				o.settledOnce(t, gone, hook)
			})
		}
	})
}

// The keys of the account stopped working, or were replaced by those of another
// merchant, who does not know the payment; or the account was set up again as a
// new configuration and the old one stays dead.
func TestAllPayPaidClosed_ReplacedKeys(t *testing.T) {
	const broken = `UPDATE payment_provider_configs SET public_config = jsonb_build_object('was', secrets), secrets = $2::jsonb WHERE id = $1`
	const mended = `UPDATE payment_provider_configs SET secrets = public_config->'was', public_config = '{}' WHERE id = $1`
	forTicketsAndCart(t, func(t *testing.T, goods bool) {
		for _, how := range []string{"refused", "another_merchant", "new_configuration"} {
			t.Run(how, func(t *testing.T) {
				o := newClosedOrder(t, goods)
				hook := lsNotice(t, o.allpayFixture, o.stub, o.cs.String())
				var secrets map[string]any
				var raw []byte
				if err := o.pool.QueryRow(t.Context(), `SELECT secrets FROM payment_provider_configs WHERE id = $1`, o.configID).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &secrets); err != nil {
					t.Fatal(err)
				}
				for k, v := range secrets {
					if v == o.login {
						secrets[k] = "other-" + o.login
					}
				}
				other, _ := json.Marshal(secrets)
				if how != "refused" {
					o.stub.account("other-"+o.login, o.apiKey)
				}
				lsExec(t, o.allpayFixture, broken, o.configID, string(other))
				o.close(t)
				for range 2 {
					o.pass(t)
				}
				wantLink(t, o.pool, o.cs.String(), "pending", 2)
				if how == "new_configuration" {
					lsExec(t, o.allpayFixture, `UPDATE payment_provider_configs SET is_active = false, deleted_at = now() WHERE id = $1`, o.configID)
					lsExec(t, o.allpayFixture, `INSERT INTO payment_provider_configs (org_id, provider, mode, provider_account_id, public_config, secrets, status, is_active)
						SELECT org_id, provider, mode, provider_account_id, '{}', public_config->'was', status, true FROM payment_provider_configs WHERE id = $1`, o.configID)
					for range 2 { // the old keys and the new ones in turns
						o.pass(t)
					}
					lsExec(t, o.allpayFixture, mended, o.configID) // for the late notice
				} else {
					lsExec(t, o.allpayFixture, mended, o.configID)
					o.pass(t)
				}
				o.settledOnce(t, false, hook)
			})
		}
	})
}

func TestAllPayPaidClosed_SettlingFailsOnce(t *testing.T) {
	forTicketsAndCart(t, func(t *testing.T, goods bool) {
		o := newClosedOrder(t, goods)
		hook := lsNotice(t, o.allpayFixture, o.stub, o.cs.String())
		o.close(t)
		apply, calls := o.r.Apply, 0
		o.r.Apply = func(ctx context.Context, src hcheckout.ConfirmedPaymentSource, ev payments.NormalizedEvent) error {
			if calls++; calls == 1 {
				return errors.New("injected")
			}
			return apply(ctx, src, ev)
		}
		o.pass(t)
		wantLink(t, o.pool, o.cs.String(), "pending", 1)
		if s := lsRead(t, o.allpayFixture, o.cs); s.Paid != 0 || s.Late != 0 || s.Order != "expired" {
			t.Fatalf("%+v; a failed settlement leaves nothing", s)
		}
		o.pass(t)
		wantLink(t, o.pool, o.cs.String(), "already_paid", 2)
		o.settledOnce(t, false, hook)
	})
}

// The late notice and two passes of the job, all at once.
func TestAllPayPaidClosed_NoticeAndTwoPasses(t *testing.T) {
	forTicketsAndCart(t, func(t *testing.T, goods bool) {
		for round := range 20 {
			gone := round%2 == 1
			o := newClosedOrder(t, goods)
			hook := lsNotice(t, o.allpayFixture, o.stub, o.cs.String())
			o.close(t)
			if gone {
				o.placesGone(t)
			}
			gate := make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				<-gate
				postAllPayWebhook(t, o.srv, o.configWebhookPath(), hook)
			})
			for range 2 {
				r := testPaymentRecoverer(o.pool, o.srv, o.stub)
				wg.Go(func() {
					<-gate
					runLinksPass(t, o.pool, o.orgID, r)
				})
			}
			close(gate)
			wg.Wait()
			// AllPay repeats a notice that was not answered 200.
			o.settledOnce(t, gone, hook)
			if t.Failed() {
				t.Fatalf("round %d", round)
			}
		}
	})
}

func TestAllPayPaidClosed_UnpaidStaysClosed(t *testing.T) {
	forTicketsAndCart(t, func(t *testing.T, goods bool) {
		o := newClosedOrder(t, goods)
		o.close(t)
		before := lsRead(t, o.allpayFixture, o.cs)
		for range 2 {
			o.pass(t)
			wantLink(t, o.pool, o.cs.String(), "cancelled", 1)
			if s := lsRead(t, o.allpayFixture, o.cs); !reflect.DeepEqual(s, before) {
				t.Errorf("%+v became %+v", before, s)
			}
		}
	})
}

// In this order for certain: the silent cart is closed, another buyer pays for
// the last piece, then the first payment is found.
func TestCancelAsks_SecondBuyerTakesTheLastPiece(t *testing.T) {
	for _, how := range []string{"notice", "job"} {
		t.Run(how, func(t *testing.T) {
			o := newClosedOrder(t, true)
			c := o.cart
			lsExec(t, o.allpayFixture, `UPDATE shop_variants SET stock = 1 WHERE id = $1`, c.variant)
			o.close(t)
			code, out, _ := postJSON(t, o.srv, "/v1/public/feeds/"+o.feedToken+"/checkout/start", map[string]any{
				"session_id": o.sessionID.String(), "tier_id": o.tierID.String(), "qty": 1, "return_url": hostedTicketsBaseURL + "/shows/last",
				"buyer":      map[string]any{"email": "last-" + o.buyerMail, "name": "Last Buyer", "phone": o.buyerPhone},
				"consent":    map[string]any{"accepted": true},
				"shop_items": []any{checkoutShopItem(o.sessionID, c.variant, 1)}, "age_confirmed": true,
			})
			if code != http.StatusCreated {
				t.Fatalf("the second buyer's checkout = %d %v", code, out)
			}
			second := uuid.MustParse(out["checkout_session"].(map[string]any)["id"].(string))
			lsPay(t, o.srv, o.allpayFixture, o.stub, second.String())
			runIssueJobs(t, t.Context(), o.srv, second)
			hook := lsNotice(t, o.allpayFixture, o.stub, o.cs.String())
			for range 2 {
				if how == "job" {
					o.pass(t)
				} else if code, body := postAllPayWebhook(t, o.srv, o.configWebhookPath(), hook); code != http.StatusOK {
					t.Fatalf("notice = %d %s", code, body)
				}
			}
			runIssueJobs(t, t.Context(), o.srv, o.cs)
			lsWantPaid(t, lsRead(t, o.allpayFixture, o.cs), 2)
			lsWantPaid(t, lsRead(t, o.allpayFixture, second), 1)
			// The organizer decides about the piece that is not there.
			if g := c.goods(t); g.Order != "manual_review" || g.Sold != 0 || g.Stock != 0 {
				t.Errorf("the first buyer's goods = %+v; want them with the operator", g)
			}
			c.cs = second
			if g := c.goods(t); g.Order != "paid" || g.Sold != 1 {
				t.Errorf("the second buyer's goods = %+v; want one sale", g)
			}
		})
	}
}

// The refund of a payment found late obeys the rule of disputes: while the
// buyer's bank decides, nothing is sent; without a dispute it is sent once.
func TestAllPayPaidClosed_RefundWaitsForADispute(t *testing.T) {
	forTicketsAndCart(t, func(t *testing.T, goods bool) {
		for _, disputed := range []bool{true, false} {
			t.Run(map[bool]string{true: "disputed", false: "no_dispute"}[disputed], func(t *testing.T) {
				o := newClosedOrder(t, goods)
				t.Cleanup(func() { lsExec(t, o.allpayFixture, `DELETE FROM payment_disputes WHERE org_id = $1`, o.orgID) })
				o.stub.markPaid(t, o.cs.String())
				o.close(t)
				o.placesGone(t)
				if disputed {
					lsExec(t, o.allpayFixture, `INSERT INTO payment_disputes (org_id, provider, provider_dispute_id, channel, payment_intent_id, config_id,
							amount_minor, currency, reason, provider_status, state)
						SELECT org_id, 'allpay', 'dp_' || id::text, 'api', id, $2, amount, currency, 'fraudulent', 'needs_response', 'needs_response'
						FROM payment_intents WHERE checkout_session_id = $1`, o.cs, o.configID)
				}
				o.pass(t)
				wantLink(t, o.pool, o.cs.String(), "already_paid", 1)
				rows, err := o.pool.Query(t.Context(), `SELECT r.id FROM refunds r JOIN payment_intents p ON p.id = r.payment_intent_id
					WHERE p.checkout_session_id = $1`, o.cs)
				if err != nil {
					t.Fatal(err)
				}
				ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
				if err != nil || len(ids) == 0 {
					t.Fatalf("refunds = %v, %v; want the refund recorded", ids, err)
				}
				for range 2 {
					for _, id := range ids {
						if _, err := o.srv.refundEngine().Drive(t.Context(), id); err != nil {
							t.Fatal(err)
						}
					}
				}
				var returned int64
				for _, n := range o.stub.refundsOf(o.cs.String()) {
					returned += n
				}
				want := lsRead(t, o.allpayFixture, o.cs).Paid
				if disputed {
					want = 0
				}
				if returned != want {
					t.Errorf("AllPay returned %d; want %d", returned, want)
				}
			})
		}
	})
}

// leftToOrganizer: the date or the event is cancelled or deleted, so the order
// is paid without tickets, nothing goes back by itself and the goods of the cart
// are sold. Nothing that comes later changes it.
func (o *closedOrder) leftToOrganizer(t *testing.T, hook []byte) {
	t.Helper()
	for _, when := range []string{"settled", "after a repeat"} {
		runIssueJobs(t, t.Context(), o.srv, o.cs)
		if s := lsRead(t, o.allpayFixture, o.cs); s.Order != "paid" || s.Checkout != "completed" || s.Outcome != "organizer_decides" ||
			s.Late != 1 || s.Letters != 1 || s.Refunds != 0 || s.Tickets != 0 || s.PlacesHeld != 0 || s.PlacesSold != 0 {
			t.Errorf("%s: %+v; want a paid order without tickets that waits for the organizer", when, s)
		}
		if o.cart != nil {
			if g := o.cart.goods(t); g.shelf() != (lcGoods{Order: "paid", Stock: 3, Sold: 1}) {
				t.Errorf("%s: goods = %+v; want one sale", when, g)
			}
		}
		if code, body := postAllPayWebhook(t, o.srv, o.configWebhookPath(), hook); code != http.StatusOK {
			t.Fatalf("a notice after it = %d %s", code, body)
		}
		o.pass(t)
	}
}

// The payment is found when nobody can go to the date any more: its places are
// free, but they are not taken again. After a cancellation or a deletion, of the
// date or of the event, the organizer decides (package dategone); after the end
// of the date the money goes back once. A date that has begun still sells.
func TestAllPayPaidClosed_DateCancelledOrOver(t *testing.T) {
	dates := map[string]string{
		"cancelled":       `UPDATE sessions SET status = 'cancelled' WHERE id = $1`,
		"event_cancelled": `UPDATE events SET status = 'cancelled' WHERE id = (SELECT event_id FROM sessions WHERE id = $1)`,
		"date_deleted":    `UPDATE sessions SET deleted_at = now() WHERE id = $1`,
		"event_deleted":   `UPDATE events SET deleted_at = now() WHERE id = (SELECT event_id FROM sessions WHERE id = $1)`,
		"over":            `UPDATE sessions SET start_at = now() - interval '3 hours', end_at = now() - interval '1 minute' WHERE id = $1`,
		"begun":           `UPDATE sessions SET start_at = now() - interval '1 hour', end_at = now() + interval '1 hour' WHERE id = $1`,
	}
	orders := map[string]func(*testing.T) *closedOrder{
		"general_admission": func(t *testing.T) *closedOrder { return newClosedOrder(t, false) },
		"seats":             newClosedSeatsOrder,
		"cart":              func(t *testing.T) *closedOrder { return newClosedOrder(t, true) },
	}
	for kind, build := range orders {
		for date, sql := range dates {
			for _, how := range []string{"notice", "job"} {
				t.Run(kind+"/"+date+"/"+how, func(t *testing.T) {
					o := build(t)
					hook := lsNotice(t, o.allpayFixture, o.stub, o.cs.String())
					o.close(t)
					lsExec(t, o.allpayFixture, sql, o.sessionID)
					if how == "job" {
						o.pass(t)
						wantLink(t, o.pool, o.cs.String(), "already_paid", 1)
					} else if code, body := postAllPayWebhook(t, o.srv, o.configWebhookPath(), hook); code != http.StatusOK {
						t.Fatalf("notice = %d %s", code, body)
					}
					want := ""
					switch date {
					case "over", "begun":
						if date == "over" {
							want = "date_over"
						}
						o.settledOnce(t, date == "over", hook)
					default:
						o.leftToOrganizer(t, hook)
					}
					if got := lsRead(t, o.allpayFixture, o.cs).Reason; got != want {
						t.Errorf("reason = %q; want %q", got, want)
					}
				})
			}
		}
	}
}
