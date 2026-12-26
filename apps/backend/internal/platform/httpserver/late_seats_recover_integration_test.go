//go:build integration

// late_seats_recover_integration_test.go — numbered seats after their hold has
// ended, against a live database and the real router, only the payment
// provider stubbed:
//
//   - a payment made in time takes the SAME seats again when all of them are
//     free, and is refunded in full when any of them is not;
//   - POST /v1/public/checkout/{token}/recover refuses a hold that had
//     numbered seats before it writes anything, and keeps working for general
//     admission;
//   - a paid notice of the page opened before /recover settles on its first
//     delivery and never leaves a second hold behind.
//
// Run with:
//
//	go test -tags integration ./apps/backend/internal/platform/httpserver/ \
//	    -run 'TestLateSeats|TestRecoverSeats|TestRecoverGA'
package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
)

// lateSeatsFixture is a session with numbered seats A|1|1..n; a hybrid one
// keeps the five general admission places of the base fixture (tier tierID)
// and its seats belong to seatTier.
type lateSeatsFixture struct {
	*allpayFixture
	srv      *Server
	stub     *stubAllPayServer
	seatTier uuid.UUID
	hybrid   bool
}

func lsExec(t *testing.T, f *allpayFixture, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func newLateSeatsFixture(t *testing.T, label string, seats int, hybrid bool) *lateSeatsFixture {
	t.Helper()
	pool := integrationPool(t)
	base, done := lateFixture(t, t.Context(), pool, label)
	plan, version := uuid.New(), uuid.New()
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `UPDATE sessions SET admission_mode = 'general_admission', seating_plan_version_id = NULL WHERE id = $1`, base.sessionID)
		_, _ = pool.Exec(bg, `DELETE FROM seating_plan_versions WHERE id = $1`, version)
		_, _ = pool.Exec(bg, `DELETE FROM seating_plans WHERE id = $1`, plan)
		done()
	})
	f := &lateSeatsFixture{allpayFixture: base, seatTier: base.tierID, hybrid: hybrid}
	f.stub = newStubAllPayServer(t, base)
	f.srv = allpayServer(t, pool, f.stub)

	mode := "assigned_seats"
	if hybrid {
		mode = "hybrid"
		f.seatTier = uuid.New()
		lsExec(t, base, `INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, price_amount, currency, sort_order)
			VALUES ($1, $2, 'Numbered', 'fixed', 4000, 'ILS', 1)`, f.seatTier, base.sessionID)
	} else {
		lsExec(t, base, `DELETE FROM session_seats WHERE session_id = $1`, base.sessionID)
	}
	lsExec(t, base, `INSERT INTO seating_plans (id, venue_id, owner_org_id, name, plan_type, status)
		VALUES ($1, $2, $3, $4, 'assigned_seats', 'active')`, plan, base.venueID, base.orgID, "Late seats "+label)
	lsExec(t, base, `INSERT INTO seating_plan_versions (id, seating_plan_id, version_number, geometry, geometry_checksum, capacity_seated)
		VALUES ($1, $2, 1, '{}'::jsonb, $3, $4)`, version, plan, "late-seats-"+version.String()[:8], seats)
	lsExec(t, base, `UPDATE sessions SET admission_mode = $3, seating_plan_version_id = $2 WHERE id = $1`, base.sessionID, version, mode)
	lsExec(t, base, `INSERT INTO session_seats (session_id, seat_key, sector_name, row_name, seat_number, tier_id, status, kind)
		SELECT $1, 'A|1|'||g, 'A', '1', g::text, $2, 'available', 'seat' FROM generate_series(1, $3::int) g`, base.sessionID, f.seatTier, seats)
	return f
}

// cart is a checkout/start body of the given seats and, on a hybrid session,
// ga general admission places. who "" is the fixture's buyer.
func (f *lateSeatsFixture) cart(who string, ga int, seats ...string) map[string]any {
	body := map[string]any{"tier_id": "", "qty": 0, "seats": seats}
	if ga > 0 {
		body["ga_items"] = []map[string]any{{"tier_id": f.tierID.String(), "quantity": ga}}
	}
	if who != "" {
		body["buyer"] = map[string]any{"email": who + "-" + f.buyerMail, "name": "Other Buyer", "phone": f.buyerPhone}
	}
	return body
}

func (f *lateSeatsFixture) start(t *testing.T, body map[string]any) (lateStart, uuid.UUID) {
	t.Helper()
	st := lateStartCheckout(t, f.srv, f.allpayFixture, body)
	return st, uuid.MustParse(st.CheckoutSession.ID)
}

