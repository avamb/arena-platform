// payment_review_park.go — money the provider reports in an order arena
// cannot pay automatically (money-checks audit 2026-12):
//
//   - D2: the payment was already refunded at the provider before its success
//     reached arena (refunds.TakeEarlyRefundTx found the remembered refund);
//   - D3: a paid event for a payment intent that an earlier event had already
//     failed (Stripe does not guarantee event order).
//
// Both park the payment intent, the checkout and the order in manual_review
// and issue nothing; the ops watchdog alerts on manual_review. A parked
// payment of these kinds is never released by a later paid event either:
// only an operator decides what happens to the money.
package hcheckout

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

const (
	// failureCodeRefundedBeforePayment: the provider refunded the payment
	// before arena processed its success (D2).
	failureCodeRefundedBeforePayment = "refunded_before_payment"
	// failureCodePaidAfterFailure: a paid event arrived for a payment intent
	// that was already failed (D3).
	failureCodePaidAfterFailure = "paid_after_failure"
)

// parkedUntilOperator reports whether a manual_review payment intent with
// this failure code must stay parked whatever the provider sends next.
func parkedUntilOperator(pi gen.PaymentIntentRow) bool {
	if pi.State != "manual_review" || pi.FailureCode == nil {
		return false
	}
	switch *pi.FailureCode {
	case failureCodeRefundedBeforePayment, failureCodePaidAfterFailure:
		return true
	}
	return false
}

// parkPaidCheckoutForReviewTx moves the checkout and its order to
// manual_review on the webhook's own transaction. A checkout that is already
// completed (another payment paid it) and an order that is already paid or
// refunded are left alone: only this payment is parked then. Any error is
// returned and the caller answers 500, so the provider redelivers — a paid
// order silently left pending is worse than a retried webhook.
func parkPaidCheckoutForReviewTx(ctx context.Context, tx pgx.Tx, csID uuid.UUID) error {
	if _, err := gen.New(tx).MarkCheckoutSessionManualReview(ctx, csID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("mark checkout session manual_review: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE orders SET status = 'manual_review', updated_at = now()
		WHERE checkout_session_id = $1
		  AND status NOT IN ('paid', 'partially_refunded', 'refunded', 'manual_review')`, csID); err != nil {
		return fmt.Errorf("mark order manual_review: %w", err)
	}
	return nil
}
