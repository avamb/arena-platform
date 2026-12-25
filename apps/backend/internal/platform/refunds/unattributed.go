package refunds

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// unattributedLiveSQL is countsAgainstBudgetSQL for a refunds row aliased r,
// plus the live-state filter (budget_predicate_test.go keeps the two equal).
const unattributedLiveSQL = `r.state NOT IN ('failed', 'rejected')
		     AND NOT (r.state = 'manual_review' AND r.provider_attempts = 0 AND r.provider_refund_id IS NULL AND r.provider IS NOT NULL)
		     AND NOT (r.state = 'manual_review' AND COALESCE(r.failure_code, '') IN ('` + failureReversedAfterSuccess + `', '` + failureFailedAfterAcceptance + `'))`

// UnattributedForTicket is the money already returned on the payment the
// ticket was sold with by live refunds that name neither a ticket nor a shop
// order (a partial dashboard refund or a flat refund of the payment). It is what a
// review hold was put there for (money of a payment that did not complete the
// checkout never holds a ticket and is not counted): lifting the hold without deciding which
// ticket it covers lets the ticket be refunded in full on top of it.
func UnattributedForTicket(ctx context.Context, q pgx.Tx, ticketID uuid.UUID) (int64, string, error) {
	var (
		amount   int64
		currency string
	)
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(r.amount), 0)::bigint, COALESCE(MAX(pi.currency), '')
		FROM tickets t
		JOIN payment_intents pi ON pi.checkout_session_id = t.checkout_session_id AND NOT `+paidByAnotherSQL("pi")+`
		LEFT JOIN refunds r ON r.payment_intent_id = pi.id AND r.ticket_id IS NULL AND r.shop_order_id IS NULL AND r.cancelled_ticket_id IS NULL
		     AND `+unattributedLiveSQL+`
		WHERE t.id = $1`, ticketID).Scan(&amount, &currency)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", nil
	}
	return amount, currency, err
}
