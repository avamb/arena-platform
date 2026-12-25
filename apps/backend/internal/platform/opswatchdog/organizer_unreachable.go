package opswatchdog

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
)

const (
	fpOrganizerUnreachable = "organizer_unreachable"
	// organizerUnreachableMaxAge ends an alert nobody acted on.
	organizerUnreachableMaxAge = 30 * 24 * time.Hour
)

// checkOrganizerUnreachable: a payment arrived after its date was cancelled,
// the organizer has to decide on the refund, and no owner has an e-mail
// address or a linked Telegram (adminnotify, late_payments.organizer_notice).
// The alert ends when a refund of the order is made. The order number only,
// never the buyer.
func (r *runner) checkOrganizerUnreachable(ctx context.Context) error {
	rows, err := r.pool.Query(ctx, `
		SELECT lp.payment_intent_id::text, o.system_id, org.name, lp.amount, lp.currency
		  FROM late_payments lp
		  JOIN orders o          ON o.id = lp.order_id
		  JOIN organizations org ON org.id = lp.org_id
		 WHERE lp.outcome = $1 AND lp.organizer_notice = 'unreachable'
		   AND o.status = 'paid' AND lp.created_at > $2
		 ORDER BY lp.created_at DESC
		 LIMIT $3`, latepayment.OutcomeOrganizerDecides, r.clk.Now().Add(-organizerUnreachableMaxAge), checkRowLimit)
	if err != nil {
		return fmt.Errorf("organizer_unreachable: query: %w", err)
	}
	current, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (AlertInput, error) {
		var id, org, currency string
		var order, amount int64
		if err := row.Scan(&id, &order, &org, &amount, &currency); err != nil {
			return AlertInput{}, err
		}
		return AlertInput{
			Fingerprint: fpOrganizerUnreachable + ":" + id,
			Severity:    "critical",
			Title:       "payment for a cancelled date, and the organizer cannot be reached",
			Details: map[string]any{
				"org": org, "order": fmt.Sprintf("%d", order), "amount": opsalert.FormatMinorUnits(amount, currency),
				"action": "contact the organizer: no owner has an e-mail address or a linked Telegram; the refund is their decision",
			},
		}, nil
	})
	if err != nil {
		return fmt.Errorf("organizer_unreachable: read: %w", err)
	}
	return r.engine.Sync(ctx, fpOrganizerUnreachable, current, nil)
}
