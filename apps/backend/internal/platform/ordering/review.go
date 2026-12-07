package ordering

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// StatusManualReview is an order parked for an operator: money arrived that
// arena cannot settle on its own (money-checks 2026-12).
const StatusManualReview = "manual_review"

// EventManualReview records the move into manual_review and why.
const EventManualReview = "manual_review"

// ReviewInput describes a park of one order for an operator.
type ReviewInput struct {
	OrderID uuid.UUID
	OrgID   uuid.UUID
	Actor   string
	// Reason is the payment's failure_code (refunded_before_payment,
	// paid_after_failure), written into the event payload.
	Reason string
}

// ParkForManualReview moves a pending_payment order to manual_review and
// appends the manual_review event. Replaying it on an order already in
// manual_review returns it unchanged with no second event. Any other status
// is ErrInvalidTransition: a paid, refunded, cancelled or expired order is
// not moved (the payment and the checkout carry the review instead).
func ParkForManualReview(ctx context.Context, q LifecycleStore, in ReviewInput) (gen.OrderRow, error) {
	current, err := q.GetOrderByID(ctx, in.OrderID, in.OrgID)
	if err != nil {
		return gen.OrderRow{}, fmt.Errorf("ordering: load order: %w", err)
	}
	if current.Status == StatusManualReview {
		return current, nil
	}
	if current.Status != StatusPendingPayment {
		return gen.OrderRow{}, fmt.Errorf("%w: %s → %s", ErrInvalidTransition, current.Status, StatusManualReview)
	}
	updated, err := q.UpdateOrderStatus(ctx, in.OrderID, in.OrgID, StatusManualReview, nil, nil)
	if err != nil {
		return gen.OrderRow{}, fmt.Errorf("ordering: park order for review: %w", err)
	}
	if _, err := q.InsertOrderEvent(ctx, updated.ID, EventManualReview, actorOrSystem(in.Actor),
		marshalPayload(map[string]any{"reason": in.Reason})); err != nil {
		return gen.OrderRow{}, fmt.Errorf("ordering: insert manual_review event: %w", err)
	}
	return updated, nil
}
