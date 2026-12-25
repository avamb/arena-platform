// issue_money_returned.go: ticket issuance of an order whose money went back
// before, or while, its tickets were being issued.
//
// Issuance runs after the payment, on a worker job that may be late or
// repeated. It takes the payment's refund lock, so a refund the provider
// accepted is either already visible here, or finds the finished tickets and
// cancels them itself.
//
//   - Nothing of the ticket money is left (or the order is cancelled): no
//     ticket is issued and the places go back on sale, once. Finally lost
//     disputes count with the refunds: the whole payment may have gone back
//     through both (refunds.MoneyGone). The order then keeps its status.
//   - A part went back and names no ticket: the tickets are issued as usual,
//     on review hold, and the order is partially_refunded.
package htickets

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

const (
	orderStatusCancelled = "cancelled"
	orderStatusRefunded  = "refunded"
	orderStatusPaid      = "paid"
	orderStatusPartially = "partially_refunded"

	// auditIssuanceVoided is written once per checkout whose issuance was
	// given up. The row is also the marker that its places were released.
	auditIssuanceVoided = refunds.AuditIssuanceVoided
)

// issuanceDecision says what issuance does with the checkout.
type issuanceDecision struct {
	// voidReason is set when no ticket may be issued.
	voidReason string
	// alreadyVoided: an earlier run gave the issuance up and released the
	// places. It stays given up even if that refund fails later: the places
	// may belong to another buyer by now.
	alreadyVoided bool
	// holdReason is set when the tickets are issued on review hold.
	holdReason string
	// reopenStatus is set when the order says refunded although its money is
	// not back (the refund failed or was reversed after it had been accepted):
	// the status the order gets with its tickets.
	reopenStatus string
}