// notice is the provider's paid event of the page id for its own amount.
func lsNotice(t *testing.T, f *allpayFixture, stub *stubAllPayServer, page string) []byte {
	t.Helper()
	pi, err := gen.New(f.pool).GetPaymentIntentByProviderID(context.Background(), page)
	if err != nil {
		t.Fatalf("intent %s: %v", page, err)
	}
	stub.markPaid(t, page)
	return f.webhook(t, page, 1, pi.Amount, f.apiKey)
}

func lsPay(t *testing.T, srv *Server, f *allpayFixture, stub *stubAllPayServer, page string) {
	t.Helper()
	if code, body := postAllPayWebhook(t, srv, f.configWebhookPath(), lsNotice(t, f, stub, page)); code != http.StatusOK {
		t.Fatalf("paid notice = %d: %s", code, body)
	}
}

// lsState is everything a purchase of the session may change.
type lsState struct {
	Checkout, Order, Outcome, Reason string
	LedgerHeld, LedgerSold           int
	PlacesHeld, PlacesSold           int
	LiveHolds, Late, Letters         int
	Refunds, Refunded, Paid          int64
	Seats                            []string // of the checkout's active tickets
	Tickets                          int
}

func lsRead(t *testing.T, f *allpayFixture, cs uuid.UUID) lsState {
	t.Helper()
	var s lsState
	if err := f.pool.QueryRow(context.Background(), `
		SELECT cs.state, o.status,
		       COALESCE((SELECT outcome FROM late_payments WHERE checkout_session_id = cs.id ORDER BY created_at LIMIT 1), ''),
		       COALESCE((SELECT reason FROM late_payments WHERE checkout_session_id = cs.id ORDER BY created_at LIMIT 1), ''),
		       (SELECT sum(capacity_held) FROM inventory_ledger WHERE session_id = $2),
		       (SELECT sum(capacity_sold) FROM inventory_ledger WHERE session_id = $2),
		       (SELECT count(*) FROM session_seats WHERE session_id = $2 AND status = 'held'),
		       (SELECT count(*) FROM session_seats WHERE session_id = $2 AND status = 'sold'),
		       (SELECT count(*) FROM reservations WHERE session_id = $2 AND state IN ('draft', 'active')),
		       (SELECT count(*) FROM late_payments WHERE checkout_session_id = cs.id),
		       (SELECT count(*) FROM worker_jobs w JOIN payment_intents p ON p.id::text = w.payload->>'payment_intent_id'
		         WHERE w.job_type IN ('checkout.late_payment_email', 'checkout.payment_after_cancel_email') AND p.checkout_session_id = cs.id),
		       (SELECT count(*) FROM refunds r JOIN payment_intents p ON p.id = r.payment_intent_id WHERE p.checkout_session_id = cs.id),
		       (SELECT COALESCE(sum(r.amount), 0) FROM refunds r JOIN payment_intents p ON p.id = r.payment_intent_id WHERE p.checkout_session_id = cs.id),
		       (SELECT COALESCE(sum(amount), 0) FROM payment_intents WHERE checkout_session_id = cs.id AND state = 'succeeded'),
		       (SELECT COALESCE(array_agg(seat_key ORDER BY seat_key), '{}') FROM tickets
		         WHERE checkout_session_id = cs.id AND status = 'active' AND seat_key LIKE 'A|%'),
		       (SELECT count(*) FROM tickets WHERE checkout_session_id = cs.id AND status = 'active')
		  FROM checkout_sessions cs JOIN orders o ON o.checkout_session_id = cs.id
		 WHERE cs.id = $1`, cs, f.sessionID).
		Scan(&s.Checkout, &s.Order, &s.Outcome, &s.Reason, &s.LedgerHeld, &s.LedgerSold, &s.PlacesHeld, &s.PlacesSold,
			&s.LiveHolds, &s.Late, &s.Letters, &s.Refunds, &s.Refunded, &s.Paid, &s.Seats, &s.Tickets); err != nil {
		t.Fatalf("read the state: %v", err)
	}
	if s.LedgerHeld != s.PlacesHeld || s.LedgerSold != s.PlacesSold {
		t.Errorf("ledger held/sold = %d/%d, places = %d/%d", s.LedgerHeld, s.LedgerSold, s.PlacesHeld, s.PlacesSold)
	}
	return s
}

func lsWantPaid(t *testing.T, s lsState, tickets int, seats ...string) {
	t.Helper()
	if s.Checkout != "completed" || s.Order != "paid" || s.Refunds != 0 || s.Letters != 0 {
		t.Errorf("%+v; want completed/paid without a refund", s)
	}
	seats = slices.Sorted(slices.Values(seats)) // "A|1|10" comes before "A|1|9"
	if s.Tickets != tickets || !slices.Equal(s.Seats, seats) {
		t.Errorf("tickets = %d of seats %v; want %d of %v", s.Tickets, s.Seats, tickets, seats)
	}
	if s.PlacesHeld != 0 {
		t.Errorf("places still held after the sale = %d", s.PlacesHeld)
	}
}

