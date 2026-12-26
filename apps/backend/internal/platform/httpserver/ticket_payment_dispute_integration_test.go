//go:build integration

package httpserver

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/disputes"
)

// disputeOf delivers one notice about a dispute of the payment and applies a
// final loss to the tickets, as the worker does.
func (f *reviewFixture) disputeOf(t *testing.T, ctx context.Context, p parkedPayment, id, status string) disputes.LossResult {
	t.Helper()
	svc := disputes.New(disputes.Options{DB: f.pool, CancelTicket: f.srv.ticketsHandler().DisputeCanceller()})
	var charge string
	if err := f.pool.QueryRow(ctx, `SELECT provider_charge_ref FROM payment_intents WHERE id = $1`, p.intent).Scan(&charge); err != nil {
		t.Fatalf("charge of the payment: %v", err)
	}
	res, err := svc.RecordProviderEvent(ctx, disputes.RecordInput{OrgID: f.orgID, Provider: "stripe",
		Event: payments.NormalizedEvent{Kind: payments.EventDisputeUpdated, Type: "charge.dispute." + status, ProviderEventID: uuid.NewString(),
			Dispute: &payments.Dispute{ID: id, PaymentIntentID: charge, Status: status, AmountMinor: p.total, Currency: "EUR"}}})
	if err != nil || !res.Found {
		t.Fatalf("dispute %s = %+v, %v", status, res, err)
	}
	loss, err := svc.CancelTicketsAfterLoss(ctx, res.DisputeID)
	if err != nil {
		t.Fatal(err)
	}
	return loss
}

