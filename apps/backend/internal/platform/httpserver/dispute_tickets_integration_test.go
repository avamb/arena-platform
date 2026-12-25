//go:build integration

// dispute_tickets_integration_test.go: what a finally lost dispute means for
// the tickets (disputes/tickets_after_loss.go), and how the money of a cart
// with tickets and goods is shared with a partly lost dispute
// (refunds/disputed.go). The sale is a real one: AllPay, places, barcodes,
// goods.
//
//	DATABASE_URL=... go test -tags integration -count=1 -p 1 \
//	    ./apps/backend/internal/platform/httpserver/ -run 'TestLostDispute_|TestDisputeOpen_'
package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/disputes"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/htickets"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

type ltEnv struct {
	*rbiEnv
	svc *disputes.Service
}

func (s rbiServer) lost(t *testing.T) *ltEnv {
	t.Helper()
	e := &ltEnv{rbiEnv: s.env(t)}
	e.svc = e.service(s.srv.ticketsHandler().DisputeCanceller())
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM worker_jobs WHERE job_type = $1
			AND payload->>'dispute_id' IN (SELECT id::text FROM payment_disputes WHERE org_id = $2)`, disputes.JobTicketsAfterLoss, e.f.orgID)
		cleanupDisputes(e.pool, e.f.orgID)
		for _, sql := range []string{
			`DELETE FROM worker_jobs WHERE job_type = 'refund.buyer_email' AND payload->>'batch_id' IN (SELECT id::text FROM refund_batches WHERE org_id = $1)`,
			`UPDATE tickets SET refund_id = NULL WHERE refund_id IN (SELECT id FROM refunds WHERE org_id = $1)`,
			`DELETE FROM refunds WHERE org_id = $1`,
			`DELETE FROM refund_batches WHERE org_id = $1`,
		} {
			if _, err := e.pool.Exec(context.Background(), sql, e.f.orgID); err != nil {
				t.Logf("cleanup %.50s: %v", sql, err)
			}
		}
	})
	return e
}

func (e *ltEnv) service(cancel disputes.CancelTicketFunc) *disputes.Service {
	// No module source: the event is taken as the provider sent it.
	return disputes.New(disputes.Options{DB: e.pool, CancelTicket: cancel})
}

func (e *ltEnv) sold(t *testing.T, goods bool) rbiSale {
	t.Helper()
	s := e.sale(t, goods, false)
	e.mustIssue(t, s)
	e.want(t, s, "paid", 2)
	return s
}

// event delivers one provider event about dispute id of the sale's payment.
func (e *ltEnv) event(s rbiSale, id, eventID, status string, amount int64) (disputes.RecordResult, error) {
	return e.svc.RecordProviderEvent(context.Background(), disputes.RecordInput{OrgID: e.f.orgID, Provider: "allpay",
		Event: payments.NormalizedEvent{Kind: payments.EventDisputeUpdated, Type: "allpay." + status, ProviderEventID: eventID,
			Dispute: &payments.Dispute{ID: id, PaymentIntentID: s.cs.String(), Status: status, AmountMinor: amount, Currency: "ILS"}}})
}

func (e *ltEnv) mustEvent(t *testing.T, s rbiSale, id, status string, amount int64) uuid.UUID {
	t.Helper()
	res, err := e.event(s, id, uuid.NewString(), status, amount)
	if err != nil || !res.Found {
		t.Fatalf("event %s = %+v, %v", status, res, err)
	}
	return res.DisputeID
}

func (e *ltEnv) jobs(t *testing.T) int64 {
	t.Helper()
	return e.n(t, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND status = 'pending'
		AND payload->>'dispute_id' IN (SELECT id::text FROM payment_disputes WHERE org_id = $2)`, disputes.JobTicketsAfterLoss, e.f.orgID)
}

// work runs the queued jobs as the worker does, whenever they are due.
func (e *ltEnv) work(t *testing.T, svc *disputes.Service) (ran int, errs error) {
	t.Helper()
	rows, err := e.pool.Query(context.Background(), `DELETE FROM worker_jobs WHERE job_type = $1 AND status = 'pending'
		AND payload->>'dispute_id' IN (SELECT id::text FROM payment_disputes WHERE org_id = $2) RETURNING payload::text`,
		disputes.JobTicketsAfterLoss, e.f.orgID)
	if err != nil {
		t.Fatal(err)
	}
	payloads, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range payloads {
		errs = errors.Join(errs, svc.TicketsAfterLossHandler()(context.Background(), []byte(p)))
	}
	return len(payloads), errs
}

func (e *ltEnv) mustWork(t *testing.T) {
	t.Helper()
	if n, err := e.work(t, e.svc); n != 1 || err != nil {
		t.Fatalf("%d jobs ran, %v; want one without an error", n, err)
	}
}

// want checks the order, its active tickets, and that every place, counter,
// barcode and event agrees with them. A cancelled ticket has exactly one
// v1.ticket.cancelled.
func (e *ltEnv) want(t *testing.T, s rbiSale, order string, active int64) {
	t.Helper()
	e.ledgerAgrees(t)
	if got := e.str(t, `SELECT status FROM orders WHERE id = $1`, s.order); got != order {
		t.Errorf("order is %s, want %s", got, order)
	}
	if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active'`, s.cs); n != active {
		t.Errorf("%d active tickets, want %d", n, active)
	}
	if n := e.n(t, `SELECT count(*) FROM session_seats WHERE session_id = $1 AND status = 'sold'`, e.f.sessionID); n != active {
		t.Errorf("%d places sold, want %d", n, active)
	}
	if n := e.n(t, `SELECT count(*) FROM tickets t JOIN barcodes b ON b.ticket_id = t.id
		WHERE t.checkout_session_id = $1 AND t.status <> 'active' AND b.status <> 'revoked'`, s.cs); n != 0 {
		t.Errorf("%d barcodes of cancelled tickets still work", n)
	}
	if n := e.n(t, `SELECT count(*) FROM tickets t WHERE t.checkout_session_id = $1 AND
		(SELECT count(*) FROM outbox_events o WHERE o.event_type = 'v1.ticket.cancelled' AND o.aggregate_id = t.id::text)
		<> (CASE WHEN t.status = 'cancelled' THEN 1 ELSE 0 END)`, s.cs); n != 0 {
		t.Errorf("%d tickets have a wrong number of v1.ticket.cancelled events", n)
	}
}

func (e *ltEnv) refunds(t *testing.T, s rbiSale) int64 {
	t.Helper()
	return e.n(t, `SELECT count(*) FROM refunds WHERE payment_intent_id = $1 OR order_id = $2`, s.pay, s.order)
}

func (e *ltEnv) sentRefunds() int {
	e.stub.mu.Lock()
	defer e.stub.mu.Unlock()
	return e.stub.refundCalls
}

