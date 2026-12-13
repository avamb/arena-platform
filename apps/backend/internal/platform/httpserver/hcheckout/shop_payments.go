// shop_payments.go — the payment webhook's hand-off to the merchandise shop
// (internal/platform/shop, spec 08_architecture/47 section 3).
//
// A shop order is paid through the same hosted-checkout providers and the
// same webhook routes as a ticket checkout, but its payment_intents row has
// no checkout_session_id: shop_orders.payment_intent_id points at it
// instead. processPaymentWebhook advances the intent exactly as for tickets
// and then, for an intent without a checkout session, asks the shop to
// follow on the same transaction. A ticket cart instead settles its shop
// order after the ticket decision.
package hcheckout

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// ShopPayments performs shop settlement on the webhook transaction.
type ShopPayments interface {
	FulfillPaidOrderTx(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID, meta map[string]any) (handled bool, err error)
	MarkPaymentFailedTx(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID) (handled bool, err error)
	MarkPaymentReviewTx(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID, meta map[string]any) (handled bool, err error)
	FulfillLinkedOrderTx(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID, outcome shop.LinkedTicketOutcome, meta map[string]any) error
}

type ticketOutcome int

const (
	ticketsUnchanged ticketOutcome = iota
	ticketsCompleted
	ticketsReacquired
	ticketsManualReview
	ticketsSecondPayment
	ticketsFailed
	ticketsLateRefundAll
	ticketsLateNoProviderRefund
)

var errLateLinkedNotImplemented = errors.New("linked shop settlement for this late payment is not implemented")

