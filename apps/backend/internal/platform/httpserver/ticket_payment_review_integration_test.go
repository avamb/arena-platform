//go:build integration

package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// reviewFixture parks payments of a hosted organizer and decides them through
// the real routes.
type reviewFixture struct {
	*hostedOrgFixture
	srv   *Server
	stub  *stubStripe
	staff func(method, path, body string) (int, map[string]any)
}

func newReviewFixture(t *testing.T, label string, places int32) *reviewFixture {
	t.Helper()
	stub := newStubStripe(t)
	srv, staff := staffSaleServer(t, stub.baseURL())
	f := newHostedOrgFixture(t, t.Context(), srv.pgxPool, label)
	t.Cleanup(f.cleanup)
	t.Cleanup(moneyChecksCleanup(srv.pgxPool, f.orgID))
	if places > 0 {
		addPlaces(t, t.Context(), f, places)
	}
	return &reviewFixture{hostedOrgFixture: f, srv: srv, stub: stub, staff: staff}
}

type parkedPayment struct {
	cs, intent uuid.UUID
	total      int64
	provider   string
}

func (f *reviewFixture) hook(t *testing.T, body []byte) {
	t.Helper()
	if code, out := postSignedWebhookTo(t, f.srv, f.configWebhookPath(), body, f.webhookSecret); code != http.StatusOK {
		t.Fatalf("webhook = %d %s", code, out)
	}
}

// parked starts a checkout and parks its payment: a payment page that failed
// first and was paid after all, or one paid with another amount.
func (f *reviewFixture) parked(t *testing.T, ctx context.Context, delta int64) parkedPayment {
	t.Helper()
	csID, total, providerID := startHostedCheckout(t, ctx, f.srv, f.hostedOrgFixture)
	if delta == 0 {
		f.hook(t, stripeSessionEvent("checkout.session.expired", providerID, "expired", "unpaid"))
	}
	f.hook(t, stripeSessionCompletedWithAmount(providerID, "pi_rev_"+uuid.NewString()[:8], total+delta, "eur"))
	p := parkedPayment{cs: csID, total: total, provider: providerID}
	if err := f.pool.QueryRow(ctx, `SELECT id FROM payment_intents WHERE provider_payment_id = $1 AND state = 'manual_review'`, providerID).Scan(&p.intent); err != nil {
		t.Fatalf("the payment is not parked: %v", err)
	}
	return p
}

func (f *reviewFixture) decide(id uuid.UUID, state string) (int, map[string]any) {
	return f.staff(http.MethodPost, "/v1/payment-intents/"+id.String()+"/transition", `{"state":"`+state+`"}`)
}

func (f *reviewFixture) mustRefuse(t *testing.T, what string, code int, out map[string]any, want string) {
	t.Helper()
	if code != http.StatusConflict || prom0113Code(out) != want {
		t.Fatalf("%s = %d %v; want 409 %s", what, code, out, want)
	}
}