func newDisputedReview(t *testing.T, label string) (*reviewFixture, *int) {
	t.Helper()
	f := newReviewFixture(t, label, 40)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM worker_jobs WHERE job_type = $1
			AND payload->>'dispute_id' IN (SELECT id::text FROM payment_disputes WHERE org_id = $2)`, disputes.JobTicketsAfterLoss, f.orgID)
		cleanupDisputes(f.pool, f.orgID)
	})
	return f, f.acceptRefunds()
}

// mustRefuseDisputed: no refund goes out because of the dispute, neither a new
// one nor one that was requested before it.
func (f *reviewFixture) mustRefuseDisputed(t *testing.T, ctx context.Context, p parkedPayment, reason string) {
	t.Helper()
	before := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider)
	code, out := f.staff(http.MethodPost, "/v1/refunds", fmt.Sprintf(`{"payment_intent_id":%q,"amount":%d,"currency":"EUR","reason":"x"}`, p.intent, p.total))
	f.mustRefuse(t, "a refund of a disputed payment", code, out, "refund.payment_disputed")
	if got := drDetail(out, "reason"); got != reason {
		t.Fatalf("details.reason = %v; want %s", got, reason)
	}
	var old uuid.UUID
	if err := f.pool.QueryRow(ctx, `INSERT INTO refunds (payment_intent_id, org_id, amount, currency) VALUES ($1, $2, $3, 'EUR') RETURNING id`, p.intent, f.orgID, p.total).Scan(&old); err != nil {
		t.Fatal(err)
	}
	code, out = f.staff(http.MethodPost, "/v1/refunds/"+old.String()+"/approve", "{}")
	f.mustRefuse(t, "the approval of a request made before the dispute", code, out, "refund.payment_disputed")
	mustExec(t, ctx, f.pool, `DELETE FROM refunds WHERE id = $1`, old)
	if after := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider); after != before {
		t.Fatalf("a refused refund changed %+v to %+v", before, after)
	}
}

// The payment that did not buy the tickets is disputed and lost: the order
// stands, no refund goes out on top, and the payment can be closed.
func TestTicketPaymentReview_DisputeOfTheOtherPayment(t *testing.T) {
	f, calls := newDisputedReview(t, "revdpo")
	ctx := t.Context()
	for _, name := range []string{"parked", "ordinary order"} {
		t.Run(name, func(t *testing.T) {
			var sold, other parkedPayment
			if name == "parked" {
				other = f.parked(t, ctx, 0)
				sold = f.addReview(t, ctx, other, "manual_review")
				f.sell(t, ctx, sold)
			} else {
				sold, other = f.paidTwice(t, ctx)
			}
			id := "dp_" + uuid.NewString()
			f.disputeOf(t, ctx, other, id, "needs_response")
			f.mustRefuseDisputed(t, ctx, other, "open")
			f.mustStand(t, ctx, "with an open dispute", sold.cs)
			if loss := f.disputeOf(t, ctx, other, id, "lost"); loss.Decision != disputes.LossOtherPayment {
				t.Fatalf("after the loss: %+v; want %s", loss, disputes.LossOtherPayment)
			}
			f.mustRefuseDisputed(t, ctx, other, "lost")
			f.mustStand(t, ctx, "after the loss", sold.cs)
			f.mustClose(t, "failed", other)
			f.mustStand(t, ctx, "after the other payment was closed", sold.cs)
		})
	}
	if *calls != 0 {
		t.Fatalf("%d refunds were sent", *calls)
	}
}

// The only payment of an order under review is disputed.
func TestTicketPaymentReview_DisputeOfTheParkedPayment(t *testing.T) {
	f, calls := newDisputedReview(t, "revdpp")
	ctx := t.Context()

	t.Run("lost is not sold", func(t *testing.T) {
		p, id := f.parked(t, ctx, 0), "dp_"+uuid.NewString()
		f.disputeOf(t, ctx, p, id, "needs_response")
		f.mustRefuseDisputed(t, ctx, p, "open")
		f.disputeOf(t, ctx, p, id, "lost")
		f.mustRefuseDisputed(t, ctx, p, "lost")
		code, out := f.decide(p.intent, "succeeded")
		f.mustRefuse(t, "succeeded for money the bank returned", code, out, "payment_intent.already_refunded")
		f.mustClose(t, "failed", p)
		f.assertClosedOnce(t, ctx, p, "failed")
	})

	t.Run("sold under an open dispute, then lost", func(t *testing.T) {
		p, id := f.parked(t, ctx, 0), "dp_"+uuid.NewString()
		f.disputeOf(t, ctx, p, id, "needs_response")
		f.sell(t, ctx, p)
		f.mustStand(t, ctx, "sold under an open dispute", p.cs)
		if loss := f.disputeOf(t, ctx, p, id, "lost"); len(loss.Cancelled) != 2 {
			t.Fatalf("after the loss: %+v; want both tickets cancelled", loss)
		}
		if held, sold := placesOf(t, ctx, f.pool, f.sessionID); held != 0 || sold != 0 {
			t.Fatalf("held %d sold %d; want the places on sale", held, sold)
		}
	})

	// Never "return it at the provider" while the bank may return it too.
	t.Run("underpaid", func(t *testing.T) {
		p, id := f.parked(t, ctx, -100), "dp_"+uuid.NewString()
		f.disputeOf(t, ctx, p, id, "needs_response")
		f.mustRefuseDisputed(t, ctx, p, "open")
		f.disputeOf(t, ctx, p, id, "lost")
		code, out := f.closeBy("refund", p)
		f.mustRefuse(t, "a refund of money the bank returned", code, out, "payment_intent.already_refunded")
		f.mustClose(t, "failed", p)
		f.assertClosedOnce(t, ctx, p, "failed")
	})
	if *calls != 0 {
		t.Fatalf("%d refunds were sent", *calls)
	}
}

// One of two payments was closed for a refund that did not go through, then its
// dispute was lost: the money is gone, so it does not block the other one.
func TestTicketPaymentReview_LostDisputeFreesTheOtherPayment(t *testing.T) {
	f, _ := newDisputedReview(t, "revdpf")
	ctx := t.Context()
	f.stub.refundHandler = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = fmt.Fprint(w, `{"error":{"type":"card_error","code":"expired_card","message":"The card has expired."}}`)
	}
	for _, decision := range []string{"failed", "succeeded"} {
		t.Run(decision, func(t *testing.T) {
			a := f.parked(t, ctx, 0)
			b := f.addReview(t, ctx, a, "manual_review")
			f.closeBy("refund", a)
			if m := moneyFootprintOf(t, ctx, f.pool, a.cs, a.provider); m.IntentState != "succeeded" || m.Order != "manual_review" {
				t.Fatalf("after the refund that did not go through: %+v", m)
			}
			id := "dp_" + uuid.NewString()
			f.disputeOf(t, ctx, a, id, "needs_response")
			code, out := f.decide(b.intent, decision)
			f.mustRefuse(t, decision+" while the bank has not decided", code, out, "payment_intent.another_payment")
			f.disputeOf(t, ctx, a, id, "lost")
			if decision == "failed" {
				f.mustClose(t, "failed", b)
				f.assertClosedOnce(t, ctx, b, "failed")
				return
			}
			f.sell(t, ctx, b)
			f.mustStand(t, ctx, "after the other payment was lost", b.cs)
		})
	}
}

// The same for a lost dispute in another currency, which counts as the whole
// payment, and for one entered by hand with the order only.
func TestTicketPaymentReview_AnyLostDisputeFreesTheOtherPayment(t *testing.T) {
	f, _ := newDisputedReview(t, "revdpa")
	ctx := t.Context()
	for _, tc := range []struct {
		name, decision, channel, currency string
	}{
		{"another currency, sold", "succeeded", "api", "USD"},
		{"another currency, closed", "failed", "api", "USD"},
		// Nobody says which payment the hand-made row is about, so the other
		// one is not sold either.
		{"by hand", "failed", "manual", "EUR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := f.parked(t, ctx, 0)
			a := f.addReview(t, ctx, b, "succeeded")
			code, out := f.decide(b.intent, tc.decision)
			f.mustRefuse(t, tc.decision+" beside a succeeded payment", code, out, "payment_intent.another_payment")
			mustExec(t, ctx, f.pool, `INSERT INTO payment_disputes (org_id, provider, provider_dispute_id, channel, payment_intent_id, order_id, amount_minor, currency, state, outcome)
				SELECT p.org_id, 'stripe', $2, $3::text, CASE WHEN $3::text = 'manual' THEN NULL ELSE p.id END, o.id, p.amount, $4, 'closed', 'lost'
				  FROM payment_intents p JOIN orders o ON o.checkout_session_id = p.checkout_session_id WHERE p.id = $1`,
				a.intent, "dp_"+uuid.NewString(), tc.channel, tc.currency)
			if tc.decision == "succeeded" {
				f.sell(t, ctx, b)
				f.mustStand(t, ctx, "sold after the loss", b.cs)
				return
			}
			f.mustClose(t, "failed", b)
			if m := moneyFootprintOf(t, ctx, f.pool, b.cs, b.provider); m.IntentState != "failed" || m.Checkout != "abandoned" || m.Order != "cancelled" {
				t.Fatalf("after the decision: %+v", m)
			}
		})
	}
}
