package hcheckout

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

var (
	errNotLinkedPurchase      = errors.New("not a linked purchase")
	errLinkedDecisionConflict = errors.New("linked purchase cannot be settled in its current state")
)

func (h *Handler) transitionLinkedPurchase(ctx context.Context, id uuid.UUID, outcome string) (gen.PaymentIntentRow, bool, error) {
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return gen.PaymentIntentRow{}, false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	actor, _ := auth.ActorFromContext(ctx)
	operatorID, _ := uuid.Parse(actor.ID)
	pi, changed, err := h.DecideLinkedPurchaseTx(ctx, tx, id, outcome, operatorID)
	if err != nil || !changed {
		return pi, false, err
	}
	return pi, true, tx.Commit(ctx)
}

// DecideLinkedPurchaseTx settles a reviewed cart on the caller's transaction.
// The caller must roll back on error. A replay returns changed=false.
func (h *Handler) DecideLinkedPurchaseTx(ctx context.Context, tx pgx.Tx, intentID uuid.UUID, outcome string, operatorID uuid.UUID) (gen.PaymentIntentRow, bool, error) {
	q := gen.New(tx)
	pi, err := q.GetPaymentIntentByIDForUpdate(ctx, intentID)
	if err != nil {
		return pi, false, err
	}
	if outcome != "succeeded" && outcome != "failed" {
		return pi, false, errLinkedDecisionConflict
	}
	if pi.CheckoutSessionID == nil {
		return pi, false, errNotLinkedPurchase
	}
	eventType := "operator.linked." + outcome
	if pi.State == outcome {
		var decided bool
		err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_intent_events WHERE payment_intent_id=$1 AND event_type=$2)`, pi.ID, eventType).Scan(&decided)
		if err == nil && !decided {
			err = errNotLinkedPurchase
		}
		return pi, false, err
	}
	if pi.State != "manual_review" {
		return pi, false, errLinkedDecisionConflict
	}
	// Free items also reserve stock. Detect them even if the shop service is offline.
	if pi.ShopAmount == 0 {
		var linked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM shop_orders o JOIN shop_order_items i ON i.order_id=o.id
 WHERE o.checkout_session_id=$1 AND o.org_id=$2 AND o.origin='ticket_cart')`, *pi.CheckoutSessionID, pi.OrgID).Scan(&linked); err != nil {
			return pi, false, err
		}
		if !linked {
			return pi, false, errNotLinkedPurchase
		}
	}
	if operatorID == uuid.Nil {
		return pi, false, errLinkedDecisionConflict
	}
	cs, err := q.LockCheckoutSessionForPayment(ctx, *pi.CheckoutSessionID)
	if err != nil {
		return pi, false, err
	}
	if cs.OrgID != pi.OrgID || cs.State != "manual_review" {
		return pi, false, errLinkedDecisionConflict
	}
	hold, err := q.LockHoldAfterCheckout(ctx, cs.ReservationID)
	if err != nil {
		return pi, false, err
	}
	ord, err := q.GetOrderByCheckoutSession(ctx, cs.ID)
	if err != nil {
		return pi, false, err
	}
	ord, err = q.LockOrderForUpdate(ctx, ord.ID, pi.OrgID)
	if err != nil {
		return pi, false, err
	}
	if !canDecideLinked(pi, cs, hold, ord, outcome) {
		return pi, false, errLinkedDecisionConflict
	}

	updated, err := q.UpdatePaymentIntentState(ctx, pi.ID, outcome, nil, nil, nil, nil, nil, nil)
	if err != nil {
		return pi, false, err
	}
	providerID := derefStr(pi.ProviderPaymentID)
	if providerID == "" {
		providerID = "operator:" + pi.ID.String()
	}
	payload, err := json.Marshal(map[string]string{"operator_id": operatorID.String(), "from": pi.State, "outcome": outcome})
	if err != nil {
		return pi, false, err
	}
	if _, err = q.InsertPaymentIntentEvent(ctx, pi.ID, providerID, eventType, payload, &outcome); err != nil {
		return pi, false, err
	}

	if outcome == "failed" {
		err = cancelReviewedCartTx(ctx, q, cs, hold, ord)
	} else {
		err = h.completeReviewedCartTx(ctx, tx, q, ord, updated, eventType)
	}
	return updated, err == nil, err
}

