package shop

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// UndoPickupHandover corrects a pickup mark without changing the sale or
// restocking the order. The caller holds the payment and scoped order locks.
func (s *Service) UndoPickupHandover(ctx context.Context, tx pgx.Tx, orgID, id uuid.UUID, in StepInput) (bool, error) {
	if err := validateStepInput(StepHandedOver, &in); err != nil {
		return false, err
	}
	if in.Reason == "" {
		return false, invalid("shop.fulfillment_reason_required", "enter a reason to remove the pickup mark")
	}
	q := gen.New(tx)
	o, err := q.GetShopOrderForUpdate(ctx, id, orgID)
	if err != nil {
		return false, err
	}
	if o.DeliveryKind != DeliveryPickup || o.Source == OrderSourceShopify ||
		(o.Status != StatusShipped && o.Status != StatusPaid && o.Status != StatusPartiallyRefunded) {
		return false, errFulfillmentClosed(o)
	}
	if CurrentStep(o) != StepHandedOver {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `
UPDATE shop_orders
SET fulfillment_step = 'waiting', shipped_at = NULL,
    status = CASE WHEN status = 'shipped' THEN 'paid' ELSE status END,
    updated_at = now()
WHERE id = $1 AND org_id = $2`, id, orgID); err != nil {
		return false, err
	}
	o, err = q.GetShopOrder(ctx, id, orgID)
	if err != nil {
		return false, err
	}
	_, err = s.recordStep(ctx, tx, q, o, StepHandedOver, StepWaiting, in)
	return err == nil, err
}
