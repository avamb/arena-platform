//go:build integration

// cancel_provider_answer_integration_test.go — POST
// /v1/public/checkout/{token}/cancel closes an order only when the payment
// provider said that nobody paid (owner's rule, 2026-12-25), against a live
// database and the real router, only the providers stubbed.
//
// Run with:
//
//	go test -tags integration ./apps/backend/internal/platform/httpserver/ \
//	    -run TestCancelAsks
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/payplus"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/holdpolicy"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hfeed"
)

// wantCancelRefused checks the 409 of a cancel; silent says whether it must
// carry the reason "nobody could say whether the order was paid".
func wantCancelRefused(t *testing.T, code int, body map[string]any, silent bool) {
	t.Helper()
	if code != http.StatusConflict || prepErrCode(body) != hfeed.ErrCodePaymentInProgress {
		t.Fatalf("cancel = %d %v; want 409 %s", code, body, hfeed.ErrCodePaymentInProgress)
	}
	if got := errDetail(body, "reason"); (got == "provider_unreachable") != silent {
		t.Errorf("reason = %v; want provider_unreachable: %v", got, silent)
	}
}

// caUntouched: the order still waits for its payment and holds its places.
func caUntouched(t *testing.T, f *lateSeatsFixture, cs uuid.UUID, places int) {
	t.Helper()
	s := lsRead(t, f.allpayFixture, cs)
	if s.Checkout != "pricing_confirmed" || s.Order != "pending_payment" || s.PlacesHeld != places || s.LiveHolds != 1 {
		t.Fatalf("%+v; want an untouched order holding %d places", s, places)
	}
}

// caFailingDB fails the queries that contain the text.
type caFailingDB struct {
	*pgxpool.Pool
	text string
}

func (db caFailingDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, db.text) {
		return nil, errors.New("injected read error")
	}
	return db.Pool.Query(ctx, sql, args...)
}

func TestCancelAsks_SilenceCancelsNothing(t *testing.T) {
	type step = func(*testing.T, *lateSeatsFixture, uuid.UUID)
	stub := func(change func(*stubAllPayServer)) step {
		return func(_ *testing.T, f *lateSeatsFixture, _ uuid.UUID) { f.stub.set(change) }
	}
	failing := func(text string) step {
		return func(_ *testing.T, f *lateSeatsFixture, _ uuid.UUID) {
			f.srv.checkoutQueries = gen.New(caFailingDB{f.pool, text})
		}
	}
	readable := func(_ *testing.T, f *lateSeatsFixture, _ uuid.UUID) { f.srv.checkoutQueries = gen.New(f.pool) }
	cases := map[string]struct{ breakIt, mendIt step }{
		"http_500": {stub(func(s *stubAllPayServer) { s.down = true }), stub(func(s *stubAllPayServer) { s.down = false })},
		"timeout":  {stub(func(s *stubAllPayServer) { s.hang = true }), stub(func(s *stubAllPayServer) { s.hang = false })},
		"keys_refused": {
			func(_ *testing.T, f *lateSeatsFixture, _ uuid.UUID) {
				f.stub.set(func(s *stubAllPayServer) { delete(s.keys, f.login) })
			},
			func(_ *testing.T, f *lateSeatsFixture, _ uuid.UUID) { f.stub.account(f.login, f.apiKey) },
		},
		"unreadable_answer": {
			func(_ *testing.T, f *lateSeatsFixture, cs uuid.UUID) {
				f.stub.setLastAttempt(cs.String(), map[string]any{"status": "soon"})
			},
			func(_ *testing.T, f *lateSeatsFixture, cs uuid.UUID) { f.stub.setLastAttempt(cs.String(), nil) },
		},
		// AllPay gave the page out and now does not know it.
		"unknown_payment": {
			func(_ *testing.T, f *lateSeatsFixture, cs uuid.UUID) {
				f.stub.set(func(s *stubAllPayServer) {
					s.ledger["kept"] = s.ledger[cs.String()]
					delete(s.ledger, cs.String())
				})
			},
			func(_ *testing.T, f *lateSeatsFixture, cs uuid.UUID) {
				f.stub.set(func(s *stubAllPayServer) { s.ledger[cs.String()] = s.ledger["kept"] })
			},
		},
		"no_usable_config": {
			func(t *testing.T, f *lateSeatsFixture, _ uuid.UUID) {
				lsExec(t, f.allpayFixture, `UPDATE payment_provider_configs SET is_active = false,
					public_config = jsonb_build_object('was', secrets), secrets = '{}' WHERE id = $1`, f.configID)
			},
			func(t *testing.T, f *lateSeatsFixture, _ uuid.UUID) {
				lsExec(t, f.allpayFixture, `UPDATE payment_provider_configs SET is_active = true,
					secrets = public_config->'was', public_config = '{}' WHERE id = $1`, f.configID)
			},
		},
		"attempts_unreadable": {failing("-- name: ListPaymentIntentsByCheckout "), readable},
		"pages_unreadable":    {failing("FROM payment_link_cancellations c"), readable},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newLateSeatsFixture(t, "cas", 4, false)
			st, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
			c.breakIt(t, f, cs)
			began := time.Now()
			code, body := postCancel(t, f.srv, st.CheckoutToken)
			if took := time.Since(began); took > 14*time.Second {
				t.Errorf("the buyer waited %s", took)
			}
			wantCancelRefused(t, code, body, true)
			caUntouched(t, f, cs, 2)

			// The provider answers again: nobody paid, the button works.
			c.mendIt(t, f, cs)
			if code, body = postCancel(t, f.srv, st.CheckoutToken); code != http.StatusOK || body["cancelled"] != true {
				t.Fatalf("cancel with an answer = %d %v; want 200 cancelled", code, body)
			}
			if s := lsRead(t, f.allpayFixture, cs); s.Order != "cancelled" || s.PlacesHeld != 0 {
				t.Errorf("%+v; want a cancelled order without places", s)
			}
		})
	}
}

