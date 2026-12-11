//go:build integration

// cancel_refund_ticket_cap_integration_test.go — POST /v1/tickets/{id}/cancel
// with refund_mode=automatic books at most what is left of the ticket's price
// (order_items.total less the refunds of the ticket that still count, under
// ticket_id or cancelled_ticket_id), and at most what is left of the payment,
// money returned outside arena included. Over either ceiling the answer is
// 422 and nothing is cancelled or written.
package httpserver

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func newCancelCapEnv(t *testing.T) *scanEnv {
	t.Helper()
	e := newScanEnv(t, "ticket.cancel", "refund.read")
	// Runs before the fixture's own cleanup (LIFO): external refunds and
	// tickets point at each other.
	t.Cleanup(func() {
		ctx := context.Background()
		for _, s := range []string{
			`UPDATE tickets SET refund_id = NULL WHERE order_id = $1`,
			`DELETE FROM refunds WHERE order_id = $1 AND settlement = 'external'`,
		} {
			if _, err := e.srv.pgxPool.Exec(ctx, s, e.f.order); err != nil {
				t.Logf("cleanup %q: %v", s, err)
			}
		}
	})
	return e
}

func (e *scanEnv) cancelAutomatic(t *testing.T, ticket uuid.UUID, amount int64) (int, map[string]any) {
	t.Helper()
	return e.pf.do(t, http.MethodPost, "/v1/tickets/"+ticket.String()+"/cancel", e.key,
		`{"reason":"cap","refund_mode":"automatic","refund_amount":`+strconv.FormatInt(amount, 10)+`}`)
}

