package shop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/referral"
)

// FulfillPaidOrderTx is called by the payment webhook, inside ITS
// transaction, once a payment intent without a checkout session succeeded.
// handled=false means the payment is not a shop payment (the caller goes on
// as before). For a shop order it marks the order paid, turns the hold into
// a sale and writes v1.shop.order.paid, all on tx. It is idempotent: an order
// already paid (or shipped, refunded) is left alone, and so is one parked
// because its goods were gone (late_payment_no_stock: the money is already
// recorded and the operator decides, see Resolve). An order parked because its
// PAYMENT was not confirmed (payment_unconfirmed, SB-04) is the one parked
// order this call moves: the payment has now succeeded, so it goes through the
// ordinary checks below and is paid, or parked again as a late payment whose
// goods are gone.
//
// Every payment, on time or late, locks the order's variants in id order and
// reads their free stock again, leaving the order's own hold out: when every
// tracked line is still there the order is paid (a late one with
// metadata.paid_after naming the status it had); when one is not, the order
// is parked in manual_review with the payment recorded, nothing taken off the
// shelf, and v1.shop.order.manual_review written for the operator. Whether
// the hold was still live is decided in SQL on the transaction's clock, the
// clock the held quantities use, never on the Go clock.
func (s *Service) FulfillPaidOrderTx(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID, meta map[string]any) (handled bool, err error) {
	q := gen.New(tx)
	o, err := q.GetShopOrderByPaymentIntentForUpdate(ctx, paymentIntentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, fmt.Errorf("shop: load order of payment %s: %w", paymentIntentID, err)
	}
	if o.Origin == linkedOrderOrigin {
		return false, nil
	}
	switch o.Status {
	case StatusPaid, StatusShipped, StatusRefunded, StatusPartiallyRefunded:
		return true, nil
	case StatusManualReview:
		if !reviewReasonIs(o, ReviewPaymentUnconfirmed) {
			return true, nil
		}
	}
	if meta == nil {
		meta = map[string]any{}
	}
	if err := q.LockShopOrderVariants(ctx, o.ID); err != nil {
		return true, fmt.Errorf("shop: lock the paid order's goods: %w", err)
	}
	holdLive, err := q.ShopOrderHoldLive(ctx, o.ID)
	if err != nil {
		return true, fmt.Errorf("shop: read the order's hold: %w", err)
	}
	// A one-time promo code (promo_batch.go) pays one order. A late payment of
	// an order whose code another order holds or used by now is parked for the
	// operator, never paid at that discount silently.
	if other, err := claimBatchPromoOnPaymentTx(ctx, tx, o.ID); err != nil {
		return true, fmt.Errorf("shop: check the order's promo code: %w", err)
	} else if other != nil {
		s.logger.Warn("shop: payment for an order whose promo code another order took; order parked for review",
			"order_id", o.ID.String(), "other_order_id", other.String(), "status", o.Status)
		return true, s.parkPromoTakenTx(ctx, tx, q, o, meta, *other)
	}
	if !holdLive {
		after := o.Status
		switch after {
		case StatusPendingPayment:
			after = "hold_expired"
		case StatusManualReview:
			after = "payment_review"
		}
		meta["paid_after"] = after
	}
	lines, err := q.ShopOrderShortages(ctx, o.ID)
	if err != nil {
		return true, fmt.Errorf("shop: read the paid order's goods: %w", err)
	}
	if short := shortLines(lines); len(short) > 0 {
		s.logger.Warn("shop: payment for goods that are gone; order parked for review",
			"order_id", o.ID.String(), "status", o.Status, "hold_live", holdLive)
		return true, s.parkForReviewTx(ctx, tx, q, o, meta, short)
	}
	if !holdLive {
		s.logger.Warn("shop: payment arrived after the order's hold ended; the goods are still there",
			"order_id", o.ID.String(), "status", o.Status)
	}
	if _, err := s.markPaidTx(ctx, tx, q, o, meta); err != nil {
		return true, err
	}
	return true, nil
}

// shortLines are the lines a late order cannot be served from: the stock
// left after every live hold is below the quantity ordered.
func shortLines(lines []gen.ShopOrderLine) []map[string]any {
	var out []map[string]any
	for _, l := range lines {
		if free := l.Stock - l.Held; free < l.Qty {
			out = append(out, map[string]any{
				"variant_id": l.VariantID.String(), "ordered": l.Qty, "available": max(free, 0),
			})
		}
	}
	return out
}