func caWantPaid(t *testing.T, srv *Server, token, what string) {
	t.Helper()
	if code, body := postCancel(t, srv, token); code != http.StatusOK || body["status"] != "paid" || body["cancelled"] != false {
		t.Fatalf("%s = %d %v; want 200 paid", what, code, body)
	}
}

func TestCancelAsks_PaidIsCompletedOnce(t *testing.T) {
	f := newLateSeatsFixture(t, "cap", 4, false)
	st, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
	hook := lsNotice(t, f.allpayFixture, f.stub, cs.String())
	caWantPaid(t, f.srv, st.CheckoutToken, "cancel of a paid order")
	runIssueJobs(t, t.Context(), f.srv, cs)
	lsWantPaid(t, lsRead(t, f.allpayFixture, cs), 2, "A|1|1", "A|1|2")
	caWantPaid(t, f.srv, st.CheckoutToken, "a repeated cancel")
	if code, body := postAllPayWebhook(t, f.srv, f.configWebhookPath(), hook); code != http.StatusOK {
		t.Fatalf("webhook after it = %d %s", code, body)
	}
	runIssueJobs(t, t.Context(), f.srv, cs)
	s := lsRead(t, f.allpayFixture, cs)
	lsWantPaid(t, s, 2, "A|1|1", "A|1|2")
	if s.Late != 0 || s.PlacesSold != 2 {
		t.Errorf("%+v; the webhook after the cancel must change nothing", s)
	}
}

// Money the provider took that arena cannot take for the payment of the order
// (part of it already went back, another amount) goes to an operator: the
// order is neither paid nor cancelled.
func TestCancelAsks_MoneyForAnOperatorIsNotCancelled(t *testing.T) {
	for name, change := range map[string]func(*allpayLedgerOrder){
		"part_refunded":  func(o *allpayLedgerOrder) { o.refunded = 100 },
		"another_amount": func(o *allpayLedgerOrder) { o.amount = 100 },
	} {
		t.Run(name, func(t *testing.T) {
			f := newLateSeatsFixture(t, "cao", 4, false)
			st, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
			f.stub.markPaid(t, cs.String())
			f.stub.set(func(s *stubAllPayServer) { change(s.ledger[cs.String()]) })
			for range 2 {
				if code, body := postCancel(t, f.srv, st.CheckoutToken); body["cancelled"] == true || (code == http.StatusOK && body["status"] == "paid") {
					t.Fatalf("cancel = %d %v; the order waits for an operator", code, body)
				}
			}
			caUntouched(t, f, cs, 2)
			if pi, err := gen.New(f.pool).GetPaymentIntentByProviderID(t.Context(), cs.String()); err != nil || pi.State != "manual_review" {
				t.Errorf("payment = %s, %v; want manual_review", pi.State, err)
			}
		})
	}
}

