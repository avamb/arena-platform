// checkout_tickets_email.go — tickets_email of the order status: the masked
// address the buyer's ticket letter goes to, so the thank-you page can say
// "we sent the tickets to a•••@gmail.com" only when that is true.
package hfeed

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/emailaddr"
)

// checkoutTicketsEmail is the tickets_email of a PAID order: the masked buyer
// address when every active ticket of the checkout (at least one) has a
// delivery job that is queued or sent to that address, else nil. A failed,
// disabled or skipped job, a job to another address (one-time resend), a
// suppressed delivery and tickets that are not issued yet all answer nil, and
// so does a read error (best effort: the status itself still renders).
//
// The recipient is resolved as the delivery worker does it: the job's own
// address, else the ticket holder's. The full address never leaves here.
func (h *Handler) checkoutTicketsEmail(ctx context.Context, checkoutSessionID uuid.UUID, buyerEmail *string) *string {
	if h.checkoutQueries == nil || buyerEmail == nil {
		return nil
	}
	masked := emailaddr.Mask(*buyerEmail)
	if masked == "" {
		return nil
	}
	// COALESCE inside bool_and: a ticket without a job gives NULL, which
	// bool_and would otherwise ignore.
	var onItsWay bool
	err := h.checkoutQueries.DB().QueryRow(ctx, `
		SELECT COALESCE(bool_and(COALESCE(
		           dj.status IN ('pending', 'processing', 'sent')
		           AND lower(btrim(COALESCE(NULLIF(btrim(dj.recipient_email), ''), t.holder_email))) = lower(btrim($2::text)),
		           false)), false)
		FROM   tickets t
		LEFT   JOIN delivery_jobs dj ON dj.ticket_id = t.id
		WHERE  t.checkout_session_id = $1 AND t.status = 'active'`,
		checkoutSessionID, *buyerEmail).Scan(&onItsWay)
	if err != nil {
		h.logger.Warn("public_checkout_status: ticket letter lookup failed",
			slog.String("checkout_session_id", checkoutSessionID.String()),
			slog.String("error", err.Error()),
		)
		return nil
	}
	if !onItsWay {
		return nil
	}
	return &masked
}