// lsWantRefunded: one full refund, one letter, no ticket, nothing held.
func lsWantRefunded(t *testing.T, s lsState, reason string) {
	t.Helper()
	if s.Checkout != "expired" || s.Order != "expired" || s.Outcome != "refund_requested" || s.Late != 1 || s.Letters != 1 {
		t.Errorf("%+v; want an expired order with one refund_requested late payment", s)
	}
	if s.Refunds != 1 || s.Refunded != s.Paid || s.Paid == 0 {
		t.Errorf("%d refunds of %d for a payment of %d; want one full refund", s.Refunds, s.Refunded, s.Paid)
	}
	if s.Tickets != 0 || s.PlacesHeld != 0 {
		t.Errorf("tickets = %d, places held = %d after a refund; want none", s.Tickets, s.PlacesHeld)
	}
	if s.Reason != reason {
		t.Errorf("reason = %q, want %q", s.Reason, reason)
	}
}

func TestLateSeats_FreeSeatsAreTakenAgain(t *testing.T) {
	f := newLateSeatsFixture(t, "lsf", 4, false)
	_, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
	expireHold(t, t.Context(), f.pool, cs)
	hook := lsNotice(t, f.allpayFixture, f.stub, cs.String())
	for i := range 2 { // the provider repeats its notice
		if code, body := postAllPayWebhook(t, f.srv, f.configWebhookPath(), hook); code != http.StatusOK {
			t.Fatalf("notice %d = %d: %s", i+1, code, body)
		}
	}
	runIssueJobs(t, t.Context(), f.srv, cs)
	s := lsRead(t, f.allpayFixture, cs)
	lsWantPaid(t, s, 2, "A|1|1", "A|1|2")
	if s.Outcome != "reacquired" || s.Late != 1 || s.PlacesSold != 2 {
		t.Errorf("%+v; want one reacquired late payment and 2 sold places", s)
	}
}

func TestLateSeats_OneSeatTakenRefundsAll(t *testing.T) {
	f := newLateSeatsFixture(t, "lst", 4, false)
	_, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
	expireHold(t, t.Context(), f.pool, cs)
	_, other := f.start(t, f.cart("other", 0, "A|1|2"))
	lsPay(t, f.srv, f.allpayFixture, f.stub, other.String())
	lsPay(t, f.srv, f.allpayFixture, f.stub, cs.String())
	runIssueJobs(t, t.Context(), f.srv, other)
	runIssueJobs(t, t.Context(), f.srv, cs)
	lsWantRefunded(t, lsRead(t, f.allpayFixture, cs), "seats_taken")
	lsWantPaid(t, lsRead(t, f.allpayFixture, other), 1, "A|1|2")
	var status string
	_ = f.pool.QueryRow(t.Context(), `SELECT status FROM session_seats WHERE session_id = $1 AND seat_key = 'A|1|1'`, f.sessionID).Scan(&status)
	if status != "available" {
		t.Errorf("the other seat is %q, want available", status)
	}
}

func TestLateSeats_MixedCartIsWholeOrRefunded(t *testing.T) {
	for _, gaGone := range []bool{false, true} {
		t.Run(map[bool]string{false: "all_free", true: "ga_gone"}[gaGone], func(t *testing.T) {
			f := newLateSeatsFixture(t, "lsm", 4, true)
			_, cs := f.start(t, f.cart("", 2, "A|1|1", "A|1|2"))
			if s := lsRead(t, f.allpayFixture, cs); s.PlacesHeld != 4 {
				t.Fatalf("held = %d, want 4", s.PlacesHeld)
			}
			expireHold(t, t.Context(), f.pool, cs)
			if gaGone {
				lsExec(t, f.allpayFixture, `UPDATE session_seats SET status = 'unavailable' WHERE session_id = $1 AND kind = 'ga_unit'`, f.sessionID)
			}
			lsPay(t, f.srv, f.allpayFixture, f.stub, cs.String())
			runIssueJobs(t, t.Context(), f.srv, cs)
			s := lsRead(t, f.allpayFixture, cs)
			if gaGone {
				lsWantRefunded(t, s, "sold_out")
				return
			}
			lsWantPaid(t, s, 4, "A|1|1", "A|1|2")
			if s.PlacesSold != 4 {
				t.Errorf("sold = %d, want 4", s.PlacesSold)
			}
		})
	}
}