func decisionEvents(t *testing.T, ctx context.Context, pool *pgxpool.Pool, intent uuid.UUID) (n int) {
	t.Helper()
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM payment_intent_events WHERE payment_intent_id = $1
		AND event_type LIKE 'operator.ticket.%' AND event_payload->>'operator_id' <> ''`, intent).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// "succeeded" sells the places and issues the tickets, once.
func TestTicketPaymentReview_SucceededIssuesTickets(t *testing.T) {
	f, ctx := newReviewFixture(t, "revok", 20), t.Context()
	p := f.parked(t, ctx, 0)
	for range 2 { // the second time is a repeat
		if code, out := f.decide(p.intent, "succeeded"); code != http.StatusOK {
			t.Fatalf("succeeded = %d %v; want 200", code, out)
		}
		if m := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider); m.IntentState != "succeeded" || m.Checkout != "completed" || m.Order != "paid" || m.IssueJobs != 1 {
			t.Fatalf("after the decision: %+v", m)
		}
		if n := decisionEvents(t, ctx, f.pool, p.intent); n != 1 {
			t.Fatalf("decision records = %d; want 1", n)
		}
	}
	runIssueJobs(t, ctx, f.srv, p.cs)
	if fl := fulfilmentOf(t, ctx, f.pool, p.cs, p.provider); fl.Tickets != 2 {
		t.Fatalf("tickets = %d; want 2", fl.Tickets)
	}
	if held, sold := placesOf(t, ctx, f.pool, f.sessionID); held != 0 || sold != 2 {
		t.Fatalf("held %d sold %d; want 0 and 2", held, sold)
	}
	code, out := f.decide(p.intent, "failed")
	if code != http.StatusConflict {
		t.Fatalf("failed after succeeded = %d %v; want 409", code, out)
	}

	// The hold ran out before the money was reported; the places are free.
	late, _, _ := startHostedCheckout(t, ctx, f.srv, f.hostedOrgFixture)
	resID, _ := reservationOf(t, ctx, f.pool, late)
	p = f.parkLate(t, ctx, late)
	if code, out := f.decide(p.intent, "succeeded"); code != http.StatusOK {
		t.Fatalf("succeeded with free places = %d %v; want 200", code, out)
	}
	if m := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider); m.Checkout != "completed" || m.Order != "paid" || m.IssueJobs != 1 || m.LatePayments != 0 {
		t.Fatalf("after the places were taken again: %+v", m)
	}
	if now, _ := reservationOf(t, ctx, f.pool, p.cs); now == resID {
		t.Fatal("the checkout still names the ended hold")
	}
	runIssueJobs(t, ctx, f.srv, p.cs)
	if held, sold := placesOf(t, ctx, f.pool, f.sessionID); held != 0 || sold != 4 {
		t.Fatalf("held %d sold %d; want 0 and 4", held, sold)
	}
}

// parkLate parks a payment that was reported paid after its page had failed
// and its hold had ended with the order.
func (f *reviewFixture) parkLate(t *testing.T, ctx context.Context, csID uuid.UUID) parkedPayment {
	t.Helper()
	p := parkedPayment{cs: csID}
	if err := f.pool.QueryRow(ctx, `SELECT id, provider_payment_id, amount FROM payment_intents WHERE checkout_session_id = $1`, csID).Scan(&p.intent, &p.provider, &p.total); err != nil {
		t.Fatal(err)
	}
	f.hook(t, stripeSessionEvent("checkout.session.expired", p.provider, "expired", "unpaid"))
	expireHold(t, ctx, f.pool, csID)
	f.hook(t, stripeSessionCompletedWithAmount(p.provider, "pi_late_"+uuid.NewString()[:8], p.total, "eur"))
	if m := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider); m.IntentState != "manual_review" || m.Order != "expired" {
		t.Fatalf("a payment after the end of its hold: %+v; want it under review", m)
	}
	return p
}

// Places somebody else has: a clear 409, and nothing changes.
func TestTicketPaymentReview_PlacesGoneChangesNothing(t *testing.T) {
	f, ctx := newReviewFixture(t, "revgone", 0), t.Context()
	f.acceptRefunds()
	late, _, _ := startHostedCheckout(t, ctx, f.srv, f.hostedOrgFixture)
	p := f.parkLate(t, ctx, late)
	mustExec(t, ctx, f.pool, `UPDATE session_seats SET status = 'unavailable' WHERE session_id = $1 AND status = 'available'`, f.sessionID)
	before := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider)
	code, out := f.decide(p.intent, "succeeded")
	f.mustRefuse(t, "succeeded without places", code, out, "payment_intent.places_unavailable")
	if after := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider); after != before || decisionEvents(t, ctx, f.pool, p.intent) != 0 {
		t.Fatalf("a refused decision changed %+v to %+v", before, after)
	}
	if held, sold := placesOf(t, ctx, f.pool, f.sessionID); held != 0 || sold != 0 {
		t.Fatalf("held %d sold %d after a refused decision", held, sold)
	}

	// The money can still go back.
	f.refund(t, ctx, p)
}

// refund returns the whole payment through the refund routes and checks that
// the review is closed.
func (f *reviewFixture) refund(t *testing.T, ctx context.Context, p parkedPayment) {
	t.Helper()
	code, out := f.staff(http.MethodPost, "/v1/refunds", fmt.Sprintf(`{"payment_intent_id":%q,"amount":%d,"currency":"EUR","reason":"review"}`, p.intent, p.total-1))
	f.mustRefuse(t, "part refund of a parked payment", code, out, "payment_intent.full_refund_only")
	code, out = f.staff(http.MethodPost, "/v1/refunds", fmt.Sprintf(`{"payment_intent_id":%q,"amount":%d,"currency":"EUR","reason":"review"}`, p.intent, p.total))
	if code != http.StatusCreated {
		t.Fatalf("refund of a parked payment = %d %v; want 201", code, out)
	}
	id := out["refund"].(map[string]any)["id"].(string)
	// A payment on its way back is not sold.
	code, out = f.decide(p.intent, "succeeded")
	if code != http.StatusConflict {
		t.Fatalf("succeeded with an open refund = %d %v; want 409", code, out)
	}
	code, out = f.staff(http.MethodPost, "/v1/refunds/"+id+"/approve", "{}")
	if code != http.StatusOK || out["refund"].(map[string]any)["state"] != "succeeded" {
		t.Fatalf("approve = %d %v; want 200 succeeded", code, out)
	}
	m := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider)
	if m.IntentState != "succeeded" || (m.Checkout != "abandoned" && m.Checkout != "expired") || (m.Order != "cancelled" && m.Order != "expired") || m.IssueJobs != 0 || m.Refunds != 1 {
		t.Fatalf("after the refund: %+v; want the checkout and the order closed", m)
	}
	if code, _ = f.staff(http.MethodPost, "/v1/refunds/"+id+"/approve", "{}"); code != http.StatusConflict {
		t.Fatalf("second approve = %d; want 409", code)
	}
	if code, _ = f.decide(p.intent, "succeeded"); code != http.StatusConflict {
		t.Fatalf("succeeded after the refund = %d; want 409", code)
	}
}

func (f *reviewFixture) acceptRefunds() *int {
	calls := new(int)
	var mu sync.Mutex
	f.stub.sessionPI = "pi_rev_" + uuid.NewString()[:12]
	f.stub.refundHandler = func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		*calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"re_%s","status":"succeeded"}`, uuid.NewString()[:12])
	}
	return calls
}

