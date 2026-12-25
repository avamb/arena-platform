// settle.go — what follows a refund the provider ACCEPTED: the ticket is
// cancelled (never before, owner decision 2026-09-20), the order moves to
// refunded / partially_refunded, and v1.ticket.refunded goes out once the
// money actually settled. Every step is idempotent and runs after the
// outcome is committed, so a crash in between only delays it: when every
// step is done the refund is stamped settled_at, and refund.sweep's repair
// pass finishes any accepted refund that is not.
package refunds

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// settle runs the after-acceptance steps.
func (e *Engine) settle(ctx context.Context, r Refund, pay Payment) {
	e.finish(ctx, ctx, r, pay)
}

// settleUntil is settle whose cancellation loop also stops starting new
// cancellations once stop is done. The drive path records an answer on a
// context detached from its caller (so an acceptance is never lost); the
// loop must still notice the caller going away — a worker shutting down
// — and leave the rest to the sweep's repair (fifth review, LOW b).
func (e *Engine) settleUntil(ctx, stop context.Context, r Refund, pay Payment) {
	e.finish(ctx, stop, r, pay)
}

// Settlement timings (fourth review, M-a).
const (
	// ticketCancelTimeout bounds ONE ticket cancellation, on a context of
	// its own: a slow or expiring caller context must not cut a
	// cancellation off half-way (third review, H1). The loop itself stops
	// starting new cancellations once the caller's context is done; the
	// sweep's repair finishes the rest.
	ticketCancelTimeout = 10 * time.Second
	// settleWriteTimeout bounds the order projection, the publish and the
	// settled_at stamp together, on a context of their own: they must not
	// fail because the cancellations used up the caller's deadline.
	settleWriteTimeout = 10 * time.Second
)

// finish runs every after-acceptance step of r and reports whether all of
// them are done; only then is the refund stamped settled_at, so that the
// sweep's repair (repairWhere) picks up whatever is left — a ticket still
// active, an order not projected, a publish not claimed.
// stop, besides ctx, ends the starting of new ticket cancellations.
func (e *Engine) finish(ctx, stop context.Context, r Refund, pay Payment) bool {
	if !r.Accepted() {
		return true
	}
	cancelled, ok := e.cancelTickets(ctx, stop, r, pay)
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleWriteTimeout)
	defer cancel()
	// A referral cashback (spec 52) moves money back without refunding a
	// ticket: the order keeps its status and no site hears "refunded".
	cashback := r.Origin == OriginReferralCashback
	if cashback {
		// A shop order is the exception: its status also depends on the
		// cashback (ordinary refunds + cashback may have returned the whole
		// payment), so the shop projection runs. A ticket order is left alone.
		if r.OrderID == nil && pay.CheckoutSessionID == nil && !e.projectPaymentOnly(wctx, r, pay) {
			ok = false
		}
	} else if !e.projectOrder(wctx, r, pay) {
		ok = false
	}
	// v1.ticket.refunded only once every due cancellation went through:
	// otherwise the repair publishes it when it finishes the cancellation,
	// so a site never hears "refunded" for a ticket that still admits, and
	// never hears it twice.
	if ok && !cashback && r.State == StateSucceeded && !e.publish(wctx, r, pay, cancelled) {
		ok = false
	}
	if ok {
		ok = e.markSettled(wctx, r)
	}
	if ok {
		e.queueBuyerNotice(wctx, r)
	}
	return ok
}

