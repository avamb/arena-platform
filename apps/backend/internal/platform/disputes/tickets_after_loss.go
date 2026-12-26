package disputes

// tickets_after_loss.go: what a finally lost dispute means for the tickets.
//
// When finally lost disputes, alone or together with the refunds whose money
// went back, cover the whole payment of an order, the buyer has all the money
// and the order's tickets must stop admitting (refunds.MoneyGone). When only a
// part went back, the organizer decides and nothing is cancelled.
//
// The transition is noticed in the transaction that writes the outcome (a
// provider event, the organizer's "accept", an outcome recorded by platform
// staff). It is marked in the journal and only a job is queued there: a
// failing cancellation never loses the outcome. A refund that succeeds after a
// marked loss queues the same job (refunds.QueueLossCheckTx). A dispute that
// was lost before this rule has no mark and starts nothing.
//
// The cancellation is not a refund: no refunds row is written and no provider
// is called. The order keeps its status, exactly as after a cancellation with
// refund_mode none: the sale happened and arena returned nothing. What
// happened is in the order's events, the dispute's journal and the audit.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// JobTicketsAfterLoss cancels the tickets of an order whose whole payment went
// back, at least a part of it in a finally lost dispute.
const JobTicketsAfterLoss = refunds.JobTicketsAfterLoss

// CancelTicketFunc cancels one ticket on the caller's transaction, without any
// refund. A ticket that is not active any more is refunds.ErrTicketNotActive.
type CancelTicketFunc func(ctx context.Context, tx pgx.Tx, ticketID uuid.UUID, reason string) error

const (
	lossJobAttempts = 5
	// lossSpacedTries failures are repeated by a new job with a growing pause
	// (up to an hour); after them the job fails for good and the ops watchdog
	// reports it.
	lossSpacedTries = 12

	reasonLostDispute = "the payment was returned to the buyer by the bank (lost dispute)"

	// orderEventTicketCancelled is the order_events type of one ticket
	// cancelled here.
	orderEventTicketCancelled = "ticket_cancelled"
)

type lossJob struct {
	DisputeID string `json:"dispute_id"`
	Try       int    `json:"try,omitempty"`
}

// queueLossTx marks the loss in the journal and queues JobTicketsAfterLoss
// when the dispute has just become finally lost: wasLost is what refunds.DisputeFinallyLostTx said before the
// change, under the dispute's row lock.
func queueLossTx(ctx context.Context, tx pgx.Tx, d Dispute, wasLost bool) error {
	if wasLost {
		return nil
	}
	lost, err := refunds.DisputeFinallyLostTx(ctx, tx, d.ID)
	if err != nil || !lost {
		return err
	}
	if _, err := insertEvent(ctx, tx, d, "note", refunds.FinalLossMark, "", Actor{Label: "system"}, map[string]any{"final_loss": true}); err != nil {
		return err
	}
	_, err = worker.EnqueueInTx(ctx, tx, JobTicketsAfterLoss, lossJob{DisputeID: d.ID.String()}, lossJobAttempts)
	return err
}

// TicketsAfterLossHandler is the worker handler of JobTicketsAfterLoss.
func (s *Service) TicketsAfterLossHandler() func(ctx context.Context, payload []byte) error {
	return func(ctx context.Context, payload []byte) error {
		var j lossJob
		if err := json.Unmarshal(payload, &j); err != nil {
			return fmt.Errorf("disputes: bad payload: %w", err)
		}
		id, err := uuid.Parse(j.DisputeID)
		if err != nil {
			return fmt.Errorf("disputes: bad dispute id %q: %w", j.DisputeID, err)
		}
		_, err = s.CancelTicketsAfterLoss(ctx, id)
		if err == nil || j.Try >= lossSpacedTries {
			return err
		}
		pause := min(time.Minute<<j.Try, time.Hour)
		if _, qerr := s.db.Exec(ctx, `INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
			VALUES ($1, jsonb_build_object('dispute_id', $2::text, 'try', $3::int), $4, 'pending', now() + make_interval(secs => $5))`,
			JobTicketsAfterLoss, j.DisputeID, j.Try+1, lossJobAttempts, pause.Seconds()); qerr != nil {
			return errors.Join(err, qerr)
		}
		s.logger.Error("disputes: cancelling the tickets of a lost dispute failed; it is repeated",
			slog.String("dispute_id", j.DisputeID), slog.Int("try", j.Try), slog.String("error", err.Error()))
		return nil
	}
}