func TestCancelAsks_KeepHoldKeepsTheSeatsOnSilence(t *testing.T) {
	f := newLateSeatsFixture(t, "cak", 4, false)
	st, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
	policy, _ := json.Marshal(holdpolicy.Default())
	lsExec(t, f.allpayFixture, `UPDATE reservations SET hold_token_hash = $2, hold_policy = $3::jsonb
		WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, cs, holdpolicy.HashHoldToken("ht_"+cs.String()), string(policy))
	f.stub.set(func(s *stubAllPayServer) { s.down = true })
	keep := func() (int, map[string]any) {
		code, body, _ := postJSON(t, f.srv, "/v1/public/checkout/"+st.CheckoutToken+"/cancel", map[string]any{"keep_hold": true})
		return code, body
	}
	code, body := keep()
	wantCancelRefused(t, code, body, true)
	caUntouched(t, f, cs, 2)

	// Another buyer cannot take the seats.
	f.stub.set(func(s *stubAllPayServer) { s.down = false })
	other := map[string]any{
		"session_id": f.sessionID.String(), "seats": []string{"A|1|1"}, "return_url": hostedTicketsBaseURL + "/shows/late",
		"buyer":   map[string]any{"email": "other-" + f.buyerMail, "name": "Other Buyer", "phone": f.buyerPhone},
		"consent": map[string]any{"accepted": true},
	}
	if code, out, _ := postJSON(t, f.srv, "/v1/public/feeds/"+f.feedToken+"/checkout/start", other); code != http.StatusConflict {
		t.Fatalf("another buyer took a held seat: %d %v", code, out)
	}
	if code, body = keep(); code != http.StatusOK || body["hold_kept"] != true {
		t.Fatalf("keep_hold with an answer = %d %v", code, body)
	}
	if s := lsRead(t, f.allpayFixture, cs); s.Order != "cancelled" || s.PlacesHeld != 2 {
		t.Errorf("%+v; want the order cancelled and the seats in the hold", s)
	}
}

func TestCancelAsks_TwoAttempts(t *testing.T) {
	second := func(t *testing.T, f *lateSeatsFixture, cs uuid.UUID) {
		lsExec(t, f.allpayFixture, `INSERT INTO payment_intents (checkout_session_id, org_id, provider, provider_payment_id, amount, currency, state,
				hosted_checkout_url, provider_config_id, provider_mode, page_expires_at)
			SELECT checkout_session_id, org_id, provider, $2, amount, currency, 'created', 'https://allpay.test/second', provider_config_id, provider_mode, page_expires_at
			FROM payment_intents WHERE checkout_session_id = $1`, cs, uuid.NewString())
	}
	t.Run("one_silent_is_enough_to_refuse", func(t *testing.T) {
		f := newLateSeatsFixture(t, "cat", 4, false)
		st, cs := f.start(t, f.cart("", 0, "A|1|1"))
		second(t, f, cs) // AllPay does not know it
		code, body := postCancel(t, f.srv, st.CheckoutToken)
		wantCancelRefused(t, code, body, true)
		caUntouched(t, f, cs, 1)
	})
	t.Run("one_paid_wins_over_one_silent", func(t *testing.T) {
		f := newLateSeatsFixture(t, "caw", 4, false)
		st, cs := f.start(t, f.cart("", 0, "A|1|1"))
		second(t, f, cs)
		f.stub.markPaid(t, cs.String())
		caWantPaid(t, f.srv, st.CheckoutToken, "cancel")
		runIssueJobs(t, t.Context(), f.srv, cs)
		lsWantPaid(t, lsRead(t, f.allpayFixture, cs), 1, "A|1|1")
	})
}

func TestCancelAsks_CartWithGoods(t *testing.T) {
	pool := integrationPool(t)
	f, variant, _ := newCheckoutShopItemsFixture(t, pool)
	stub := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, stub)
	q := gen.New(pool)
	body := f.gaCart(1, "", "")
	body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 2)}
	body["age_confirmed"] = true
	body["buyer"] = map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
	body["consent"] = map[string]any{"accepted": true}
	body["return_url"] = hostedTicketsBaseURL + "/shows/cart"
	code, raw := f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
	if code != http.StatusCreated {
		t.Fatalf("checkout/start = %d %s", code, raw)
	}
	var st lateStart
	_ = json.Unmarshal(raw, &st)
	cs := uuid.MustParse(st.CheckoutSession.ID)
	assertLinkedAvailable(t, q, f, variant, 2)

	stub.set(func(s *stubAllPayServer) { s.down = true })
	code, out := postCancel(t, srv, st.CheckoutToken)
	wantCancelRefused(t, code, out, true)
	assertLinkedShopHold(t, pool, cs, "pending_payment", 0)
	assertLinkedAvailable(t, q, f, variant, 2)
	if heldOf(t, t.Context(), pool, f.sessionID) != 1 {
		t.Error("the ticket of the cart was released")
	}

	stub.set(func(s *stubAllPayServer) { s.down = false })
	stub.markPaid(t, cs.String())
	caWantPaid(t, srv, st.CheckoutToken, "cancel of a paid cart")
	assertLinkedShopHold(t, pool, cs, "paid", 0)
	var ticketOrder string
	if err := pool.QueryRow(t.Context(), `SELECT status FROM orders WHERE checkout_session_id = $1`, cs).Scan(&ticketOrder); err != nil || ticketOrder != "paid" {
		t.Errorf("ticket order = %q, %v; want paid", ticketOrder, err)
	}
}

// No endless dead end: with a provider that never answers, the order ends with
// its hold, through the sweeps, which ask nobody. For a short time after that
// the cancel still asks, then it answers "expired" whatever the provider does.
// A payment notified later follows the late-payment rules.
func TestCancelAsks_SilentUntilTheHoldEnds(t *testing.T) {
	for _, gone := range []bool{false, true} {
		t.Run(map[bool]string{false: "seats_free", true: "seats_taken"}[gone], func(t *testing.T) {
			f := newLateSeatsFixture(t, "cae", 4, false)
			st, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
			hook := lsNotice(t, f.allpayFixture, f.stub, cs.String())
			f.stub.set(func(s *stubAllPayServer) { s.down = true })
			code, body := postCancel(t, f.srv, st.CheckoutToken)
			wantCancelRefused(t, code, body, true)
			expireHold(t, t.Context(), f.pool, cs)
			if s := lsRead(t, f.allpayFixture, cs); s.PlacesHeld != 0 || s.LiveHolds != 0 {
				t.Fatalf("%+v; the hold ended, nothing may stay held", s)
			}
			code, body = postCancel(t, f.srv, st.CheckoutToken)
			wantCancelRefused(t, code, body, true)
			lsExec(t, f.allpayFixture, `UPDATE checkout_sessions SET expired_at = now() - interval '16 minutes' WHERE id = $1`, cs)
			if code, body := postCancel(t, f.srv, st.CheckoutToken); code != http.StatusOK || body["status"] != "expired" || body["cancelled"] != false {
				t.Fatalf("cancel long after the hold = %d %v; want 200 expired", code, body)
			}
			// AllPay is back and delivers its notice.
			f.stub.set(func(s *stubAllPayServer) { s.down = false })
			if gone {
				_, other := f.start(t, f.cart("other", 0, "A|1|2"))
				lsPay(t, f.srv, f.allpayFixture, f.stub, other.String())
			}
			if code, body := postAllPayWebhook(t, f.srv, f.configWebhookPath(), hook); code != http.StatusOK {
				t.Fatalf("late notice = %d %s", code, body)
			}
			runIssueJobs(t, t.Context(), f.srv, cs)
			if s := lsRead(t, f.allpayFixture, cs); gone {
				lsWantRefunded(t, s, "seats_taken")
			} else {
				lsWantPaid(t, s, 2, "A|1|1", "A|1|2")
			}
		})
	}
}

// Two tabs: the order was paid in one, its notice is still on the way and the
// hold has ended; the other tab leaves the order before it starts a new one.
func TestCancelAsks_ExpiredOrderIsAskedAboutToo(t *testing.T) {
	expired := func(t *testing.T, f *lateSeatsFixture, token string) {
		t.Helper()
		if code, body := postCancel(t, f.srv, token); code != http.StatusOK || body["status"] != "expired" || body["cancelled"] != false {
			t.Fatalf("cancel = %d %v; want 200 expired", code, body)
		}
	}
	for _, c := range []string{"unpaid", "paid", "paid_seats_taken"} {
		t.Run(c, func(t *testing.T) {
			f := newLateSeatsFixture(t, "cax", 4, false)
			st, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
			expireHold(t, t.Context(), f.pool, cs)
			if c == "unpaid" {
				expired(t, f, st.CheckoutToken)
				return
			}
			if c == "paid_seats_taken" {
				_, other := f.start(t, f.cart("other", 0, "A|1|2"))
				lsPay(t, f.srv, f.allpayFixture, f.stub, other.String())
			}
			hook := lsNotice(t, f.allpayFixture, f.stub, cs.String())
			for range 2 {
				if c == "paid" {
					caWantPaid(t, f.srv, st.CheckoutToken, "cancel of an expired order paid in time")
				} else {
					expired(t, f, st.CheckoutToken)
				}
			}
			if code, body := postAllPayWebhook(t, f.srv, f.configWebhookPath(), hook); code != http.StatusOK {
				t.Fatalf("the notice after it = %d %s", code, body)
			}
			runIssueJobs(t, t.Context(), f.srv, cs)
			if s := lsRead(t, f.allpayFixture, cs); c == "paid" {
				lsWantPaid(t, s, 2, "A|1|1", "A|1|2")
			} else {
				lsWantRefunded(t, s, "seats_taken")
			}
		})
	}
}

// A lookup that may still say "unpaid", the paid webhook and the cancel at
// once: either the buyer has tickets, or the order is cancelled and the money
// goes back in full. Never both, never neither.
func TestCancelAsks_ConcurrentWebhook(t *testing.T) {
	paidRounds := 0
	for round := range 12 {
		f := newLateSeatsFixture(t, fmt.Sprintf("cac%d", round), 4, false)
		st, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
		hook := lsNotice(t, f.allpayFixture, f.stub, cs.String())
		// The webhook's own read-back needs "paid", so the answer changes while
		// both requests are running.
		f.stub.set(func(s *stubAllPayServer) { s.ledger[cs.String()].status = 0 })
		var wg sync.WaitGroup
		var code int
		var body map[string]any
		wg.Go(func() { code, body = postCancel(t, f.srv, st.CheckoutToken) })
		wg.Go(func() {
			time.Sleep(time.Duration(round) * 3 * time.Millisecond)
			f.stub.markPaid(t, cs.String())
			postAllPayWebhook(t, f.srv, f.configWebhookPath(), hook)
		})
		wg.Wait()
		// AllPay repeats what was not answered 200.
		if c, b := postAllPayWebhook(t, f.srv, f.configWebhookPath(), hook); c != http.StatusOK {
			t.Fatalf("round %d: repeated webhook = %d %s", round, c, b)
		}
		runIssueJobs(t, t.Context(), f.srv, cs)
		s := lsRead(t, f.allpayFixture, cs)
		switch {
		case body["cancelled"] == true:
			if s.Order != "cancelled" || s.Refunds != 1 || s.Refunded != s.Paid || s.Tickets != 0 || s.PlacesHeld != 0 {
				t.Errorf("round %d: cancelled, but %+v", round, s)
			}
		case code == http.StatusConflict || body["status"] == "paid":
			paidRounds++
			lsWantPaid(t, s, 2, "A|1|1", "A|1|2")
		default:
			t.Errorf("round %d: cancel = %d %v", round, code, body)
		}
	}
	t.Logf("the payment won %d of 12 rounds", paidRounds)
}

// A payment event is being written when the cancel takes its locks: the
// places of what may be a paid order are not released.
func TestCancelAsks_AttemptBeingWritten(t *testing.T) {
	f := newLateSeatsFixture(t, "cal", 4, false)
	st, cs := f.start(t, f.cart("", 0, "A|1|1"))
	tx, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(), `SELECT id FROM payment_intents WHERE checkout_session_id = $1 FOR UPDATE`, cs); err != nil {
		t.Fatal(err)
	}
	code, body := postCancel(t, f.srv, st.CheckoutToken)
	wantCancelRefused(t, code, body, false)
	caUntouched(t, f, cs, 1)
}

// caProvider is one provider asked in the test below.
type caProvider struct {
	f     *hostedOrgFixture
	srv   *Server
	say   func(answer string) // down, hang, processing, unpaid, paid
	close func()
}

func caBroken(answer string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if answer == "hang" {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}
}

func caFlitt(t *testing.T, pool *pgxpool.Pool) caProvider {
	f := newFlittFixture(t, t.Context(), pool, "caf", "EUR")
	stub := newStubFlittServer(t, f.paymentKey)
	srv := buildHostedCheckoutServer(t, pool, "")
	srv.flittAPIBaseURL = stub.baseURL()
	srv.cfg.AppPublicURL = "https://api.arena-integration.test"
	return caProvider{f.hostedOrgFixture, srv, func(answer string) {
		handler := caBroken(answer)
		if status := map[string]string{"processing": "processing", "unpaid": "declined", "paid": "approved"}[answer]; status != "" {
			ord := stub.last(t)
			handler = func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"response":{"response_status":"success","order_id":"%v","order_status":%q,"amount":"%v","currency":"%v","payment_id":805243692}}`,
					ord["order_id"], status, ord["amount"], ord["currency"])
			}
		}
		stub.mu.Lock()
		stub.status = handler
		stub.mu.Unlock()
	}, f.cleanup}
}