func canDecideLinked(pi gen.PaymentIntentRow, cs gen.CheckoutSessionRow, hold gen.HoldCheckoutRow, ord gen.OrderRow, outcome string) bool {
	if hold.OrgID != pi.OrgID || ord.Status != ordering.StatusManualReview ||
		ord.ReservationID != cs.ReservationID || ord.CheckoutSessionID != cs.ID {
		return false
	}
	switch outcome {
	case "failed":
		return hold.State == "active" || hold.State == "draft" || hold.State == "expired" || hold.State == "cancelled"
	case "succeeded":
		return hold.State == "active" && cs.Total != nil && *cs.Total == pi.TicketAmount() &&
			ord.Total == pi.TicketAmount() && cs.Currency != nil && sameCurrency(*cs.Currency, pi.Currency) && sameCurrency(ord.Currency, pi.Currency)
	default:
		return false
	}
}

// completeReviewedCartTx restores the webhook's entry states under lock
// so the confirmed payment follows the same fulfilment path for both orders.
func (h *Handler) completeReviewedCartTx(ctx context.Context, tx pgx.Tx, q *gen.Queries, ord gen.OrderRow, pi gen.PaymentIntentRow, eventType string) error {
	id := ord.CheckoutSessionID
	if _, err := q.UpdateOrderStatus(ctx, ord.ID, pi.OrgID, ordering.StatusPendingPayment, nil, nil); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE checkout_sessions SET state='pricing_confirmed' WHERE id=$1 AND state='manual_review'`, id); err != nil {
		return err
	}
	if _, err := q.CompleteCheckoutSession(ctx, id, pi.ID.String(), pi.Provider); err != nil {
		return err
	}
	if _, err := FulfillCompletedCheckoutTx(ctx, tx, q, id, map[string]any{
		"payment_intent_id": pi.ID.String(), "provider_payment_id": derefStr(pi.ProviderPaymentID), "event_type": eventType,
	}); err != nil {
		return err
	}
	return h.applyLinkedShopTx(ctx, tx, pi, ticketsCompleted, lateSettlement{})
}

func cancelReviewedCartTx(ctx context.Context, q *gen.Queries, cs gen.CheckoutSessionRow, hold gen.HoldCheckoutRow, ord gen.OrderRow) error {
	if _, err := q.UpdateOrderStatus(ctx, ord.ID, cs.OrgID, ordering.StatusPendingPayment, nil, nil); err != nil {
		return err
	}
	if _, err := q.AbandonCheckoutSession(ctx, cs.ID); err != nil {
		return err
	}
	if _, err := ordering.Cancel(ctx, q, ordering.CancelInput{OrderID: ord.ID, OrgID: cs.OrgID, Actor: ordering.ActorSystem, Reason: "operator_payment_failed"}); err != nil {
		return err
	}
	if hold.State == "active" || hold.State == "draft" {
		if _, err := releaseHoldTx(ctx, q, cs.ReservationID); err != nil {
			return err
		}
	}
	// CloseLinkedShopOrderTx releases pending orders only. Lock all rows in
	// order before clearing the payment review, after all ticket writes.
	orders, err := q.ListLinkedShopOrdersForUpdate(ctx, cs.ID, cs.OrgID)
	if err != nil {
		return err
	}
	for _, o := range orders {
		if o.Status == shop.StatusCancelled || o.Status == shop.StatusExpired || o.Status == shop.StatusPendingPayment {
			continue
		}
		if o.Status != shop.StatusManualReview || derefStr(o.ReviewReason) != shop.ReviewPaymentUnconfirmed {
			return errLinkedDecisionConflict
		}
		if _, err := q.SetShopOrderStatus(ctx, o.ID, shop.StatusPendingPayment, nil, nil); err != nil {
			return err
		}
	}
	owns, err := shop.LinkedCheckoutPaymentOwnsStock(ctx, q, cs.ID)
	if err != nil {
		return err
	}
	if owns {
		return errLinkedDecisionConflict
	}
	return shop.CloseLinkedShopOrderTx(ctx, q, cs.ID, shop.StatusCancelled)
}
