//go:build integration

// allpay_cancel_links_integration_test.go — the job payment.allpay_cancel_links
// and the test/live rule of AllPay api16 against a live database and the real
// router, only AllPay stubbed:
//
//   - the buyer's cancel frees the seats once AllPay has said that nobody paid
//     (never while it is silent), without waiting for the link to be closed:
//     the job closes it when AllPay is back;
//   - "the buyer is paying now" (27), "already cancelled" (28) and "already
//     paid" (15);
//   - a checkout still waiting for its payment is never touched;
//   - a paid webhook after the cancellation is still a late payment;
//   - a live configuration whose AllPay integration is in test mode opens no
//     page and issues no tickets.
//
// Run with:
//
//	go test -tags integration ./apps/backend/internal/platform/httpserver/ \
//	    -run 'TestAllPayCancelLinks|TestAllPay_Live'
package httpserver

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpaylinkcancel"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hfeed"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// linksOfOrg keeps a pass away from the payments other tests leave in a shared
// database.
type linksOfOrg struct {
	*allpaylinkcancel.PGStore
	org uuid.UUID
}

func (s linksOfOrg) Due(ctx context.Context, _, _ int) ([]allpaylinkcancel.Link, error) {
	all, err := s.PGStore.Due(ctx, 100000, 100000)
	return slices.DeleteFunc(all, func(l allpaylinkcancel.Link) bool { return l.OrgID != s.org }), err
}

// cancelLinks runs one pass of the job arena-worker runs.
func cancelLinks(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, stub *stubAllPayServer) allpaylinkcancel.Report {
	t.Helper()
	return runLinksPass(t, pool, org, NewPaymentRecoverer(pool, &config.Config{AllPayAPIBaseURL: stub.baseURL()}, slog.New(slog.DiscardHandler)))
}

func runLinksPass(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, r *hfeed.PaymentRecoverer) allpaylinkcancel.Report {
	t.Helper()
	o := AllPayCancelLinksOptions(pool, r, slog.New(slog.DiscardHandler))
	o.Store, o.CallTimeout = linksOfOrg{allpaylinkcancel.NewPGStore(pool), org}, 2*time.Second
	rep, err := allpaylinkcancel.New(o).Run(t.Context())
	if err != nil {
		t.Error(err)
	}
	return rep
}

// retryNow makes the pending cancellation of a payment due.
func retryNow(t *testing.T, pool *pgxpool.Pool, orderRef string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `UPDATE payment_link_cancellations SET next_attempt_at = now() - interval '1 second'
		WHERE outcome = 'pending' AND payment_intent_id = (SELECT id FROM payment_intents WHERE provider_payment_id = $1)`, orderRef); err != nil {
		t.Fatal(err)
	}
}

