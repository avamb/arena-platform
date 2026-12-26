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
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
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
	ticketsLateNoProviderRefund
)

// linkedGoodsOfTicketPaymentSQL is true for a goods order (alias o) that a
// payment with shop_amount 0 settles: free goods always, also closed ones.
// Goods with a price that were closed before the payment (their hold ended and
// /recover brought back the tickets alone) are not part of it: to such a payment
// the cart is tickets only, for its completion, its refund and an operator.
const linkedGoodsOfTicketPaymentSQL = `(o.status NOT IN ('expired', 'cancelled') OR o.total = 0)`

// hasLinkedShopPayment includes carts with free products: their shop_amount
// is zero, but they still have stock to settle. Removed pickup rows have no items.
func (h *Handler) hasLinkedShopPayment(ctx context.Context, tx pgx.Tx, pi gen.PaymentIntentRow) (bool, error) {
	if pi.CheckoutSessionID == nil {
		return false, nil
	}
	if pi.ShopAmount > 0 {
		return true, nil
	}
	if pi.State != "succeeded" && pi.State != "manual_review" {
		return false, nil
	}
	var exists bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM shop_orders o
			JOIN shop_order_items i ON i.order_id = o.id
			WHERE o.checkout_session_id = $1 AND o.org_id = $2 AND o.origin = 'ticket_cart'
			  AND `+linkedGoodsOfTicketPaymentSQL+`
		)`, *pi.CheckoutSessionID, pi.OrgID).Scan(&exists)
	if err != nil {
		return false, err
	}
	if exists && h.shopPayments == nil {
		// Answering false would complete the tickets and leave the goods
		// waiting for good, with nothing to retry.
		return false, errShopUnavailable
	}
	return exists, nil
}

// errShopUnavailable: the payment covers goods, but the handler was built
// without WithShopPayments. The event is refused and applied again later.
var errShopUnavailable = errors.New("shop settlement is unavailable")

// applyLinkedShopTx runs after all ticket writes so that shop order and stock
// locks are acquired last. Its caller rolls back the full webhook on error.
func (h *Handler) applyLinkedShopTx(ctx context.Context, tx pgx.Tx, pi gen.PaymentIntentRow, outcome ticketOutcome, late lateSettlement) error {
	switch outcome {
	case ticketsCompleted, ticketsReacquired:
		if h.shopPayments == nil {
			return errShopUnavailable
		}
		// Linked fulfilment binds the winning intent before touching stock.
		meta := map[string]any{
			"payment_intent_id":   pi.ID.String(),
			"provider_payment_id": derefStr(pi.ProviderPaymentID),
		}
		err := h.shopPayments.FulfillLinkedOrderTx(ctx, tx, pi.ID, shop.LinkedTicketsCompleted, meta)
		if !errors.Is(err, shop.ErrLinkedOrderClosed) {
			return err
		}
		// The products can be released before the payment arrives: by an
		// expiry before the webhook retakes the places, or by the end of a
		// hold the buyer then recovered. Restore the product hold, then let
		// fulfilment check stock.
		if err := shop.ParkLinkedTx(ctx, tx, *pi.CheckoutSessionID, latepayment.OutcomeReacquired); err != nil {
			return err
		}
		return h.shopPayments.FulfillLinkedOrderTx(ctx, tx, pi.ID, shop.LinkedTicketsCompleted, meta)
	case ticketsManualReview, ticketsLateNoProviderRefund:
		// The ordinary review transition leaves already closed checkouts
		// alone. A linked review must also mark those whose stock is parked.
		if _, err := tx.Exec(ctx, `
			UPDATE checkout_sessions SET state = 'manual_review', updated_at = now()
			WHERE id = $1 AND state IN ('abandoned', 'expired')`, *pi.CheckoutSessionID); err != nil {
			return fmt.Errorf("park closed linked checkout: %w", err)
		}
		reason := derefStr(pi.FailureCode)
		if outcome == ticketsLateNoProviderRefund {
			reason = late.reason
		}
		if err := shop.ParkLinkedTx(ctx, tx, *pi.CheckoutSessionID, reason); err != nil {
			return err
		}
		if outcome == ticketsLateNoProviderRefund {
			// A prior webhook may have parked the product order under a
			// different reason. ParkLinkedTx leaves such rows alone.
			if _, err := tx.Exec(ctx, `
				UPDATE shop_orders
				SET metadata = metadata || jsonb_build_object('linked_review_reason', $3::text), updated_at = now()
				WHERE checkout_session_id = $1 AND org_id = $2 AND origin = 'ticket_cart'
				  AND status = 'manual_review' AND review_reason = $4
				  AND metadata->>'linked_review_reason' IS DISTINCT FROM $3::text`,
				*pi.CheckoutSessionID, pi.OrgID, reason, shop.ReviewPaymentUnconfirmed); err != nil {
				return fmt.Errorf("record late linked shop review reason: %w", err)
			}
		}
		return nil
	case ticketsUnchanged, ticketsSecondPayment, ticketsFailed:
		return nil
	default:
		return fmt.Errorf("unknown ticket payment outcome %d", outcome)
	}
}

// refundLateLinkedOrderTx completes the refund after the ticket decision.
// The caller rolls back both parts together before parking the purchase.
func refundLateLinkedOrderTx(ctx context.Context, tx pgx.Tx, pi gen.PaymentIntentRow, lateCase string) error {
	// A cart edit can leave a cancelled zero-total order without lines.
	rows, err := tx.Query(ctx, `
		SELECT o.id, o.total, o.currency, o.status, o.review_reason
		FROM shop_orders o
		WHERE o.checkout_session_id = $1 AND o.org_id = $2 AND o.origin = 'ticket_cart'
		  AND (o.status <> 'cancelled' OR o.total <> 0 OR EXISTS (
		      SELECT 1 FROM shop_order_items i WHERE i.order_id = o.id))
		ORDER BY o.id FOR UPDATE OF o`, *pi.CheckoutSessionID, pi.OrgID)
	if err != nil {
		return fmt.Errorf("lock late linked shop order: %w", err)
	}
	order, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[struct {
		ID           uuid.UUID
		Total        int64
		Currency     string
		Status       string
		ReviewReason *string
	}])
	if err != nil {
		return fmt.Errorf("late payment: expected one linked shop order: %w", err)
	}
	// The ticket refund uses TicketAmount. Matching the remainder makes the
	// total of the refund rows equal to the amount captured by the provider.
	if order.Total != pi.ShopAmount || !sameCurrency(order.Currency, pi.Currency) {
		return fmt.Errorf("late payment: linked shop total or currency disagrees with payment: %w", errLateAmountMismatch)
	}
	holdsStock := order.Status == shop.StatusPendingPayment ||
		(order.Status == shop.StatusManualReview && derefStr(order.ReviewReason) == shop.ReviewPaymentUnconfirmed)
	if !holdsStock && order.Status != shop.StatusExpired && order.Status != shop.StatusCancelled {
		return fmt.Errorf("late payment: linked shop order in status %s cannot be cancelled", order.Status)
	}
	if order.Total > 0 {
		key := lateRefundKey(pi.ID) + ":shop:" + order.ID.String()
		if _, err := insertLateRefundPart(ctx, tx, pi, nil, &order.ID, order.Total, lateCase, key); err != nil {
			return err
		}
	}
	return closeLateShopOrderTx(ctx, gen.New(tx), order.ID, pi.OrgID, order.Status, holdsStock)
}

func closeLateShopOrderTx(ctx context.Context, q *gen.Queries, orderID, orgID uuid.UUID, status string, holdsStock bool) error {
	if status == shop.StatusCancelled {
		return nil
	}
	if holdsStock {
		if err := q.LockShopOrderVariants(ctx, orderID); err != nil {
			return fmt.Errorf("lock late linked shop order variants: %w", err)
		}
		if err := q.JournalShopOrderHold(ctx, orderID, orgID, shop.MoveRelease); err != nil {
			return fmt.Errorf("release late linked shop order hold: %w", err)
		}
	}
	if _, err := q.SetShopOrderStatus(ctx, orderID, shop.StatusCancelled, nil, nil); err != nil {
		return fmt.Errorf("cancel late linked shop order: %w", err)
	}
	return nil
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
	// The payment of a shop subscription attempt (origin 'subscription') is
	// decided by the subscription core, never by the shop's own fulfilment
	// (spec 73 §5.5). It runs on the same transaction, after the intent.
	// Only the routing unit tests call this without a transaction.
	if tx != nil {
		meta := map[string]any{
			"payment_intent_id":   paymentIntentID.String(),
			"provider_payment_id": req.ProviderPaymentID,
			"event_type":          req.EventType,
		}
		if handled, err := shopsub.ApplyLinkPaymentTx(ctx, tx, h.shopPayments, updated, req.ConfigID, meta); handled || err != nil {
			return handled, err
		}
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

// transitionByOperator is the ordinary transition of a payment. A final state
// leaves the same trace as a decision about a parked payment: an
// "operator.transition.<state>" event, so that no later notice of the provider
// overrides a person (dateGoneAfterFailureTx).
func (h *Handler) transitionByOperator(ctx context.Context, id uuid.UUID, current gen.PaymentIntentRow, req transitionPaymentIntentRequest) (gen.PaymentIntentRow, error) {
	move := func(q *gen.Queries) (gen.PaymentIntentRow, error) {
		return q.UpdatePaymentIntentStateGuarded(ctx, id, current.State, req.State,
			req.ScaRedirectURL, req.ClientSecret, req.FailureCode, req.FailureMessage, req.ProviderPaymentID,
			nil) // provider_charge_ref is learned from provider webhooks only
	}
	if !isTerminalPaymentIntentState(req.State) {
		return move(h.paymentIntentQueries)
	}
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return gen.PaymentIntentRow{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	q := h.paymentIntentQueries.WithTx(tx)
	updated, err := move(q)
	if err != nil {
		return updated, err
	}
	if updated.State == "succeeded" && noMoneyBehind(ctx, current) {
		return updated, errNoMoney
	}
	actor, _ := auth.ActorFromContext(ctx)
	operatorID, _ := uuid.Parse(actor.ID)
	if err := recordOperatorDecisionTx(ctx, q, current, updated.State, "operator.transition."+updated.State, operatorID); err != nil {
		return updated, err
	}
	return updated, tx.Commit(ctx)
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
	q := h.paymentIntentQueries.WithTx(tx)
	if req.State == "succeeded" {
		locked, err := q.GetPaymentIntentByIDForUpdate(ctx, id)
		if err != nil {
			return gen.PaymentIntentRow{}, err
		}
		if noMoneyBehind(ctx, locked) {
			return gen.PaymentIntentRow{}, errNoMoney
		}
	}
	updated, err := q.UpdatePaymentIntentStateGuarded(ctx,
		id, current.State, req.State,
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
