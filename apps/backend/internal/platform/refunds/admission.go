package refunds

import (
	"context"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// AdmissionPending runs in a fresh statement after the scanner locks the ticket.
// The provider claim takes the same lock before recording its first attempt.
// Match whole-payment refunds to the checkout owner just as blockScannedAtClaim does.
func AdmissionPending(ctx context.Context, db gen.DBTX, ticketID uuid.UUID) (bool, error) {
	var pending bool
	err := db.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM tickets t
 JOIN payment_intents pi ON pi.checkout_session_id = t.checkout_session_id
 JOIN refunds r ON r.payment_intent_id = pi.id
 WHERE t.id = $1 AND r.shop_order_id IS NULL
 AND (r.state IN ('provider_pending','manual_review') OR (r.state='succeeded' AND r.cancel_ticket))
 AND (r.provider_attempts > 0 OR r.provider_refund_id IS NOT NULL)
 AND `+refundIgnoresScanSQL+` IS NOT TRUE
 AND (COALESCE(r.ticket_id,r.cancelled_ticket_id) = t.id
      OR (COALESCE(r.ticket_id,r.cancelled_ticket_id) IS NULL AND NOT `+paidByAnotherSQL("pi")+`))
 )`, ticketID).Scan(&pending)
	return pending, err
}
