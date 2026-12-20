// payment_refunds.go — arena's refunds of many payments, one by one, for a job
// that compares them with the provider's own list of refunds (AllPay's
// gettransactions, internal/platform/allpayreconcile). Read-only, and without
// the payment lock: the caller only informs an operator and looks again on its
// next pass, so it must never hold a refund up.
package refunds

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PaymentRefund is one refund that moved money of a payment, or may have.
type PaymentRefund struct {
	PaymentID uuid.UUID
	RefundID  uuid.UUID
	Amount    int64
	Currency  string
	// Dashboard: arena learned of the refund from the provider's dashboard
	// (origin provider_dashboard); it did not make it.
	Dashboard bool
	// Unsettled: the provider call is in flight or ended without a clear
	// answer, so the money may or may not have moved.
	Unsettled bool
	// At is when the refund succeeded, else when the provider was last
	// called, else when it was created.
	At time.Time
}

// paymentRefundsSQL follows the rules of providerKnownTx. A missing
// provider_status makes notSentSQL NULL, hence IS NOT TRUE: an unclear refund
// must stay in the list.
const paymentRefundsSQL = `
	SELECT payment_intent_id, id, amount, currency, origin = 'provider_dashboard',
	       provider IS NOT NULL AND origin <> 'provider_dashboard' AND (
	          (provider_refund_id IS NULL AND provider_attempts > 0 AND state IN ('provider_pending', 'manual_review'))
	       OR (provider_refund_id IS NOT NULL AND state = 'manual_review' AND provider_status IS DISTINCT FROM 'succeeded')),
	       COALESCE(succeeded_at, provider_attempted_at, created_at)
	FROM refunds
	WHERE payment_intent_id = ANY($1) AND settlement = 'provider'
	  AND state NOT IN ('failed', 'rejected') AND ` + countsAgainstBudgetSQL + ` AND NOT ` + legacyParkedSQL + `
	  AND (` + reachedProviderSQL + ` OR origin = 'provider_dashboard') AND ` + notSentSQL + ` IS NOT TRUE
	UNION ALL
	SELECT xp.id, x.id, x.amount, x.currency, false, false, COALESCE(x.succeeded_at, x.created_at)
	FROM refunds x
	JOIN orders xo ON xo.id = x.order_id
	JOIN payment_intents xp ON xp.checkout_session_id = xo.checkout_session_id AND xp.org_id = xo.org_id
	WHERE xp.id = ANY($1) AND x.settlement = 'external' AND x.state NOT IN ('failed', 'rejected')`

// ListPaymentRefunds lists the refunds of the payments that moved money or may
// have: settled ones, ones without a clear answer, dashboard refunds, and the
// external refunds of the payment's order. Left out: failed and rejected
// refunds, refunds not sent yet, and refunds the provider's module refused
// before sending anything (notSent, see DashboardRecordOptions.NotSentCodes).
func ListPaymentRefunds(ctx context.Context, pool *pgxpool.Pool, paymentIDs []uuid.UUID, notSent []string) ([]PaymentRefund, error) {
	rows, err := pool.Query(ctx, paymentRefundsSQL, paymentIDs, codes(notSent))
	if err != nil {
		return nil, fmt.Errorf("refunds: list the refunds of payments: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (PaymentRefund, error) {
		var r PaymentRefund
		err := row.Scan(&r.PaymentID, &r.RefundID, &r.Amount, &r.Currency, &r.Dashboard, &r.Unsettled, &r.At)
		return r, err
	})
	if err != nil {
		return nil, fmt.Errorf("refunds: list the refunds of payments: %w", err)
	}
	return out, nil
}
