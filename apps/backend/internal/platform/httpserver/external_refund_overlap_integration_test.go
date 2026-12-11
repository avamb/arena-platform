//go:build integration

// external_refund_overlap_integration_test.go — task 19: money returned
// outside arena (the external-refund route, the Bil24 gateway's
// REFUND_TICKET) and a refund arena drives through the provider must see
// each other, or the same money goes back twice.
package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/htickets"
)

type extOverlapEnv struct {
	srv *Server
	pf  *prom0113Fixture
	org uuid.UUID
	key string
	f   *pay03Fixture
}

func newExtOverlapEnv(t *testing.T, label string) *extOverlapEnv {
	t.Helper()
	srv, _ := productionIntegrationServerCfg(t, nil)
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)
	pf := &prom0113Fixture{ts: ts, client: ts.Client(), q: gen.New(srv.pgxPool)}
	user, err := pf.q.InsertUser(context.Background(), "extov-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	pf.userID = user.ID
	org := pf.org(t, label)
	key := pf.key(t, org, "refund.create", "refund.read", "order.read")
	f := newPay03Order(t, srv.pgxPool, org, "stripe")
	// Runs BEFORE the fixture's own cleanup (LIFO): external refunds and
	// tickets point at each other.
	t.Cleanup(func() {
		for _, s := range []string{
			`UPDATE tickets SET refund_id = NULL WHERE order_id = $1`,
			`DELETE FROM refunds WHERE order_id = $1 AND settlement = 'external'`,
			`DELETE FROM barcodes WHERE ticket_id IN (SELECT id FROM tickets WHERE order_id = $1)`,
		} {
			if _, err := srv.pgxPool.Exec(context.Background(), s, f.order); err != nil {
				t.Logf("cleanup %q: %v", s, err)
			}
		}
		_, _ = srv.pgxPool.Exec(context.Background(),
			`DELETE FROM outbox_events WHERE aggregate_id = ANY($1::text[])`, []string{f.tickets[0].String(), f.tickets[1].String()})
	})
	return &extOverlapEnv{srv: srv, pf: pf, org: org, key: key, f: f}
}

func (e *extOverlapEnv) externalRefund(t *testing.T, ticket uuid.UUID, amount int64) (int, map[string]any) {
	t.Helper()
	path := fmt.Sprintf("/v1/organizations/%s/orders/%s/external-refund", e.org, e.f.order)
	body := fmt.Sprintf(`{"items":[{"ticket_id":%q,"amount_minor":%d,"provider_refund_ref":"AP-OV"}]}`, ticket, amount)
	return e.pf.do(t, http.MethodPost, path, e.key, body)
}

func (e *extOverlapEnv) refundRow(t *testing.T, id uuid.UUID) (state, failureCode string, alertDue bool) {
	t.Helper()
	if err := e.srv.pgxPool.QueryRow(context.Background(),
		`SELECT state, COALESCE(failure_code, ''), alert_due_at IS NOT NULL FROM refunds WHERE id = $1`, id).
		Scan(&state, &failureCode, &alertDue); err != nil {
		t.Fatal(err)
	}
	return state, failureCode, alertDue
}

// A flat POST /v1/refunds after an external refund of the same payment must
// not return that money a second time: the external amount counts against
// the payment.
func TestExternalRefundOverlap_FlatRefundAfterExternalRespectsThePayment(t *testing.T) {
	e := newExtOverlapEnv(t, "EXTOV1")
	if st, out := e.externalRefund(t, e.f.tickets[0], 2500); st != http.StatusOK {
		t.Fatalf("external refund: %d %v", st, out)
	}
	body := fmt.Sprintf(`{"payment_intent_id":%q,"amount":5000,"currency":"EUR"}`, e.f.pay)
	st, out := e.pf.do(t, http.MethodPost, "/v1/refunds", e.key, body)
	if st != http.StatusConflict || prom0113Code(out) != "refund.amount_exceeds_refundable" {
		t.Fatalf("flat refund of the whole payment after a 2500 external refund: %d %v; want 409 refund.amount_exceeds_refundable", st, out)
	}
	// What is really left can still be refunded.
	body = fmt.Sprintf(`{"payment_intent_id":%q,"amount":2500,"currency":"EUR"}`, e.f.pay)
	if st, out := e.pf.do(t, http.MethodPost, "/v1/refunds", e.key, body); st != http.StatusCreated {
		t.Fatalf("flat refund of the rest: %d %v; want 201", st, out)
	}
}