// The order's items must describe exactly the hold that ended.
func TestLateSeats_AnUnclearListIsRefunded(t *testing.T) {
	const hold = `(SELECT reservation_id FROM checkout_sessions WHERE id = $1)`
	for name, c := range map[string]struct{ sql, reason string }{
		"quantity": {`UPDATE reservations SET quantity = 3 WHERE id = ` + hold, "seats_unknown"},
		"snapshot": {`UPDATE reservations SET hold_policy = '{"seat_keys":["A|1|1","A|1|3"]}' WHERE id = ` + hold, "seats_unknown"},
		"no item":  {`DELETE FROM order_items WHERE order_id = (SELECT id FROM orders WHERE checkout_session_id = $1) AND ordinal = 2`, "seats_unknown"},
		"price":    {`UPDATE order_items SET unit_price = unit_price + 100 WHERE order_id = (SELECT id FROM orders WHERE checkout_session_id = $1) AND ordinal = 2`, "amount_mismatch"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLateSeatsFixture(t, "lsu", 4, false)
			_, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
			expireHold(t, t.Context(), f.pool, cs)
			lsExec(t, f.allpayFixture, c.sql, cs)
			lsPay(t, f.srv, f.allpayFixture, f.stub, cs.String())
			lsWantRefunded(t, lsRead(t, f.allpayFixture, cs), c.reason)
		})
	}
}

// A hold of the click: the order's items and the hold's own snapshot agree.
func TestLateSeats_ClickHold(t *testing.T) {
	for _, resold := range []bool{false, true} {
		t.Run(map[bool]string{false: "free", true: "resold"}[resold], func(t *testing.T) {
			pool, ctx := integrationPool(t), t.Context()
			f := newSeatHoldFixture(t, ctx, pool, "lsh"+uuid.NewString()[:4])
			defer f.cleanup()
			defer moneyChecksCleanup(pool, f.orgID)()
			base := &allpayFixture{hostedOrgFixture: f.hostedOrgFixture}
			defer lsExec(t, base, `DELETE FROM late_payments WHERE org_id = $1`, f.orgID)
			lsExec(t, base, `UPDATE reservations SET hold_policy = jsonb_set(hold_policy, '{seat_keys}', '["S-A-1","S-A-2"]') WHERE id = $1`, f.reservationID)
			srv := buildEmbeddedServer(t, pool, newStubStripe(t).baseURL(), true)

			buyer := map[string]any{"email": f.buyerMail, "name": "First Buyer", "phone": f.buyerPhone}
			code, out, body := postHoldStart(t, srv, f, preparedHold)
			if code != http.StatusCreated {
				t.Fatalf("start = %d %s", code, body)
			}
			token := out["checkout_token"].(string)
			cs := uuid.MustParse(out["checkout_session"].(map[string]any)["id"].(string))
			if code, o := attachBuyer(t, srv, token, buyer, nil); code != http.StatusOK {
				t.Fatalf("attach = %d %v", code, o)
			}
			page := *intentsOf(t, ctx, pool, cs.String())[0].ProviderPaymentID
			lsExec(t, base, `UPDATE payment_intents SET page_expires_at = now() - interval '10 minutes', created_at = created_at - interval '2 hours' WHERE checkout_session_id = $1`, cs)
			expireHold(t, ctx, pool, cs)

			pay := func(session string) {
				t.Helper()
				ev := sessionCompletedEvent(session, "pi_ls_"+uuid.NewString()[:8], "paid")
				if code, b := postSignedWebhook(t, srv, ev, f.webhookSecret); code != http.StatusOK {
					t.Fatalf("paid event = %d %s", code, b)
				}
			}
			if resold {
				code, out, body := postHoldStart(t, srv, f, map[string]any{"hold_token": nil, "seats": []string{"S-A-1", "S-A-2"}, "buyer": buyer})
				if code != http.StatusCreated {
					t.Fatalf("second buyer = %d %s", code, body)
				}
				second := out["checkout_session"].(map[string]any)["id"].(string)
				pay(*intentsOf(t, ctx, pool, second)[0].ProviderPaymentID)
			}
			pay(page)
			runIssueJobs(t, ctx, srv, cs)
			s := lsRead(t, base, cs)
			if resold {
				lsWantRefunded(t, s, "seats_taken")
				if s.PlacesSold != 2 {
					t.Errorf("sold = %d, want the second buyer's 2", s.PlacesSold)
				}
				return
			}
			lsWantPaid(t, s, 2)
			var seats []string
			_ = pool.QueryRow(ctx, `SELECT array_agg(seat_key ORDER BY seat_key) FROM tickets WHERE checkout_session_id = $1 AND status = 'active'`, cs).Scan(&seats)
			if !slices.Equal(seats, []string{"S-A-1", "S-A-2"}) {
				t.Errorf("ticket seats = %v", seats)
			}
		})
	}
}