// parkForReviewTx records a payment whose goods are gone: status manual_review
// with review_reason late_payment_no_stock and paid_at (the money was taken),
// the short lines in metadata, the hold's release journaled when the order was
// still pending, and the outbox event.
func (s *Service) parkForReviewTx(ctx context.Context, tx pgx.Tx, q *gen.Queries, o gen.ShopOrderRow, meta map[string]any, short []map[string]any) error {
	meta["short_items"] = short
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	parked, err := q.SetShopOrderReview(ctx, o.ID, ReviewLatePaymentNoStock, true, raw)
	if err != nil {
		return fmt.Errorf("shop: park order for review: %w", err)
	}
	if o.Origin == linkedOrderOrigin {
		// In linked manual review the hold remains in place. Queue the
		// organizer notification separately from the shop's sales chats.
		return enqueueLinkedStockReview(ctx, tx, parked, short)
	}
	if o.Status == StatusPendingPayment {
		if err := q.JournalShopOrderHold(ctx, o.ID, o.OrgID, MoveRelease); err != nil {
			return fmt.Errorf("shop: journal release: %w", err)
		}
	}
	return s.appendEvent(ctx, tx, EventOrderManualReview, parked, map[string]any{
		"reason": ReviewLatePaymentNoStock, "short_items": short,
	})
}

// parkPromoTakenTx records a payment whose one-time promo code another order
// held or used by then: status manual_review with review_reason
// promo_code_taken and paid_at (the money was taken), the other order in
// metadata, the hold's release journaled when the order was still pending
// (nothing is taken off the shelf), and the outbox event. The operator
// decides with Resolve: fulfil honours the discount, refund_and_cancel
// returns the money.
func (s *Service) parkPromoTakenTx(ctx context.Context, tx pgx.Tx, q *gen.Queries, o gen.ShopOrderRow, meta map[string]any, other uuid.UUID) error {
	meta["promo_code_taken_by"] = other.String()
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	parked, err := q.SetShopOrderReview(ctx, o.ID, ReviewPromoCodeTaken, true, raw)
	if err != nil {
		return fmt.Errorf("shop: park order for review: %w", err)
	}
	if o.Status == StatusPendingPayment {
		if err := q.JournalShopOrderHold(ctx, o.ID, o.OrgID, MoveRelease); err != nil {
			return fmt.Errorf("shop: journal release: %w", err)
		}
	}
	return s.appendEvent(ctx, tx, EventOrderManualReview, parked, map[string]any{
		"reason": ReviewPromoCodeTaken, "promo_code_taken_by": other.String(),
	})
}

// markPaidTx is the one "this order is paid" write: status, stock, journal,
// outbox event.
func (s *Service) markPaidTx(ctx context.Context, tx pgx.Tx, q *gen.Queries, o gen.ShopOrderRow, meta map[string]any) (gen.ShopOrderRow, error) {
	var raw json.RawMessage
	if len(meta) > 0 {
		b, err := json.Marshal(meta)
		if err != nil {
			return gen.ShopOrderRow{}, err
		}
		raw = b
	}
	paid, err := q.SetShopOrderStatus(ctx, o.ID, StatusPaid, nil, raw)
	if err != nil {
		return gen.ShopOrderRow{}, fmt.Errorf("shop: mark order paid: %w", err)
	}
	if err := s.applySaleTx(ctx, q, o); err != nil {
		return gen.ShopOrderRow{}, err
	}
	extra := map[string]any{"subtotal": paid.Subtotal, "shipping_fee": paid.ShippingFee}
	if paid.Origin == linkedOrderOrigin {
		extra["origin"] = paid.Origin
	}
	if o.Status == StatusManualReview {
		// review_reason is cleared by the status change above, so the fact that
		// the order was parked travels in the event: the sales chat already got
		// the review notice and hears no second fact (spec 61 section 7a.2).
		extra["after_review"] = true
	}
	if err := s.appendEvent(ctx, tx, EventOrderPaid, paid, extra); err != nil {
		return gen.ShopOrderRow{}, err
	}
	// The partner's code of a running counter promo (counter_promo.go), behind
	// its own SAVEPOINT: before the letter is queued, so the letter prints it.
	s.issueCounterPromoTx(ctx, tx, paid)
	if paid.Origin != linkedOrderOrigin {
		s.enqueueOrderEmailTx(ctx, tx, EmailReceived, paid)
	}
	s.recordReferralTx(ctx, tx, paid)
	return paid, nil
}

