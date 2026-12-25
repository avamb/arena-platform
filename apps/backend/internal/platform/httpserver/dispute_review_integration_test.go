//go:build integration

// dispute_review_integration_test.go: doubt never cancels a ticket for good,
// and a dispute never ends in a dead end (review of 2026-12-25).
//
//	DATABASE_URL=... go test -tags integration -count=1 -p 1 \
//	    ./apps/backend/internal/platform/httpserver/ -run TestDisputeReview_
package httpserver

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/disputes"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/htickets"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// refunded writes a refund the provider named, as RecordDashboardRefund does.
func (e *ltEnv) refunded(t *testing.T, s rbiSale, amount int64, state, more string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	e.exec(t, `INSERT INTO refunds (id, payment_intent_id, org_id, amount, currency, reason, state, settlement, provider, provider_refund_id, provider_attempts, settled_at)
		VALUES ($1::uuid, $2, $3, $4, 'ILS', 'review', $5, 'provider', 'allpay', 'rv-' || $1::uuid::text, 1, now())`, id, s.pay, e.f.orgID, amount, state)
	if more != "" {
		e.exec(t, `UPDATE refunds SET `+more+` WHERE id = $1`, id)
	}
	return id
}

func (e *ltEnv) returnedOutside(t *testing.T, s rbiSale, ticket int, amount int64) {
	t.Helper()
	if _, err := e.srv.ticketsHandler().RefundTicketForGateway(context.Background(), htickets.GatewayRefundParams{
		TicketID: e.ticketIDs(t, s)[ticket], OrgID: e.f.orgID, Reason: "review", RefundPrice: &amount, Actor: "gateway:1"}); err != nil {
		t.Fatal(err)
	}
}

func (e *ltEnv) card(t *testing.T, dispute uuid.UUID) map[string]any {
	t.Helper()
	code, out := e.call(http.MethodGet, "/v1/organizations/"+e.f.orgID.String()+"/disputes/"+dispute.String(), nil)
	if code != http.StatusOK {
		t.Fatalf("card = %d %v", code, out)
	}
	return out
}

// told runs the watch twice and returns the operator's messages that name one
// of the disputes and ask to issue tickets by hand.
func (e *ltEnv) told(t *testing.T, ids ...uuid.UUID) []string {
	t.Helper()
	ops := &embeddedRecordingNotifier{}
	for range 2 {
		if _, err := e.svc.RunWatch(context.Background(), disputes.Notifier{Ops: ops}, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	var out []string
	for _, text := range ops.all() {
		for _, id := range ids {
			if strings.Contains(text, id.String()) && strings.Contains(text, "by hand") {
				out = append(out, text)
			}
		}
	}
	return out
}

// D1: the seller returns 30 % in the provider's dashboard and tells arena
// about the same money; 40 % is lost. 70 % is back, not 100 %.
func TestDisputeReview_OneReturnIsNotCountedTwice(t *testing.T) {
	srv := newRBIServer(t)
	for _, lossFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("loss_first=%v", lossFirst), func(t *testing.T) {
			e := srv.lost(t)
			s := e.sold(t, false)
			part := s.paid * 3 / 10
			if lossFirst {
				e.mustEvent(t, s, dpID(), "lost", s.paid-2*part)
			}
			e.refunded(t, s, part, "succeeded", `origin = 'provider_dashboard'`)
			e.returnedOutside(t, s, 0, part)
			if !lossFirst {
				e.mustEvent(t, s, dpID(), "lost", s.paid-2*part)
			}
			if _, err := e.work(t, e.svc); err != nil {
				t.Fatal(err)
			}
			e.want(t, s, "partially_refunded", 1)
		})
	}
	t.Run("named_tickets_are_different_money", func(t *testing.T) {
		e := srv.lost(t)
		s := e.sold(t, false)
		part := s.paid * 3 / 10
		e.refunded(t, s, part, "succeeded", fmt.Sprintf(`ticket_id = '%s', cancel_ticket = false`, e.ticketIDs(t, s)[1]))
		e.returnedOutside(t, s, 0, part)
		e.mustEvent(t, s, dpID(), "lost", s.paid-2*part)
		e.mustWork(t)
		e.want(t, s, "partially_refunded", 0)
	})
}

