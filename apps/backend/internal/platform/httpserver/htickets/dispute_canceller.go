// dispute_canceller.go: how a finally lost payment dispute cancels a ticket
// (disputes/tickets_after_loss.go): the same cancellation transaction an
// operator runs, with refund_mode none and no refund row.
package htickets

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// disputeActor names the principal in the cancellation audit row.
const disputeActor = "payment_dispute"

// DisputeCanceller returns the disputes.CancelTicketFunc backed by
// CancelTicketInTx. A ticket that is no longer active answers
// refunds.ErrTicketNotActive.
func (h *Handler) DisputeCanceller() func(ctx context.Context, tx pgx.Tx, ticketID uuid.UUID, reason string) error {
	return func(ctx context.Context, tx pgx.Tx, ticketID uuid.UUID, reason string) error {
		_, cErr := h.CancelTicketInTx(ctx, tx, CancelTicketParams{
			TicketID: ticketID, Reason: reason, RefundMode: RefundModeNone,
			ActorType: "system", ActorLabel: disputeActor,
		})
		if cErr == nil {
			return nil
		}
		if cErr.Code == "ticket.not_active" {
			return errors.Join(refunds.ErrTicketNotActive, cErr)
		}
		return cErr
	}
}