// An external refund while arena's own refund of the payment is still with
// the provider (a call whose answer has not come back) is refused: the
// operator sorts that refund out first.
func TestExternalRefundOverlap_RefusedWhileAnArenaRefundIsInFlight(t *testing.T) {
	e := newExtOverlapEnv(t, "EXTOV2")
	ctx := context.Background()
	// A flat refund of the whole payment, sent, the provider has not answered.
	var inFlight uuid.UUID
	if err := e.srv.pgxPool.QueryRow(ctx, `
		INSERT INTO refunds (org_id, payment_intent_id, order_id, amount, currency, state, settlement, provider,
		                     provider_attempts, provider_attempted_at, first_attempted_at, approved_at)
		VALUES ($1, $2, $3, 5000, 'EUR', 'provider_pending', 'provider', 'stripe', 1, now(), now(), now())
		RETURNING id`, e.org, e.f.pay, e.f.order).Scan(&inFlight); err != nil {
		t.Fatal(err)
	}
	st, out := e.externalRefund(t, e.f.tickets[0], 2500)
	if st != http.StatusConflict || prom0113Code(out) != "refund.in_flight" {
		t.Fatalf("external refund over an in-flight arena refund: %d %v; want 409 refund.in_flight", st, out)
	}
	if d := extRefundDetails(out); d["refund_id"] != inFlight.String() {
		t.Fatalf("details = %v; want the in-flight refund named", d)
	}
	if s, _ := e.f.ticket(t, 0); s != "active" {
		t.Fatalf("ticket 0 = %s after a refused call; want active", s)
	}
	// A ticket refund that is only requested blocks too.
	if _, err := e.srv.pgxPool.Exec(ctx, `UPDATE refunds SET state = 'failed', failed_at = now() WHERE id = $1`, inFlight); err != nil {
		t.Fatal(err)
	}
	var requested uuid.UUID
	if err := e.srv.pgxPool.QueryRow(ctx, `
		INSERT INTO refunds (org_id, payment_intent_id, order_id, ticket_id, amount, currency, state, settlement)
		VALUES ($1, $2, $3, $4, 1000, 'EUR', 'requested', 'provider') RETURNING id`,
		e.org, e.f.pay, e.f.order, e.f.tickets[1]).Scan(&requested); err != nil {
		t.Fatal(err)
	}
	if st, out := e.externalRefund(t, e.f.tickets[1], 1500); st != http.StatusConflict || prom0113Code(out) != "refund.in_flight" {
		t.Fatalf("external refund over a requested refund of the ticket: %d %v; want 409 refund.in_flight", st, out)
	}
	// Once nothing is live, the external refund goes through.
	if st, out := e.externalRefund(t, e.f.tickets[0], 2500); st != http.StatusOK {
		t.Fatalf("external refund with nothing live: %d %v; want 200", st, out)
	}
}