// A cashback that succeeded left the same payment: with a lost dispute it may
// be the last of it. Its settle asks.
func TestDisputeReview_CashbackCompletesTheLoss(t *testing.T) {
	srv := newRBIServer(t)
	for _, state := range []string{"succeeded", "provider_pending"} {
		t.Run(state, func(t *testing.T) {
			e := srv.lost(t)
			s := e.sold(t, false)
			part := s.paid / 10
			e.mustEvent(t, s, dpID(), "lost", s.paid-part)
			e.mustWork(t)
			e.want(t, s, "paid", 2)
			e.refunded(t, s, part, state, `origin = 'referral_cashback', cancel_ticket = false, settled_at = NULL, updated_at = now()`)
			e.refundSweep(t)
			if _, err := e.work(t, e.svc); err != nil {
				t.Fatal(err)
			}
			want := int64(0)
			if state != "succeeded" {
				want = 2
			}
			e.want(t, s, "paid", want)
		})
	}
}

// The loss cancels the tickets before the refund of the other half is settled:
// arena refunded a part, whichever comes first.
func TestDisputeReview_OrderStatusWhenTheLossComesBeforeTheSettle(t *testing.T) {
	e := newRBIServer(t).lost(t)
	s := e.sold(t, false)
	half := s.paid / 2
	e.refunded(t, s, half, "succeeded", fmt.Sprintf(`ticket_id = '%s', cancel_ticket = false, settled_at = NULL, order_id = '%s'`, e.ticketIDs(t, s)[0], s.order))
	e.mustEvent(t, s, dpID(), "lost", s.paid-half)
	e.mustWork(t)
	e.want(t, s, "paid", 0)
	e.refundSweep(t)
	e.want(t, s, "partially_refunded", 0)
}