func (e *ltEnv) notes(t *testing.T, dispute uuid.UUID, decision string) int64 {
	t.Helper()
	return e.n(t, `SELECT count(*) FROM payment_dispute_events WHERE dispute_id = $1 AND payload->>'tickets_after_loss' = $2`, dispute, decision)
}

func (e *ltEnv) ticketIDs(t *testing.T, s rbiSale) []uuid.UUID {
	t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT id FROM tickets WHERE checkout_session_id = $1 ORDER BY id`, s.cs)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func (e *ltEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%.80s: %v", sql, err)
	}
}

func dpID() string { return "dp-" + uuid.NewString() }

func TestLostDispute_FullLossCancelsOnce(t *testing.T) {
	srv := newRBIServer(t)
	e := srv.lost(t)
	s, id := e.sold(t, false), dpID()
	e.mustEvent(t, s, id, "needs_response", s.paid)
	e.mustEvent(t, s, id, "under_review", s.paid)
	if n := e.jobs(t); n != 0 {
		t.Fatalf("%d jobs before the bank decided", n)
	}
	eventID, sent := uuid.NewString(), e.sentRefunds()
	first, err := e.event(s, id, eventID, "lost", s.paid)
	if err != nil {
		t.Fatal(err)
	}
	e.mustWork(t)
	e.want(t, s, "paid", 0)
	if n := e.n(t, `SELECT count(*) FROM order_events WHERE order_id = $1 AND type = 'ticket_cancelled' AND payload->>'dispute_id' = $2`,
		s.order, first.DisputeID.String()); n != 2 {
		t.Errorf("%d order events, want 2", n)
	}
	if n := e.n(t, `SELECT count(*) FROM audit_events WHERE action = 'v1.ticket.cancel' AND metadata->>'refund_mode' = 'none'
		AND metadata->>'actor' = 'payment_dispute' AND resource_id IN (SELECT id::text FROM tickets WHERE checkout_session_id = $1)`, s.cs); n != 2 {
		t.Errorf("%d audit rows, want 2", n)
	}
	// The same event, the same news under another id, and the job once more.
	if res, err := e.event(s, id, eventID, "lost", s.paid); err != nil || !res.Duplicate {
		t.Errorf("replayed event = %+v, %v", res, err)
	}
	e.mustEvent(t, s, id, "lost", s.paid)
	if n := e.jobs(t); n != 0 {
		t.Errorf("%d jobs after the repeated news", n)
	}
	if res, err := e.svc.CancelTicketsAfterLoss(context.Background(), first.DisputeID); err != nil || len(res.Cancelled) != 0 {
		t.Errorf("repeated job = %+v, %v", res, err)
	}
	e.want(t, s, "paid", 0)
	if n := e.notes(t, first.DisputeID, disputes.LossCancelled); n != 1 {
		t.Errorf("%d journal notes, want 1", n)
	}
	if r, c := e.refunds(t, s), e.sentRefunds()-sent; r != 0 || c != 0 {
		t.Errorf("%d refund rows and %d provider calls, want none", r, c)
	}
	// The places are sold again; a late repeat takes nothing from the buyer.
	next := e.sale(t, false, false)
	e.mustIssue(t, next)
	if _, err := e.svc.CancelTicketsAfterLoss(context.Background(), first.DisputeID); err != nil {
		t.Error(err)
	}
	e.want(t, next, "paid", 2)
}

func TestLostDispute_ParallelDeliveries(t *testing.T) {
	srv := newRBIServer(t)
	for i := range 6 {
		t.Run(fmt.Sprintf("known=%v_%d", i%2 == 0, i), func(t *testing.T) {
			e := srv.lost(t)
			s, id := e.sold(t, false), dpID()
			if i%2 == 0 {
				e.mustEvent(t, s, id, "needs_response", s.paid)
			}
			var wg sync.WaitGroup
			errs := make([]error, 4)
			for k := range errs {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, errs[k] = e.event(s, id, uuid.NewString(), "lost", s.paid)
				}()
			}
			wg.Wait()
			if err := errors.Join(errs...); err != nil {
				t.Fatal(err)
			}
			if n := e.jobs(t); n != 1 {
				t.Fatalf("%d jobs, want 1", n)
			}
			dispute := uuid.MustParse(e.str(t, `SELECT id::text FROM payment_disputes WHERE provider_dispute_id = $1`, id))
			for k := range errs {
				wg.Add(1)
				go func() { defer wg.Done(); _, errs[k] = e.svc.CancelTicketsAfterLoss(context.Background(), dispute) }()
			}
			wg.Wait()
			if err := errors.Join(errs...); err != nil {
				t.Fatal(err)
			}
			e.want(t, s, "paid", 0)
			if n := e.notes(t, dispute, disputes.LossCancelled); n != 1 {
				t.Errorf("%d journal notes, want 1", n)
			}
		})
	}
}

func TestLostDispute_PartKeepsTicketsUntilTheSumIsFull(t *testing.T) {
	e := newRBIServer(t).lost(t)
	s := e.sold(t, false)
	first := e.mustEvent(t, s, dpID(), "lost", s.paid/2)
	e.mustWork(t)
	e.want(t, s, "paid", 2)
	if n := e.notes(t, first, disputes.LossPartial); n != 1 {
		t.Errorf("%d notes about the part, want 1", n)
	}
	// The same part entered by hand from the bank's letter is not a second loss.
	d, err := e.svc.CreateManual(context.Background(), e.f.orgID, disputes.ManualInput{OrderID: s.order, AmountMinor: s.paid / 2}, disputes.Actor{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Accept(context.Background(), e.f.orgID, d.ID, disputes.Actor{}); err != nil {
		t.Fatal(err)
	}
	e.mustWork(t)
	e.want(t, s, "paid", 2)

	id := dpID()
	second := e.mustEvent(t, s, id, "needs_response", s.paid-s.paid/2)
	if n := e.jobs(t); n != 0 {
		t.Fatalf("%d jobs while the second dispute is open", n)
	}
	e.mustEvent(t, s, id, "lost", s.paid-s.paid/2)
	e.mustWork(t)
	e.want(t, s, "paid", 0)
	if n := e.notes(t, second, disputes.LossCancelled); n != 1 || e.refunds(t, s) != 0 {
		t.Errorf("%d notes, %d refund rows; want 1 and 0", n, e.refunds(t, s))
	}
}

func TestLostDispute_WhatIsNotAFinalLoss(t *testing.T) {
	srv := newRBIServer(t)
	for _, tc := range []struct {
		name     string
		statuses []string
	}{
		{"won", []string{"needs_response", "won"}},
		{"withdrawn", []string{"needs_response", "warning_closed"}},
		{"chargeback_reverted", []string{"chargeback", "chargeback_revert"}},
		{"waiting_for_the_bank", []string{"needs_response", "under_review"}},
		{"inquiry", []string{"warning_needs_response", "warning_under_review"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := srv.lost(t)
			s, id := e.sold(t, false), dpID()
			for _, st := range tc.statuses {
				e.mustEvent(t, s, id, st, s.paid)
			}
			if n := e.jobs(t); n != 0 {
				t.Errorf("%d jobs", n)
			}
			e.want(t, s, "paid", 2)
		})
	}
	t.Run("a_passed_deadline_waits_for_the_provider", func(t *testing.T) {
		e := srv.lost(t)
		s, id := e.sold(t, false), dpID()
		d := e.mustEvent(t, s, id, "needs_response", s.paid)
		e.exec(t, `UPDATE payment_disputes SET due_by = now() - interval '1 minute', due_by_source = 'provider' WHERE id = $1`, d)
		if _, err := e.svc.RunWatch(context.Background(), disputes.Notifier{}, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if st := e.str(t, `SELECT state FROM payment_disputes WHERE id = $1`, d); st != disputes.StateExpired || e.jobs(t) != 0 {
			t.Fatalf("state %s, %d jobs", st, e.jobs(t))
		}
		if code, out := e.call(http.MethodPost, "/v1/refunds", map[string]any{"payment_intent_id": s.pay, "amount": 100, "currency": "ILS"}); code != http.StatusConflict ||
			drDetail(out, "reason") != refunds.DisputeReasonOpen {
			t.Errorf("refund after the deadline = %d %v, want 409 open: the bank has not decided", code, out)
		}
		e.mustEvent(t, s, id, "lost", s.paid)
		e.mustWork(t)
		e.want(t, s, "paid", 0)
	})
	t.Run("corrected_before_the_job_ran", func(t *testing.T) {
		e := srv.lost(t)
		s, id := e.sold(t, false), dpID()
		e.mustEvent(t, s, id, "lost", s.paid)
		e.mustEvent(t, s, id, "won", s.paid)
		e.mustWork(t)
		e.want(t, s, "paid", 2)
	})
	t.Run("lost_before_this_rule_existed", func(t *testing.T) {
		e := srv.lost(t)
		s, id := e.sold(t, false), dpID()
		e.mustEvent(t, s, id, "needs_response", s.paid)
		e.exec(t, `UPDATE payment_disputes SET state = 'closed', outcome = 'lost', closed_at = now(), provider_status = 'lost' WHERE provider_dispute_id = $1`, id)
		e.mustEvent(t, s, id, "lost", s.paid)
		if _, err := e.svc.RunWatch(context.Background(), disputes.Notifier{}, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if n := e.jobs(t); n != 0 {
			t.Errorf("%d jobs", n)
		}
		e.want(t, s, "paid", 2)
	})
	t.Run("an_extra_payment_of_the_checkout", func(t *testing.T) {
		e := srv.lost(t)
		s, ref := e.sold(t, false), uuid.NewString()
		e.exec(t, `INSERT INTO payment_intents (checkout_session_id, org_id, provider, provider_payment_id, amount, currency, state)
			VALUES ($1, $2, 'allpay', $3, $4, 'ILS', 'succeeded')`, s.cs, e.f.orgID, ref, s.paid)
		res, err := e.svc.RecordProviderEvent(context.Background(), disputes.RecordInput{OrgID: e.f.orgID, Provider: "allpay",
			Event: payments.NormalizedEvent{Dispute: &payments.Dispute{ID: ref, PaymentIntentID: ref, Status: "lost", AmountMinor: s.paid, Currency: "ILS"}}})
		if err != nil || !res.Created {
			t.Fatalf("%+v %v", res, err)
		}
		e.mustWork(t)
		e.want(t, s, "paid", 2)
		if e.notes(t, res.DisputeID, disputes.LossOtherPayment) != 1 {
			t.Error("the kept tickets are not in the journal")
		}
	})
	t.Run("an_old_checkout_with_two_payments_and_no_name", func(t *testing.T) {
		e := srv.lost(t)
		s := e.sold(t, false)
		e.exec(t, `UPDATE checkout_sessions SET payment_intent_id = NULL WHERE id = $1`, s.cs)
		e.exec(t, `INSERT INTO payment_intents (checkout_session_id, org_id, provider, provider_payment_id, amount, currency, state)
			VALUES ($1, $2, 'allpay', $3, $4, 'ILS', 'succeeded')`, s.cs, e.f.orgID, uuid.NewString(), s.paid)
		d := e.mustEvent(t, s, dpID(), "lost", s.paid)
		e.mustWork(t)
		e.want(t, s, "paid", 2)
		if e.notes(t, d, disputes.LossOtherPayment) != 1 {
			t.Error("the kept tickets are not in the journal")
		}
	})
	t.Run("a_payment_without_a_ticket_order", func(t *testing.T) {
		// A shop order or a subscription renewal.
		e := srv.lost(t)
		ref := uuid.NewString()
		e.exec(t, `INSERT INTO payment_intents (org_id, provider, provider_payment_id, amount, currency, state)
			VALUES ($1, 'allpay', $2, 4500, 'ILS', 'succeeded')`, e.f.orgID, ref)
		t.Cleanup(func() {
			cleanupDisputes(e.pool, e.f.orgID)
			_, _ = e.pool.Exec(context.Background(), `DELETE FROM payment_intents WHERE provider_payment_id = $1`, ref)
		})
		res, err := e.svc.RecordProviderEvent(context.Background(), disputes.RecordInput{OrgID: e.f.orgID, Provider: "allpay",
			Event: payments.NormalizedEvent{Dispute: &payments.Dispute{ID: ref, PaymentIntentID: ref, Status: "lost", AmountMinor: 4500, Currency: "ILS"}}})
		if err != nil || !res.Created {
			t.Fatalf("%+v %v", res, err)
		}
		e.mustWork(t)
		if e.notes(t, res.DisputeID, disputes.LossNoOrder) != 1 {
			t.Error("not in the journal")
		}
	})
}

// A hand-entered dispute: the organizer accepts it, or platform staff records
// the bank's letter.
func TestLostDispute_ManualDispute(t *testing.T) {
	srv := newRBIServer(t)
	ctx := context.Background()
	for _, how := range []string{"accepted", "outcome_lost", "accepted_part"} {
		t.Run(how, func(t *testing.T) {
			e := srv.lost(t)
			s := e.sold(t, false)
			in, active := disputes.ManualInput{OrderID: s.order}, int64(0)
			if how == "accepted_part" {
				in.AmountMinor, active = s.paid/2, 2
			}
			d, err := e.svc.CreateManual(ctx, e.f.orgID, in, disputes.Actor{})
			if err != nil {
				t.Fatal(err)
			}
			if how == "outcome_lost" {
				for range 2 { // the second press records nothing new
					if _, err = e.svc.SetOutcome(ctx, e.f.orgID, d.ID, disputes.OutcomeInput{Outcome: "lost"}, disputes.Actor{}, nil); err != nil {
						t.Fatal(err)
					}
				}
			} else if _, err = e.svc.Accept(ctx, e.f.orgID, d.ID, disputes.Actor{}); err != nil {
				t.Fatal(err)
			}
			e.mustWork(t)
			e.want(t, s, "paid", active)
			if n := e.refunds(t, s); n != 0 {
				t.Errorf("%d refund rows", n)
			}
		})
	}
}

func TestLostDispute_TicketsThatAreNotPlain(t *testing.T) {
	srv := newRBIServer(t)
	t.Run("scanned", func(t *testing.T) {
		e := srv.lost(t)
		s := e.sold(t, false)
		scanned := e.ticketIDs(t, s)[0]
		e.exec(t, `UPDATE tickets SET used_at = now() WHERE id = $1`, scanned)
		d := e.mustEvent(t, s, dpID(), "lost", s.paid)
		e.mustWork(t)
		e.want(t, s, "paid", 1)
		if st := e.str(t, `SELECT status || '/' || (used_at IS NOT NULL) FROM tickets WHERE id = $1`, scanned); st != "active/true" {
			t.Errorf("the scanned ticket is %s", st)
		}
		if got := e.str(t, `SELECT (payload->'kept_scanned')::text || jsonb_array_length(payload->'cancelled') FROM payment_dispute_events
			WHERE dispute_id = $1 AND payload->>'tickets_after_loss' = 'cancelled'`, d); got != fmt.Sprintf(`["%s"]1`, scanned) {
			t.Errorf("journal = %s", got)
		}
	})
	t.Run("one_cancelled_before", func(t *testing.T) {
		e := srv.lost(t)
		s := e.sold(t, false)
		if code, out := e.call(http.MethodPost, "/v1/tickets/"+e.ticketIDs(t, s)[0].String()+"/cancel", map[string]any{"reason": "x", "refund_mode": "none"}); code != http.StatusOK {
			t.Fatalf("cancel = %d %v", code, out)
		}
		e.mustEvent(t, s, dpID(), "lost", s.paid)
		e.mustWork(t)
		e.want(t, s, "paid", 0)
	})
	for name, sql := range map[string]string{
		"past_session":      `UPDATE sessions SET start_at = now() - interval '3 days', end_at = now() - interval '2 days' WHERE id = $1`,
		"cancelled_session": `UPDATE sessions SET status = 'cancelled' WHERE id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			e := srv.lost(t)
			s := e.sold(t, false)
			e.exec(t, sql, e.f.sessionID)
			e.mustEvent(t, s, dpID(), "lost", s.paid)
			e.mustWork(t)
			e.want(t, s, "paid", 0)
		})
	}
}