// wantLink checks the job's record of a payment.
func wantLink(t *testing.T, pool *pgxpool.Pool, orderRef, outcome string, attempts int) {
	t.Helper()
	var got string
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT k.outcome, k.attempts FROM payment_link_cancellations k
		JOIN payment_intents pi ON pi.id = k.payment_intent_id WHERE pi.provider_payment_id = $1`, orderRef).Scan(&got, &n); err != nil {
		t.Fatalf("the job's record: %v", err)
	}
	if got != outcome || n != attempts {
		t.Fatalf("link = %q after %d attempts; want %q after %d", got, n, outcome, attempts)
	}
}

// While AllPay is silent the order keeps its seats (owner's rule, 2026-12-25).
// After its answer they go back at once, the link still open; the link is
// closed when AllPay is back, and the payment itself stays as it was.
func TestAllPayCancelLinks_ClosedWhenAllPayIsBack(t *testing.T) {
	for name, broken := range map[string]func(*stubAllPayServer, bool){
		"http 500":  func(s *stubAllPayServer, on bool) { s.down = on },
		"no answer": func(s *stubAllPayServer, on bool) { s.hang = on },
	} {
		t.Run(name, func(t *testing.T) {
			pool := integrationPool(t)
			ctx := t.Context()
			f, done := lateFixture(t, ctx, pool, "aclk")
			defer done()
			stub := newStubAllPayServer(t, f)
			srv := allpayServer(t, pool, stub)

			st := lateStartCheckout(t, srv, f, nil)
			ref := st.CheckoutSession.ID
			stub.set(func(s *stubAllPayServer) { broken(s, true) })
			code, body := postCancel(t, srv, st.CheckoutToken)
			wantCancelRefused(t, code, body, true)
			if held := heldOf(t, ctx, pool, f.sessionID); held != 2 {
				t.Fatalf("held = %d; the order keeps its places while AllPay is silent", held)
			}
			stub.set(func(s *stubAllPayServer) { broken(s, false) })
			if code, body := postCancel(t, srv, st.CheckoutToken); code != http.StatusOK || body["cancelled"] != true {
				t.Fatalf("cancel = %d %v", code, body)
			}
			if held := heldOf(t, ctx, pool, f.sessionID); held != 0 {
				t.Fatalf("held = %d; the seats do not wait for the link to be closed", held)
			}
			stub.set(func(s *stubAllPayServer) { broken(s, true) })
			if rep := cancelLinks(t, pool, f.orgID, stub); rep.Failed != 1 {
				t.Fatalf("report = %+v", rep)
			}
			wantLink(t, pool, ref, "pending", 1)
			if rep := cancelLinks(t, pool, f.orgID, stub); rep != (allpaylinkcancel.Report{}) {
				t.Fatalf("asked again before the back-off ended: %+v", rep)
			}

			stub.set(func(s *stubAllPayServer) { broken(s, false) })
			retryNow(t, pool, ref)
			cancelLinks(t, pool, f.orgID, stub)
			wantLink(t, pool, ref, "cancelled", 2)
			if got := stub.cancelledOrders(); !slices.Equal(got, []string{ref}) {
				t.Errorf("cancelpayment calls AllPay answered = %v", got)
			}
			if pi, err := gen.New(pool).GetPaymentIntentByProviderID(ctx, ref); err != nil || pi.State != "created" {
				t.Errorf("payment = %s, %v; a cancellation must not change it", pi.State, err)
			}
			if rep := cancelLinks(t, pool, f.orgID, stub); rep != (allpaylinkcancel.Report{}) {
				t.Errorf("a closed link was asked about again: %+v", rep)
			}
		})
	}
}

func TestAllPayCancelLinks_Answers(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f, done := lateFixture(t, ctx, pool, "acla")
	defer done()
	stub := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, stub)

	cancelled := func(code int) string {
		t.Helper()
		st := lateStartCheckout(t, srv, f, nil)
		if code, body := postCancel(t, srv, st.CheckoutToken); code != http.StatusOK {
			t.Fatalf("cancel = %d %v", code, body)
		}
		stub.set(func(s *stubAllPayServer) { s.cancelErrors = []int{code} })
		cancelLinks(t, pool, f.orgID, stub)
		return st.CheckoutSession.ID
	}

	// The buyer is paying right now: normal, asked again, then closed.
	ref := cancelled(allpay.ErrCodeCannotCancel)
	wantLink(t, pool, ref, "pending", 1)
	var lastError *string
	if err := pool.QueryRow(ctx, `SELECT last_error FROM payment_link_cancellations k JOIN payment_intents pi ON pi.id = k.payment_intent_id
		WHERE pi.provider_payment_id = $1`, ref).Scan(&lastError); err != nil || lastError != nil {
		t.Errorf("last_error = %v, %v; a buyer who is paying is not an error", lastError, err)
	}
	retryNow(t, pool, ref)
	cancelLinks(t, pool, f.orgID, stub)
	wantLink(t, pool, ref, "cancelled", 2)

	wantLink(t, pool, cancelled(allpay.ErrCodeOrderCancelled), "already_cancelled", 1)
	// Paid by its error code, while the status AllPay reports is still unpaid:
	// nothing is settled on the code alone.
	wantLink(t, pool, cancelled(allpay.ErrCodeAlreadyPaid), "pending", 1)
	// Another merchant's keys get this answer about a page that exists.
	ref = cancelled(allpay.ErrCodeOrderNotFound)
	wantLink(t, pool, ref, "pending", 1)
	// No page ever reached arena, so no buyer could pay.
	if _, err := pool.Exec(ctx, `UPDATE payment_intents SET hosted_checkout_url = NULL, created_at = now() - interval '5 minutes' WHERE provider_payment_id = $1`, ref); err != nil {
		t.Fatal(err)
	}
	retryNow(t, pool, ref)
	stub.set(func(s *stubAllPayServer) { s.cancelErrors = []int{allpay.ErrCodeOrderNotFound} })
	cancelLinks(t, pool, f.orgID, stub)
	wantLink(t, pool, ref, "not_found", 2)
}

// Waiting for payment: never touched. A checkout revived before the job came
// is payable again and left alone. Expired for good: closed.
func TestAllPayCancelLinks_LiveAndExpiredCheckouts(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f, done := lateFixture(t, ctx, pool, "acle")
	defer done()
	stub := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, stub)

	st := lateStartCheckout(t, srv, f, nil)
	ref := st.CheckoutSession.ID
	if rep := cancelLinks(t, pool, f.orgID, stub); rep != (allpaylinkcancel.Report{}) || len(stub.cancelledOrders()) != 0 {
		t.Fatalf("a checkout waiting for payment was touched: %+v %v", rep, stub.cancelledOrders())
	}
	expireHold(t, ctx, pool, uuid.MustParse(ref))
	if code, out, _ := postJSON(t, srv, "/v1/public/checkout/"+st.CheckoutToken+"/recover", map[string]any{}); code != http.StatusOK {
		t.Fatalf("recover = %d %v", code, out)
	}
	if rep := cancelLinks(t, pool, f.orgID, stub); rep != (allpaylinkcancel.Report{}) {
		t.Fatalf("a revived checkout was touched: %+v", rep)
	}
	expireHold(t, ctx, pool, uuid.MustParse(ref))
	cancelLinks(t, pool, f.orgID, stub)
	wantLink(t, pool, ref, "cancelled", 1)
}

// A payment that arrives in spite of the cancellation is refunded exactly as
// without it.
func TestAllPayCancelLinks_LatePaidWebhookIsStillALatePayment(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f, done := lateFixture(t, ctx, pool, "acll")
	defer done()
	stub := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, stub)

	st := lateStartCheckout(t, srv, f, nil)
	ref := st.CheckoutSession.ID
	if code, body := postCancel(t, srv, st.CheckoutToken); code != http.StatusOK {
		t.Fatalf("cancel = %d %v", code, body)
	}
	cancelLinks(t, pool, f.orgID, stub)
	wantLink(t, pool, ref, "cancelled", 1)

	pi, err := gen.New(pool).GetPaymentIntentByProviderID(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	stub.markPaid(t, ref)
	if code, body := postAllPayWebhook(t, srv, f.configWebhookPath(), f.webhook(t, ref, 1, pi.Amount, f.apiKey)); code != http.StatusOK {
		t.Fatalf("late webhook = %d: %s", code, body)
	}
	var lateCase, outcome string
	if err := pool.QueryRow(ctx, `SELECT late_case, outcome FROM late_payments WHERE payment_intent_id = $1`, pi.ID).Scan(&lateCase, &outcome); err != nil {
		t.Fatal(err)
	}
	if lateCase != latepayment.CaseBuyerCancelled || outcome != latepayment.OutcomeRefundRequested {
		t.Errorf("late payment = %s/%s; want buyer_cancelled/refund_requested", lateCase, outcome)
	}
}

// A shop order closed by the shop: its link is closed too.
func TestAllPayCancelLinks_ShopOrder(t *testing.T) {
	f := newShopAllPayFixture(t)
	_, variant := f.openShop(4500, 3)
	code, body := f.checkout(variant, 1)
	if code != http.StatusCreated {
		t.Fatalf("checkout = %d %v", code, body)
	}
	o, _ := f.intentOf(body["order_token"].(string))
	if rep := cancelLinks(t, f.pool, f.orgA, f.stub); rep != (allpaylinkcancel.Report{}) {
		t.Fatalf("a shop order waiting for payment was touched: %+v", rep)
	}
	if code, body, _ := f.do(http.MethodPost, f.orgPath(f.orgA, "/orders/"+o.ID.String()+"/cancel"), f.ownerA, ""); code != http.StatusOK {
		t.Fatalf("shop cancel = %d %v", code, body)
	}
	if got, _ := f.q.GetShopOrder(t.Context(), o.ID, f.orgA); got.Status != shop.StatusCancelled {
		t.Fatalf("shop order = %s", got.Status)
	}
	due, err := linksOfOrg{allpaylinkcancel.NewPGStore(f.pool), f.orgA}.Due(t.Context(), 0, 0)
	if err != nil || len(due) != 1 || !due[0].ShopOnly {
		t.Fatalf("due = %+v, %v; want one payment without a checkout", due, err)
	}
	cancelLinks(t, f.pool, f.orgA, f.stub)
	wantLink(t, f.pool, o.ID.String(), "cancelled", 1)
}

// A closed shop order AllPay reports paid is settled like its notification: the
// goods are still on the shelf, so the order is paid.
func TestAllPayCancelLinks_PaidShopOrder(t *testing.T) {
	f := newShopAllPayFixture(t)
	_, variant := f.openShop(4500, 3)
	code, body := f.checkout(variant, 1)
	if code != http.StatusCreated {
		t.Fatalf("checkout = %d %v", code, body)
	}
	o, _ := f.intentOf(body["order_token"].(string))
	if code, body, _ := f.do(http.MethodPost, f.orgPath(f.orgA, "/orders/"+o.ID.String()+"/cancel"), f.ownerA, ""); code != http.StatusOK {
		t.Fatalf("shop cancel = %d %v", code, body)
	}
	f.stub.markPaid(t, o.ID.String())
	if rep := cancelLinks(t, f.pool, f.orgA, f.stub); rep.Paid != 1 {
		t.Fatalf("report = %+v", rep)
	}
	wantLink(t, f.pool, o.ID.String(), "already_paid", 1)
	pi, err := f.q.GetPaymentIntentByProviderID(t.Context(), o.ID.String())
	got, _ := f.q.GetShopOrder(t.Context(), o.ID, f.orgA)
	if err != nil || pi.State != "succeeded" || got.Status != shop.StatusPaid {
		t.Errorf("payment %s, shop order %s, %v; want a paid order", pi.State, got.Status, err)
	}
}

// liveAllPay is an AllPay fixture whose configuration is filed as live.
func liveAllPay(t *testing.T, pool *pgxpool.Pool, label string) (*allpayFixture, *stubAllPayServer, *Server, func()) {
	t.Helper()
	f, done := lateFixture(t, t.Context(), pool, label)
	if _, err := pool.Exec(t.Context(), `UPDATE payment_provider_configs SET mode = 'live' WHERE id = $1`, f.configID); err != nil {
		done()
		t.Fatal(err)
	}
	stub := newStubAllPayServer(t, f)
	return f, stub, allpayServer(t, pool, stub), done
}

// wantRefusedStart checks what a definitively refused payment start leaves:
// the checkout closed, its order cancelled with the refusal as the reason, the
// payment open and without a page (a page address never left arena).
func wantRefusedStart(t *testing.T, pool *pgxpool.Pool, org uuid.UUID) (checkout uuid.UUID, ref string) {
	t.Helper()
	var state, order, payment, reason string
	var page *string
	if err := pool.QueryRow(t.Context(), `SELECT cs.id, pi.provider_payment_id, cs.state, o.status, pi.state, pi.hosted_checkout_url,
			COALESCE((SELECT e.payload->>'reason' FROM order_events e WHERE e.order_id = o.id AND e.payload->>'reason' IS NOT NULL LIMIT 1), '')
		FROM payment_intents pi JOIN checkout_sessions cs ON cs.id = pi.checkout_session_id JOIN orders o ON o.checkout_session_id = cs.id
		WHERE pi.org_id = $1`, org).Scan(&checkout, &ref, &state, &order, &payment, &page, &reason); err != nil {
		t.Fatal(err)
	}
	if state != "abandoned" || order != "cancelled" || reason != hcheckout.PaymentStartRefusedReason || payment != "created" || page != nil {
		t.Fatalf("checkout %s, order %s (%s), payment %s with page %v", state, order, reason, payment, page)
	}
	return checkout, ref
}

// wantRefusedLinkClosed: the page AllPay made for the refused start is closed
// by the job, as soon as no request can still be creating it.
func wantRefusedLinkClosed(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, stub *stubAllPayServer, ref string) {
	t.Helper()
	if rep := cancelLinks(t, pool, org, stub); rep != (allpaylinkcancel.Report{}) {
		t.Fatalf("closed while the request may still run: %+v", rep)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE payment_intents SET created_at = now() - interval '3 minutes' WHERE provider_payment_id = $1`, ref); err != nil {
		t.Fatal(err)
	}
	if rep := cancelLinks(t, pool, org, stub); rep.Closed != 1 {
		t.Fatalf("report %+v; want the page closed", rep)
	}
	wantLink(t, pool, ref, "cancelled", 1)
}