// assertUntouched: the ticket is still active with no refund linked, the
// cancel route wrote no refund for it, and no cancellation went out.
func (e *scanEnv) assertUntouched(t *testing.T, ticket uuid.UUID) {
	t.Helper()
	var status string
	var refundID *uuid.UUID
	if err := e.srv.pgxPool.QueryRow(context.Background(), `SELECT status, refund_id FROM tickets WHERE id = $1`, ticket).
		Scan(&status, &refundID); err != nil {
		t.Fatal(err)
	}
	if status != "active" || refundID != nil {
		t.Fatalf("ticket %s refund_id %v; want active with no refund", status, refundID)
	}
	if n := e.count(t, `SELECT count(*) FROM refunds WHERE cancelled_ticket_id = $1 AND reason = 'cap'`, ticket); n != 0 {
		t.Fatalf("refunds booked by the cancel = %d; want 0", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = 'v1.ticket.cancelled'`, ticket.String()); n != 0 {
		t.Fatalf("v1.ticket.cancelled events = %d; want 0", n)
	}
	if n := e.count(t, `SELECT count(*) FROM audit_events WHERE resource_id = $1 AND action = 'v1.ticket.cancel'`, ticket.String()); n != 0 {
		t.Fatalf("cancel audit rows = %d; want 0", n)
	}
}

// The payment has room (5000) but the ticket was sold for 2500: the cancel
// may not refund the other ticket's money.
func TestCancelAutomaticRefund_CappedAtTheTicketPrice(t *testing.T) {
	e := newCancelCapEnv(t)
	ticket := e.f.tickets[0]
	st, out := e.cancelAutomatic(t, ticket, 2501)
	if st != http.StatusUnprocessableEntity || prom0113Code(out) != "ticket.refund_amount_exceeds_ticket" {
		t.Fatalf("cancel with 2501 of a 2500 ticket = %d %v; want 422 ticket.refund_amount_exceeds_ticket", st, out)
	}
	e.assertUntouched(t, ticket)
	if st, out := e.cancelAutomatic(t, ticket, 5000); st != http.StatusUnprocessableEntity {
		t.Fatalf("cancel with the whole payment = %d %v; want 422", st, out)
	}
	e.assertUntouched(t, ticket)
	// The whole price of the ticket is a legitimate full refund.
	if st, out := e.cancelAutomatic(t, ticket, 2500); st != http.StatusOK {
		t.Fatalf("cancel with the ticket's full price = %d %v; want 200", st, out)
	}
}

// An earlier partial refund that names the ticket (ticket_id) lowers the cap.
func TestCancelAutomaticRefund_EarlierRefundsOfTheTicketLowerTheCap(t *testing.T) {
	e := newCancelCapEnv(t)
	e.exec(t, `INSERT INTO refunds (org_id, payment_intent_id, order_id, ticket_id, amount, currency, state,
		settlement, provider, cancel_ticket, succeeded_at, provider_refund_id)
		VALUES ($1, $2, $3, $4, 1000, 'EUR', 'succeeded', 'provider', 'stripe', false, now(), $5)`,
		e.org, e.f.pay, e.f.order, e.f.tickets[0], "re_"+uuid.NewString())
	if st, out := e.cancelAutomatic(t, e.f.tickets[0], 1501); st != http.StatusUnprocessableEntity || prom0113Code(out) != "ticket.refund_amount_exceeds_ticket" {
		t.Fatalf("cancel above what is left (ticket_id) = %d %v; want 422 ticket.refund_amount_exceeds_ticket", st, out)
	}
	e.assertUntouched(t, e.f.tickets[0])
	if st, out := e.cancelAutomatic(t, e.f.tickets[0], 1500); st != http.StatusOK {
		t.Fatalf("cancel with exactly what is left = %d %v; want 200", st, out)
	}
}

// The cancel route's own earlier refund of the ticket (cancelled_ticket_id,
// no ticket_id) lowers the cap too. The payment keeps room, so only the
// ticket's ceiling can refuse.
func TestCancelAutomaticRefund_CancelRouteRefundOfTheTicketLowersTheCap(t *testing.T) {
	e := newCancelCapEnv(t)
	e.exec(t, `INSERT INTO refunds (org_id, payment_intent_id, amount, currency, reason, state, settlement, cancelled_ticket_id)
		VALUES ($1, $2, 1000, 'EUR', 'earlier cancel refund', 'requested', 'provider', $3)`, e.org, e.f.pay, e.f.tickets[1])
	if st, out := e.cancelAutomatic(t, e.f.tickets[1], 1501); st != http.StatusUnprocessableEntity || prom0113Code(out) != "ticket.refund_amount_exceeds_ticket" {
		t.Fatalf("cancel above what is left (cancelled_ticket_id) = %d %v; want 422 ticket.refund_amount_exceeds_ticket", st, out)
	}
	e.assertUntouched(t, e.f.tickets[1])
	if st, out := e.cancelAutomatic(t, e.f.tickets[1], 1500); st != http.StatusOK {
		t.Fatalf("cancel with exactly what is left = %d %v; want 200", st, out)
	}
}

// A ticket without an order line has no known price: only the payment caps it.
func TestCancelAutomaticRefund_TicketWithoutAnOrderLineIsNotCapped(t *testing.T) {
	e := newCancelCapEnv(t)
	e.exec(t, `DELETE FROM order_items WHERE ticket_id = $1`, e.f.tickets[1])
	if st, out := e.cancelAutomatic(t, e.f.tickets[1], 5001); st != http.StatusUnprocessableEntity || prom0113Code(out) != "ticket.refund_amount_exceeds_refundable" {
		t.Fatalf("cancel above the payment = %d %v; want 422 ticket.refund_amount_exceeds_refundable", st, out)
	}
	if st, out := e.cancelAutomatic(t, e.f.tickets[1], 5000); st != http.StatusOK {
		t.Fatalf("cancel of a ticket without an order line = %d %v; want 200", st, out)
	}
}

// Money returned outside arena for the order takes its share of the payment:
// the cancel of the other ticket may not refund it a second time.
func TestCancelAutomaticRefund_ExternalRefundCountsAgainstThePayment(t *testing.T) {
	e := newCancelCapEnv(t)
	ctx := context.Background()
	reason, by := "payment level", "test"
	if _, err := gen.New(e.srv.pgxPool).InsertRefund(ctx, e.f.pay, e.org, 2500, "EUR", &reason, &by); err != nil {
		t.Fatal(err)
	}
	ext, extBy := "returned by the site", "gateway:1"
	if _, err := gen.New(e.srv.pgxPool).InsertExternalRefund(ctx, e.org, &e.f.order, e.f.tickets[0], 2500, "EUR", &ext, &extBy); err != nil {
		t.Fatal(err)
	}
	st, out := e.cancelAutomatic(t, e.f.tickets[1], 2500)
	if st != http.StatusUnprocessableEntity || prom0113Code(out) != "ticket.refund_amount_exceeds_refundable" {
		t.Fatalf("cancel with the payment spent inside and outside arena = %d %v; want 422 ticket.refund_amount_exceeds_refundable", st, out)
	}
	e.assertUntouched(t, e.f.tickets[1])
}