func TestLateSeats_ParallelDeliveriesSettleOnce(t *testing.T) {
	f := newLateSeatsFixture(t, "lsp", 4, false)
	_, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
	expireHold(t, t.Context(), f.pool, cs)
	hook := lsNotice(t, f.allpayFixture, f.stub, cs.String())
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { postAllPayWebhook(t, f.srv, f.configWebhookPath(), hook) })
	}
	wg.Wait()
	if code, body := postAllPayWebhook(t, f.srv, f.configWebhookPath(), hook); code != http.StatusOK {
		t.Fatalf("the repeat = %d: %s", code, body)
	}
	runIssueJobs(t, t.Context(), f.srv, cs)
	lsWantPaid(t, lsRead(t, f.allpayFixture, cs), 2, "A|1|1", "A|1|2")
}

// The notice of an ended hold races another buyer of the same seats.
func TestLateSeats_RaceWithAnotherBuyer(t *testing.T) {
	const rounds = 24
	f := newLateSeatsFixture(t, "lsr", 2*rounds, false)
	kept, refunded := 0, 0
	for i := range rounds {
		seats := []string{fmt.Sprintf("A|1|%d", 2*i+1), fmt.Sprintf("A|1|%d", 2*i+2)}
		_, cs := f.start(t, f.cart(fmt.Sprintf("late%d", i), 0, seats...))
		expireHold(t, t.Context(), f.pool, cs)
		hook := lsNotice(t, f.allpayFixture, f.stub, cs.String())
		body := f.cart(fmt.Sprintf("new%d", i), 0, seats[i%2])
		body["session_id"], body["return_url"] = f.sessionID.String(), hostedTicketsBaseURL+"/shows/late"
		body["consent"] = map[string]any{"accepted": true}

		var (
			wg      sync.WaitGroup
			hookRes int
			begin   = make(chan struct{})
			start   struct {
				code int
				body []byte
			}
		)
		wg.Go(func() {
			<-begin
			hookRes, _ = postAllPayWebhook(t, f.srv, f.configWebhookPath(), hook)
		})
		wg.Go(func() {
			<-begin
			// The notice reads the payment back first: give it a varying lead,
			// so that both sides win some rounds.
			time.Sleep(time.Duration(i%8) * 10 * time.Millisecond)
			rec := callCheckoutShopItems(t, f.srv, http.MethodPost, "/v1/public/feeds/"+f.feedToken+"/checkout/start", body)
			start.code, start.body = rec.Code, rec.Body.Bytes()
		})
		close(begin)
		wg.Wait()
		if hookRes != http.StatusOK {
			t.Fatalf("round %d: notice = %d", i, hookRes)
		}
		runIssueJobs(t, t.Context(), f.srv, cs)
		switch start.code {
		case http.StatusCreated:
			var st lateStart
			if err := json.Unmarshal(start.body, &st); err != nil {
				t.Fatal(err)
			}
			lsPay(t, f.srv, f.allpayFixture, f.stub, st.CheckoutSession.ID)
			other := uuid.MustParse(st.CheckoutSession.ID)
			runIssueJobs(t, t.Context(), f.srv, other)
			lsWantRefunded(t, lsRead(t, f.allpayFixture, cs), "seats_taken")
			lsWantPaid(t, lsRead(t, f.allpayFixture, other), 1, seats[i%2])
			refunded++
		case http.StatusConflict:
			lsWantPaid(t, lsRead(t, f.allpayFixture, cs), 2, seats...)
			kept++
		default:
			t.Fatalf("round %d: start = %d %s", i, start.code, start.body)
		}
		var double int
		_ = f.pool.QueryRow(t.Context(), `SELECT count(*) FROM (SELECT 1 FROM tickets WHERE session_id = $1 AND status = 'active'
			GROUP BY seat_key HAVING count(*) > 1) d`, f.sessionID).Scan(&double)
		if double != 0 || t.Failed() {
			t.Fatalf("round %d: %d seats with two active tickets", i, double)
		}
	}
	t.Logf("%d rounds: the late payment kept its seats in %d, was refunded in %d", rounds, kept, refunded)
}

// ── /recover ────────────────────────────────────────────────────────────────

func lsRecover(t *testing.T, srv *Server, token string) (int, string) {
	t.Helper()
	rec := callCheckoutShopItems(t, srv, http.MethodPost, "/v1/public/checkout/"+token+"/recover", map[string]any{})
	return rec.Code, rec.Body.String()
}

