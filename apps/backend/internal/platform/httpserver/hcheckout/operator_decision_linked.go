package hcheckout

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

var (
	errNotLinkedPurchase      = errors.New("not a linked purchase")
	errLinkedDecisionConflict = errors.New("linked purchase cannot be settled in its current state")
)

func (h *Handler) transitionLinkedPurchase(ctx context.Context, id uuid.UUID, expected, outcome string) (gen.PaymentIntentRow, bool, error) {
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return gen.PaymentIntentRow{}, false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	actor, _ := auth.ActorFromContext(ctx)
	operatorID, _ := uuid.Parse(actor.ID)
	pi, changed, err := h.decideLinkedPurchaseTx(ctx, tx, id, expected, outcome, operatorID)
	if err != nil || !changed {
		return pi, false, err
	}
	return pi, true, tx.Commit(ctx)
}

// DecideLinkedPurchaseTx settles a reviewed cart on the caller's transaction.
// The caller must roll back on error. A replay returns changed=false.
func (h *Handler) DecideLinkedPurchaseTx(ctx context.Context, tx pgx.Tx, intentID uuid.UUID, outcome string, operatorID uuid.UUID) (gen.PaymentIntentRow, bool, error) {
	return h.decideLinkedPurchaseTx(ctx, tx, intentID, "", outcome, operatorID)
}

func (h *Handler) decideLinkedPurchaseTx(ctx context.Context, tx pgx.Tx, intentID uuid.UUID, expected, outcome string, operatorID uuid.UUID) (gen.PaymentIntentRow, bool, error) {
	q := gen.New(tx)
	pi, err := q.GetPaymentIntentByIDForUpdate(ctx, intentID)
	if err != nil {
		return pi, false, err
	}
	if outcome != "succeeded" && outcome != "failed" {
		return pi, false, errLinkedDecisionConflict
	}
	if expected != "" && pi.State != expected {
		return pi, false, errLinkedDecisionConflict
	}
	if pi.CheckoutSessionID == nil {
		return pi, false, errNotLinkedPurchase
	}
	eventType := "operator.linked." + outcome
	returned := false
	if pi.State == outcome {
		var decided bool
		err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_intent_events WHERE payment_intent_id=$1 AND event_type=$2)`, pi.ID, eventType).Scan(&decided)
		if err != nil || decided {
			return pi, false, err
		}
		if outcome != "succeeded" {
			return pi, false, errNotLinkedPurchase
		}
		eventType = "operator.linked.external_refund"
		decided, returned, err = returnedCartStatus(ctx, tx, pi, eventType)
		if err != nil || decided {
			return pi, false, err
		}
		if !returned {
			return pi, false, errNotLinkedPurchase
		}
		outcome = "failed" // Cancel the cart, preserving the captured payment.
	}
	// Free items also reserve stock. Detect them even if the shop service is offline.
	// Priced goods closed before this payment are not part of it.
	if pi.ShopAmount == 0 {
		var linked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM shop_orders o JOIN shop_order_items i ON i.order_id=o.id
 WHERE o.checkout_session_id=$1 AND o.org_id=$2 AND o.origin='ticket_cart' AND `+linkedGoodsOfTicketPaymentSQL+`)`, *pi.CheckoutSessionID, pi.OrgID).Scan(&linked); err != nil {
			return pi, false, err
		}
		if !linked {
			return pi, false, errNotLinkedPurchase
		}
	}
	if (!returned && pi.State != "manual_review") || operatorID == uuid.Nil {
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
	if outcome == "succeeded" {
		if noMoneyBehind(ctx, pi) {
			return pi, false, errNoMoney
		}
		// Before anything is written: neither the tickets nor the goods of the
		// cart are sold for a date nobody can go to.
		if err := refuseClosedDateTx(ctx, tx, ord.SessionID); err != nil {
			return pi, false, err
		}
	}

	updated := pi
	decision := outcome
	if returned {
		decision = "external_refund"
	} else {
		updated, err = q.UpdatePaymentIntentStateGuarded(ctx, pi.ID, pi.State, outcome, nil, nil, nil, nil, nil, nil)
		if err != nil {
			return pi, false, err
		}
	}
	providerID := derefStr(pi.ProviderPaymentID)
	if providerID == "" {
		providerID = "operator:" + pi.ID.String()
	}
	payload, err := json.Marshal(map[string]string{"operator_id": operatorID.String(), "from": pi.State, "outcome": decision})
	if err != nil {
		return pi, false, err
	}
	if _, err = q.InsertPaymentIntentEvent(ctx, pi.ID, providerID, eventType, payload, &updated.State); err != nil {
		return pi, false, err
	}

	if outcome == "failed" {
		err = cancelReviewedCartTx(ctx, q, cs, hold, ord, updated)
	} else {
		err = h.completeReviewedCartTx(ctx, tx, q, ord, updated, eventType)
	}
	return updated, err == nil, err
}