// recordReferralTx writes the "Refer a friend" reward of a paid order that used
// a personal code. It runs under a SAVEPOINT: a failure here is logged and
// rolled back alone, and the friend's paid order commits regardless (AGENTS.md:
// best-effort writes inside a money transaction). The cashback itself is paid
// later by the referral.payout job, which the reward enqueues in this same
// transaction.
func (s *Service) recordReferralTx(ctx context.Context, tx pgx.Tx, o gen.ShopOrderRow) {
	if o.PromoCodeID == nil {
		return
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		s.logger.Warn("shop: could not open a savepoint, no referral reward written", "order_id", o.ID.String(), "error", err.Error())
		return
	}
	if err := referral.RecordFriendShopOrderTx(ctx, sp, o); err != nil {
		_ = sp.Rollback(ctx)
		s.logger.Error("shop: referral reward not written", "order_id", o.ID.String(), "error", err.Error())
		return
	}
	if err := sp.Commit(ctx); err != nil {
		s.logger.Error("shop: referral reward savepoint release failed", "order_id", o.ID.String(), "error", err.Error())
	}
}

// applySaleTx takes the order's goods off the shelf, locking the variant
// rows in id order first.
func (s *Service) applySaleTx(ctx context.Context, q *gen.Queries, o gen.ShopOrderRow) error {
	if err := q.LockShopOrderVariants(ctx, o.ID); err != nil {
		return fmt.Errorf("shop: lock the paid goods: %w", err)
	}
	if err := q.ApplyShopOrderSale(ctx, o.ID, o.OrgID); err != nil {
		return fmt.Errorf("shop: take the paid goods off the shelf: %w", err)
	}
	return nil
}

// The two causes of a manual_review order (shop_orders.review_reason, migration
// 0180). They need different people to do different things: a late payment
// whose goods are gone has its money (ship late, or refund), an unconfirmed
// payment may have none (settle the payment first).
const (
	// ReviewLatePaymentNoStock: the money was taken, the hold had ended and the
	// goods are gone. paid_at is set.
	ReviewLatePaymentNoStock = "late_payment_no_stock"
	// ReviewPaymentUnconfirmed: the provider's report is not trusted (SA-09),
	// the money may not have arrived. paid_at stays empty.
	ReviewPaymentUnconfirmed = "payment_unconfirmed"
	// ReviewSubscriptionLateCharge: money of a shop subscription attempt that
	// could no longer pay its cycle (spec 73 §5.5, migration 0249). paid_at is
	// set, nothing was taken off the shelf; the subscription's operator
	// decision (shopsub.ResolveLateCharge) refunds it or credits the cycle.
	// The shop's own Resolve does not act on it.
	ReviewSubscriptionLateCharge = "subscription_late_charge"
	// ReviewPromoCodeTaken: the money was taken, but the order's one-time
	// promo code (promo_batch.go) was held or used by another order by then
	// (a late payment of an expired or cancelled order). paid_at is set,
	// nothing was taken off the shelf; Resolve fulfils at the price paid or
	// refunds.
	ReviewPromoCodeTaken = "promo_code_taken"
)