// decideIssuanceTx reads the order and the payment's accepted refunds. The
// caller holds the refund lock of every payment in payments (more than one
// only for an old checkout that does not name its payment) and the issuance
// lock. Where arena took money, the money decides, never the order's
// "refunded": that status may come from a refund that failed later.
func decideIssuanceTx(ctx context.Context, tx pgx.Tx, checkoutID uuid.UUID, payments []uuid.UUID, order *gen.OrderRow, existing []gen.TicketRow) (issuanceDecision, error) {
	var d issuanceDecision
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM audit_events
		WHERE resource_type = 'checkout_session' AND resource_id = $1 AND action = $2)`,
		checkoutID.String(), auditIssuanceVoided).Scan(&d.alreadyVoided); err != nil {
		return d, fmt.Errorf("read issuance marker: %w", err)
	}
	if d.alreadyVoided {
		d.voidReason = "voided_before"
		return d, nil
	}
	// A payment that went back through a lost dispute, alone or with refunds,
	// pays for nothing any more; what the refunds left of the others decides.
	// Only money that is really back counts there: a refund still on its way
	// may fail, and a voided issuance is never undone. If it succeeds, its
	// settle cancels the tickets (refunds.QueueLossCheckTx). Money returned
	// outside arena names the order, not one of several payments, so then the
	// losses alone must cover each of them.
	paying := make([]uuid.UUID, 0, len(payments))
	for _, id := range payments {
		gone, err := refunds.MoneyGoneTx(ctx, tx, id)
		if err != nil {
			return d, fmt.Errorf("read lost disputes: %w", err)
		}
		if gone.Whole() && (len(payments) == 1 || gone.Lost >= gone.Paid) {
			continue
		}
		paying = append(paying, id)
	}
	money, err := refunds.CheckoutTicketMoneyTx(ctx, tx, paying)
	if err != nil {
		return d, fmt.Errorf("read returned money: %w", err)
	}
	refunded := order != nil && order.Status == orderStatusRefunded
	switch {
	case order != nil && order.Status == orderStatusCancelled:
		d.voidReason = "order_cancelled"
	case len(payments) > 0 && len(paying) == 0, money.AllReturned && len(paying) < len(payments):
		d.voidReason = "lost_dispute"
	case money.AllReturned:
		d.voidReason = "money_returned"
	case len(payments) == 0 && refunded:
		d.voidReason = "order_refunded"
	case len(money.Unallocated) > 0:
		d.holdReason = money.HoldReason() // moves the order itself
	case refunded:
		d.reopenStatus = orderStatusPaid
		if money.Any {
			d.reopenStatus = orderStatusPartially
		}
		for _, t := range existing {
			if t.Status != "active" {
				d.reopenStatus = orderStatusPartially
			}
		}
	}
	return d, nil
}

// reopenOrderTx takes an order out of "refunded" together with the tickets it
// gets after all. The caller holds the order row.
func (h *Handler) reopenOrderTx(ctx context.Context, tx pgx.Tx, order *gen.OrderRow, status string) error {
	if _, err := tx.Exec(ctx, `UPDATE orders SET status = $2, updated_at = now() WHERE id = $1 AND status = 'refunded'`,
		order.ID, status); err != nil {
		return fmt.Errorf("order status: %w", err)
	}
	h.logger.Warn("tickets: issued for an order marked refunded, its refund did not go through",
		slog.String("order_id", order.ID.String()), slog.String("order_status", status))
	return nil
}

// voidIssuanceTx gives the issuance up: it releases the places that have no
// ticket and writes the audit row, both once. missing is how many tickets were
// not issued, existing how many an interrupted earlier run left.
//
// Lock order: the reservation, the sessions row, the places, the ledger, as
// the conversion job takes them, so whichever of the two comes second sees
// what the first one did.
func (h *Handler) voidIssuanceTx(ctx context.Context, tx pgx.Tx, cs gen.CheckoutSessionRow, order *gen.OrderRow, reason string, existing, missing int) error {
	q := gen.New(tx)
	res, err := q.LockReservationForUpdate(ctx, cs.ReservationID)
	if err != nil {
		return fmt.Errorf("lock reservation: %w", err)
	}
	released := 0
	switch res.State {
	case "draft", "active":
		if existing > 0 {
			// Some places are sold with their tickets: only the conversion can
			// move the hold as a whole. The job retries after it.
			return errors.New("the hold of a partly issued order is not converted yet")
		}
		if released, err = releaseHeldPlacesTx(ctx, q, res); err != nil {
			return err
		}
	case "converted":
		if released, err = releaseSoldPlacesTx(ctx, tx, q, res, missing); err != nil {
			return err
		}
	default:
		// cancelled or expired: whoever closed the hold released its places.
	}
	if existing == 0 && (res.State == "draft" || res.State == "active" || res.State == "converted") {
		// A conversion job that comes later finds a closed hold.
		if _, err := q.UpdateReservationStateGuarded(ctx, res.ID, res.State, "cancelled"); err != nil {
			return fmt.Errorf("close reservation: %w", err)
		}
	}
	// Goods of the same cart that still wait for a payment nobody will make (an
	// order cancelled before its issuance) go back on the shelf. Goods a payment
	// was taken for are never touched here: their money goes back by a refund.
	if err := shop.CloseLinkedShopOrderTx(ctx, q, cs.ID, shop.StatusCancelled); err != nil {
		return fmt.Errorf("close the goods order: %w", err)
	}
	meta := map[string]any{
		"reason": reason, "reservation_id": res.ID.String(), "reservation_state": res.State,
		"places_released": released, "tickets_not_issued": missing, "tickets_existing": existing,
	}
	if order != nil {
		meta["order_id"], meta["org_id"] = order.ID.String(), order.OrgID.String()
	}
	if err := audit.NewPGWriter(nil).WriteTx(ctx, tx, audit.Event{
		OccurredAt: time.Now().UTC(), ActorType: "system", Action: auditIssuanceVoided,
		ResourceType: "checkout_session", ResourceID: cs.ID.String(), Metadata: meta,
	}); err != nil {
		return fmt.Errorf("audit: %w", err)
	}
	h.logger.Warn("tickets: nothing issued, the order's money went back or the order is cancelled",
		slog.String("checkout_session_id", cs.ID.String()), slog.String("reason", reason),
		slog.Int("places_released", released), slog.Int("tickets_not_issued", missing))
	return nil
}

// releaseHeldPlacesTx releases a hold that was not converted, returning the
// capacity in the scope it was taken (hcheckout.releaseHoldCapacityTx, which
// this package cannot import).
func releaseHeldPlacesTx(ctx context.Context, q *gen.Queries, res gen.ReservationRow) (int, error) {
	seats, err := q.ListReservationSeats(ctx, res.ID)
	if err != nil {
		return 0, fmt.Errorf("list held places: %w", err)
	}
	version, err := q.IncrementSessionSeatStatusVersion(ctx, res.SessionID)
	if err != nil {
		return 0, fmt.Errorf("lock session: %w", err)
	}
	released := int32(0)
	for _, s := range seats {
		if _, err := q.ReleaseSessionSeat(ctx, s.ID, res.ID, version); errors.Is(err, pgx.ErrNoRows) {
			continue // not held by this reservation any more
		} else if err != nil {
			return 0, fmt.Errorf("release place %s: %w", s.SeatKey, err)
		}
		released++
	}
	if len(seats) > 0 {
		if err := q.DeleteReservationSeats(ctx, res.ID); err != nil {
			return 0, fmt.Errorf("unlink held places: %w", err)
		}
	}
	if released > 0 {
		if _, err := q.ReleaseCapacity(ctx, res.SessionID, nil, released); err != nil {
			return 0, fmt.Errorf("release capacity: %w", err)
		}
		return int(released), nil
	}
	lines, err := q.ListReservationGAItems(ctx, res.ID)
	if err != nil {
		return 0, fmt.Errorf("list held lines: %w", err)
	}
	for _, l := range lines {
		tier := l.TierID
		if _, err := q.ReleaseCapacity(ctx, res.SessionID, &tier, l.Quantity); err != nil {
			return 0, fmt.Errorf("release capacity: %w", err)
		}
		released += l.Quantity
	}
	if len(lines) > 0 {
		return int(released), nil
	}
	if _, err := q.ReleaseCapacity(ctx, res.SessionID, res.TierID, res.Quantity); err != nil {
		return 0, fmt.Errorf("release capacity: %w", err)
	}
	return int(res.Quantity), nil
}

// releaseSoldPlacesTx releases the sold places of a converted reservation
// that no active ticket stands on. A place an invitation took from the
// organizer's blocked ones goes back there (order_items.seat_origin).
func releaseSoldPlacesTx(ctx context.Context, tx pgx.Tx, q *gen.Queries, res gen.ReservationRow, missing int) (int, error) {
	version, err := q.IncrementSessionSeatStatusVersion(ctx, res.SessionID)
	if err != nil {
		return 0, fmt.Errorf("lock session: %w", err)
	}
	tag, err := tx.Exec(ctx, `UPDATE session_seats ss
		SET status = CASE WHEN EXISTS (SELECT 1 FROM order_items oi JOIN orders o ON o.id = oi.order_id
		                                WHERE oi.session_seat_id = ss.id AND o.reservation_id = $2
		                                  AND oi.seat_origin = 'unavailable')
		                  THEN 'unavailable' ELSE 'available' END,
		    reservation_id = NULL, status_version = $3, updated_at = now()
		WHERE ss.session_id = $1 AND ss.reservation_id = $2 AND ss.status = 'sold'
		  AND NOT EXISTS (SELECT 1 FROM tickets t
		                   WHERE t.session_id = ss.session_id AND t.seat_key = ss.seat_key AND t.status = 'active')`,
		res.SessionID, res.ID, version)
	if err != nil {
		return 0, fmt.Errorf("release sold places: %w", err)
	}
	n := int32(tag.RowsAffected()) //nolint:gosec // bounded by the order's places
	if n > 0 {
		if _, err := q.RestoreSoldCapacity(ctx, res.SessionID, nil, n); err != nil {
			return 0, fmt.Errorf("restore capacity: %w", err)
		}
		return int(n), nil
	}
	seats, err := q.ListReservationSeats(ctx, res.ID)
	if err != nil {
		return 0, fmt.Errorf("list sold places: %w", err)
	}
	if len(seats) > 0 {
		return 0, nil // the places were released before
	}
	// A reservation without place rows: only the ledger knows about it.
	places := int32(missing) //nolint:gosec // bounded by the order's places
	if _, err := q.RestoreSoldCapacity(ctx, res.SessionID, res.TierID, places); err != nil {
		return 0, fmt.Errorf("restore capacity: %w", err)
	}
	return missing, nil
}

// holdIssuedTicketsTx puts the tickets of an order that lost a part of its
// money on review hold and moves the order to partially_refunded. The caller
// holds the order row.
func holdIssuedTicketsTx(ctx context.Context, tx pgx.Tx, q *gen.Queries, checkoutID uuid.UUID, order *gen.OrderRow, reason string) error {
	if _, err := q.SetTicketsReviewHoldByCheckoutSession(ctx, checkoutID, reason); err != nil {
		return fmt.Errorf("review hold: %w", err)
	}
	if order == nil {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE orders SET status = 'partially_refunded', updated_at = now()
		WHERE id = $1 AND status IN ('paid', 'refunded')`, order.ID)
	if err != nil {
		return fmt.Errorf("order status: %w", err)
	}
	return nil
}
