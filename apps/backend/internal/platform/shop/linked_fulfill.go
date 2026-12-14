package shop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

const linkedOrderOrigin = "ticket_cart"

// LinkedTicketOutcome is the caller's decision after processing the tickets.
type LinkedTicketOutcome string

const LinkedTicketsCompleted LinkedTicketOutcome = "completed"

var (
	// ErrLinkedOrderClosed hands a closed order back to the ticket payment
	// caller, which decides what to do with the product portion of the payment.
	ErrLinkedOrderClosed = errors.New("shop: linked order is closed")
	// ErrLinkedPaymentMultipleOrders means the payment cannot be linked to
	// every pickup order under the current unique payment_intent_id index.
	ErrLinkedPaymentMultipleOrders = errors.New("shop: linked payment covers multiple pickup orders")
)

// BindLinkedPaymentIntentTx links a newly created checkout payment attempt to
// the pending product order before starting the payment with the provider.
// The caller holds the payment and checkout locks and has finished ticket
// writes. The same lock order applies to FulfillLinkedOrderTx.
func BindLinkedPaymentIntentTx(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID) error {
	q := gen.New(tx)
	intent, orders, err := linkedPaymentOrders(ctx, q, paymentIntentID)
	if err != nil {
		return err
	}
	var pending []gen.ShopOrderRow
	for _, order := range orders {
		if order.Status == StatusPendingPayment {
			pending = append(pending, order)
		}
	}
	if len(pending) > 1 {
		return ErrLinkedPaymentMultipleOrders
	}
	if len(pending) == 0 {
		if intent.ShopAmount != 0 {
			return errors.New("shop: linked payment has no pending product order")
		}
		return nil
	}
	return setLinkedOrderPayment(ctx, q, pending[0], intent)
}

// FulfillLinkedOrderTx settles the product portion after the caller records
// payment success and completes the tickets. The caller handles other ticket
// outcomes and rolls back the transaction on write errors.
func (s *Service) FulfillLinkedOrderTx(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID, outcome LinkedTicketOutcome, meta map[string]any) error {
	if outcome != LinkedTicketsCompleted {
		return fmt.Errorf("shop: linked fulfillment requires completed tickets, got %q", outcome)
	}
	q := gen.New(tx)
	intent, orders, err := linkedPaymentOrders(ctx, q, paymentIntentID)
	if err != nil {
		return err
	}
	if intent.State != "succeeded" {
		return errors.New("shop: linked payment has not succeeded")
	}
	for _, order := range orders {
		switch order.Status {
		case StatusExpired, StatusCancelled:
			return ErrLinkedOrderClosed
		}
	}
	if len(orders) > 1 {
		return ErrLinkedPaymentMultipleOrders
	}
	if len(orders) == 0 {
		if intent.ShopAmount != 0 {
			return errors.New("shop: linked payment has no product order")
		}
		return nil
	}
	order := orders[0]
	if order.Status != StatusPendingPayment && !reviewReasonIs(order, ReviewPaymentUnconfirmed) {
		return nil
	}
	if err := setLinkedOrderPayment(ctx, q, order, intent); err != nil {
		return err
	}
	if err := q.LockShopOrderVariants(ctx, order.ID); err != nil {
		return fmt.Errorf("shop: lock linked order variants: %w", err)
	}
	lines, err := q.ShopOrderShortages(ctx, order.ID)
	if err != nil {
		return fmt.Errorf("shop: read linked order stock: %w", err)
	}
	if short := shortLines(lines); len(short) != 0 {
		reviewMeta := make(map[string]any, len(meta)+1)
		maps.Copy(reviewMeta, meta)
		return s.parkForReviewTx(ctx, tx, q, order, reviewMeta, short)
	}
	_, err = s.markPaidTx(ctx, tx, q, order, meta)
	return err
}

func linkedPaymentOrders(ctx context.Context, q *gen.Queries, paymentIntentID uuid.UUID) (gen.PaymentIntentRow, []gen.ShopOrderRow, error) {
	intent, err := q.GetPaymentIntentByID(ctx, paymentIntentID)
	if err != nil {
		return intent, nil, fmt.Errorf("shop: read linked payment: %w", err)
	}
	if intent.CheckoutSessionID == nil {
		return intent, nil, errors.New("shop: linked payment has no checkout")
	}
	orders, err := lockLinkedOrdersWithItems(ctx, q, *intent.CheckoutSessionID, intent.OrgID)
	return intent, orders, err
}

func setLinkedOrderPayment(ctx context.Context, q *gen.Queries, order gen.ShopOrderRow, intent gen.PaymentIntentRow) error {
	if order.Total != intent.ShopAmount || order.Currency != intent.Currency {
		return errors.New("shop: linked payment amount or currency disagrees with product order")
	}
	if order.PaymentIntentID != nil && *order.PaymentIntentID == intent.ID {
		return nil
	}
	if err := q.SetShopOrderPayment(ctx, order.ID, intent.ID, intent.Provider); err != nil {
		return fmt.Errorf("shop: bind linked order payment: %w", err)
	}
	return nil
}

// ParkLinkedTx parks the checkout's unresolved product orders and retains
// their stock holds. The caller locks the checkout and payment first.
func ParkLinkedTx(ctx context.Context, tx pgx.Tx, checkoutID uuid.UUID, reason string) error {
	q := gen.New(tx)
	checkout, err := q.GetCheckoutSessionByID(ctx, checkoutID)
	if err != nil {
		return fmt.Errorf("shop: read linked checkout for review: %w", err)
	}
	orders, err := lockLinkedOrdersWithItems(ctx, q, checkoutID, checkout.OrgID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(map[string]string{"linked_review_reason": reason})
	if err != nil {
		return err
	}
	var closed []uuid.UUID
	for _, order := range orders {
		if order.Status == StatusExpired || order.Status == StatusCancelled {
			closed = append(closed, order.ID)
		}
	}
	if len(closed) > 0 {
		if err := q.LockShopOrdersVariants(ctx, closed); err != nil {
			return fmt.Errorf("shop: lock closed linked order variants: %w", err)
		}
	}
	for _, order := range orders {
		switch order.Status {
		case StatusExpired, StatusCancelled:
			if err := q.JournalShopOrderHold(ctx, order.ID, order.OrgID, MoveReserve); err != nil {
				return fmt.Errorf("shop: journal linked order hold for review: %w", err)
			}
		case StatusPendingPayment:
		default:
			continue
		}
		if _, err := q.SetShopOrderReview(ctx, order.ID, ReviewPaymentUnconfirmed, false, raw); err != nil {
			return fmt.Errorf("shop: park linked order: %w", err)
		}
	}
	return nil
}

// JobTypeLinkedStockReview is consumed by the organizer notification worker.
const JobTypeLinkedStockReview = "shop.linked_stock_review"

func enqueueLinkedStockReview(ctx context.Context, tx pgx.Tx, order gen.ShopOrderRow, short []map[string]any) error {
	_, err := worker.EnqueueInTx(ctx, tx, JobTypeLinkedStockReview, map[string]any{
		"order_id": order.ID, "org_id": order.OrgID, "reason": ReviewLatePaymentNoStock,
		"short_items": short,
	}, 5)
	return err
}