// ParkSubscriptionLateChargeTx records, on the caller's transaction, money
// that arrived for the order of a shop subscription attempt that can no
// longer pay its cycle (spec 73 §5.5). The order goes to manual_review with
// ReviewSubscriptionLateCharge and paid_at: a pending one releases its hold
// (its goods go back on sale, nothing ships), an expired or cancelled one is
// reopened (ReopenShopOrderForReview, stock untouched), one already parked
// takes the new reason. An order already paid, shipped or refunded is left
// as it is. Lock order (spec 73 §5.1): the caller holds the payment intent,
// the subscription, the cycle and the attempt; the order and then its goods
// are locked here.
func ParkSubscriptionLateChargeTx(ctx context.Context, tx pgx.Tx, orderID, orgID uuid.UUID, meta map[string]any) (gen.ShopOrderRow, error) {
	q := gen.New(tx)
	o, err := q.GetShopOrderForUpdate(ctx, orderID, orgID)
	if err != nil {
		return gen.ShopOrderRow{}, fmt.Errorf("shop: load the late subscription order %s: %w", orderID, err)
	}
	if o.Origin != OriginSubscription {
		return gen.ShopOrderRow{}, fmt.Errorf("shop: order %s is not a subscription order", orderID)
	}
	if meta == nil {
		meta = map[string]any{}
	}
	meta["review_cause"] = ReviewSubscriptionLateCharge
	raw, err := json.Marshal(meta)
	if err != nil {
		return gen.ShopOrderRow{}, err
	}
	switch o.Status {
	case StatusPendingPayment:
		if err := q.LockShopOrderVariants(ctx, o.ID); err != nil {
			return gen.ShopOrderRow{}, fmt.Errorf("shop: lock the late order's goods: %w", err)
		}
		parked, err := q.SetShopOrderReview(ctx, o.ID, ReviewSubscriptionLateCharge, true, raw)
		if err != nil {
			return gen.ShopOrderRow{}, fmt.Errorf("shop: park the late subscription order: %w", err)
		}
		if err := q.JournalShopOrderHold(ctx, o.ID, o.OrgID, MoveRelease); err != nil {
			return gen.ShopOrderRow{}, fmt.Errorf("shop: journal release: %w", err)
		}
		return parked, nil
	case StatusExpired, StatusCancelled:
		reopened, err := q.ReopenShopOrderForReview(ctx, o.ID, ReviewSubscriptionLateCharge, raw)
		if err != nil {
			return gen.ShopOrderRow{}, fmt.Errorf("shop: reopen the late subscription order: %w", err)
		}
		return reopened, nil
	case StatusManualReview:
		if reviewReasonIs(o, ReviewSubscriptionLateCharge) {
			return o, nil
		}
		// Parked before for another cause (the payment was unconfirmed): its
		// hold was released then; only the cause and paid_at change.
		parked, err := q.SetShopOrderReview(ctx, o.ID, ReviewSubscriptionLateCharge, true, raw)
		if err != nil {
			return gen.ShopOrderRow{}, fmt.Errorf("shop: re-park the late subscription order: %w", err)
		}
		return parked, nil
	}
	return o, nil
}

// PayReviewedSubscriptionOrderTx pays, on the caller's transaction, a
// subscription order parked as ReviewSubscriptionLateCharge once an operator
// credited its money to the cycle (spec 73 §5.5, "credit the cycle"). The
// goods are checked again under their locks: when every tracked line is
// still there the order is paid like any other (markPaidTx: status, sale,
// event, letter) and paid=true; when one is not, nothing is written and
// paid=false (the order stays in review, only a refund is left). The caller
// has already moved the order's payment intent to succeeded and holds the
// locks before the order (spec 73 §5.1).
func (s *Service) PayReviewedSubscriptionOrderTx(ctx context.Context, tx pgx.Tx, orderID, orgID uuid.UUID, meta map[string]any) (paid bool, order gen.ShopOrderRow, err error) {
	q := gen.New(tx)
	o, err := q.GetShopOrderForUpdate(ctx, orderID, orgID)
	if err != nil {
		return false, gen.ShopOrderRow{}, fmt.Errorf("shop: load the reviewed subscription order %s: %w", orderID, err)
	}
	if o.Origin != OriginSubscription || !reviewReasonIs(o, ReviewSubscriptionLateCharge) {
		return false, o, newErr(http.StatusConflict, "shop.order_not_in_review",
			"this order is not a subscription payment waiting for a decision (it is "+o.Status+")")
	}
	if err := q.LockShopOrderVariants(ctx, o.ID); err != nil {
		return false, o, fmt.Errorf("shop: lock the reviewed order's goods: %w", err)
	}
	lines, err := q.ShopOrderShortages(ctx, o.ID)
	if err != nil {
		return false, o, fmt.Errorf("shop: read the reviewed order's goods: %w", err)
	}
	if short := shortLines(lines); len(short) > 0 {
		return false, o, nil
	}
	if meta == nil {
		meta = map[string]any{}
	}
	meta["paid_after"] = ReviewSubscriptionLateCharge
	paidOrder, err := s.markPaidTx(ctx, tx, q, o, meta)
	if err != nil {
		return false, o, err
	}
	return true, paidOrder, nil
}