// Results of CancelTicketsAfterLoss (LossResult.Decision, also in the journal).
const (
	// LossCancelled: the whole payment went back; what could be cancelled is.
	LossCancelled = "cancelled"
	// LossPartial: only a part of the payment went back; the tickets stay.
	LossPartial = "kept_partial_loss"
	// LossOtherPayment: the payment did not buy the order's tickets, or
	// another payment may still pay for them.
	LossOtherPayment = "kept_other_payment"
	// LossNoOrder: the payment paid for no tickets (a shop order, a renewal, an
	// order paid after its date was cancelled).
	LossNoOrder = "no_ticket_order"
	// LossNotFinal: the dispute is not lost any more; nothing is journaled.
	LossNotFinal = "not_final"
)

// LossResult says what one run did.
type LossResult struct {
	Decision string
	// Cancelled are the tickets this run cancelled.
	Cancelled []uuid.UUID
	// Scanned tickets were used at the gate: they stay valid, on review hold.
	Scanned []uuid.UUID
	// LeftToRefund tickets are being cancelled by a refund the provider has
	// already accepted.
	LeftToRefund []uuid.UUID
}

// CancelTicketsAfterLoss applies a final loss to the order's tickets in one
// transaction. Lock order: the payment, the order (shared), the sessions, the
// tickets, then what the cancellation itself takes. Each ticket has its own
// savepoint: one that cannot be cancelled does not hold the others back, and
// an error is returned so that the run is repeated for it. A repeated run
// changes nothing.
func (s *Service) CancelTicketsAfterLoss(ctx context.Context, disputeID uuid.UUID) (LossResult, error) {
	d, err := getDisputeAnyOrg(ctx, s.db, disputeID, false)
	if errors.Is(err, ErrNotFound) {
		return LossResult{Decision: LossNotFinal}, nil
	}
	if err != nil {
		return LossResult{}, err
	}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return LossResult{}, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	res, failed, err := s.applyLossTx(ctx, tx, d)
	if err != nil {
		return LossResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return LossResult{}, err
	}
	return res, failed
}

// applyLossTx is the body of CancelTicketsAfterLoss. failed joins the errors
// of tickets that could not be cancelled; the rest is still to be committed.
func (s *Service) applyLossTx(ctx context.Context, tx pgx.Tx, d Dispute) (res LossResult, failed, err error) {
	payID, err := disputedPaymentTx(ctx, tx, d)
	if err != nil {
		return res, nil, err
	}
	if payID == nil {
		res.Decision = LossNoOrder
		return res, nil, s.journalLossTx(ctx, tx, d, nil, res, nil)
	}
	if err := refunds.LockPayment(ctx, tx, *payID); err != nil {
		return res, nil, err
	}
	// Under the lock the outcome is read again: it may have been corrected.
	if final, err := refunds.DisputeFinallyLostTx(ctx, tx, d.ID); err != nil || !final {
		res.Decision = LossNotFinal
		return res, nil, err
	}
	gone, err := refunds.MoneyGoneTx(ctx, tx, *payID)
	if err != nil {
		return res, nil, err
	}
	meta := map[string]any{"payment_intent_id": payID.String(), "lost_minor": gone.Lost, "refunded_minor": gone.Refunded, "payment_minor": gone.Paid}
	other, err := refunds.PaidByAnotherPaymentTx(ctx, tx, *payID)
	if err != nil {
		return res, nil, err
	}
	var checkoutID, orderID *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT pi.checkout_session_id, o.id FROM payment_intents pi
		LEFT JOIN orders o ON o.checkout_session_id = pi.checkout_session_id AND o.org_id = pi.org_id
		WHERE pi.id = $1`, *payID).Scan(&checkoutID, &orderID); err != nil {
		return res, nil, err
	}
	// An old checkout that names none of its several payments: another one may
	// still pay for the tickets, so a person decides.
	var payers []uuid.UUID
	if checkoutID != nil {
		if payers, err = refunds.PaidCheckoutPaymentsTx(ctx, tx, *checkoutID); err != nil {
			return res, nil, err
		}
	}
	// Paid after its date was cancelled: no ticket exists or is owed.
	unissued := false
	if orderID != nil {
		if unissued, err = refunds.IsUnissuedOrder(ctx, tx, *orderID); err != nil {
			return res, nil, err
		}
	}
	switch {
	case checkoutID == nil || unissued:
		res.Decision = LossNoOrder
	case other || len(payers) > 1:
		res.Decision = LossOtherPayment
	case !gone.Whole():
		res.Decision = LossPartial
	default:
		res.Decision = LossCancelled
		if failed, err = s.cancelOrderTicketsTx(ctx, tx, d, *checkoutID, orderID, &res); err != nil {
			return res, nil, err
		}
	}
	if failed != nil {
		return res, failed, nil // journaled by the run that finishes the order
	}
	return res, nil, s.journalLossTx(ctx, tx, d, orderID, res, meta)
}

// disputedPaymentTx is the payment the dispute is about. A hand-entered
// dispute names an order; its payment is the one that paid that order.
func disputedPaymentTx(ctx context.Context, tx pgx.Tx, d Dispute) (*uuid.UUID, error) {
	if d.Channel != ChannelManual || d.OrderID == nil {
		return d.PaymentIntentID, nil
	}
	var checkoutID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT checkout_session_id FROM orders WHERE id = $1`, *d.OrderID).Scan(&checkoutID); err != nil {
		return nil, err
	}
	pay, err := refunds.CompletingPaymentTx(ctx, tx, checkoutID)
	if err != nil || pay != nil {
		return pay, err
	}
	return d.PaymentIntentID, nil
}