// markSettled stamps settled_at — only while the row is still in the state
// finish acted on: a pending refund the lookup moved to succeeded meanwhile
// (which clears settled_at) still owes its publish.
func (e *Engine) markSettled(ctx context.Context, r Refund) bool {
	if err := e.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE refunds SET settled_at = now()
			WHERE id = $1 AND state = $2 AND settled_at IS NULL`, r.ID, r.State)
		if err != nil || tag.RowsAffected() == 0 || r.State != StateSucceeded || r.Origin == OriginReferralCashback {
			return err
		}
		// The money went back: with a lost dispute it may be the whole payment.
		return QueueLossCheckTx(ctx, tx, r.PaymentIntentID)
	}); err != nil {
		e.logger.Error("refunds: marking the refund settled failed; the sweep repair retries it", "refund_id", r.ID.String(), "error", err.Error())
		return false
	}
	return true
}

// scopeTicket is one ticket a refund covers.
type scopeTicket struct {
	id     uuid.UUID
	price  int64
	active bool
	// cancel: this refund is the one that cancels the ticket.
	cancel bool
}

// refundScope lists the tickets a refund covers (third review, H1/M4;
// fourth review, H-1). It is the ONE place that decides it: the sweep's
// repair selects by settled_at, never by its own copy of these rules.
//   - a ticket-level refund covers its ticket; it cancels it when
//     cancel_ticket is set. A money-only refund of a ticket whose
//     cancellation ANOTHER live refund owns covers nothing (that refund
//     speaks for the ticket);
//   - a refund written by the ticket-cancel route (fromTicketCancel, its
//     cancelled_ticket_id marker) covers that ticket when the ticket links
//     back to it through tickets.refund_id OR carries no link at all (the
//     route writes the link best-effort, a failed write must not silence
//     the refund; a ticket linked to ANOTHER refund is that refund's), and cancels nothing (fifth
//     review, M-4): the operator cancelled its ticket before the refund existed,
//     and its amount — even the whole payment — is that ticket's money;
//   - an order-level refund (no ticket, the flat POST /v1/refunds) of the
//     WHOLE payment covers every ticket of the order that it cancelled
//     already (tickets.refund_id) plus every active ticket no other live
//     refund owns — the set stays the same however many times it is
//     settled, so a cancellation that failed half-way is finished later;
//   - so does the partial order-level refund that completes the return of the
//     whole ticket money together with the refunds before it;
//   - any other partial order-level refund covers nothing (its tickets were put on
//     review hold when the provider accepted it), and so does any order-level
//     refund of a payment that did not complete the checkout (PaidByAnother).
func (e *Engine) refundScope(ctx context.Context, r Refund, pay Payment) ([]scopeTicket, error) {
	var out []scopeTicket
	err := e.inTx(ctx, func(tx pgx.Tx) error {
		var (
			rows pgx.Rows
			err  error
		)
		whole := r.Amount >= pay.TicketAmount()
		if !whole && r.speaksForTheOrder(pay) {
			if whole, err = completesTicketMoneyTx(ctx, tx, r, pay); err != nil {
				return err
			}
		}
		switch {
		case r.ShopOrderID != nil:
			return nil // a shop-order refund returns goods money and covers no ticket
		case r.TicketID != nil:
			rows, err = tx.Query(ctx, `SELECT t.id, COALESCE(oi.total, 0)::bigint, t.status = 'active', $2::boolean
				FROM tickets t LEFT JOIN order_items oi ON oi.ticket_id = t.id
				WHERE t.id = $1 AND ($2::boolean OR NOT EXISTS (
					SELECT 1 FROM refunds o WHERE o.ticket_id = t.id AND o.id <> $3
					  AND o.cancel_ticket AND o.state NOT IN ('failed', 'rejected')))`,
				*r.TicketID, r.CancelTicket, r.ID)
		case r.fromTicketCancel():
			rows, err = tx.Query(ctx, `SELECT t.id, COALESCE(oi.total, 0)::bigint, t.status = 'active', false
				FROM tickets t LEFT JOIN order_items oi ON oi.ticket_id = t.id
				WHERE t.id = $2 AND (t.refund_id = $1 OR t.refund_id IS NULL)`, r.ID, *r.CancelledTicketID)
		case pay.CheckoutSessionID != nil && !pay.PaidByAnother && whole:
			rows, err = tx.Query(ctx, `SELECT t.id, COALESCE(oi.total, 0)::bigint, t.status = 'active', true
				FROM tickets t LEFT JOIN order_items oi ON oi.ticket_id = t.id
				WHERE t.checkout_session_id = $1
				  AND (t.refund_id = $2 OR (t.status = 'active' AND t.refund_id IS NULL AND NOT EXISTS (
				       SELECT 1 FROM refunds o WHERE o.ticket_id = t.id AND o.id <> $2
				         AND o.cancel_ticket AND o.state NOT IN ('failed', 'rejected'))))
				ORDER BY t.ordinal, t.id`, *pay.CheckoutSessionID, r.ID)
		default:
			return nil
		}
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t scopeTicket
			if err := rows.Scan(&t.id, &t.price, &t.active, &t.cancel); err != nil {
				return err
			}
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, err
}

// cancelTickets cancels every active ticket of the refund's scope that it
// is due to cancel, each on its own deadline, and returns the ids of the
// whole scope. It starts no new cancellation once ctx is done (a big order
// must not hold the caller far past its deadline, fourth review M-a). ok is
// false when a due cancellation failed or was not started; the refund then
// stays unsettled and the sweep's repair finishes it.
func (e *Engine) cancelTickets(ctx, stop context.Context, r Refund, pay Payment) (ids []string, ok bool) {
	scope, err := e.refundScope(ctx, r, pay)
	if err != nil {
		e.logger.Error("refunds: listing the refund's tickets failed", "refund_id", r.ID.String(), "error", err.Error())
		return nil, false
	}
	ids = make([]string, 0, len(scope))
	ok = true
	for _, t := range scope {
		ids = append(ids, t.id.String())
		if !t.cancel || !t.active {
			continue
		}
		if ctx.Err() != nil || stop.Err() != nil {
			ok = false
			continue
		}
		amount := t.price
		if r.TicketID != nil {
			amount = r.Amount
		}
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ticketCancelTimeout)
		done := e.cancelOne(tctx, CancelRequest{TicketID: t.id, RefundID: r.ID, Amount: amount, Reason: deref(r.Reason)})
		cancel()
		if !done {
			ok = false
		}
	}
	if ok && len(ids) > 0 && r.Amount < pay.TicketAmount() && r.speaksForTheOrder(pay) {
		// Two partial refunds accepted together may both see the whole money
		// returned: each ticket is announced by the one that cancelled it.
		if scope, err = e.refundScope(ctx, r, pay); err != nil {
			return nil, false
		}
		ids = ids[:0]
		for _, t := range scope {
			ids = append(ids, t.id.String())
		}
	}
	return ids, ok
}

// speaksForTheOrder: a refund of ticket money that names no ticket and goes
// back through the payment that bought the order.
func (r Refund) speaksForTheOrder(pay Payment) bool {
	return r.TicketID == nil && r.ShopOrderID == nil && !r.fromTicketCancel() && r.Origin != OriginReferralCashback &&
		pay.CheckoutSessionID != nil && !pay.PaidByAnother
}

// completesTicketMoneyTx reports whether the accepted refund r and the other
// accepted refunds of the payment return the whole ticket money together: the
// remaining tickets then end as they do after one full refund.
func completesTicketMoneyTx(ctx context.Context, tx pgx.Tx, r Refund, pay Payment) (bool, error) {
	if !r.Accepted() || pay.ID == uuid.Nil {
		return false, nil
	}
	returned, err := TicketMoneyReturnedTx(ctx, tx, pay.ID)
	return returned.AllReturned, err
}

// cancelOne reports whether the ticket is cancelled now (already cancelled
// counts).
func (e *Engine) cancelOne(ctx context.Context, req CancelRequest) bool {
	if e.cancelTicket == nil {
		e.logger.Warn("refunds: no ticket canceller wired; the sweep repair will cancel the ticket",
			"refund_id", req.RefundID.String(), "ticket_id", req.TicketID.String())
		return false
	}
	if err := e.cancelTicket(ctx, req); err != nil && !errors.Is(err, ErrTicketNotActive) {
		e.logger.Error("refunds: ticket cancellation after an accepted refund failed; the sweep repair retries it",
			"refund_id", req.RefundID.String(), "ticket_id", req.TicketID.String(), "error", err.Error())
		return false
	}
	return true
}

// projectOrder moves the order to refunded (no active ticket left) or
// partially_refunded, and appends one order_events row per refund. A flat
// refund names no order; its payment's checkout session does. It reports
// whether the projection is in place (true when there is no order).
func (e *Engine) projectOrder(ctx context.Context, r Refund, pay Payment) bool {
	if r.ShopOrderID == nil && r.OrderID == nil && pay.CheckoutSessionID == nil {
		return e.projectPaymentOnly(ctx, r, pay)
	}
	err := e.inTx(ctx, func(tx pgx.Tx) error {
		if r.ShopOrderID != nil && pay.ID != uuid.Nil {
			if err := LockPayment(ctx, tx, pay.ID); err != nil {
				return err
			}
		}
		return e.ProjectOrderTx(ctx, tx, r, pay)
	})
	if err != nil {
		e.logger.Error("refunds: order projection failed; the sweep repair retries it", "refund_id", r.ID.String(), "error", err.Error())
		return false
	}
	return true
}

// projectPaymentOnly runs Options.ProjectPayment for a payment that is
// neither a ticket order nor a checkout (a shop order).
func (e *Engine) projectPaymentOnly(ctx context.Context, r Refund, pay Payment) bool {
	if e.projectPayment == nil || pay.ID == uuid.Nil {
		return true
	}
	err := e.inTx(ctx, func(tx pgx.Tx) error { return e.projectPayment(ctx, tx, pay.ID) })
	if err != nil {
		e.logger.Error("refunds: payment projection failed; the sweep repair retries it", "refund_id", r.ID.String(), "error", err.Error())
		return false
	}
	return true
}

// ProjectOrderTx updates the order affected by the refund on the caller's
// transaction. The caller holds the payment lock for a shop-order refund.
func (e *Engine) ProjectOrderTx(ctx context.Context, tx pgx.Tx, r Refund, pay Payment) error {
	if r.ShopOrderID != nil {
		if e.projectPayment == nil || pay.ID == uuid.Nil {
			return nil
		}
		return e.projectPayment(ctx, tx, pay.ID)
	}
	if r.OrderID == nil && pay.CheckoutSessionID == nil {
		return nil
	}
	if pay.PaidByAnother && r.TicketID == nil && !r.fromTicketCancel() {
		return nil // this payment did not buy the order
	}
	orderID := r.OrderID
	if orderID == nil {
		var id uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id FROM orders WHERE checkout_session_id = $1`, *pay.CheckoutSessionID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		orderID = &id
	}
	// The status is recomputed on EVERY settle, even when this refund's
	// event is already written: a settle cut short by its deadline
	// projects while a ticket of its scope is still active, and only a
	// later repair cancels it (fifth review, M-3). Only the event is
	// written once; the order row lock serializes two settles of the
	// same refund (a request and a repair) between check and insert.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM orders WHERE id = $1 FOR UPDATE`, *orderID); err != nil {
		return err
	}
	// A checkout without any ticket is not issued yet: "no active ticket left"
	// says nothing about it, only the money returned does.
	unissued := false
	if pay.ID != uuid.Nil {
		var noTickets bool
		if err := tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM tickets t
			JOIN orders o ON o.checkout_session_id = t.checkout_session_id WHERE o.id = $1)`, *orderID).Scan(&noTickets); err != nil {
			return err
		}
		if noTickets {
			returned, err := TicketMoneyReturnedTx(ctx, tx, pay.ID)
			if err != nil {
				return err
			}
			unissued = !returned.AllReturned
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE orders o
		SET status = CASE WHEN $2::boolean OR EXISTS (SELECT 1 FROM tickets t
		                                WHERE t.checkout_session_id = o.checkout_session_id AND t.status = 'active')
		                  THEN 'partially_refunded' ELSE 'refunded' END,
		    updated_at = now()
		WHERE o.id = $1 AND o.status IN ('paid', 'partially_refunded')`, *orderID, unissued); err != nil {
		return err
	}
	var already bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM order_events
		WHERE order_id = $1 AND type IN ('ticket_refunded', 'refunded') AND payload->>'refund_id' = $2)`,
		*orderID, r.ID.String()).Scan(&already); err != nil {
		return err
	}
	if already {
		return nil
	}
	kind := "refunded"
	payload := map[string]any{"refund_id": r.ID.String(), "amount": r.Amount, "currency": r.Currency,
		"provider_refund_id": deref(r.ProviderRefundID), "refund_mode": "automatic"}
	if deref(r.RequestedBy) == "provider_dashboard" {
		payload["refund_mode"] = "provider_dashboard"
	}
	switch {
	case r.TicketID != nil:
		kind = "ticket_refunded"
		payload["ticket_id"] = r.TicketID.String()
	case r.fromTicketCancel():
		// The ticket-cancel route's refund speaks for one ticket too.
		kind = "ticket_refunded"
		payload["ticket_id"] = r.CancelledTicketID.String()
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO order_events (order_id, type, actor, payload) VALUES ($1, $2, 'system', $3)`,
		*orderID, kind, raw)
	return err
}