// The integration was left in test mode: the buyer never gets its page, the
// places go back at once, and the page AllPay made is closed.
func TestAllPay_LiveConfigInTestModeOpensNoPage(t *testing.T) {
	pool := integrationPool(t)
	f, stub, srv, done := liveAllPay(t, pool, "altp")
	defer done()
	stub.set(func(s *stubAllPayServer) { s.testMode = "1" })
	code, body := f.startCheckout(t, srv, hostedTicketsBaseURL+"/live")
	if code != http.StatusServiceUnavailable || !strings.Contains(string(body), "checkout.payment_start_failed") ||
		strings.Contains(string(body), "allpay.test") {
		t.Fatalf("checkout/start = %d %s; want 503 without the page", code, body)
	}
	if held := heldOf(t, t.Context(), pool, f.sessionID); held != 0 {
		t.Errorf("held = %d; a refused payment start must not keep places", held)
	}
	_, ref := wantRefusedStart(t, pool, f.orgID)
	wantRefusedLinkClosed(t, pool, f.orgID, stub, ref)
}

// An error 28 is as final as test mode. A lost answer and another AllPay error
// are not: the page may exist, the places stay held.
func TestAllPay_OnlyADefinitiveRefusalFreesThePlaces(t *testing.T) {
	for name, c := range map[string]struct {
		broken func(*stubAllPayServer)
		held   bool
	}{
		"order id already cancelled (28)": {func(s *stubAllPayServer) { s.createError = allpay.ErrCodeOrderCancelled }, false},
		"another error":                   {func(s *stubAllPayServer) { s.createError = allpay.ErrCodeInvalidParam }, true},
		"the answer is lost":              {func(s *stubAllPayServer) { s.loseCreateAnswers = 1 }, true},
		"http 500":                        {func(s *stubAllPayServer) { s.down = true }, true},
	} {
		t.Run(name, func(t *testing.T) {
			pool := integrationPool(t)
			f, stub, srv, done := liveAllPay(t, pool, "aldr")
			defer done()
			stub.set(c.broken)
			if code, body := f.startCheckout(t, srv, hostedTicketsBaseURL+"/live"); code != http.StatusServiceUnavailable {
				t.Fatalf("checkout/start = %d %s", code, body)
			}
			if held := heldOf(t, t.Context(), pool, f.sessionID); (held > 0) != c.held {
				t.Errorf("held = %d; want places held: %v", held, c.held)
			}
			if !c.held {
				wantRefusedStart(t, pool, f.orgID)
				return
			}
			var state, order string
			if err := pool.QueryRow(t.Context(), `SELECT cs.state, o.status FROM checkout_sessions cs JOIN orders o ON o.checkout_session_id = cs.id
				WHERE cs.org_id = $1`, f.orgID).Scan(&state, &order); err != nil || state != "pricing_confirmed" || order != "pending_payment" {
				t.Errorf("checkout %s, order %s, %v; want both open", state, order, err)
			}
		})
	}
}