func TestLostDispute_CartWithGoods(t *testing.T) {
	srv := newRBIServer(t)
	t.Run("whole_payment", func(t *testing.T) {
		e := srv.lost(t)
		s := e.sold(t, true)
		state := func() string {
			return e.str(t, `SELECT (SELECT stock FROM shop_variants WHERE id = $1) || '/' || (SELECT count(*) FROM shop_stock_moves WHERE org_id = $2)
				|| '/' || (SELECT status || '/' || refunded_minor FROM shop_orders WHERE checkout_session_id = $3)`, e.variant, e.f.orgID, s.cs)
		}
		before := state()
		// The ticket part alone is not the whole payment.
		e.mustEvent(t, s, dpID(), "lost", s.tickets)
		e.mustWork(t)
		e.want(t, s, "paid", 2)
		d := e.mustEvent(t, s, dpID(), "lost", s.paid-s.tickets)
		e.mustWork(t)
		e.want(t, s, "paid", 0)
		if after := state(); after != before {
			t.Errorf("goods changed: %s, was %s", after, before)
		}
		if n := e.n(t, `SELECT jsonb_array_length(payload->'shop_orders_unchanged') FROM payment_dispute_events
			WHERE dispute_id = $1 AND payload->>'tickets_after_loss' = 'cancelled'`, d); n != 1 || e.refunds(t, s) != 0 {
			t.Errorf("%d goods orders in the journal, %d refund rows", n, e.refunds(t, s))
		}
	})
	// A part of the charge is lost. Whoever comes first, tickets or goods,
	// refunds plus the loss never exceed the payment.
	for _, goodsFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("part_lost_goods_first=%v", goodsFirst), func(t *testing.T) {
			e := srv.lost(t)
			s := e.sold(t, true)
			goods := s.paid - s.tickets
			const lost = 500
			d := dpID()
			e.mustEvent(t, s, d, "needs_response", lost)
			shopOrder := e.str(t, `SELECT id::text FROM shop_orders WHERE checkout_session_id = $1`, s.cs)
			refundGoods := func(amount int64) (int, map[string]any) {
				return e.call(http.MethodPost, "/v1/organizations/"+e.f.orgID.String()+"/shop/orders/"+shopOrder+"/refund", map[string]any{"amount_minor": amount})
			}
			refundTickets := func(amounts ...int64) (int, map[string]any) {
				items := []any{}
				for i, a := range amounts {
					items = append(items, map[string]any{"ticket_id": e.ticketIDs(t, s)[i], "amount": a})
				}
				return e.call(http.MethodPost, "/v1/organizations/"+e.f.orgID.String()+"/orders/"+s.order.String()+"/refunds",
					map[string]any{"items": items, "reason": "part", "cancel_tickets": false})
			}
			refused := func(what, reason string, code int, out map[string]any) {
				t.Helper()
				if code != http.StatusConflict || prom0113Code(out) != refunds.CodePaymentDisputed || drDetail(out, "reason") != reason {
					t.Errorf("%s = %d %v, want 409 %s %s", what, code, out, refunds.CodePaymentDisputed, reason)
				}
			}
			code, out := refundGoods(100)
			refused("goods under an open dispute", "open", code, out)
			code, out = refundTickets(100)
			refused("a ticket under an open dispute", "open", code, out)
			e.mustEvent(t, s, d, "lost", lost)
			e.mustWork(t)
			e.want(t, s, "paid", 2)

			half := s.tickets / 2
			if goodsFirst {
				if code, out = refundGoods(goods); code != http.StatusOK {
					t.Fatalf("goods = %d %v", code, out)
				}
				code, out = refundTickets(half, half)
				refused("all the ticket money after the goods", "lost", code, out)
				if code, out = refundTickets(half, half-lost); code != http.StatusAccepted {
					t.Fatalf("the rest of the ticket money = %d %v", code, out)
				}
			} else {
				if code, out = refundTickets(half, half); code != http.StatusAccepted {
					t.Fatalf("ticket money = %d %v", code, out)
				}
				code, out = refundGoods(goods)
				refused("all the goods money after the tickets", "lost", code, out)
				if left := drDetail(out, "remaining"); left != float64(goods-lost) {
					t.Errorf("remaining %v, want %d", left, goods-lost)
				}
				if code, out = refundGoods(goods - lost); code != http.StatusOK {
					t.Fatalf("the rest of the goods money = %d %v", code, out)
				}
			}
			if n := e.n(t, `SELECT sum(amount) FROM refunds WHERE payment_intent_id = $1 AND state = 'succeeded'`, s.pay); n != s.paid-lost {
				t.Errorf("returned %d and lost %d of %d", n, lost, s.paid)
			}
			code, out = refundGoods(1)
			if code != http.StatusConflict {
				t.Errorf("one more goods refund = %d %v", code, out)
			}
			code, out = refundTickets(1)
			if code != http.StatusConflict {
				t.Errorf("one more ticket refund = %d %v", code, out)
			}
			// Now the whole payment went back: tickets, goods and the loss.
			if _, err := e.work(t, e.svc); err != nil {
				t.Fatal(err)
			}
			e.want(t, s, "partially_refunded", 0)
		})
	}
}