// hasLinkedShopPayment includes carts with free products: their shop_amount
// is zero, but they still have stock to settle. Removed pickup rows have no items.
func (h *Handler) hasLinkedShopPayment(ctx context.Context, tx pgx.Tx, pi gen.PaymentIntentRow) (bool, error) {
	if pi.CheckoutSessionID == nil {
		return false, nil
	}
	if pi.ShopAmount > 0 {
		return true, nil
	}
	if h.shopPayments == nil || (pi.State != "succeeded" && pi.State != "manual_review") {
		return false, nil
	}
	var exists bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM shop_orders o
			JOIN shop_order_items i ON i.order_id = o.id
			WHERE o.checkout_session_id = $1 AND o.org_id = $2 AND o.origin = 'ticket_cart'
		)`, *pi.CheckoutSessionID, pi.OrgID).Scan(&exists)
	return exists, err
}

// applyLinkedShopTx runs after all ticket writes so that shop order and stock
// locks are acquired last. Its caller rolls back the full webhook on error.
func (h *Handler) applyLinkedShopTx(ctx context.Context, tx pgx.Tx, pi gen.PaymentIntentRow, outcome ticketOutcome) error {
	switch outcome {
	case ticketsCompleted, ticketsReacquired:
		if h.shopPayments == nil {
			return errors.New("shop settlement is unavailable")
		}
		// Linked fulfilment binds the winning intent before touching stock.
		meta := map[string]any{
			"payment_intent_id":   pi.ID.String(),
			"provider_payment_id": derefStr(pi.ProviderPaymentID),
		}
		err := h.shopPayments.FulfillLinkedOrderTx(ctx, tx, pi.ID, shop.LinkedTicketsCompleted, meta)
		if outcome != ticketsReacquired || !errors.Is(err, shop.ErrLinkedOrderClosed) {
			return err
		}
		// Expiry can release the products before the webhook retakes the
		// places. Restore the product hold, then let fulfilment check stock.
		if err := shop.ParkLinkedTx(ctx, tx, *pi.CheckoutSessionID, latepayment.OutcomeReacquired); err != nil {
			return err
		}
		return h.shopPayments.FulfillLinkedOrderTx(ctx, tx, pi.ID, shop.LinkedTicketsCompleted, meta)
	case ticketsManualReview:
		// The ordinary review transition leaves already closed checkouts
		// alone. A linked review must also mark those whose stock is parked.
		if _, err := tx.Exec(ctx, `
			UPDATE checkout_sessions SET state = 'manual_review', updated_at = now()
			WHERE id = $1 AND state IN ('abandoned', 'expired')`, *pi.CheckoutSessionID); err != nil {
			return fmt.Errorf("park closed linked checkout: %w", err)
		}
		return shop.ParkLinkedTx(ctx, tx, *pi.CheckoutSessionID, derefStr(pi.FailureCode))
	case ticketsLateRefundAll, ticketsLateNoProviderRefund:
		return errLateLinkedNotImplemented
	case ticketsUnchanged, ticketsSecondPayment, ticketsFailed:
		return nil
	default:
		return fmt.Errorf("unknown ticket payment outcome %d", outcome)
	}
}

func parkUncompletedLinkedPaymentTx(ctx context.Context, tx pgx.Tx, q *gen.Queries, pi gen.PaymentIntentRow) (gen.PaymentIntentRow, error) {
	code := "checkout_not_completed"
	message := "the checkout could not be completed after payment"
	updated, err := q.UpdatePaymentIntentState(ctx, pi.ID, "manual_review", nil, nil, &code, &message, nil, nil)
	if err != nil {
		return updated, err
	}
	return updated, parkPaidCheckoutForReviewTx(ctx, tx, *pi.CheckoutSessionID, code)
}

// WithShopPayments wires the shop. Without it a payment intent without a
// checkout session is advanced and nothing else happens (the behaviour
// before the shop existed).
func (h *Handler) WithShopPayments(s ShopPayments) *Handler {
	h.shopPayments = s
	return h
}

// applyShopPayment hands a shop payment's new state to the shop: succeeded
// pays the order, failed expires it, manual_review (the amount the provider
// reports differs from the order's, the payment status is not trusted)
// parks the order in manual_review too, so the expiry sweep never expires
// an order whose money may have arrived and the operator sees it under the
// manual-review tab (SA-09). Any other state (processing) leaves the order
// pending.
func (h *Handler) applyShopPayment(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID, updated gen.PaymentIntentRow, req webhookPaymentIntentRequest) (bool, error) {
	if h.shopPayments == nil || updated.CheckoutSessionID != nil {
		return false, nil
	}
	switch updated.State {
	case "succeeded":
		return h.shopPayments.FulfillPaidOrderTx(ctx, tx, paymentIntentID, map[string]any{
			"payment_intent_id":   paymentIntentID.String(),
			"provider_payment_id": req.ProviderPaymentID,
			"event_type":          req.EventType,
		})
	case "failed":
		return h.shopPayments.MarkPaymentFailedTx(ctx, tx, paymentIntentID)
	case "manual_review":
		return h.shopPayments.MarkPaymentReviewTx(ctx, tx, paymentIntentID, map[string]any{
			"payment_intent_id":   paymentIntentID.String(),
			"provider_payment_id": req.ProviderPaymentID,
			"event_type":          req.EventType,
		})
	default:
		return false, nil
	}
}

// transitionShopPayment is the operator's transition of a payment intent that
// has no checkout session (it may pay a shop order): the state change and the
// shop's follow-up (applyShopPayment) commit together or not at all, so an
// operator settling a payment parked in manual_review (succeeded, failed)
// moves the parked order in the same step (SB-04).
func (h *Handler) transitionShopPayment(ctx context.Context, id uuid.UUID, current gen.PaymentIntentRow, req transitionPaymentIntentRequest) (gen.PaymentIntentRow, error) {
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return gen.PaymentIntentRow{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	updated, err := h.paymentIntentQueries.WithTx(tx).UpdatePaymentIntentState(ctx,
		id, req.State,
		req.ScaRedirectURL, req.ClientSecret,
		req.FailureCode, req.FailureMessage,
		req.ProviderPaymentID,
		nil, // provider_charge_ref is learned from provider webhooks only
	)
	if err != nil {
		return gen.PaymentIntentRow{}, err
	}
	providerID := ""
	if current.ProviderPaymentID != nil {
		providerID = *current.ProviderPaymentID
	}
	if _, err := h.applyShopPayment(ctx, tx, id, updated, webhookPaymentIntentRequest{
		ProviderPaymentID: providerID, EventType: "operator.transition",
	}); err != nil {
		return gen.PaymentIntentRow{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return gen.PaymentIntentRow{}, err
	}
	return updated, nil
}