// REFUND_TICKET over an arena refund that was never sent: the site's refund
// is booked and the ticket cancelled, and the arena refund is stopped in
// manual_review with an alert instead of also being sent.
func TestExternalRefundOverlap_GatewayRefundParksAnUnsentArenaRefund(t *testing.T) {
	e := newExtOverlapEnv(t, "EXTOV3")
	ctx := context.Background()
	var ticketRefund, paymentRefund, otherTicket uuid.UUID
	if err := e.srv.pgxPool.QueryRow(ctx, `
		INSERT INTO refunds (org_id, payment_intent_id, order_id, ticket_id, amount, currency, state, settlement, provider,
		                     cancel_ticket, approved_at)
		VALUES ($1, $2, $3, $4, 2500, 'EUR', 'provider_pending', 'provider', 'stripe', true, now()) RETURNING id`,
		e.org, e.f.pay, e.f.order, e.f.tickets[0]).Scan(&ticketRefund); err != nil {
		t.Fatal(err)
	}
	reason, by := "flat", "test"
	flat, err := gen.New(e.srv.pgxPool).InsertRefund(ctx, e.f.pay, e.org, 1000, "EUR", &reason, &by)
	if err != nil {
		t.Fatal(err)
	}
	paymentRefund = flat.ID
	// Another ticket's refund is not about this money and stays as it is.
	if err := e.srv.pgxPool.QueryRow(ctx, `
		INSERT INTO refunds (org_id, payment_intent_id, order_id, ticket_id, amount, currency, state, settlement)
		VALUES ($1, $2, $3, $4, 500, 'EUR', 'requested', 'provider') RETURNING id`,
		e.org, e.f.pay, e.f.order, e.f.tickets[1]).Scan(&otherTicket); err != nil {
		t.Fatal(err)
	}

	price := int64(2500)
	if _, err := e.srv.ticketsHandler().RefundTicketForGateway(ctx, htickets.GatewayRefundParams{
		TicketID: e.f.tickets[0], OrgID: e.org, Reason: "site refund", RefundPrice: &price, Actor: "gateway:1",
	}); err != nil {
		t.Fatalf("gateway refund: %v", err)
	}
	if s, link := e.f.ticket(t, 0); s != "cancelled" || link == nil {
		t.Fatalf("ticket 0 = %s link %v; want cancelled with the external refund", s, link)
	}
	for name, id := range map[string]uuid.UUID{"ticket refund": ticketRefund, "payment refund": paymentRefund} {
		state, code, alert := e.refundRow(t, id)
		if state != "manual_review" || code != "external_refund_overlap" || !alert {
			t.Fatalf("%s after the gateway refund: %s %q alert=%v; want manual_review external_refund_overlap with an alert", name, state, code, alert)
		}
	}
	if state, _, _ := e.refundRow(t, otherTicket); state != "requested" {
		t.Fatalf("the other ticket's refund = %s; want requested", state)
	}
}

// REFUND_TICKET may not book more than the ticket's price, less what was
// already refunded on it.
func TestExternalRefundOverlap_GatewayRefundPriceCappedAtTheTicket(t *testing.T) {
	e := newExtOverlapEnv(t, "EXTOV4")
	ctx := context.Background()
	over := int64(2501)
	_, err := e.srv.ticketsHandler().RefundTicketForGateway(ctx, htickets.GatewayRefundParams{
		TicketID: e.f.tickets[0], OrgID: e.org, Reason: "site refund", RefundPrice: &over, Actor: "gateway:1",
	})
	if !errors.Is(err, htickets.ErrGatewayRefundExceedsPrice) {
		t.Fatalf("refundPrice above the ticket price: err %v; want ErrGatewayRefundExceedsPrice", err)
	}
	if s, _ := e.f.ticket(t, 0); s != "active" {
		t.Fatalf("ticket 0 = %s after a refused refund; want active", s)
	}
	// An earlier partial refund of the ticket lowers the cap.
	if _, err := e.srv.pgxPool.Exec(ctx, `
		INSERT INTO refunds (org_id, payment_intent_id, order_id, ticket_id, amount, currency, state,
		                     settlement, provider, cancel_ticket, succeeded_at, provider_refund_id)
		VALUES ($1, $2, $3, $4, 1000, 'EUR', 'succeeded', 'provider', 'stripe', false, now(), $5)`,
		e.org, e.f.pay, e.f.order, e.f.tickets[0], "re_"+uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	rest := int64(1501)
	if _, err := e.srv.ticketsHandler().RefundTicketForGateway(ctx, htickets.GatewayRefundParams{
		TicketID: e.f.tickets[0], OrgID: e.org, Reason: "site refund", RefundPrice: &rest, Actor: "gateway:1",
	}); !errors.Is(err, htickets.ErrGatewayRefundExceedsPrice) {
		t.Fatalf("refundPrice above what is left: err %v; want ErrGatewayRefundExceedsPrice", err)
	}
	rest = 1500
	if _, err := e.srv.ticketsHandler().RefundTicketForGateway(ctx, htickets.GatewayRefundParams{
		TicketID: e.f.tickets[0], OrgID: e.org, Reason: "site refund", RefundPrice: &rest, Actor: "gateway:1",
	}); err != nil {
		t.Fatalf("refundPrice of exactly what is left: %v", err)
	}
}