// cancelOrderTicketsTx cancels the active tickets of the checkout. failed
// joins the tickets that could not be cancelled, err ends the transaction.
func (s *Service) cancelOrderTicketsTx(ctx context.Context, tx pgx.Tx, d Dispute, checkoutID uuid.UUID, orderID *uuid.UUID, res *LossResult) (failed, err error) {
	if s.cancelTicket == nil {
		return nil, errors.New("disputes: no ticket canceller is wired")
	}
	if orderID != nil {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM orders WHERE id = $1 FOR KEY SHARE`, *orderID); err != nil {
			return nil, err
		}
	}
	if err := refunds.LockCheckoutTicketsTx(ctx, tx, checkoutID); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT t.id, EXISTS (SELECT 1 FROM refunds r WHERE r.ticket_id = t.id AND r.cancel_ticket
			AND (r.state = 'succeeded' OR (r.state = 'provider_pending' AND r.provider_refund_id IS NOT NULL)))
		FROM tickets t WHERE t.checkout_session_id = $1 AND t.status = 'active' ORDER BY t.id`, checkoutID)
	if err != nil {
		return nil, err
	}
	type active struct {
		ID        uuid.UUID
		Refunding bool
	}
	tickets, err := pgx.CollectRows(rows, pgx.RowToStructByPos[active])
	if err != nil {
		return nil, err
	}
	for _, t := range tickets {
		if t.Refunding {
			res.LeftToRefund = append(res.LeftToRefund, t.ID)
			continue
		}
		scanned, err := refunds.TicketScannedTx(ctx, tx, t.ID)
		if err != nil {
			return nil, err
		}
		if scanned {
			if err := s.holdUsedTicketTx(ctx, tx, d, t.ID); err != nil {
				return nil, err
			}
			res.Scanned = append(res.Scanned, t.ID)
			continue
		}
		cancelled, cerr := s.cancelLostTicketTx(ctx, tx, d, orderID, t.ID)
		if cerr != nil {
			if ctx.Err() != nil {
				return nil, cerr
			}
			s.logger.Error("disputes: a ticket of a lost dispute could not be cancelled",
				slog.String("dispute_id", d.ID.String()), slog.String("ticket_id", t.ID.String()), slog.String("error", cerr.Error()))
			failed = errors.Join(failed, fmt.Errorf("ticket %s: %w", t.ID, cerr))
			continue
		}
		if cancelled {
			res.Cancelled = append(res.Cancelled, t.ID)
		}
	}
	return failed, nil
}