// lsRows is a text of every row /recover could write.
func lsRows(t *testing.T, f *allpayFixture, cs uuid.UUID) string {
	t.Helper()
	var s string
	if err := f.pool.QueryRow(context.Background(), `SELECT concat_ws(' ',
		(SELECT row_to_json(c)::text FROM checkout_sessions c WHERE id = $1),
		(SELECT row_to_json(o)::text FROM orders o WHERE checkout_session_id = $1),
		(SELECT count(*) FROM order_events e JOIN orders o ON o.id = e.order_id WHERE o.checkout_session_id = $1),
		(SELECT count(*) FROM order_items i JOIN orders o ON o.id = i.order_id WHERE o.checkout_session_id = $1),
		(SELECT string_agg(r.id||r.state, ',' ORDER BY r.id) FROM reservations r WHERE session_id = $2),
		(SELECT string_agg(row_to_json(l)::text, ',' ORDER BY l.id) FROM inventory_ledger l WHERE session_id = $2),
		(SELECT string_agg(seat_key||status||status_version, ',' ORDER BY seat_key) FROM session_seats WHERE session_id = $2),
		(SELECT seat_status_version FROM sessions WHERE id = $2))`, cs, f.sessionID).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// lsEndHold runs only the hold sweep: the order still waits for its payment.
func lsEndHold(t *testing.T, f *allpayFixture, cs uuid.UUID) {
	t.Helper()
	lsExec(t, f, `UPDATE reservations SET expires_at = now() - interval '1 minute'
		WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, cs)
	q := gen.New(f.pool)
	if _, err := hcheckout.NewReservationProcessor(f.pool, q, slog.New(slog.NewTextHandler(io.Discard, nil))).
		WithCheckoutQueries(q).ProcessExpiredReservations(t.Context(), 100); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverSeats_IsRefusedBeforeAnyWrite(t *testing.T) {
	for name, c := range map[string]struct {
		hybrid, pending bool
		ga              int
		seats           []string
	}{
		"seated":            {seats: []string{"A|1|1", "A|1|2"}},
		"order pending":     {pending: true, seats: []string{"A|1|1", "A|1|2"}},
		"mixed":             {hybrid: true, ga: 1, seats: []string{"A|1|1"}},
		"seats of a hybrid": {hybrid: true, seats: []string{"A|1|1"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLateSeatsFixture(t, "lrs", 4, c.hybrid)
			st, cs := f.start(t, f.cart("", c.ga, c.seats...))
			if c.pending {
				lsEndHold(t, f.allpayFixture, cs)
			} else {
				expireHold(t, t.Context(), f.pool, cs)
			}
			before := lsRows(t, f.allpayFixture, cs)
			code, body := lsRecover(t, f.srv, st.CheckoutToken)
			if code != http.StatusConflict || !strings.Contains(body, `"reservation.seats_conflict"`) || !strings.Contains(body, `"conflicts":[]`) {
				t.Fatalf("recover = %d %s; want 409 reservation.seats_conflict without conflicts", code, body)
			}
			if after := lsRows(t, f.allpayFixture, cs); after != before {
				t.Errorf("a refused recover wrote something:\n%s\n%s", before, after)
			}
			// The payment of the page may still arrive and take the seats again.
			lsPay(t, f.srv, f.allpayFixture, f.stub, cs.String())
			runIssueJobs(t, t.Context(), f.srv, cs)
			lsWantPaid(t, lsRead(t, f.allpayFixture, cs), len(c.seats)+c.ga, c.seats...)
		})
	}
}

// The general admission part of a session with seats can still be recovered.
func TestRecoverGA_OnASessionWithSeats(t *testing.T) {
	f := newLateSeatsFixture(t, "lrh", 4, true)
	st, cs := f.start(t, map[string]any{"qty": 2})
	expireHold(t, t.Context(), f.pool, cs)
	if code, body := lsRecover(t, f.srv, st.CheckoutToken); code != http.StatusOK {
		t.Fatalf("recover = %d %s", code, body)
	}
	lsPay(t, f.srv, f.allpayFixture, f.stub, cs.String())
	runIssueJobs(t, t.Context(), f.srv, cs)
	lsWantPaid(t, lsRead(t, f.allpayFixture, cs), 2)
}

type lsGA struct {
	*allpayFixture
	srv   *Server
	stub  *stubAllPayServer
	token string
	cs    uuid.UUID
}

// newExpiredGA is an unpaid general admission order of 2 that has expired.
func newExpiredGA(t *testing.T, label string) *lsGA {
	t.Helper()
	pool := integrationPool(t)
	base, done := lateFixture(t, t.Context(), pool, label)
	t.Cleanup(done)
	f := &lsGA{allpayFixture: base, stub: newStubAllPayServer(t, base)}
	f.srv = allpayServer(t, pool, f.stub)
	st := lateStartCheckout(t, f.srv, base, nil)
	f.token, f.cs = st.CheckoutToken, uuid.MustParse(st.CheckoutSession.ID)
	expireHold(t, t.Context(), pool, f.cs)
	return f
}

func (f *lsGA) recover(t *testing.T) {
	t.Helper()
	if code, body := lsRecover(t, f.srv, f.token); code != http.StatusOK {
		t.Fatalf("recover = %d %s", code, body)
	}
	if s := lsRead(t, f.allpayFixture, f.cs); s.Checkout != "pricing_confirmed" || s.Order != "pending_payment" {
		t.Fatalf("after recover: checkout %s, order %s; want a payable pair", s.Checkout, s.Order)
	}
}

// newPage adds a second open payment page of the checkout at its present
// amount and returns its provider id.
func (f *lsGA) newPage(t *testing.T) string {
	t.Helper()
	page := uuid.NewString()
	lsExec(t, f.allpayFixture, `INSERT INTO payment_intents (checkout_session_id, org_id, provider, provider_payment_id, amount, currency, state)
		SELECT cs.id, cs.org_id, 'allpay', $2, cs.total, cs.currency, 'created' FROM checkout_sessions cs WHERE cs.id = $1`, f.cs, page)
	var amount int64
	_ = f.pool.QueryRow(t.Context(), `SELECT amount FROM payment_intents WHERE provider_payment_id = $1`, page).Scan(&amount)
	f.stub.paidOrder(f.login, page, amount, "ILS")
	return page
}

func TestRecoverGA_OldNoticeAtTheSamePriceIsPaid(t *testing.T) {
	f := newExpiredGA(t, "lro")
	f.recover(t)
	lsPay(t, f.srv, f.allpayFixture, f.stub, f.cs.String())
	runIssueJobs(t, t.Context(), f.srv, f.cs)
	s := lsRead(t, f.allpayFixture, f.cs)
	lsWantPaid(t, s, 2)
	if s.LiveHolds != 0 || s.PlacesSold != 2 {
		t.Errorf("live holds = %d, sold = %d; want one hold, sold", s.LiveHolds, s.PlacesSold)
	}
	if code, body := lsRecover(t, f.srv, f.token); code != http.StatusBadRequest || !strings.Contains(body, "checkout.already_completed") {
		t.Errorf("recover of a paid order = %d %s", code, body)
	}
}

func TestRecoverGA_OldNoticeAfterAPriceChangeIsRefunded(t *testing.T) {
	f := newExpiredGA(t, "lrc")
	lsExec(t, f.allpayFixture, `UPDATE ticket_tiers SET price_amount = 5000 WHERE id = $1`, f.tierID)
	f.recover(t)
	if s := getLateStatus(t, f.srv, f.token); s.Status != "pending" || s.PaymentURL != nil {
		t.Errorf("status = %+v; a page of the old price must not be offered", s)
	}
	lsPay(t, f.srv, f.allpayFixture, f.stub, f.cs.String())
	runIssueJobs(t, t.Context(), f.srv, f.cs)
	s := lsRead(t, f.allpayFixture, f.cs)
	lsWantRefunded(t, s, "amount_mismatch")
	if s.LiveHolds != 0 {
		t.Errorf("live holds = %d after the refund", s.LiveHolds)
	}
	before := lsRows(t, f.allpayFixture, f.cs)
	if code, body := lsRecover(t, f.srv, f.token); code != http.StatusBadRequest || !strings.Contains(body, "checkout.abandoned") {
		t.Errorf("recover after a received payment = %d %s; want 400 checkout.abandoned", code, body)
	}
	if after := lsRows(t, f.allpayFixture, f.cs); after != before {
		t.Error("a refused recover wrote something")
	}
}

func TestRecoverGA_NewPaymentIsPaid(t *testing.T) {
	for _, second := range []bool{false, true} {
		t.Run(map[bool]string{false: "alone", true: "with_a_second_open_order"}[second], func(t *testing.T) {
			f := newExpiredGA(t, "lrn")
			var customer *uuid.UUID
			_ = f.pool.QueryRow(t.Context(), `SELECT customer_id FROM orders WHERE checkout_session_id = $1`, f.cs).Scan(&customer)
			if customer == nil {
				t.Fatal("the order has no customer")
			}
			if second {
				lateStartCheckout(t, f.srv, f.allpayFixture, map[string]any{"qty": 1})
			}
			lsExec(t, f.allpayFixture, `UPDATE ticket_tiers SET price_amount = 5000 WHERE id = $1`, f.tierID)
			f.recover(t)
			lsPay(t, f.srv, f.allpayFixture, f.stub, f.newPage(t))
			runIssueJobs(t, t.Context(), f.srv, f.cs)
			s := lsRead(t, f.allpayFixture, f.cs)
			if s.Checkout != "completed" || s.Order != "paid" || s.Tickets != 2 || s.Late != 0 || s.Refunds != 0 {
				t.Errorf("%+v; want an ordinary paid order", s)
			}
			if want := map[bool]int{false: 0, true: 1}[second]; s.PlacesHeld != want {
				t.Errorf("held = %d, want %d", s.PlacesHeld, want)
			}
			var after *uuid.UUID
			_ = f.pool.QueryRow(t.Context(), `SELECT customer_id FROM orders WHERE checkout_session_id = $1`, f.cs).Scan(&after)
			if after == nil || *after != *customer {
				t.Errorf("customer of the paid order = %v, want %v", after, *customer)
			}
		})
	}
}

// The order sweep ran before the hold sweep: the hold is still there and the
// payment completes it.
func TestLateSeats_OrderExpiredBeforeItsHold(t *testing.T) {
	f := newLateSeatsFixture(t, "lse", 4, false)
	_, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
	lsExec(t, f.allpayFixture, `UPDATE orders SET expires_at = now() - interval '1 minute' WHERE checkout_session_id = $1`, cs)
	if _, err := ordering.RunExpireSweep(t.Context(), gen.New(f.pool), time.Now().UTC(), 100, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	lsPay(t, f.srv, f.allpayFixture, f.stub, cs.String())
	runIssueJobs(t, t.Context(), f.srv, cs)
	lsWantPaid(t, lsRead(t, f.allpayFixture, cs), 2, "A|1|1", "A|1|2")
}

// lsBreak makes one kind of write fail until the returned function is called.
func lsBreak(t *testing.T, f *allpayFixture, table, event, when string) func() {
	t.Helper()
	name := "ls_break_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	lsExec(t, f, `CREATE FUNCTION `+name+`() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'forced failure'; END $$`)
	lsExec(t, f, `CREATE TRIGGER `+name+` BEFORE `+event+` ON `+table+` FOR EACH ROW WHEN (`+when+`) EXECUTE FUNCTION `+name+`()`)
	var once sync.Once
	drop := func() { once.Do(func() { lsExec(t, f, `DROP FUNCTION `+name+`() CASCADE`) }) }
	t.Cleanup(drop)
	return drop
}

func TestLateSeats_AFailureInTheMiddleLeavesNothing(t *testing.T) {
	t.Run("the seats cannot be linked", func(t *testing.T) {
		f := newLateSeatsFixture(t, "lx1", 4, false)
		_, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
		expireHold(t, t.Context(), f.pool, cs)
		var second uuid.UUID
		_ = f.pool.QueryRow(t.Context(), `SELECT id FROM session_seats WHERE session_id = $1 AND seat_key = 'A|1|2'`, f.sessionID).Scan(&second)
		lsBreak(t, f.allpayFixture, "reservation_seats", "INSERT", `NEW.session_seat_id = '`+second.String()+`'`)
		lsPay(t, f.srv, f.allpayFixture, f.stub, cs.String())
		s := lsRead(t, f.allpayFixture, cs)
		lsWantRefunded(t, s, "rehold_failed")
		if s.LiveHolds != 0 {
			t.Errorf("live holds = %d", s.LiveHolds)
		}
	})
	t.Run("the tickets cannot be queued", func(t *testing.T) {
		f := newLateSeatsFixture(t, "lx2", 4, false)
		_, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
		expireHold(t, t.Context(), f.pool, cs)
		repair := lsBreak(t, f.allpayFixture, "worker_jobs", "INSERT", `NEW.payload->>'checkout_session_id' = '`+cs.String()+`'`)
		hook := lsNotice(t, f.allpayFixture, f.stub, cs.String())
		before := lsRows(t, f.allpayFixture, cs)
		if code, _ := postAllPayWebhook(t, f.srv, f.configWebhookPath(), hook); code != http.StatusInternalServerError {
			t.Fatalf("notice = %d, want 500", code)
		}
		if after := lsRows(t, f.allpayFixture, cs); after != before {
			t.Error("a failed settlement left something behind")
		}
		repair()
		lsPay(t, f.srv, f.allpayFixture, f.stub, cs.String())
		runIssueJobs(t, t.Context(), f.srv, cs)
		lsWantPaid(t, lsRead(t, f.allpayFixture, cs), 2, "A|1|1", "A|1|2")
	})
	t.Run("the recovered hold cannot be closed", func(t *testing.T) {
		f := newExpiredGA(t, "lx3")
		lsExec(t, f.allpayFixture, `UPDATE ticket_tiers SET price_amount = 5000 WHERE id = $1`, f.tierID)
		f.recover(t)
		repair := lsBreak(t, f.allpayFixture, "checkout_sessions", "UPDATE", `NEW.id = '`+f.cs.String()+`' AND NEW.state = 'expired'`)
		hook := lsNotice(t, f.allpayFixture, f.stub, f.cs.String())
		before := lsRows(t, f.allpayFixture, f.cs)
		if code, _ := postAllPayWebhook(t, f.srv, f.configWebhookPath(), hook); code != http.StatusInternalServerError {
			t.Fatalf("notice = %d, want 500", code)
		}
		if after := lsRows(t, f.allpayFixture, f.cs); after != before {
			t.Error("a failed settlement left something behind")
		}
		repair()
		lsPay(t, f.srv, f.allpayFixture, f.stub, f.cs.String())
		lsWantRefunded(t, lsRead(t, f.allpayFixture, f.cs), "amount_mismatch")
	})
}