// Tickets and goods in one cart: the goods go back on sale with the places,
// although the recorded payment is still open.
func TestAllPay_RefusedSharedCartFreesTheGoodsToo(t *testing.T) {
	pool := integrationPool(t)
	f, variant, _ := newCheckoutShopItemsFixture(t, pool)
	shopCartExec(t, pool, `UPDATE payment_provider_configs SET mode = 'live' WHERE id = $1`, f.configID)
	stub := newStubAllPayServer(t, f)
	stub.set(func(s *stubAllPayServer) { s.testMode = "1" })
	srv := allpayServer(t, pool, stub)
	body := f.gaCart(1, "", "")
	body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 1)}
	body["age_confirmed"] = true
	body["buyer"] = map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
	body["consent"] = map[string]any{"accepted": true}
	body["return_url"] = hostedTicketsBaseURL + "/embed"
	if code, raw := f.postJSON(t, srv, f.feedToken, "/checkout/start", body); code != http.StatusServiceUnavailable {
		t.Fatalf("checkout start = %d %s; want 503", code, raw)
	}
	if held := heldOf(t, t.Context(), pool, f.sessionID); held != 0 {
		t.Errorf("held = %d", held)
	}
	checkout, ref := wantRefusedStart(t, pool, f.orgID)
	assertLinkedShopHold(t, pool, checkout, shop.StatusCancelled, 1)
	assertLinkedAvailable(t, gen.New(pool), f, variant, 4)
	wantRefusedLinkClosed(t, pool, f.orgID, stub, ref)
}