// A payment with another amount never sells: it is returned, and the return
// closes the checkout, the order and the hold.
func TestTicketPaymentReview_AmountMismatchOnlyRefunds(t *testing.T) {
	f, ctx := newReviewFixture(t, "revamt", 0), t.Context()
	calls := f.acceptRefunds()
	p := f.parked(t, ctx, -100)
	code, out := f.decide(p.intent, "succeeded")
	f.mustRefuse(t, "succeeded with another amount", code, out, "payment_intent.refund_only")
	if held, _ := placesOf(t, ctx, f.pool, f.sessionID); held != 2 {
		t.Fatalf("held %d after a refused decision; want 2", held)
	}
	f.refund(t, ctx, p)
	if *calls != 1 {
		t.Fatalf("provider refund calls = %d; want 1", *calls)
	}
	if held, sold := placesOf(t, ctx, f.pool, f.sessionID); held != 0 || sold != 0 {
		t.Fatalf("held %d sold %d after the refund; want the places on sale", held, sold)
	}
}

// Money that came twice or has gone back is never sold; "failed" closes it.
func TestTicketPaymentReview_ReturnedAndSecondPayments(t *testing.T) {
	f, ctx := newReviewFixture(t, "revdbl", 20), t.Context()
	back := f.parked(t, ctx, 0)
	mustExec(t, ctx, f.pool, `UPDATE payment_intents SET failure_code = 'refunded_before_payment' WHERE id = $1`, back.intent)
	code, out := f.decide(back.intent, "succeeded")
	f.mustRefuse(t, "succeeded for returned money", code, out, "payment_intent.already_refunded")
	code, out = f.staff(http.MethodPost, "/v1/refunds", fmt.Sprintf(`{"payment_intent_id":%q,"amount":%d,"currency":"EUR","reason":"x"}`, back.intent, back.total))
	f.mustRefuse(t, "refund of returned money", code, out, "payment_intent.already_refunded")
	for range 2 {
		if code, out = f.decide(back.intent, "failed"); code != http.StatusOK {
			t.Fatalf("failed = %d %v; want 200", code, out)
		}
	}
	if m := moneyFootprintOf(t, ctx, f.pool, back.cs, back.provider); m.IntentState != "failed" || m.Checkout != "abandoned" || m.Order != "cancelled" || m.IssueJobs != 0 {
		t.Fatalf("after failed: %+v", m)
	}
	if held, _ := placesOf(t, ctx, f.pool, f.sessionID); held != 0 {
		t.Fatalf("held %d after failed; want 0", held)
	}

	// Closed as failed, then reported paid after all: reviewed again. Its
	// order is closed, so it is not sold, and it can be closed again.
	{
		again := f.parked(t, ctx, 0)
		if code, out = f.decide(again.intent, "failed"); code != http.StatusOK {
			t.Fatalf("failed = %d %v; want 200", code, out)
		}
		f.hook(t, []byte(strings.Replace(string(stripeSessionCompletedWithAmount(again.provider, "pi_late_"+uuid.NewString()[:8], again.total, "eur")),
			"checkout.session.completed", "checkout.session.async_payment_succeeded", 1)))
		if m := moneyFootprintOf(t, ctx, f.pool, again.cs, again.provider); m.IntentState != "manual_review" {
			t.Fatalf("a payment reported paid after the review: %+v; want it reviewed again", m)
		}
		code, out = f.decide(again.intent, "succeeded")
		f.mustRefuse(t, "succeeded for a closed order", code, out, "payment_intent.order_closed")
		if code, out = f.decide(again.intent, "failed"); code != http.StatusOK {
			t.Fatalf("failed the second time = %d %v; want 200", code, out)
		}
		if m := moneyFootprintOf(t, ctx, f.pool, again.cs, again.provider); m.IntentState != "failed" || m.Order != "cancelled" || m.IssueJobs != 0 {
			t.Fatalf("after the second failed: %+v", m)
		}
		if n := decisionEvents(t, ctx, f.pool, again.intent); n != 2 {
			t.Fatalf("decision records = %d; want 2", n)
		}
	}

	// The second payment of a checkout another payment completed.
	csID, total, providerID := startHostedCheckout(t, ctx, f.srv, f.hostedOrgFixture)
	f.hook(t, stripeSessionCompletedWithAmount(providerID, "pi_first_"+uuid.NewString()[:8], total, "eur"))
	runIssueJobs(t, ctx, f.srv, csID)
	ref := "cs_second_" + uuid.NewString()
	var second uuid.UUID
	if err := f.pool.QueryRow(ctx, `INSERT INTO payment_intents (checkout_session_id, org_id, provider, provider_payment_id, amount, currency, state, failure_code)
		VALUES ($1, $2, 'stripe', $3, $4, 'EUR', 'manual_review', 'double_payment') RETURNING id`, csID, f.orgID, ref, total).Scan(&second); err != nil {
		t.Fatal(err)
	}
	code, out = f.decide(second, "succeeded")
	f.mustRefuse(t, "succeeded for a second payment", code, out, "payment_intent.second_payment")
	if code, out = f.decide(second, "failed"); code != http.StatusOK {
		t.Fatalf("failed for a second payment = %d %v; want 200", code, out)
	}
	if m := moneyFootprintOf(t, ctx, f.pool, csID, providerID); m.IntentState != "succeeded" || m.Checkout != "completed" || m.Order != "paid" || m.IssueJobs != 1 {
		t.Fatalf("the purchase of the first payment changed: %+v", m)
	}
	if fl := fulfilmentOf(t, ctx, f.pool, csID, providerID); fl.Tickets != 2 {
		t.Fatalf("tickets = %d; want 2", fl.Tickets)
	}
}