func caPayPlus(t *testing.T, pool *pgxpool.Pool) caProvider {
	f := newPayPlusFixture(t, t.Context(), pool, "cay")
	stub := newStubPayPlusServer(t, f.apiKey, f.secretKey)
	srv := buildHostedCheckoutServer(t, pool, "")
	srv.payplusAPIBaseURL = stub.baseURL()
	srv.cfg.AppPublicURL = "https://api.arena-integration.test"
	return caProvider{f.hostedOrgFixture, srv, func(answer string) {
		handler := caBroken(answer)
		switch answer {
		case "processing":
			handler = func(w http.ResponseWriter, _ *http.Request) {
				stubPPJSON(w, http.StatusOK, stubPPOK(map[string]any{
					"transaction_type": "Approval",
					"transaction":      map[string]any{"uid": "reserved", "status_code": "000"},
				}))
			}
		case "unpaid":
			handler = nil // the ledger has no charge: "payment request not found"
		case "paid":
			var page string
			var amount int64
			if err := pool.QueryRow(t.Context(), `SELECT provider_payment_id, amount FROM payment_intents WHERE org_id = $1`, f.orgID).Scan(&page, &amount); err != nil {
				t.Fatal(err)
			}
			handler = func(w http.ResponseWriter, _ *http.Request) {
				stubPPJSON(w, http.StatusOK, stubPPOK(map[string]any{"transaction_type": "Charge", "transaction": map[string]any{
					"uid": "pp-" + page, "payment_request_uid": page, "status_code": "000",
					"amount": json.Number(payplus.MinorToMajor(amount)), "currency": "ILS",
				}}))
			}
		}
		stub.mu.Lock()
		stub.ipn = handler
		stub.mu.Unlock()
	}, f.cleanup}
}

