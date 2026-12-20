//go:build integration

// allpay_cancel_links_integration_test.go — the job payment.allpay_cancel_links
// and the test/live rule of AllPay api16 against a live database and the real
// router, only AllPay stubbed:
//
//   - the buyer's cancel frees the seats whatever AllPay answers (500, no
//     answer at all), and the job closes the link afterwards;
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
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpaylinkcancel"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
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

// cancelLinks runs one pass, wired as in cmd/arena-worker.
func cancelLinks(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, stub *stubAllPayServer) allpaylinkcancel.Report {
	t.Helper()
	modules := hcheckout.NewRefundModuleSource(gen.New(pool), payments.Options{AllPayAPIBaseURL: stub.baseURL()})
	rep, err := allpaylinkcancel.New(allpaylinkcancel.Options{
		Store: linksOfOrg{allpaylinkcancel.NewPGStore(pool), org},
		Canceller: func(ctx context.Context, orgID uuid.UUID) (allpaylinkcancel.Canceller, error) {
			mod, err := modules.Build(ctx, orgID, allpay.Name)
			if err != nil {
				return nil, err
			}
			return mod.(allpaylinkcancel.Canceller), nil
		},
		CallTimeout: 2 * time.Second,
		Logger:      slog.New(slog.DiscardHandler),
	}).Run(t.Context())
	if err != nil {
		t.Fatal(err)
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

// The seats go back at once with AllPay failing or silent; the link is closed
// when AllPay is back, and the payment itself stays as it was.
func TestAllPayCancelLinks_SeatsAreFreeWhileAllPayIsDown(t *testing.T) {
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
			if code, body := postCancel(t, srv, st.CheckoutToken); code != http.StatusOK || body["cancelled"] != true {
				t.Fatalf("cancel = %d %v", code, body)
			}
			if held := heldOf(t, ctx, pool, f.sessionID); held != 0 {
				t.Fatalf("held = %d; the seats must be free while AllPay is down", held)
			}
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
	wantLink(t, pool, cancelled(allpay.ErrCodeAlreadyPaid), "already_paid", 1)
	wantLink(t, pool, cancelled(allpay.ErrCodeOrderNotFound), "not_found", 1)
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
	cancelLinks(t, f.pool, f.orgA, f.stub)
	wantLink(t, f.pool, o.ID.String(), "cancelled", 1)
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

// The integration was left in test mode: the buyer never gets its page.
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
	var page *string
	if err := pool.QueryRow(t.Context(), `SELECT hosted_checkout_url FROM payment_intents WHERE org_id = $1`, f.orgID).Scan(&page); err != nil || page != nil {
		t.Errorf("stored page = %v, %v; want none", page, err)
	}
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