// Completing a paid checkout by hand needs the payment that paid it.
func TestCheckoutComplete_NeedsASettledPayment(t *testing.T) {
	f, ctx := newReviewFixture(t, "revcomp", 20), t.Context()
	csID, _, providerID := startHostedCheckout(t, ctx, f.srv, f.hostedOrgFixture)
	other, _, otherID := startOtherBuyer(t, ctx, f)
	complete := func(cs uuid.UUID, ref string) (int, map[string]any) {
		return f.staff(http.MethodPost, "/v1/checkout/"+cs.String()+"/complete", fmt.Sprintf(`{"payment_intent_id":%q,"payment_provider":"stripe"}`, ref))
	}
	mustExec(t, ctx, f.pool, `UPDATE payment_intents SET state = 'succeeded' WHERE provider_payment_id = $1`, otherID)
	for _, ref := range []string{"unknown", uuid.NewString(), providerID, otherID} {
		code, out := complete(csID, ref)
		f.mustRefuse(t, "completion with "+ref, code, out, "checkout.payment_not_settled")
	}
	if m := moneyFootprintOf(t, ctx, f.pool, csID, providerID); m.Checkout != "pricing_confirmed" || m.Order != "pending_payment" || m.IssueJobs != 0 {
		t.Fatalf("refused completions changed %+v", m)
	}
	if code, out := complete(other, otherID); code != http.StatusOK {
		t.Fatalf("completion with its payment = %d %v; want 200", code, out)
	}
	if m := moneyFootprintOf(t, ctx, f.pool, other, otherID); m.Checkout != "completed" || m.Order != "paid" || m.IssueJobs != 1 {
		t.Fatalf("after the completion: %+v", m)
	}
	// A payment that is neither parked nor taken is the provider's to confirm.
	var pending uuid.UUID
	_ = f.pool.QueryRow(ctx, `SELECT id FROM payment_intents WHERE provider_payment_id = $1`, providerID).Scan(&pending)
	mustExec(t, ctx, f.pool, `UPDATE payment_intents SET state = 'processing' WHERE id = $1`, pending)
	code, out := f.decide(pending, "succeeded")
	f.mustRefuse(t, "succeeded for an unconfirmed payment", code, out, "payment_intent.provider_confirms")
}