// holdUsedTicketTx puts a ticket that was used at the gate on review hold, as a
// refund of the whole payment does. Once per ticket: the journal remembers it,
// so a repeated run never brings back a hold that a person took off.
func (s *Service) holdUsedTicketTx(ctx context.Context, tx pgx.Tx, d Dispute, ticketID uuid.UUID) error {
	mark := "arena.used_ticket." + ticketID.String()
	var before bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_dispute_events e JOIN payment_disputes o ON o.id = e.dispute_id
		WHERE o.org_id = $1 AND e.provider_event_id = $2 AND (o.id = $3 OR o.payment_intent_id = $4 OR o.order_id = $5))`,
		d.OrgID, mark, d.ID, d.PaymentIntentID, d.OrderID).Scan(&before); err != nil || before {
		return err
	}
	// A hold that is there already keeps its older reason.
	var held bool
	if err := tx.QueryRow(ctx, `SELECT review_hold FROM tickets WHERE id = $1`, ticketID).Scan(&held); err != nil {
		return err
	}
	if !held {
		if _, err := refunds.HoldUsedTicketsTx(ctx, tx, []uuid.UUID{ticketID},
			refunds.UsedTicketHoldReason("by the bank, lost dispute "+d.ID.String())); err != nil {
			return err
		}
	}
	if _, err := insertEvent(ctx, tx, d, "note", mark, "", Actor{Label: "system"},
		map[string]any{"used_ticket_kept": ticketID.String()}); err != nil {
		return err
	}
	s.logger.Error("disputes: THE MONEY OF A USED TICKET WAS RETURNED; it was not cancelled and waits for review",
		slog.String("event", "refund_of_used_ticket"), slog.String("dispute_id", d.ID.String()), slog.String("ticket_id", ticketID.String()))
	return nil
}

// cancelLostTicketTx cancels one ticket and writes the order's event in a
// savepoint of its own.
func (s *Service) cancelLostTicketTx(ctx context.Context, tx pgx.Tx, d Dispute, orderID *uuid.UUID, ticketID uuid.UUID) (bool, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = sp.Rollback(context.WithoutCancel(ctx)) }()
	if err := s.cancelTicket(ctx, sp, ticketID, reasonLostDispute); errors.Is(err, refunds.ErrTicketNotActive) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if orderID != nil {
		if _, err := sp.Exec(ctx, `INSERT INTO order_events (order_id, type, actor, payload)
			VALUES ($1, $2, 'system', jsonb_build_object('ticket_id', $3::text, 'dispute_id', $4::text,
			        'refund_mode', 'none', 'reason', $5::text))`,
			*orderID, orderEventTicketCancelled, ticketID.String(), d.ID.String(), reasonLostEvent); err != nil {
			return false, err
		}
	}
	return true, sp.Commit(ctx)
}

// journalLossTx writes what was decided into the dispute's journal and the
// audit, once per decision. Goods paid with the same payment are named only:
// whether they were handed over is the organizer's to settle.
func (s *Service) journalLossTx(ctx context.Context, tx pgx.Tx, d Dispute, orderID *uuid.UUID, res LossResult, meta map[string]any) error {
	payload := map[string]any{"tickets_after_loss": res.Decision}
	for k, v := range meta {
		payload[k] = v
	}
	if res.Decision == LossCancelled {
		// An earlier, unfinished run may have cancelled some of them.
		cancelled := idStrings(res.Cancelled)
		if orderID != nil {
			rows, err := tx.Query(ctx, `SELECT payload->>'ticket_id' FROM order_events
				WHERE order_id = $1 AND type = $2 AND payload->>'dispute_id' = $3 ORDER BY created_at, id`,
				*orderID, orderEventTicketCancelled, d.ID.String())
			if err != nil {
				return err
			}
			if cancelled, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
				return err
			}
		}
		payload["cancelled"] = cancelled
		payload["kept_scanned"] = idStrings(res.Scanned)
		payload["left_to_refund"] = idStrings(res.LeftToRefund)
	}
	if payID, ok := meta["payment_intent_id"]; ok {
		rows, err := tx.Query(ctx, `SELECT number FROM shop_orders WHERE payment_intent_id = $1 ORDER BY number`, payID)
		if err != nil {
			return err
		}
		goods, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		if len(goods) > 0 {
			payload["shop_orders_unchanged"] = goods
		}
	}
	first, err := insertEvent(ctx, tx, d, "note", "arena.tickets_after_loss."+res.Decision, "", Actor{Label: "system"}, payload)
	if err != nil || !first {
		return err
	}
	return audit.NewPGWriter(nil).WriteTx(ctx, tx, audit.Event{
		OccurredAt: time.Now().UTC(), ActorType: "system", Action: "v1.dispute.tickets_after_loss",
		ResourceType: "payment_dispute", ResourceID: d.ID.String(), Metadata: payload,
	})
}

func idStrings(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}