// reviewReasonIs: the order is parked in manual_review for that reason.
func reviewReasonIs(o gen.ShopOrderRow, reason string) bool {
	return o.Status == StatusManualReview && o.ReviewReason != nil && *o.ReviewReason == reason
}

// MarkPaymentReviewTx is called by the payment webhook, inside its
// transaction, when a shop order's payment intent was parked in manual_review
// (the paid amount differs from the intent's, the provider's payment status
// is not one arena trusts). The money may or may not have arrived, so the
// order must not be left pending, where the expiry sweep would free its goods
// and expire it under a buyer who may have paid: it is parked in
// manual_review like a late payment whose goods are gone (the hold is
// released, v1.shop.order.manual_review is written, the order shows under
// the manual-review tab) and no letter goes out. Its paid_at stays empty: nothing is known to be paid
// (SB-02). When the payment then succeeds (the provider's next webhook, or the
// operator's transition of the payment intent) FulfillPaidOrderTx pays the
// order; when it fails, MarkPaymentFailedTx ends it. Until then the operator
// can ship it only after the payment succeeded (Ship).
// handled=false: not a shop payment. An order that is not pending any more
// is left alone.
func (s *Service) MarkPaymentReviewTx(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID, meta map[string]any) (handled bool, err error) {
	q := gen.New(tx)
	o, err := q.GetShopOrderByPaymentIntentForUpdate(ctx, paymentIntentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, fmt.Errorf("shop: load order of payment %s: %w", paymentIntentID, err)
	}
	if o.Status != StatusPendingPayment {
		return true, nil
	}
	if meta == nil {
		meta = map[string]any{}
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return true, err
	}
	if err := q.LockShopOrderVariants(ctx, o.ID); err != nil {
		return true, fmt.Errorf("shop: lock the parked order's goods: %w", err)
	}
	parked, err := q.SetShopOrderReview(ctx, o.ID, ReviewPaymentUnconfirmed, false, raw)
	if err != nil {
		return true, fmt.Errorf("shop: park order for payment review: %w", err)
	}
	if err := q.JournalShopOrderHold(ctx, o.ID, o.OrgID, MoveRelease); err != nil {
		return true, fmt.Errorf("shop: journal release: %w", err)
	}
	s.logger.Warn("shop: payment parked in manual_review; order parked with it", "order_id", o.ID.String())
	return true, s.appendEvent(ctx, tx, EventOrderManualReview, parked, map[string]any{
		"reason": ReviewPaymentUnconfirmed,
	})
}

// MarkPaymentFailedTx is called by the payment webhook, inside its
// transaction, when a shop order's payment failed for good (the hosted page
// expired unpaid, an asynchronous payment failed). A pending order expires
// and its goods go back on sale. handled=false: not a shop payment.
func (s *Service) MarkPaymentFailedTx(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID) (handled bool, err error) {
	q := gen.New(tx)
	o, err := q.GetShopOrderByPaymentIntentForUpdate(ctx, paymentIntentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, fmt.Errorf("shop: load order of payment %s: %w", paymentIntentID, err)
	}
	if reviewReasonIs(o, ReviewPaymentUnconfirmed) {
		// The payment was parked for review and the operator then decided it
		// failed: nothing was paid and the goods went back on sale when the
		// order was parked, so the order simply ends.
		if _, err := q.SetShopOrderStatus(ctx, o.ID, StatusExpired, nil, []byte(`{"expired_by":"payment_failed"}`)); err != nil {
			return true, fmt.Errorf("shop: expire order: %w", err)
		}
		return true, nil
	}
	if o.Status != StatusPendingPayment {
		return true, nil
	}
	if _, err := q.SetShopOrderStatus(ctx, o.ID, StatusExpired, nil, []byte(`{"expired_by":"payment_failed"}`)); err != nil {
		return true, fmt.Errorf("shop: expire order: %w", err)
	}
	if err := q.LockShopOrderVariants(ctx, o.ID); err != nil {
		return true, fmt.Errorf("shop: lock the expired order's goods: %w", err)
	}
	if err := q.JournalShopOrderHold(ctx, o.ID, o.OrgID, MoveRelease); err != nil {
		return true, fmt.Errorf("shop: journal release: %w", err)
	}
	return true, nil
}