func startOtherBuyer(t *testing.T, ctx context.Context, f *reviewFixture) (uuid.UUID, int64, string) {
	t.Helper()
	mail := f.buyerMail
	f.buyerMail = "other-" + mail
	defer func() { f.buyerMail = mail }()
	return startHostedCheckout(t, ctx, f.srv, f.hostedOrgFixture)
}

// Two operators and a repeated payment notice at once: one outcome, and the
// ledger agrees with the places.
func TestTicketPaymentReview_RaceOneOutcome(t *testing.T) {
	const rounds = 30
	f, ctx := newReviewFixture(t, "revrace", 2*rounds+10), t.Context()
	soldWant, issued, closed := 0, 0, 0
	for i := range rounds {
		p := f.parked(t, ctx, 0)
		event := stripeSessionCompletedWithAmount(p.provider, "pi_again_"+uuid.NewString()[:8], p.total, "eur")
		codes := make([]int, 3)
		var wg sync.WaitGroup
		for j, act := range []func() int{
			func() int { c, _ := f.decide(p.intent, "succeeded"); return c },
			func() int { c, _ := f.decide(p.intent, "failed"); return c },
			func() int {
				c, _ := postSignedWebhookTo(t, f.srv, f.configWebhookPath(), event, f.webhookSecret)
				return c
			},
		} {
			wg.Add(1)
			go func() { defer wg.Done(); codes[j] = act() }()
		}
		wg.Wait()
		m := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider)
		switch {
		case m.Checkout == "completed" && m.Order == "paid" && m.IntentState == "succeeded" && m.IssueJobs == 1 && codes[0] == http.StatusOK && codes[1] != http.StatusOK:
			soldWant += 2
			issued++
		// "failed" won; a notice that came after it parks the payment again.
		case m.Checkout == "abandoned" && m.Order == "cancelled" && (m.IntentState == "failed" || m.IntentState == "manual_review") && m.IssueJobs == 0 && codes[1] == http.StatusOK && codes[0] != http.StatusOK:
			closed++
		default:
			t.Fatalf("round %d: codes %v, %+v", i, codes, m)
		}
		if held, sold := placesOf(t, ctx, f.pool, f.sessionID); held != 0 || sold != soldWant {
			t.Fatalf("round %d: held %d sold %d; want 0 and %d (%+v)", i, held, sold, soldWant, m)
		}
	}
	t.Logf("issued %d, closed %d", issued, closed)
}