// The switch was turned on after the page was made, and a test card paid: the
// payment waits for an operator and the order stays unpaid (its hold expires as
// usual), from the webhook and from the read-back alike.
func TestAllPay_LiveConfigTestPaymentIssuesNoTickets(t *testing.T) {
	for _, how := range []string{"webhook", "read-back"} {
		t.Run(how, func(t *testing.T) {
			pool := integrationPool(t)
			ctx := t.Context()
			f, stub, srv, done := liveAllPay(t, pool, "altt")
			defer done()
			stub.set(func(s *stubAllPayServer) { s.testMode = "0" })
			ref := lateStartCheckout(t, srv, f, nil).CheckoutSession.ID
			pi, err := gen.New(pool).GetPaymentIntentByProviderID(ctx, ref)
			if err != nil {
				t.Fatal(err)
			}
			stub.markPaid(t, ref)
			stub.set(func(s *stubAllPayServer) { s.testMode = "1" })
			if how == "webhook" {
				if code, body := postAllPayWebhook(t, srv, f.configWebhookPath(), f.webhook(t, ref, 1, pi.Amount, f.apiKey)); code != http.StatusOK {
					t.Fatalf("webhook = %d: %s", code, body)
				}
			} else {
				if _, err := pool.Exec(ctx, `UPDATE payment_intents SET created_at = now() - interval '10 minutes' WHERE id = $1`, pi.ID); err != nil {
					t.Fatal(err)
				}
				if rs, err := testPaymentRecoverer(pool, srv, stub).ReconcileUnsettledPayments(ctx, 100); err != nil || rs.Settled < 1 {
					t.Fatalf("reconcile = %+v, %v", rs, err)
				}
			}
			var state, checkout, order, failure string
			var jobs int
			if err := pool.QueryRow(ctx, `SELECT pi.state, COALESCE(pi.failure_code, ''), cs.state, o.status,
					(SELECT count(*) FROM worker_jobs w WHERE w.job_type = 'checkout.issue_tickets' AND w.payload->>'checkout_session_id' = cs.id::text)
				FROM payment_intents pi JOIN checkout_sessions cs ON cs.id = pi.checkout_session_id JOIN orders o ON o.checkout_session_id = cs.id
				WHERE pi.id = $1`, pi.ID).Scan(&state, &failure, &checkout, &order, &jobs); err != nil {
				t.Fatal(err)
			}
			if state != "manual_review" || checkout != "pricing_confirmed" || order != "pending_payment" || jobs != 0 {
				t.Errorf("payment %s, checkout %s, order %s, %d ticket jobs; want the payment in review, the order unpaid and no tickets",
					state, checkout, order, jobs)
			}
			if failure != allpay.FailureTestPayment {
				t.Errorf("failure code = %q; want %s", failure, allpay.FailureTestPayment)
			}
		})
	}
}