// A late capture remains succeeded. Only a recorded full dashboard refund
// allows an operator to release the cart without issuing tickets.
func returnedCartStatus(ctx context.Context, tx pgx.Tx, pi gen.PaymentIntentRow, event string) (bool, bool, error) {
	var done, eligible bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM payment_intent_events WHERE payment_intent_id=$1 AND event_type=$2),
		       EXISTS (SELECT 1 FROM late_payments WHERE payment_intent_id=$1 AND checkout_session_id=$3
		               AND org_id=$4 AND outcome=$5 AND refund_id IS NULL AND amount=$6 AND currency=$7)
		       AND (SELECT sum(amount)=$6 AND bool_and((state='succeeded' AND origin='provider_dashboard'
		              AND currency=$7 AND org_id=$4 AND provider=$8 AND provider_refund_id IS NOT NULL) IS TRUE)
		            FROM refunds WHERE payment_intent_id=$1 AND state NOT IN ('failed','rejected')) IS TRUE`,
		pi.ID, event, *pi.CheckoutSessionID, pi.OrgID, latepayment.OutcomeOperatorReview, pi.Amount, pi.Currency, pi.Provider).Scan(&done, &eligible)
	return done, eligible, err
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

func cancelReviewedCartTx(ctx context.Context, q *gen.Queries, cs gen.CheckoutSessionRow, hold gen.HoldCheckoutRow, ord gen.OrderRow, pi gen.PaymentIntentRow) error {
	reason := "operator_payment_failed"
	if pi.State == "succeeded" {
		reason = "operator_external_refund"
		var otherPayment bool
		if err := q.DB().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_intents WHERE checkout_session_id=$1 AND id<>$2 AND state<>'failed')`, cs.ID, pi.ID).Scan(&otherPayment); err != nil {
			return err
		}
		if otherPayment {
			return errLinkedDecisionConflict
		}
	}
	if _, err := q.UpdateOrderStatus(ctx, ord.ID, cs.OrgID, ordering.StatusPendingPayment, nil, nil); err != nil {
		return err
	}
	if _, err := q.AbandonCheckoutSession(ctx, cs.ID); err != nil {
		return err
	}
	if _, err := ordering.Cancel(ctx, q, ordering.CancelInput{OrderID: ord.ID, OrgID: cs.OrgID, Actor: ordering.ActorSystem, Reason: reason}); err != nil {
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
	if pi.State == "succeeded" {
		if len(orders) != 1 || orders[0].Status != shop.StatusManualReview || derefStr(orders[0].ReviewReason) != shop.ReviewPaymentUnconfirmed ||
			orders[0].Total != pi.ShopAmount || !sameCurrency(orders[0].Currency, pi.Currency) {
			return errLinkedDecisionConflict
		}
		return closeLateShopOrderTx(ctx, q, orders[0].ID, pi.OrgID, orders[0].Status, true)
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