// A hold with numbered seats that ran out before the money was reported: the same seats
// and places are taken again whole and the buyer gets their tickets; with one
// seat gone nothing is.
func TestTicketPaymentReview_NumberedSeatsAreTakenAgain(t *testing.T) {
	f, ctx := newReviewFixture(t, "revseat", 0), t.Context()
	hs, _, gaTier := f.addHybridSession(t, ctx)
	t.Cleanup(func() { f.cleanupTickets(hs) })
	start := func(seats ...string) parkedPayment {
		t.Helper()
		code, body := f.postJSON(t, f.srv, f.feedToken, "/checkout/start", map[string]any{
			"session_id": hs.String(), "seats": seats, "ga_items": []map[string]any{{"tier_id": gaTier.String(), "quantity": 1}},
			"buyer": map[string]any{"email": uuid.NewString()[:8] + "-" + f.buyerMail, "name": "Seat Buyer", "phone": f.buyerPhone},
		})
		var out hostedStartResponse
		if _ = json.Unmarshal(body, &out); code != http.StatusCreated {
			t.Fatalf("start = %d %s", code, body)
		}
		return f.parkLate(t, ctx, uuid.MustParse(out.CheckoutSession.ID))
	}

	p := start("A|1|1", "A|1|2")
	if code, out := f.decide(p.intent, "succeeded"); code != http.StatusOK {
		t.Fatalf("succeeded with free seats = %d %v; want 200", code, out)
	}
	runIssueJobs(t, ctx, f.srv, p.cs)
	var keys string
	if err := f.pool.QueryRow(ctx, `SELECT string_agg(seat_key, ',' ORDER BY seat_key) FROM tickets WHERE checkout_session_id = $1 AND seat_key LIKE 'A|%'`, p.cs).Scan(&keys); err != nil || keys != "A|1|1,A|1|2" {
		t.Fatalf("seats on the tickets = %q (%v)", keys, err)
	}
	if held, sold := placesOf(t, ctx, f.pool, hs); held != 0 || sold != 3 {
		t.Fatalf("held %d sold %d; want 0 and 3", held, sold)
	}

	p = start("A|1|3", "A|1|4")
	mustExec(t, ctx, f.pool, `UPDATE session_seats SET status = 'unavailable' WHERE session_id = $1 AND seat_key = 'A|1|4'`, hs)
	code, out := f.decide(p.intent, "succeeded")
	f.mustRefuse(t, "succeeded with a seat gone", code, out, "payment_intent.places_unavailable")
	if held, sold := placesOf(t, ctx, f.pool, hs); held != 0 || sold != 3 {
		t.Fatalf("held %d sold %d after a refused decision; want 0 and 3", held, sold)
	}
}
