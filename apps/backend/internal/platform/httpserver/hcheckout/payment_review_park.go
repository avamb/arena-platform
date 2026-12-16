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
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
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
	case shopsub.FailureRefundedBeforeConfirm:
		// AllPay reported the payment paid AND already refunded (status 3/4)
		// before arena confirmed it (spec 73 §4.4). A redelivered "paid"
		// must not turn that money into a succeeded payment; an operator
		// reconciles what went back.
		return true
	}
	return false
}

// parkPaidCheckoutForReviewTx moves the checkout and its order to
// manual_review on the webhook's own transaction. The checkout goes through
// MarkCheckoutSessionManualReview (a completed, abandoned or expired one is
// left alone), the order through ordering.ParkForManualReview, which writes
// the order_events row and moves only a pending_payment order: a paid,
// refunded, cancelled or expired order keeps its status, and the payment
// intent's own manual_review (with the ops watchdog alert on it) carries the
// case. Any other error is returned and the caller answers 500, so the
// provider redelivers — a paid order silently left pending is worse than a
// retried webhook.
func parkPaidCheckoutForReviewTx(ctx context.Context, tx pgx.Tx, csID uuid.UUID, reason string) error {
	q := gen.New(tx)
	if _, err := q.MarkCheckoutSessionManualReview(ctx, csID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("mark checkout session manual_review: %w", err)
	}
	ord, err := q.GetOrderByCheckoutSession(ctx, csID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("order lookup: %w", err)
	}
	_, err = ordering.ParkForManualReview(ctx, q, ordering.ReviewInput{
		OrderID: ord.ID, OrgID: ord.OrgID, Actor: ordering.ActorSystem, Reason: reason,
	})
	if err != nil && !errors.Is(err, ordering.ErrInvalidTransition) {
		return fmt.Errorf("park order for review: %w", err)
	}
	return nil
}