// publish emits v1.ticket.refunded for the refund EXACTLY ONCE: it claims
// refunds.refunded_published_at, so two settles (a request and a sweep
// repair, or two sweep chains) can never both publish. With AppendRefunded
// the claim and the outbox rows are one transaction: a failure leaves the
// claim unset and the sweep repair retries. The older PublishRefunded path
// commits the claim before the outbox write; a crash between the two loses
// that one publish (spec 36 §14). It reports whether the publish is done
// (claimed now or before, or nothing to send).
func (e *Engine) publish(ctx context.Context, r Refund, pay Payment, ticketIDs []string) bool {
	if (e.publishRefunded == nil && e.appendRefunded == nil) || len(ticketIDs) == 0 {
		return true
	}
	cs := ""
	if pay.CheckoutSessionID != nil {
		cs = pay.CheckoutSessionID.String()
	}
	if e.appendRefunded != nil {
		if err := e.inTx(ctx, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE refunds SET refunded_published_at = now()
				WHERE id = $1 AND refunded_published_at IS NULL`, r.ID)
			if err != nil || tag.RowsAffected() != 1 {
				return err
			}
			return e.appendRefunded(ctx, tx, ticketIDs, cs, r.ID.String(), r.Currency, r.Amount)
		}); err != nil {
			e.logger.Error("refunds: writing the refunded events failed; the sweep repair retries it", "refund_id", r.ID.String(), "error", err.Error())
			return false
		}
		return true
	}
	claimed := false
	if err := e.inTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE refunds SET refunded_published_at = now()
			WHERE id = $1 AND refunded_published_at IS NULL`, r.ID)
		claimed = err == nil && tag.RowsAffected() == 1
		return err
	}); err != nil {
		e.logger.Error("refunds: claiming the refunded publish failed; the sweep repair retries it", "refund_id", r.ID.String(), "error", err.Error())
		return false
	}
	if !claimed {
		return true
	}
	e.publishRefunded(ctx, ticketIDs, cs, r.ID.String(), r.Currency, r.Amount)
	return true
}
