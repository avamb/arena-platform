package disputes

// tickets_stay_cancelled.go: a loss that is corrected later (lost, then won or
// withdrawn) after the order's tickets were cancelled, or after their issuance
// was given up. The places may belong to other buyers by now, so nothing
// brings the tickets back by itself: the dispute's card names them and the
// operator is told once. Nothing is said while the whole payment is back with
// the buyer all the same (another lost dispute, refunds): no ticket is owed.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// noticeStayCancelled is the payment_dispute_notices key of the one message.
const noticeStayCancelled = "tickets_stay_cancelled"

// reasonLostEvent is the reason in the order event of a cancelled ticket and
// in the audit row of an issuance that was given up.
const reasonLostEvent = refunds.TicketLostReason

// StayCancelled are the tickets an order lacks because of a loss that is
// corrected. They must be issued by hand.
type StayCancelled struct {
	// Cancelled tickets existed.
	Cancelled int
	// NotIssued tickets were never made: the money was gone before.
	NotIssued int
}

// Any reports whether a ticket is missing.
func (c StayCancelled) Any() bool { return c.Cancelled > 0 || c.NotIssued > 0 }

// correctedSQL is true for a dispute row aliased d whose loss was seen by this
// rule and that is not lost any more.
const correctedSQL = `(NOT ` + refunds.FinalLossSQL + ` AND EXISTS (SELECT 1 FROM payment_dispute_events m
	WHERE m.dispute_id = d.id AND m.provider_event_id = '` + refunds.FinalLossMark + `'))`

// missingTicketsSQL answers (cancelled, not issued) for the order of the
// dispute row aliased d.
const missingTicketsSQL = `WITH o AS (
		SELECT o.id, o.checkout_session_id FROM orders o WHERE o.org_id = d.org_id
		  AND (o.id = d.order_id OR o.checkout_session_id = (SELECT pi.checkout_session_id FROM payment_intents pi WHERE pi.id = d.payment_intent_id)))
	SELECT (SELECT count(DISTINCT oe.payload->>'ticket_id') FROM o JOIN order_events oe ON oe.order_id = o.id
	          AND oe.type = '` + orderEventTicketCancelled + `' AND oe.payload->>'reason' = '` + reasonLostEvent + `') AS cancelled,
	       (SELECT COALESCE(SUM((a.metadata->>'tickets_not_issued')::int), 0) FROM o JOIN audit_events a
	          ON a.resource_type = 'checkout_session' AND a.resource_id = o.checkout_session_id::text
	          AND a.action = '` + refunds.AuditIssuanceVoided + `' AND a.metadata->>'reason' = '` + reasonLostEvent + `') AS not_issued`

// TicketsStayCancelled tells which tickets of the dispute's order are missing
// although its loss was corrected.
func (s *Service) TicketsStayCancelled(ctx context.Context, orgID, id uuid.UUID) (StayCancelled, error) {
	var c StayCancelled
	err := s.db.QueryRow(ctx, `SELECT x.cancelled, x.not_issued FROM payment_disputes d
		CROSS JOIN LATERAL (`+missingTicketsSQL+`) x
		WHERE d.id = $1 AND d.org_id = $2 AND `+correctedSQL, id, orgID).Scan(&c.Cancelled, &c.NotIssued)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !c.Any()) {
		return StayCancelled{}, nil
	}
	if err != nil {
		return c, err
	}
	if back, err := s.paymentIsBack(ctx, id); err != nil || back {
		return StayCancelled{}, err
	}
	return c, nil
}

// paymentIsBack reports whether nothing of the dispute's payment is left now.
func (s *Service) paymentIsBack(ctx context.Context, id uuid.UUID) (bool, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	d, err := getDisputeAnyOrg(ctx, tx, id, false)
	if err != nil {
		return false, err
	}
	pay, err := disputedPaymentTx(ctx, tx, d)
	if err != nil || pay == nil {
		return false, err
	}
	gone, err := refunds.MoneyGoneTx(ctx, tx, *pay)
	return gone.AllBack(), err
}

// tellStayCancelled sends the operator one message per order that lacks
// tickets because of a corrected loss.
func (s *Service) tellStayCancelled(ctx context.Context, n Notifier) error {
	if n.Ops == nil {
		return nil
	}
	rows, err := s.db.Query(ctx, `SELECT d.id, d.order_id, d.payment_intent_id, d.outcome, x.cancelled, x.not_issued
		FROM payment_disputes d CROSS JOIN LATERAL (`+missingTicketsSQL+`) x
		WHERE d.outcome IN ('won', 'withdrawn') AND `+correctedSQL+`
		  AND NOT EXISTS (SELECT 1 FROM payment_dispute_notices y WHERE y.dispute_id = d.id AND y.notice_key = $1)
		  AND x.cancelled + x.not_issued > 0
		ORDER BY d.id`, noticeStayCancelled)
	if err != nil {
		return err
	}
	type corrected struct {
		id             uuid.UUID
		order, payment *uuid.UUID
		outcome        string
		StayCancelled
	}
	var list []corrected
	for rows.Next() {
		var c corrected
		if err := rows.Scan(&c.id, &c.order, &c.payment, &c.outcome, &c.Cancelled, &c.NotIssued); err != nil {
			rows.Close()
			return err
		}
		list = append(list, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	told := map[uuid.UUID]bool{}
	for _, c := range list {
		back, err := s.paymentIsBack(ctx, c.id)
		if err != nil {
			return err
		}
		if back {
			continue // asked again in the next pass: that may change too
		}
		claimed, err := s.claimNotice(ctx, c.id, noticeStayCancelled)
		if err != nil {
			return err
		}
		subject := c.order
		if subject == nil {
			subject = c.payment
		}
		if !claimed || (subject != nil && told[*subject]) {
			continue // two disputes of one order: one message
		}
		order := "-"
		if subject != nil {
			told[*subject] = true
		}
		if c.order != nil {
			order = c.order.String()
		}
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err = n.Ops.Send(sctx, stayCancelledText(c.id, c.outcome, order, c.StayCancelled))
		cancel()
		if err != nil {
			s.logger.Warn("dispute watch: the notice about cancelled tickets failed",
				slog.String("dispute_id", c.id.String()), slog.String("error", err.Error()))
		}
	}
	return nil
}

func stayCancelledText(id uuid.UUID, outcome, order string, c StayCancelled) string {
	text := fmt.Sprintf("Dispute %s was lost and is now %s.", id, outcome)
	if c.Cancelled > 0 {
		text += fmt.Sprintf(" Its loss had cancelled %d ticket(s) of order %s. They stay cancelled and their places may be sold.", c.Cancelled, order)
	}
	if c.NotIssued > 0 {
		text += fmt.Sprintf(" Because of its loss %d ticket(s) of order %s were never issued, and their places went back on sale.", c.NotIssued, order)
	}
	return text + " If the buyer keeps the purchase, issue the tickets again by hand."
}