func TestCancelAsks_FlittAndPayPlus(t *testing.T) {
	for name, build := range map[string]func(*testing.T, *pgxpool.Pool) caProvider{"flitt": caFlitt, "payplus": caPayPlus} {
		for _, end := range []string{"unpaid", "paid"} {
			t.Run(name+"_"+end, func(t *testing.T) {
				pool := integrationPool(t)
				p := build(t, pool)
				defer p.close()
				defer moneyChecksCleanup(pool, p.f.orgID)()
				code, raw := p.f.startCheckout(t, p.srv, hostedTicketsBaseURL+"/shows/asks")
				if code != http.StatusCreated {
					t.Fatalf("checkout/start = %d %s", code, raw)
				}
				var st lateStart
				_ = json.Unmarshal(raw, &st)
				cs := uuid.MustParse(st.CheckoutSession.ID)
				status := func() (order string) {
					if err := pool.QueryRow(t.Context(), `SELECT status FROM orders WHERE checkout_session_id = $1`, cs).Scan(&order); err != nil {
						t.Fatal(err)
					}
					return order
				}
				for _, answer := range []string{"down", "hang", "processing"} {
					p.say(answer)
					code, body := postCancel(t, p.srv, st.CheckoutToken)
					wantCancelRefused(t, code, body, answer != "processing")
					if o, held := status(), heldOf(t, t.Context(), pool, p.f.sessionID); o != "pending_payment" || held != 2 {
						t.Fatalf("%s: order %s holds %d places; want it untouched with 2", answer, o, held)
					}
				}
				p.say(end)
				code, body := postCancel(t, p.srv, st.CheckoutToken)
				if want := map[string]string{"unpaid": "cancelled", "paid": "paid"}[end]; code != http.StatusOK || body["status"] != want || status() != want {
					t.Fatalf("cancel = %d %v, order %s; want 200 %s", code, body, status(), want)
				}
				if held := heldOf(t, t.Context(), pool, p.f.sessionID); held != 0 {
					t.Errorf("held = %d after the end", held)
				}
			})
		}
	}
}