// Refunds and finally lost disputes together: what counts is that the whole
// payment went back, in whatever order. Refunds alone never start this.
func TestLostDispute_TogetherWithRefunds(t *testing.T) {
	srv := newRBIServer(t)
	refund := func(e *ltEnv, t *testing.T, s rbiSale, ticket int, amount int64, cancel bool) {
		t.Helper()
		if code, out := e.call(http.MethodPost, "/v1/organizations/"+e.f.orgID.String()+"/orders/"+s.order.String()+"/refunds",
			map[string]any{"items": []any{map[string]any{"ticket_id": e.ticketIDs(t, s)[ticket], "amount": amount}},
				"reason": "one ticket", "cancel_tickets": cancel}); code != http.StatusAccepted {
			t.Fatalf("refund = %d %v", code, out)
		}
	}
	// row records a refund as some other path left it.
	row := func(e *ltEnv, t *testing.T, s rbiSale, amount int64, state, more string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		e.exec(t, `INSERT INTO refunds (id, payment_intent_id, org_id, order_id, amount, currency, reason, state, settlement, provider)
			VALUES ($1, $2, $3, $4, $5, 'ILS', 'lt', $6, 'provider', 'allpay')`, id, s.pay, e.f.orgID, s.order, amount, state)
		if more != "" {
			e.exec(t, `UPDATE refunds SET `+more+` WHERE id = $1`, id)
		}
		return id
	}
	// replay: the same news and the same job again change nothing.
	replay := func(e *ltEnv, t *testing.T, s rbiSale, id, order string, active int64) {
		t.Helper()
		rows := e.refunds(t, s)
		d := e.mustEvent(t, s, id, "lost", s.paid)
		e.refundSweep(t)
		if n := e.jobs(t); n != 0 {
			t.Errorf("%d jobs after the repeated news", n)
		}
		if res, err := e.svc.CancelTicketsAfterLoss(context.Background(), d); err != nil || len(res.Cancelled) != 0 {
			t.Errorf("repeated job = %+v, %v", res, err)
		}
		e.want(t, s, order, active)
		if n := e.refunds(t, s); n != rows {
			t.Errorf("%d refund rows, had %d", n, rows)
		}
	}
	run := func(name string, fn func(t *testing.T, e *ltEnv, s rbiSale, half int64)) {
		t.Run(name, func(t *testing.T) {
			e := srv.lost(t)
			s := e.sold(t, false)
			fn(t, e, s, s.paid/2)
		})
	}

	run("refund_then_loss_of_the_rest", func(t *testing.T, e *ltEnv, s rbiSale, half int64) {
		refund(e, t, s, 0, half, true)
		if n := e.jobs(t); n != 0 {
			t.Fatalf("%d jobs without any loss", n)
		}
		e.want(t, s, "partially_refunded", 1)
		id := dpID()
		d := e.mustEvent(t, s, id, "lost", s.paid-half)
		e.mustWork(t)
		e.want(t, s, "partially_refunded", 0)
		if got := e.str(t, `SELECT (payload->>'lost_minor') || '+' || (payload->>'refunded_minor') || '=' || (payload->>'payment_minor')
			FROM payment_dispute_events WHERE dispute_id = $1 AND payload->>'tickets_after_loss' = 'cancelled'`, d); got != fmt.Sprintf("%d+%d=%d", s.paid-half, half, s.paid) {
			t.Errorf("journal %s", got)
		}
		replay(e, t, s, id, "partially_refunded", 0)
	})
	run("refund_then_loss_of_everything", func(t *testing.T, e *ltEnv, s rbiSale, half int64) {
		// The dispute is about the refunded money too: no more than the payment.
		refund(e, t, s, 0, half, true)
		e.mustEvent(t, s, dpID(), "lost", s.paid)
		e.mustWork(t)
		e.want(t, s, "partially_refunded", 0)
	})
	run("refund_then_loss_that_leaves_a_part", func(t *testing.T, e *ltEnv, s rbiSale, half int64) {
		refund(e, t, s, 0, half, true)
		e.mustEvent(t, s, dpID(), "lost", s.paid-half-1)
		e.mustWork(t)
		e.want(t, s, "partially_refunded", 1)
	})
	run("loss_then_refund_of_the_rest", func(t *testing.T, e *ltEnv, s rbiSale, half int64) {
		id := dpID()
		e.mustEvent(t, s, id, "lost", half)
		e.mustWork(t)
		e.want(t, s, "paid", 2)
		refund(e, t, s, 0, s.paid-half-1, false)
		e.mustWork(t)
		e.want(t, s, "partially_refunded", 2)
		refund(e, t, s, 1, 1, false)
		e.mustWork(t)
		e.want(t, s, "partially_refunded", 0)
		e.refundSweep(t)
		if n := e.jobs(t); n != 0 {
			t.Errorf("%d jobs after the sweep", n)
		}
	})
	run("a_scanned_ticket_stays", func(t *testing.T, e *ltEnv, s rbiSale, half int64) {
		refund(e, t, s, 0, half, false)
		e.exec(t, `UPDATE tickets SET used_at = now() WHERE id = $1`, e.ticketIDs(t, s)[1])
		e.mustEvent(t, s, dpID(), "lost", s.paid-half)
		e.mustWork(t)
		e.want(t, s, "partially_refunded", 1)
	})
	run("returned_outside_arena_after_the_loss", func(t *testing.T, e *ltEnv, s rbiSale, half int64) {
		e.mustEvent(t, s, dpID(), "lost", s.paid-half)
		e.mustWork(t)
		if _, err := e.srv.ticketsHandler().RefundTicketForGateway(context.Background(), htickets.GatewayRefundParams{
			TicketID: e.ticketIDs(t, s)[0], OrgID: e.f.orgID, Reason: "lt", RefundPrice: &half, Actor: "gateway:1"}); err != nil {
			t.Fatal(err)
		}
		e.mustWork(t)
		e.want(t, s, "partially_refunded", 0) // the site returned one ticket's money
	})
	for _, succeeds := range []bool{true, false} {
		run(fmt.Sprintf("pending_refund_succeeds=%v", succeeds), func(t *testing.T, e *ltEnv, s rbiSale, half int64) {
			id := row(e, t, s, half, "provider_pending", `provider_refund_id = 'lt-' || id::text, provider_attempts = 1, cancel_ticket = false, settled_at = now()`)
			e.mustEvent(t, s, dpID(), "lost", s.paid-half)
			e.mustWork(t)
			e.want(t, s, "paid", 2)
			if succeeds { // as the sweep's look-up writes it
				e.exec(t, `UPDATE refunds SET state = 'succeeded', succeeded_at = now(), settled_at = NULL WHERE id = $1`, id)
				e.refundSweep(t)
				e.mustWork(t)
				e.want(t, s, "partially_refunded", 0)
				return
			}
			e.exec(t, `UPDATE refunds SET state = 'failed', failed_at = now() WHERE id = $1`, id)
			e.refundSweep(t)
			if n := e.jobs(t); n != 0 {
				t.Errorf("%d jobs after a failed refund", n)
			}
			e.want(t, s, "paid", 2)
		})
	}
	run("closed_by_an_operator_after_the_loss", func(t *testing.T, e *ltEnv, s rbiSale, half int64) {
		id := row(e, t, s, half, "manual_review", `provider_attempts = 1, cancel_ticket = false`)
		e.mustEvent(t, s, dpID(), "lost", s.paid-half)
		e.mustWork(t)
		e.want(t, s, "paid", 2)
		if _, err := e.srv.refundEngine().Resolve(context.Background(), refunds.ResolveInput{OrgID: e.f.orgID, RefundID: id,
			Outcome: refunds.ResolveRefunded, Note: "seen at the provider", Actor: refunds.Actor{Type: "user"}}); err != nil {
			t.Fatal(err)
		}
		e.mustWork(t)
		e.want(t, s, "partially_refunded", 0)
	})
	run("money_that_did_not_go_back", func(t *testing.T, e *ltEnv, s rbiSale, half int64) {
		for state, more := range map[string]string{"requested": "", "provider_pending": `provider_refund_id = 'lt-' || id::text, settled_at = now()`,
			"manual_review": `failure_code = 'reversed_after_success', provider_attempts = 1`, "failed": "", "rejected": ""} {
			row(e, t, s, half, state, more)
		}
		row(e, t, s, half, "succeeded", `origin = 'referral_cashback', settled_at = now()`)
		row(e, t, s, half, "succeeded", `currency = 'USD', settled_at = now()`)
		d := e.mustEvent(t, s, dpID(), "lost", s.paid-half)
		e.mustWork(t)
		if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active'`, s.cs); n != 2 || e.notes(t, d, disputes.LossPartial) != 1 {
			t.Errorf("%d active tickets, want 2", n)
		}
	})
	run("one_return_recorded_twice", func(t *testing.T, e *ltEnv, s rbiSale, half int64) {
		// The site's refund and the provider's for the same ticket; a third of
		// the payment stays unlost.
		ticket := e.ticketIDs(t, s)[0]
		row(e, t, s, half, "succeeded", fmt.Sprintf(`ticket_id = '%s', cancel_ticket = false, settled_at = now()`, ticket))
		e.exec(t, `INSERT INTO refunds (org_id, order_id, ticket_id, amount, currency, reason, state, settlement)
			VALUES ($1, $2, $3, $4, 'ILS', 'lt', 'succeeded', 'external')`, e.f.orgID, s.order, ticket, half)
		e.mustEvent(t, s, dpID(), "lost", s.paid/3)
		e.mustWork(t)
		e.want(t, s, "paid", 2)
	})
	run("loss_in_another_currency", func(t *testing.T, e *ltEnv, s rbiSale, half int64) {
		id := dpID()
		if _, err := e.svc.RecordProviderEvent(context.Background(), disputes.RecordInput{OrgID: e.f.orgID, Provider: "allpay",
			Event: payments.NormalizedEvent{ProviderEventID: id, Dispute: &payments.Dispute{ID: id, PaymentIntentID: s.cs.String(),
				Status: "lost", AmountMinor: s.paid, Currency: "USD"}}}); err != nil {
			t.Fatal(err)
		}
		row(e, t, s, half, "succeeded", `settled_at = NULL, cancel_ticket = false`)
		e.mustWork(t)
		e.refundSweep(t)
		e.mustWork(t)
		e.want(t, s, "partially_refunded", 2)
	})
	run("a_loss_before_this_rule_then_a_refund", func(t *testing.T, e *ltEnv, s rbiSale, half int64) {
		id := dpID()
		e.mustEvent(t, s, id, "needs_response", s.paid-half)
		e.exec(t, `UPDATE payment_disputes SET state = 'closed', outcome = 'lost', closed_at = now(), provider_status = 'lost' WHERE provider_dispute_id = $1`, id)
		refund(e, t, s, 0, half, false)
		e.refundSweep(t)
		if n := e.jobs(t); n != 0 {
			t.Errorf("%d jobs", n)
		}
		e.want(t, s, "partially_refunded", 2)
	})
}

