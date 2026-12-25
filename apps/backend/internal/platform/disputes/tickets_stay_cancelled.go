package disputes

// tickets_stay_cancelled.go: a loss that is corrected later (lost, then won or
// withdrawn) after the order's tickets were cancelled. Their places may belong
// to other buyers by now, so nothing brings the tickets back by itself: the
// dispute's card names them and the operator is told once.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// noticeStayCancelled is the payment_dispute_notices key of the one message.
const noticeStayCancelled = "tickets_stay_cancelled"

// reasonLostEvent is the reason in the order event of a cancelled ticket.
const reasonLostEvent = "lost_dispute"

// stayCancelledSQL counts the tickets that a loss cancelled on the order of
// the dispute row aliased d, 0 while d is lost or when its loss was never
// marked.
const stayCancelledSQL = `(SELECT count(DISTINCT oe.payload->>'ticket_id') FROM orders o
	JOIN order_events oe ON oe.order_id = o.id AND oe.type = '` + orderEventTicketCancelled + `' AND oe.payload->>'reason' = '` + reasonLostEvent + `'
	WHERE o.org_id = d.org_id AND NOT ` + refunds.FinalLossSQL + `
	  AND (o.id = d.order_id OR o.checkout_session_id = (SELECT pi.checkout_session_id FROM payment_intents pi WHERE pi.id = d.payment_intent_id))
	  AND EXISTS (SELECT 1 FROM payment_dispute_events m WHERE m.dispute_id = d.id AND m.provider_event_id = '` + refunds.FinalLossMark + `'))`

// TicketsStayCancelled is the number of tickets of the dispute's order that a
// loss cancelled although the dispute is not lost any more. They must be
// issued again by hand.
func (s *Service) TicketsStayCancelled(ctx context.Context, orgID, id uuid.UUID) (int, error) {
	var n int
	err := s.db.QueryRow(ctx, `SELECT `+stayCancelledSQL+` FROM payment_disputes d WHERE d.id = $1 AND d.org_id = $2`, id, orgID).Scan(&n)
	return n, err
}

// tellStayCancelled sends the operator one message per corrected loss whose
// tickets are gone.
func (s *Service) tellStayCancelled(ctx context.Context, n Notifier) error {
	if n.Ops == nil {
		return nil
	}
	rows, err := s.db.Query(ctx, `SELECT * FROM (
			SELECT d.id, d.order_id, COALESCE(d.outcome, d.state), `+stayCancelledSQL+` AS tickets
			FROM payment_disputes d
			WHERE d.outcome IN ('won', 'withdrawn')
			  AND NOT EXISTS (SELECT 1 FROM payment_dispute_notices x WHERE x.dispute_id = d.id AND x.notice_key = $1)) c
		WHERE c.tickets > 0`, noticeStayCancelled)
	if err != nil {
		return err
	}
	type corrected struct {
		id      uuid.UUID
		order   *uuid.UUID
		outcome string
		tickets int
	}
	var list []corrected
	for rows.Next() {
		var c corrected
		if err := rows.Scan(&c.id, &c.order, &c.outcome, &c.tickets); err != nil {
			rows.Close()
			return err
		}
		list = append(list, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range list {
		claimed, err := s.claimNotice(ctx, c.id, noticeStayCancelled)
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		order := "-"
		if c.order != nil {
			order = c.order.String()
		}
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err = n.Ops.Send(sctx, fmt.Sprintf("Dispute %s was lost and is now %s, but its loss had cancelled %d ticket(s) of order %s. "+
			"They stay cancelled and their places may be sold. If the buyer keeps the purchase, issue the tickets again by hand.",
			c.id, c.outcome, c.tickets, order))
		cancel()
		if err != nil {
			s.logger.Warn("dispute watch: the notice about cancelled tickets failed",
				slog.String("dispute_id", c.id.String()), slog.String("error", err.Error()))
		}
	}
	return nil
}