// The old refund webhook and the provider's dashboard event ask too.
func TestDisputeReview_ProviderRefundEventsAfterALoss(t *testing.T) {
	for _, route := range []string{"dashboard", "old_webhook"} {
		t.Run(route, func(t *testing.T) {
			e := newUsedEnv(t)
			pool := e.srv.pgxPool
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM worker_jobs WHERE job_type = $1 AND payload->>'dispute_id' IN
					(SELECT id::text FROM payment_disputes WHERE org_id = $2)`, disputes.JobTicketsAfterLoss, e.org)
				cleanupDisputes(pool, e.org)
			})
			e.exec(t, useTicketSQL["used_at"], e.f.tickets[1])
			svc := disputes.New(disputes.Options{DB: pool, CancelTicket: e.srv.ticketsHandler().DisputeCanceller()})
			res, err := svc.RecordProviderEvent(context.Background(), disputes.RecordInput{OrgID: e.org, Provider: "stripe",
				Event: payments.NormalizedEvent{ProviderEventID: dpID(), Dispute: &payments.Dispute{ID: dpID(), PaymentIntentID: e.piRef, Status: "lost", AmountMinor: 2500, Currency: "EUR"}}})
			if err != nil || !res.Created {
				t.Fatalf("%+v %v", res, err)
			}
			e.exec(t, `DELETE FROM worker_jobs WHERE job_type = $1 AND payload->>'dispute_id' = $2`, disputes.JobTicketsAfterLoss, res.DisputeID.String())
			if code, body := e.wholeRefunds(t, 2500)[route].deliver(); code != http.StatusOK || body["processed"] != true {
				t.Fatalf("delivery = %d %v", code, body)
			}
			if n := e.text(t, `SELECT count(*)::text FROM worker_jobs WHERE job_type = $1 AND payload->>'dispute_id' = $2`, disputes.JobTicketsAfterLoss, res.DisputeID.String()); n != "1" {
				t.Fatalf("%s jobs after the refund, want 1", n)
			}
			got, err := svc.CancelTicketsAfterLoss(context.Background(), res.DisputeID)
			if err != nil || len(got.Cancelled) != 1 || len(got.Scanned) != 1 {
				t.Fatalf("%+v %v; want the unused ticket cancelled, the used one kept", got, err)
			}
		})
	}
}

// D2: "issue the tickets again" is said only once a part of the payment is
// with the seller again.
func TestDisputeReview_CorrectedLossWhileAnotherOneHoldsTheMoney(t *testing.T) {
	e := newRBIServer(t).lost(t)
	s, one, two := e.sold(t, false), dpID(), dpID()
	d1 := e.mustEvent(t, s, one, "lost", s.paid)
	e.mustWork(t)
	d2 := e.mustEvent(t, s, two, "lost", s.paid)
	e.mustWork(t)
	e.mustEvent(t, s, one, "won", s.paid)
	if v := e.card(t, d1)["tickets_stay_cancelled"]; v != nil {
		t.Errorf("the card asks for %v tickets although the buyer has all the money", v)
	}
	if got := e.told(t, d1, d2); len(got) != 0 {
		t.Errorf("told %v although the buyer has all the money", got)
	}
	e.mustEvent(t, s, two, "won", s.paid)
	for _, d := range []uuid.UUID{d1, d2} {
		if v := e.card(t, d)["tickets_stay_cancelled"]; v != float64(2) {
			t.Errorf("tickets_stay_cancelled = %v, want 2", v)
		}
	}
	if got := e.told(t, d1, d2); len(got) != 1 {
		t.Errorf("%d messages, want one for the order: %v", len(got), got)
	}
	e.want(t, s, "paid", 0)
}

// D3: the issuance was given up because of a loss that was corrected later.
func TestDisputeReview_CorrectedLossOfTicketsNeverIssued(t *testing.T) {
	e := newRBIServer(t).lost(t)
	s, id := e.sale(t, false, false), dpID()
	d := e.mustEvent(t, s, id, "lost", s.paid)
	if _, err := e.work(t, e.svc); err != nil {
		t.Fatal(err)
	}
	e.mustIssue(t, s)
	e.want(t, s, "paid", 0)
	e.mustEvent(t, s, id, "won", s.paid)
	if v := e.card(t, d)["tickets_never_issued"]; v != float64(2) {
		t.Errorf("tickets_never_issued = %v, want 2", v)
	}
	if got := e.told(t, d); len(got) != 1 || !strings.Contains(got[0], "never issued") || !strings.Contains(got[0], s.order.String()) {
		t.Errorf("messages %v, want one", got)
	}
	e.mustIssue(t, s) // nothing comes back by itself
	e.want(t, s, "paid", 0)
}

// D4: before the issuance only money that is really back counts.
func TestDisputeReview_IssuanceCountsOnlyMoneyThatIsBack(t *testing.T) {
	srv := newRBIServer(t)
	for _, succeeds := range []bool{true, false} {
		t.Run(fmt.Sprintf("pending_refund_succeeds=%v", succeeds), func(t *testing.T) {
			e := srv.lost(t)
			s := e.sale(t, false, false)
			half := s.paid / 2
			r := e.refunded(t, s, half, "provider_pending", "")
			e.mustEvent(t, s, dpID(), "lost", s.paid-half)
			if _, err := e.work(t, e.svc); err != nil {
				t.Fatal(err)
			}
			e.mustIssue(t, s)
			if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active'`, s.cs); n != 2 {
				t.Fatalf("%d tickets issued while a half of the money may stay, want 2", n)
			}
			active := int64(2)
			if succeeds {
				active = 0
				e.exec(t, `UPDATE refunds SET state = 'succeeded', succeeded_at = now(), settled_at = NULL WHERE id = $1`, r)
			} else {
				e.exec(t, `UPDATE refunds SET state = 'failed', failed_at = now() WHERE id = $1`, r)
			}
			e.refundSweep(t)
			if _, err := e.work(t, e.svc); err != nil {
				t.Fatal(err)
			}
			if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active'`, s.cs); n != active {
				t.Errorf("%d active tickets, want %d", n, active)
			}
			e.ledgerAgrees(t)
		})
	}
	t.Run("returned_outside_arena", func(t *testing.T) {
		e := srv.lost(t)
		s := e.sold(t, false)
		ids, half := e.ticketIDs(t, s), s.paid/2
		// An interrupted issuance left one of the two tickets.
		e.exec(t, `UPDATE order_items SET ticket_id = NULL WHERE ticket_id = $1`, ids[1])
		e.exec(t, `DELETE FROM barcodes WHERE ticket_id = $1`, ids[1])
		e.exec(t, `DELETE FROM tickets WHERE id = $1`, ids[1])
		e.returnedOutside(t, s, 0, half)
		e.mustEvent(t, s, dpID(), "lost", s.paid-half)
		e.mustIssue(t, s)
		if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1`, s.cs); n != 1 {
			t.Errorf("%d tickets, want the old one only: nothing of the payment is left", n)
		}
	})
}

// D5: the closing event of a Stripe dispute was lost and its deadline passed.
func TestDisputeReview_OverdueDispute(t *testing.T) {
	w := newDRWorld(t)
	ctx := context.Background()
	pool := w.srv.pgxPool
	overdue := func(t *testing.T, label string) (*drEnv, *pay03Fixture, uuid.UUID) {
		t.Helper()
		w.t = t
		w.stripe.disputeAPI(false, "")
		e := w.env(label, "stripe", false)
		f := e.order()
		d := e.disputeOf(f)
		t.Cleanup(func() {
			_, _ = pool.Exec(ctx, `DELETE FROM worker_jobs WHERE job_type = $1 AND payload->>'dispute_id' = $2`, disputes.JobTicketsAfterLoss, d.String())
			_, _ = pool.Exec(ctx, `DELETE FROM audit_events WHERE action = 'v1.dispute.outcome_set' AND resource_id = $1`, d.String())
		})
		if _, err := pool.Exec(ctx, `UPDATE payment_disputes SET due_by = now() - interval '1 minute' WHERE id = $1`, d); err != nil {
			t.Fatal(err)
		}
		return e, f, d
	}
	state := func(t *testing.T, d uuid.UUID) string {
		t.Helper()
		var st string
		if err := pool.QueryRow(ctx, `SELECT state || '/' || COALESCE(outcome, '') || '/' || provider_status FROM payment_disputes WHERE id = $1`, d).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	watch := func(t *testing.T, later time.Duration) {
		t.Helper()
		if _, err := w.srv.disputeService().RunWatch(ctx, disputes.Notifier{}, time.Now().UTC().Add(later)); err != nil {
			t.Fatal(err)
		}
	}
	for _, status := range []string{"lost", "won"} {
		t.Run("the_watch_learns_"+status, func(t *testing.T) {
			e, f, d := overdue(t, "stripe_over_"+status)
			w.stripe.disputeAPI(false, "needs_response")
			reads := w.stripe.disputeReads()
			for range 3 {
				watch(t, 0)
			}
			if n := w.stripe.disputeReads() - reads; n != 1 || state(t, d) != "expired/expired/needs_response" {
				t.Fatalf("%d questions, dispute %s; want one and still undecided", n, state(t, d))
			}
			w.stripe.disputeAPI(true, "")
			watch(t, 7*time.Hour)
			w.stripe.disputeAPI(false, status)
			watch(t, 14*time.Hour)
			watch(t, 21*time.Hour)
			var jobs int
			_ = pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND payload->>'dispute_id' = $2`, disputes.JobTicketsAfterLoss, d.String()).Scan(&jobs)
			code, out := e.refundTicket(f, 0)
			if status == "lost" {
				if jobs != 1 || code != http.StatusConflict || drDetail(out, "reason") != refunds.DisputeReasonLost {
					t.Errorf("dispute %s, %d jobs, refund %d %v; want one job and 409 lost", state(t, d), jobs, code, out)
				}
			} else if jobs != 0 || code != http.StatusAccepted || state(t, d) != "closed/won/won" {
				t.Errorf("dispute %s, %d jobs, refund %d %v; want none and 202", state(t, d), jobs, code, out)
			}
		})
	}
	const wrong = "dispute.wrong_channel"
	// silentEarlier moves the first unanswered question half an hour back.
	silentEarlier := func(t *testing.T, d uuid.UUID) {
		t.Helper()
		if tag, err := pool.Exec(ctx, `UPDATE payment_dispute_notices SET sent_at = now() - interval '31 minutes'
			WHERE dispute_id = $1 AND notice_key = 'provider_silent'`, d); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("no unanswered question is remembered: %v", err)
		}
	}
	t.Run("the_watch_was_not_answered_earlier", func(t *testing.T) {
		e, _, d := overdue(t, "stripe_over_silent")
		w.stripe.disputeAPI(true, "")
		watch(t, 0)
		silentEarlier(t, d)
		if st, out := e.setOutcome(d, "withdrawn", w.superadmin, "letter"); st != http.StatusOK {
			t.Errorf("= %d %v, want 200", st, out)
		}
	})
	// The provider named no deadline, so arena guessed one.
	guessed := func(t *testing.T, label, ago string) (*drEnv, *pay03Fixture, uuid.UUID) {
		t.Helper()
		e, f, d := overdue(t, label)
		if _, err := pool.Exec(ctx, `UPDATE payment_disputes SET due_by_source = 'default', due_by = now() - $2::interval WHERE id = $1`, d, ago); err != nil {
			t.Fatal(err)
		}
		return e, f, d
	}
	t.Run("a_guessed_deadline_within_the_margin", func(t *testing.T) {
		e, _, d := guessed(t, "stripe_guess_early", "29 days")
		w.stripe.disputeAPI(false, "won")
		reads := w.stripe.disputeReads()
		watch(t, 0)
		if st, out := e.setOutcome(d, "won", w.superadmin, "letter"); st != http.StatusConflict || prom0113Code(out) != wrong {
			t.Errorf("= %d %v, want 409", st, out)
		}
		if n := w.stripe.disputeReads() - reads; n != 0 || state(t, d) != "needs_response//needs_response" {
			t.Errorf("%d questions, dispute %s; want none and no change", n, state(t, d))
		}
	})
	t.Run("a_guessed_deadline_after_the_margin", func(t *testing.T) {
		e, f, d := guessed(t, "stripe_guess_late", "31 days")
		w.stripe.disputeAPI(false, "needs_response")
		reads := w.stripe.disputeReads()
		watch(t, 0)
		var expired int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM payment_dispute_notices WHERE dispute_id = $1 AND notice_key = 'expired'`, d).Scan(&expired)
		if n := w.stripe.disputeReads() - reads; n != 1 || expired != 0 || state(t, d) != "needs_response//needs_response" {
			t.Fatalf("%d questions, %d expired notices, dispute %s; want one, none, undecided", n, expired, state(t, d))
		}
		w.stripe.disputeAPI(false, "won")
		watch(t, 25*time.Hour)
		if st, out := e.refundTicket(f, 0); st != http.StatusAccepted || state(t, d) != "closed/won/won" {
			t.Errorf("dispute %s, refund %d %v; want won and 202", state(t, d), st, out)
		}
	})
	t.Run("a_guessed_deadline_and_a_silent_provider", func(t *testing.T) {
		e, f, d := guessed(t, "stripe_guess_hand", "31 days")
		w.stripe.disputeAPI(true, "")
		watch(t, 0)
		silentEarlier(t, d)
		if st, out := e.setOutcome(d, "withdrawn", w.superadmin, "letter"); st != http.StatusOK {
			t.Fatalf("= %d %v, want 200", st, out)
		}
		if st, out := e.refundTicket(f, 0); st != http.StatusAccepted {
			t.Errorf("refund afterwards = %d %v, want 202", st, out)
		}
	})
	t.Run("by_hand_only_when_the_provider_is_silent", func(t *testing.T) {
		e, f, d := overdue(t, "stripe_over_hand")
		w.stripe.disputeAPI(false, "under_review")
		if st, out := e.setOutcome(d, "won", w.superadmin, "letter"); st != http.StatusConflict || prom0113Code(out) != wrong {
			t.Fatalf("the provider answers = %d %v, want 409", st, out)
		}
		if got := state(t, d); got != "under_review//under_review" {
			t.Errorf("the provider's answer was not applied: %s", got)
		}
		w.stripe.disputeAPI(true, "")
		if st, _ := e.setOutcome(d, "won", e.owner, "letter"); st != http.StatusForbidden {
			t.Errorf("owner = %d, want 403", st)
		}
		if st, out := e.setOutcome(d, "won", w.superadmin, ""); st != http.StatusBadRequest {
			t.Errorf("no reason = %d %v, want 400", st, out)
		}
		silentOnce := func(when string) {
			t.Helper()
			if st, out := e.setOutcome(d, "won", w.superadmin, "bank letter"); st != http.StatusServiceUnavailable || prom0113Code(out) != "dispute.provider_unavailable" {
				t.Fatalf("%s = %d %v, want 503", when, st, out)
			}
		}
		silentOnce("the first silence")
		silentOnce("a second press at once")
		silentEarlier(t, d)
		w.stripe.disputeAPI(false, "under_review")
		if st, out := e.setOutcome(d, "won", w.superadmin, "letter"); st != http.StatusConflict || prom0113Code(out) != wrong {
			t.Fatalf("the provider answers again = %d %v, want 409", st, out)
		}
		w.stripe.disputeAPI(true, "")
		silentOnce("silence after an answer")
		silentEarlier(t, d)
		if st, out := e.setOutcome(d, "won", w.superadmin, "bank letter"); st != http.StatusOK {
			t.Fatalf("the provider is silent for long = %d %v, want 200", st, out)
		}
		var audits, notes int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = 'v1.dispute.outcome_set' AND resource_id = $1 AND metadata->>'admin_reason' = 'bank letter'`, d.String()).Scan(&audits)
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM payment_dispute_events WHERE dispute_id = $1 AND payload->>'outcome_set' = 'won' AND payload->>'provider_answer' = 'unavailable'`, d).Scan(&notes)
		if audits != 1 || notes != 1 {
			t.Errorf("%d audit rows, %d journal rows, want 1 and 1", audits, notes)
		}
		if st, out := e.setOutcome(d, "withdrawn", w.superadmin, "second letter"); st != http.StatusOK {
			t.Errorf("a correction by hand = %d %v, want 200", st, out)
		}
		if st, out := e.refundTicket(f, 0); st != http.StatusAccepted {
			t.Errorf("refund afterwards = %d %v, want 202", st, out)
		}
	})
	t.Run("unknown_at_the_provider", func(t *testing.T) {
		e, _, d := overdue(t, "stripe_over_unknown")
		w.stripe.mu.Lock()
		clear(w.stripe.disputes)
		w.stripe.mu.Unlock()
		if st, out := e.setOutcome(d, "withdrawn", w.superadmin, "letter"); st != http.StatusOK {
			t.Errorf("= %d %v, want 200", st, out)
		}
	})
	t.Run("never_before_the_deadline_nor_after_a_decision", func(t *testing.T) {
		e, _, d := overdue(t, "stripe_over_early")
		if _, err := pool.Exec(ctx, `UPDATE payment_disputes SET due_by = now() + interval '1 hour' WHERE id = $1`, d); err != nil {
			t.Fatal(err)
		}
		w.stripe.disputeAPI(true, "")
		reads := w.stripe.disputeReads()
		if st, out := e.setOutcome(d, "won", w.superadmin, "letter"); st != http.StatusConflict || prom0113Code(out) != wrong {
			t.Errorf("before the deadline = %d %v, want 409", st, out)
		}
		watch(t, 0)
		if _, err := pool.Exec(ctx, `UPDATE payment_disputes SET due_by = now() - interval '1 hour', state = 'closed', outcome = 'lost', provider_status = 'lost' WHERE id = $1`, d); err != nil {
			t.Fatal(err)
		}
		if st, out := e.setOutcome(d, "won", w.superadmin, "letter"); st != http.StatusConflict || prom0113Code(out) != wrong {
			t.Errorf("after the provider's decision = %d %v, want 409", st, out)
		}
		watch(t, 0)
		if n := w.stripe.disputeReads() - reads; n != 0 {
			t.Errorf("%d questions, want none", n)
		}
	})
}

// A used ticket stays valid after the loss, on review hold, once.
func TestDisputeReview_UsedTicketGoesOnReviewHold(t *testing.T) {
	srv := newRBIServer(t)
	hold := func(e *ltEnv, t *testing.T, id uuid.UUID) string {
		t.Helper()
		return e.str(t, `SELECT status || '/' || review_hold || '/' || COALESCE(review_hold_reason, '') || '/' ||
			(SELECT string_agg(status, ',') FROM barcodes WHERE ticket_id = tickets.id) FROM tickets WHERE id = $1`, id)
	}
	for name, use := range map[string]string{
		"used_at": `UPDATE tickets SET used_at = now() WHERE id = $1`,
		"barcode": `UPDATE barcodes SET scanned_at = now() WHERE ticket_id = $1`,
		"scan_event": `INSERT INTO scan_events (org_id, session_id, ticket_id, credential_code, scanned_at, gate, result, source)
			SELECT ev.org_id, t.session_id, t.id, 'rv-' || t.id, now(), 'A', 'admitted', 'arena_scanner'
			FROM tickets t JOIN sessions s ON s.id = t.session_id JOIN events ev ON ev.id = s.event_id WHERE t.id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			e := srv.lost(t)
			s, id := e.sold(t, false), dpID()
			ids := e.ticketIDs(t, s)
			t.Cleanup(func() {
				_, _ = e.pool.Exec(context.Background(), `DELETE FROM scan_events WHERE ticket_id = $1`, ids[0])
			})
			e.exec(t, use, ids[0])
			d := e.mustEvent(t, s, id, "lost", s.paid)
			e.mustWork(t)
			e.want(t, s, "paid", 1)
			want := "active/true/the whole ticket money was returned (by the bank, lost dispute " + d.String() +
				"), but this ticket was already used at the gate: it was not cancelled and keeps its place/active"
			if got := hold(e, t, ids[0]); got != want {
				t.Fatalf("ticket = %s, want %s", got, want)
			}
			again := func() {
				t.Helper()
				e.mustEvent(t, s, id, "lost", s.paid)
				if _, err := e.svc.CancelTicketsAfterLoss(context.Background(), d); err != nil {
					t.Fatal(err)
				}
			}
			again()
			if n := e.n(t, `SELECT count(*) FROM payment_dispute_events WHERE dispute_id = $1 AND payload->>'used_ticket_kept' = $2`, d, ids[0].String()); n != 1 {
				t.Errorf("%d journal rows, want 1", n)
			}
			e.exec(t, `UPDATE tickets SET review_hold = false, review_hold_reason = NULL WHERE id = $1`, ids[0])
			again()
			if got := hold(e, t, ids[0]); got != "active/false//active" {
				t.Errorf("a repeat brought the hold back: %s", got)
			}
		})
	}
	t.Run("an_older_hold_keeps_its_reason", func(t *testing.T) {
		e := srv.lost(t)
		s := e.sold(t, false)
		ids := e.ticketIDs(t, s)
		e.exec(t, `UPDATE tickets SET used_at = now(), review_hold = true, review_hold_reason = 'older' WHERE id = $1`, ids[0])
		e.mustEvent(t, s, dpID(), "lost", s.paid)
		e.mustWork(t)
		if got := hold(e, t, ids[0]); got != "active/true/older/active" {
			t.Errorf("ticket = %s", got)
		}
	})
}