// A refund made in the provider's dashboard after a loss.
func TestLostDispute_ThenADashboardRefund(t *testing.T) {
	e := newDashEnv(t, "DASHLOSS")
	ctx := context.Background()
	t.Cleanup(func() {
		e.exec(t, `DELETE FROM worker_jobs WHERE job_type = $1`, disputes.JobTicketsAfterLoss)
		cleanupDisputes(e.f.pool, e.org)
	})
	svc := disputes.New(disputes.Options{DB: e.f.pool, CancelTicket: e.srv.ticketsHandler().DisputeCanceller()})
	res, err := svc.RecordProviderEvent(ctx, disputes.RecordInput{OrgID: e.org, Provider: "stripe", Event: payments.NormalizedEvent{
		ProviderEventID: uuid.NewString(), Dispute: &payments.Dispute{ID: dpID(), PaymentIntentID: e.piRef, Status: "lost", AmountMinor: 3000, Currency: "EUR"}}})
	if err != nil || !res.Created {
		t.Fatalf("%+v %v", res, err)
	}
	active := func() (n int) {
		if err := e.f.pool.QueryRow(ctx, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active'`, e.f.cs).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if _, err := svc.CancelTicketsAfterLoss(ctx, res.DisputeID); err != nil || active() != 2 {
		t.Fatalf("after the loss of a part: %d tickets, %v", active(), err)
	}
	e.exec(t, `DELETE FROM worker_jobs WHERE job_type = $1`, disputes.JobTicketsAfterLoss)
	ref := "re_loss_" + uuid.NewString()
	e.stub.setRefund(ref, "succeeded", 2000, "eur", e.piRef)
	if code, body := e.post(t, "refund.updated", ref, e.piRef, 2000); code != http.StatusOK || body["processed"] != true {
		t.Fatalf("delivery = %d %v", code, body)
	}
	var queued int
	if err := e.f.pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND payload->>'dispute_id' = $2`,
		disputes.JobTicketsAfterLoss, res.DisputeID.String()).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("%d jobs, %v; want 1", queued, err)
	}
	if _, err := svc.CancelTicketsAfterLoss(ctx, res.DisputeID); err != nil || active() != 0 {
		t.Fatalf("after the refund of the rest: %d tickets, %v", active(), err)
	}
}

// The refund settles while the loss arrives: whichever is written second sees
// the first, so the jobs queued by the two always end with no valid ticket.
func TestLostDispute_RacesWithARefundThatSettles(t *testing.T) {
	srv := newRBIServer(t)
	for i := range 16 {
		t.Run(fmt.Sprintf("%02d", i), func(t *testing.T) {
			e := srv.lost(t)
			s := e.sold(t, false)
			half := s.paid / 2
			ticket := e.ticketIDs(t, s)[0]
			var wg sync.WaitGroup
			var code int
			var eventErr error
			stop := make(chan struct{})
			worked := make(chan error, 1)
			wg.Add(2)
			go func() {
				defer wg.Done()
				code, _ = e.call(http.MethodPost, "/v1/organizations/"+e.f.orgID.String()+"/orders/"+s.order.String()+"/refunds",
					map[string]any{"items": []any{map[string]any{"ticket_id": ticket, "amount": half}}, "reason": "race", "cancel_tickets": false})
			}()
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration(i) * 8 * time.Millisecond)
				_, eventErr = e.event(s, dpID(), uuid.NewString(), "lost", s.paid-half)
			}()
			go func() { // the worker takes jobs as they come
				var errs error
				for {
					_, err := e.work(t, e.svc)
					errs = errors.Join(errs, err)
					select {
					case <-stop:
						worked <- errs
						return
					case <-time.After(3 * time.Millisecond):
					}
				}
			}()
			wg.Wait()
			close(stop)
			if err := errors.Join(<-worked, eventErr); err != nil || code != http.StatusAccepted {
				t.Fatalf("refund %d, %v", code, err)
			}
			if _, err := e.work(t, e.svc); err != nil {
				t.Fatal(err)
			}
			e.want(t, s, "partially_refunded", 0)
			if n := e.refunds(t, s); n != 1 {
				t.Errorf("%d refund rows, want 1", n)
			}
		})
	}
}

// AllPay has no idempotency key: a refund approved before the dispute opened
// must stop at the claim, also one whose first call got no answer.
func TestDisputeOpen_ApprovedRefundStopsAtTheClaim(t *testing.T) {
	srv := newRBIServer(t)
	for _, attempted := range []bool{false, true} {
		t.Run(fmt.Sprintf("attempted=%v", attempted), func(t *testing.T) {
			e := srv.lost(t)
			ctx := context.Background()
			s := e.sold(t, false)
			id, err := e.requestRefund(s, s.paid)
			if err != nil {
				t.Fatal(err)
			}
			if err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
				if err := refunds.LockPayment(ctx, tx, s.pay); err != nil {
					return err
				}
				_, err := refunds.MarkApprovedTx(ctx, tx, uuid.MustParse(id), "allpay")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if attempted {
				e.exec(t, `UPDATE refunds SET provider_attempts = 1, provider_attempted_at = now() - interval '10 minutes',
					first_attempted_at = now() - interval '10 minutes', provider_status = 'unknown_outcome' WHERE id = $1`, id)
			}
			e.mustEvent(t, s, dpID(), "chargeback", s.paid)
			sent := e.sentRefunds()
			for range 2 {
				if _, err := e.srv.refundEngine().Drive(ctx, uuid.MustParse(id)); err != nil {
					t.Fatal(err)
				}
				e.refundSweep(t)
			}
			if n := e.sentRefunds() - sent; n != 0 {
				t.Errorf("%d refund calls under an open dispute", n)
			}
			if st := e.str(t, `SELECT state || ' ' || failure_code FROM refunds WHERE id = $1`, id); st != "manual_review payment_disputed" {
				t.Errorf("refund is %s", st)
			}
			e.want(t, s, "paid", 2)
		})
	}
}

// A refund and the opening of a dispute at the same moment: either the refund
// was claimed first and went out once, or it was refused or stopped.
func TestDisputeOpen_RacesWithARefund(t *testing.T) {
	srv := newRBIServer(t)
	var before, after int
	for i := range 16 {
		if !t.Run(fmt.Sprintf("%02d", i), func(t *testing.T) {
			e := srv.lost(t)
			s, sent := e.sold(t, false), e.sentRefunds()
			var wg sync.WaitGroup
			var eventErr error
			wg.Add(2)
			go func() { defer wg.Done(); _ = e.refund(s, s.paid) }()
			go func() {
				defer wg.Done()
				time.Sleep(time.Duration(i) * 20 * time.Millisecond)
				_, eventErr = e.event(s, dpID(), uuid.NewString(), "chargeback", s.paid)
			}()
			wg.Wait()
			if eventErr != nil {
				t.Fatal(eventErr)
			}
			opened := e.sentRefunds()
			e.refundSweep(t)
			calls, done := e.sentRefunds()-sent, e.n(t, `SELECT count(*) FROM refunds WHERE payment_intent_id = $1 AND state = 'succeeded'`, s.pay)
			if e.sentRefunds() != opened || int64(calls) != done || calls > 1 {
				t.Errorf("%d calls (%d after the opening), %d refunds done", calls, e.sentRefunds()-opened, done)
			}
			if done == 1 {
				before++
				e.want(t, s, "refunded", 0)
			} else {
				after++
				e.want(t, s, "paid", 2)
			}
		}) {
			return
		}
	}
	t.Logf("refund first %d, dispute first %d", before, after)
}

// One ticket cannot be cancelled: the other one is, the outcome of the
// dispute stays, and a later run finishes the order.
func TestLostDispute_FailureInTheMiddleIsRepeated(t *testing.T) {
	e := newRBIServer(t).lost(t)
	s := e.sold(t, false)
	ids := e.ticketIDs(t, s)
	real, broken := e.srv.ticketsHandler().DisputeCanceller(), true
	svc := e.service(func(ctx context.Context, tx pgx.Tx, id uuid.UUID, reason string) error {
		if err := real(ctx, tx, id, reason); err != nil {
			return err
		}
		if broken && id == ids[1] { // everything of this ticket is undone
			_, err := tx.Exec(ctx, `SELECT 1/0`)
			return err
		}
		return nil
	})
	d := e.mustEvent(t, s, dpID(), "lost", s.paid)
	if n, err := e.work(t, svc); n != 1 || err != nil {
		t.Fatalf("%d jobs, %v; want one, repeated later", n, err)
	}
	e.want(t, s, "paid", 1)
	if e.jobs(t) != 1 || e.notes(t, d, disputes.LossCancelled) != 0 {
		t.Fatalf("%d jobs queued, %d notes; want 1 and 0", e.jobs(t), e.notes(t, d, disputes.LossCancelled))
	}
	if st := e.str(t, `SELECT outcome FROM payment_disputes WHERE id = $1`, d); st != "lost" {
		t.Errorf("outcome %s", st)
	}
	broken = false
	if n, err := e.work(t, svc); n != 1 || err != nil {
		t.Fatalf("%d jobs, %v", n, err)
	}
	e.want(t, s, "paid", 0)
	if n := e.n(t, `SELECT jsonb_array_length(payload->'cancelled') FROM payment_dispute_events
		WHERE dispute_id = $1 AND payload->>'tickets_after_loss' = 'cancelled'`, d); n != 2 {
		t.Errorf("%d cancelled tickets in the journal, want 2", n)
	}

	// The pauses run out: the job fails for good, where the watchdog sees it.
	broken = true
	next := e.sold(t, false)
	ids = e.ticketIDs(t, next)
	e.mustEvent(t, next, dpID(), "lost", next.paid)
	var last error
	for range 20 {
		if _, last = e.work(t, svc); last != nil {
			break
		}
	}
	if last == nil || !strings.Contains(last.Error(), ids[1].String()) {
		t.Errorf("the job never gives up: %v", last)
	}
	e.want(t, next, "paid", 1)
}

// The run dies before its commit: nothing of it stays, and the next one does
// everything.
func TestLostDispute_RollbackInTheMiddle(t *testing.T) {
	e := newRBIServer(t).lost(t)
	s := e.sold(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	real, done := e.srv.ticketsHandler().DisputeCanceller(), 0
	svc := e.service(func(ctx context.Context, tx pgx.Tx, id uuid.UUID, reason string) error {
		err := real(ctx, tx, id, reason)
		if done++; done == 2 {
			cancel()
			return ctx.Err()
		}
		return err
	})
	d := e.mustEvent(t, s, dpID(), "lost", s.paid)
	if _, err := svc.CancelTicketsAfterLoss(ctx, d); err == nil {
		t.Fatal("the interrupted run reports success")
	}
	e.want(t, s, "paid", 2)
	if n := e.n(t, `SELECT count(*) FROM order_events WHERE order_id = $1 AND type = 'ticket_cancelled'`, s.order); n != 0 {
		t.Errorf("%d order events left behind", n)
	}
	e.mustWork(t)
	e.want(t, s, "paid", 0)
}

// The tickets were not issued yet when the money was gone: none is issued.
func TestLostDispute_BeforeTheTicketsAreIssued(t *testing.T) {
	srv := newRBIServer(t)
	for _, tc := range []struct {
		name         string
		refund, lost int64 // halves of the payment
		tickets      int64
	}{{"whole_loss", 0, 2, 0}, {"refund_and_loss", 1, 1, 0}, {"a_part", 0, 1, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			e := srv.lost(t)
			s := e.sale(t, false, false)
			half := s.paid / 2
			order := "paid"
			if tc.refund > 0 {
				e.mustRefund(t, s, tc.refund*half)
				order = "partially_refunded"
			}
			rows := e.refunds(t, s)
			e.mustEvent(t, s, dpID(), "lost", tc.lost*half)
			if _, err := e.work(t, e.svc); err != nil {
				t.Fatal(err)
			}
			e.mustIssue(t, s)
			e.mustIssue(t, s)
			e.want(t, s, order, tc.tickets)
			void, places := int64(1), int64(5)
			if tc.tickets > 0 {
				void, places = 0, 3
			}
			if n := e.n(t, `SELECT count(*) FROM audit_events WHERE resource_type = 'checkout_session' AND resource_id = $1
				AND action = 'v1.ticket.issuance_voided' AND metadata->>'reason' = 'lost_dispute'`, s.cs.String()); n != void {
				t.Errorf("%d audit rows about the voided issuance, want %d", n, void)
			}
			if n := e.n(t, `SELECT count(*) FROM session_seats WHERE session_id = $1 AND status = 'available'`, e.f.sessionID); n != places {
				t.Errorf("%d places on sale, want %d", n, places)
			}
			if n := e.refunds(t, s); n != rows {
				t.Errorf("%d refund rows, had %d", n, rows)
			}
		})
	}
}

// A loss corrected to "won" after the tickets were cancelled: they stay
// cancelled, and the operator is told once.
func TestLostDispute_CorrectedAfterwards(t *testing.T) {
	srv := newRBIServer(t)
	for _, cancelled := range []bool{true, false} {
		t.Run(fmt.Sprintf("provider_tickets_cancelled=%v", cancelled), func(t *testing.T) {
			e := srv.lost(t)
			s, id := e.sold(t, false), dpID()
			lost, left := s.paid, int64(0)
			if !cancelled {
				lost, left = s.paid/2, 2
			}
			d := e.mustEvent(t, s, id, "lost", lost)
			e.mustWork(t)
			e.mustEvent(t, s, id, "won", lost)
			ops := &embeddedRecordingNotifier{}
			for range 2 {
				if _, err := e.svc.RunWatch(context.Background(), disputes.Notifier{Ops: ops}, time.Now().UTC()); err != nil {
					t.Fatal(err)
				}
			}
			told := 0
			for _, text := range ops.all() {
				if strings.Contains(text, d.String()) && strings.Contains(text, "stay cancelled") && strings.Contains(text, "by hand") {
					told++
				}
			}
			if want := map[bool]int{true: 1, false: 0}[cancelled]; told != want {
				t.Errorf("%d messages, want %d: %v", told, want, ops.all())
			}
			if n := e.jobs(t); n != 0 {
				t.Errorf("%d jobs", n)
			}
			e.want(t, s, "paid", left)
		})
	}
	t.Run("outcome_route", func(t *testing.T) {
		w := newDRWorld(t)
		pp := w.env("payplus_corrected", "payplus", false)
		f := pp.order()
		d := pp.disputeOf(f)
		svc := disputes.New(disputes.Options{DB: w.srv.pgxPool, CancelTicket: w.srv.ticketsHandler().DisputeCanceller()})
		t.Cleanup(func() {
			_, _ = w.srv.pgxPool.Exec(context.Background(), `DELETE FROM worker_jobs WHERE job_type = $1 AND payload->>'dispute_id' = $2`, disputes.JobTicketsAfterLoss, d.String())
		})
		if st, out := pp.setOutcome(d, "lost", w.superadmin, "letter"); st != http.StatusOK || out["tickets_stay_cancelled"] != nil {
			t.Fatalf("lost = %d %v", st, out)
		}
		if res, err := svc.CancelTicketsAfterLoss(context.Background(), d); err != nil || len(res.Cancelled) != 2 {
			t.Fatalf("%+v %v", res, err)
		}
		if st, out := pp.setOutcome(d, "won", w.superadmin, "second letter"); st != http.StatusOK || out["tickets_stay_cancelled"] != float64(2) {
			t.Fatalf("won = %d, tickets_stay_cancelled %v; want 2", st, out["tickets_stay_cancelled"])
		}
	})
}