// The embedded form of Stripe: no answer to "expire" is silence too.
func TestCancelAsks_EmbeddedSilence(t *testing.T) {
	pool, ctx := integrationPool(t), t.Context()
	f, _ := embeddedFixture(t, ctx, pool, "caz")
	defer f.cleanup()
	start := prepareOK(t, buildEmbeddedServer(t, pool, newStubStripe(t).baseURL(), true), f)
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer dead.Close()
	code, body := postCancel(t, buildEmbeddedServer(t, pool, dead.URL, true), start.CheckoutToken)
	wantCancelRefused(t, code, body, true)
	if o := orderOf(t, ctx, pool, start.CheckoutSess.ID); o.Status != "pending_payment" || heldPlaces(t, ctx, pool, f.sessionID) != 1 {
		t.Errorf("order %s; want it untouched", o.Status)
	}
}

// caStripePage is a Stripe hosted page that has ended by arena's clock.
type caStripePage struct {
	f         *hostedOrgFixture
	pool      *pgxpool.Pool
	srv       *Server
	stripe    *stubStripe
	cs        uuid.UUID
	page      string
	token     string
	cancelled func() (int, map[string]any)
}

func newCAStripePage(t *testing.T) *caStripePage {
	t.Helper()
	pool, ctx := integrationPool(t), t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "cah")
	money := moneyChecksCleanup(pool, f.orgID)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM late_payments WHERE org_id = $1`, f.orgID)
		money()
		f.cleanup()
	})
	c := &caStripePage{f: f, pool: pool, stripe: newStubStripe(t)}
	c.srv = buildHostedCheckoutServer(t, pool, c.stripe.baseURL())
	c.cs, _, c.page = startHostedCheckout(t, ctx, c.srv, f)
	if err := pool.QueryRow(ctx, `SELECT checkout_token FROM checkout_sessions WHERE id = $1`, c.cs).Scan(&c.token); err != nil {
		t.Fatal(err)
	}
	c.cancelled = func() (int, map[string]any) { return postCancel(t, c.srv, c.token) }
	return c
}

func (c *caStripePage) end(t *testing.T) {
	t.Helper()
	if _, err := c.pool.Exec(t.Context(), `UPDATE payment_intents SET page_expires_at = now() - interval '1 hour' WHERE checkout_session_id = $1`, c.cs); err != nil {
		t.Fatal(err)
	}
}

func (c *caStripePage) order(t *testing.T) (status string) {
	t.Helper()
	if err := c.pool.QueryRow(t.Context(), `SELECT status FROM orders WHERE checkout_session_id = $1`, c.cs).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// issued counts the ticket jobs of the checkout.
func (c *caStripePage) issued(t *testing.T) (n int) {
	t.Helper()
	if err := c.pool.QueryRow(t.Context(), `SELECT count(*) FROM worker_jobs
		WHERE job_type = 'checkout.issue_tickets' AND payload->>'checkout_session_id' = $1`, c.cs.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCancelAsks_StripeHostedPage(t *testing.T) {
	t.Run("open_page_is_409_whatever_stripe_says", func(t *testing.T) {
		c := newCAStripePage(t)
		c.stripe.setPage(c.page, "down")
		code, body := c.cancelled()
		wantCancelRefused(t, code, body, false)
	})
	for _, tc := range []struct {
		state  string
		silent bool
	}{{"down", true}, {"open", false}, {"processing", false}, {"paid_unnamed", false}} {
		t.Run("ended_"+tc.state, func(t *testing.T) {
			c := newCAStripePage(t)
			c.end(t)
			c.stripe.setPage(c.page, tc.state)
			code, body := c.cancelled()
			wantCancelRefused(t, code, body, tc.silent)
			if o, held := c.order(t), heldOf(t, t.Context(), c.pool, c.f.sessionID); o != "pending_payment" || held != 2 {
				t.Fatalf("order %s holds %d places; want it untouched with 2", o, held)
			}
		})
	}
	t.Run("ended_unpaid_is_cancelled", func(t *testing.T) {
		c := newCAStripePage(t)
		c.end(t)
		c.stripe.setPage(c.page, "expired")
		if code, body := c.cancelled(); code != http.StatusOK || body["cancelled"] != true || heldOf(t, t.Context(), c.pool, c.f.sessionID) != 0 {
			t.Fatalf("cancel = %d %v; want 200 cancelled and no place held", code, body)
		}
	})
	// "delayed": Stripe's `completed` came before the money did, and the event
	// about the money was lost.
	for _, delayed := range []bool{false, true} {
		t.Run(map[bool]string{false: "ended_paid", true: "ended_paid_delayed_method"}[delayed], func(t *testing.T) {
			c := newCAStripePage(t)
			if delayed {
				if code, body := postSignedWebhook(t, c.srv, sessionCompletedEvent(c.page, "pi_"+c.page, "unpaid"), c.f.webhookSecret); code != http.StatusOK {
					t.Fatalf("completed without the money = %d %s", code, body)
				}
			}
			c.end(t)
			c.stripe.setPage(c.page, "paid")
			caWantPaid(t, c.srv, c.token, "cancel of a paid page")
			caWantPaid(t, c.srv, c.token, "a repeated cancel")
			// The notice comes after all.
			if code, body := postSignedWebhook(t, c.srv, sessionCompletedEvent(c.page, "pi_"+c.page, "paid"), c.f.webhookSecret); code != http.StatusOK {
				t.Fatalf("notice after it = %d %s", code, body)
			}
			var state, charge string
			var late, refunds int
			if err := c.pool.QueryRow(t.Context(), `SELECT state, COALESCE(provider_charge_ref, ''),
				(SELECT count(*) FROM late_payments l WHERE l.payment_intent_id = p.id), (SELECT count(*) FROM refunds r WHERE r.payment_intent_id = p.id)
				FROM payment_intents p WHERE checkout_session_id = $1`, c.cs).Scan(&state, &charge, &late, &refunds); err != nil {
				t.Fatal(err)
			}
			if state != "succeeded" || charge != "pi_"+c.page || late != 0 || refunds != 0 || c.order(t) != "paid" || c.issued(t) != 1 {
				t.Errorf("payment %s/%s, late %d, refunds %d, order %s, ticket jobs %d; want one paid order", state, charge, late, refunds, c.order(t), c.issued(t))
			}
		})
	}
	t.Run("another_amount_is_not_paid", func(t *testing.T) {
		c := newCAStripePage(t)
		c.end(t)
		stubSessionCharges.Store(c.page, stubCharge{amount: 1, currency: "czk"})
		c.stripe.setPage(c.page, "paid")
		for range 2 {
			code, body := c.cancelled()
			wantCancelRefused(t, code, body, false)
		}
		if o := c.order(t); o == "paid" || o == "cancelled" {
			t.Errorf("order = %s; another amount is an operator's", o)
		}
	})
}

func TestCancelAsks_StripeExpiredOrder(t *testing.T) {
	expired := func(t *testing.T, c *caStripePage) {
		t.Helper()
		if code, body := c.cancelled(); code != http.StatusOK || body["status"] != "expired" || body["cancelled"] != false {
			t.Fatalf("cancel = %d %v; want 200 expired", code, body)
		}
	}
	start := func(t *testing.T, state string) *caStripePage {
		c := newCAStripePage(t)
		expireHold(t, t.Context(), c.pool, c.cs)
		c.stripe.setPage(c.page, state)
		return c
	}
	t.Run("unpaid", func(t *testing.T) { expired(t, start(t, "expired")) })
	t.Run("paid", func(t *testing.T) {
		c := start(t, "paid")
		caWantPaid(t, c.srv, c.token, "cancel of an expired order paid in time")
		if c.order(t) != "paid" || c.issued(t) != 1 {
			t.Errorf("order %s, ticket jobs %d; want paid with one", c.order(t), c.issued(t))
		}
	})
	t.Run("silent_for_15_minutes_only", func(t *testing.T) {
		c := start(t, "down")
		code, body := c.cancelled()
		wantCancelRefused(t, code, body, true)
		if _, err := c.pool.Exec(t.Context(), `UPDATE checkout_sessions SET expired_at = now() - interval '16 minutes' WHERE id = $1`, c.cs); err != nil {
			t.Fatal(err)
		}
		expired(t, c)
	})
}
