package shop

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// OrderView is an order with its lines and, when it has one, its payment.
type OrderView struct {
	gen.ShopOrderRow
	Items   []gen.ShopOrderItemRow
	Payment *gen.PaymentIntentRow
	// Events is the history of the delivery steps, oldest first. Only the
	// single-order answers read it; a list leaves it nil.
	Events []gen.ShopOrderEventRow
	// RefundHold tells why a refund keeps the goods on the shelf
	// ("" when none does):
	// fulfil, handed_over and ship then answer 409. Only the single-order
	// answers read it; a list leaves it "".
	RefundHold string
}

func (s *Service) view(ctx context.Context, q *gen.Queries, o gen.ShopOrderRow) (OrderView, error) {
	items, err := q.ListShopOrderItems(ctx, []uuid.UUID{o.ID})
	if err != nil {
		return OrderView{}, err
	}
	events, err := q.ListShopOrderEvents(ctx, o.ID, o.OrgID)
	if err != nil {
		return OrderView{}, err
	}
	hold, err := refundHold(ctx, q, o)
	if err != nil {
		return OrderView{}, err
	}
	v := OrderView{ShopOrderRow: o, Items: items, Events: events, RefundHold: hold}
	if o.PaymentIntentID != nil {
		pi, err := q.GetPaymentIntentByID(ctx, *o.PaymentIntentID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return OrderView{}, err
		}
		if err == nil {
			v.Payment = &pi
		}
	}
	return v, nil
}

// GetOrder reads one order of the organization. It never writes: refunds
// reach the order through the refund engine's projection (ProjectPaymentTx).
func (s *Service) GetOrder(ctx context.Context, orgID, id uuid.UUID) (OrderView, error) {
	if err := s.ready(); err != nil {
		return OrderView{}, err
	}
	o, err := s.q.GetShopOrder(ctx, id, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return OrderView{}, ErrOrderNotFound
	}
	if err != nil {
		return OrderView{}, err
	}
	return s.view(ctx, s.q, o)
}

// OrderFilter filters the order list (see gen.ListShopOrdersParams).
type OrderFilter struct {
	Status string
	// View is a tab of the list: ViewToShip, ViewUnpaid, ViewShipped or
	// ViewRefunds. "" is the whole list.
	View string
	// Step is a delivery step (fulfillment_step) among the orders that can
	// still move; "" is every step.
	Step   string
	Query  string
	From   *time.Time
	To     *time.Time
	Limit  int
	Offset int
}

var orderStatuses = map[string]bool{
	StatusPendingPayment: true, StatusPaid: true, StatusShipped: true, StatusCancelled: true,
	StatusExpired: true, StatusRefunded: true, StatusPartiallyRefunded: true, StatusManualReview: true,
}

// The tabs of the order list. to_ship is what a manager asks first thing in
// the morning: paid, something to hand over, not shipped yet.
const (
	ViewToShip  = "to_ship"
	ViewUnpaid  = "unpaid"
	ViewShipped = "shipped"
	ViewRefunds = "refunds"
)

var orderViews = map[string]bool{ViewToShip: true, ViewUnpaid: true, ViewShipped: true, ViewRefunds: true}

// OrderCounts is how many orders each tab of the list holds.
type OrderCounts = gen.ShopOrderCounts

// CountOrders counts the orders of every tab in one query.
func (s *Service) CountOrders(ctx context.Context, orgID uuid.UUID) (OrderCounts, error) {
	if err := s.ready(); err != nil {
		return OrderCounts{}, err
	}
	return s.q.CountShopOrders(ctx, orgID)
}

// ListOrders lists one page of orders, newest first, with their lines.
func (s *Service) ListOrders(ctx context.Context, orgID uuid.UUID, f OrderFilter) ([]OrderView, error) {
	out, _, err := s.ListOrdersPage(ctx, orgID, f)
	return out, err
}

// ListOrdersPage is ListOrders that also says whether another page follows:
// one row more than the page is read and left out, so an exact multiple of
// the page size has no empty last page (SA-37).
func (s *Service) ListOrdersPage(ctx context.Context, orgID uuid.UUID, f OrderFilter) (out []OrderView, more bool, err error) {
	if err := s.ready(); err != nil {
		return nil, false, err
	}
	if f.Status != "" && !orderStatuses[f.Status] {
		return nil, false, newErr(http.StatusBadRequest, "shop.invalid_filter", "status is not an order status")
	}
	if f.View != "" && !orderViews[f.View] {
		return nil, false, newErr(http.StatusBadRequest, "shop.invalid_filter", "view must be to_ship, unpaid, shipped or refunds")
	}
	if f.Step != "" && !fulfillmentSteps[f.Step] {
		return nil, false, newErr(http.StatusBadRequest, "shop.invalid_filter",
			"fulfillment_step must be waiting, packed, handed_over, delivered or failed")
	}
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Limit > 200 || f.Offset < 0 || f.Offset > 1_000_000 {
		return nil, false, newErr(http.StatusBadRequest, "shop.invalid_filter", "limit must be 1-200 and offset zero or more")
	}
	rows, err := s.q.ListShopOrders(ctx, gen.ListShopOrdersParams{
		OrgID: orgID, Status: f.Status, View: f.View, Step: f.Step, Query: strings.TrimSpace(f.Query), From: f.From, To: f.To,
		Limit: int32(f.Limit + 1), Offset: int32(f.Offset), //nolint:gosec // bounded above
	})
	if err != nil {
		return nil, false, err
	}
	if len(rows) > f.Limit {
		rows, more = rows[:f.Limit], true
	}
	out = make([]OrderView, 0, len(rows))
	if len(rows) == 0 {
		return out, false, nil
	}
	ids := make([]uuid.UUID, len(rows))
	for i, o := range rows {
		ids[i] = o.ID
	}
	items, err := s.q.ListShopOrderItems(ctx, ids)
	if err != nil {
		return nil, false, err
	}
	byOrder := map[uuid.UUID][]gen.ShopOrderItemRow{}
	for _, it := range items {
		byOrder[it.OrderID] = append(byOrder[it.OrderID], it)
	}
	for _, o := range rows {
		out = append(out, OrderView{ShopOrderRow: o, Items: byOrder[o.ID]})
	}
	return out, more, nil
}

// Ship marks a paid order shipped: the delivery step handed_over
// (SetFulfillmentStep), which writes v1.shop.order.shipped and the buyer's
// letter the first time. Shipping an order that is shipped already, and at
// handed_over, delivered or failed, only replaces a courier order's tracking
// note under the order's row lock: no step moves (a delivered order stays delivered, a
// failed one stays failed), no history row, no outbox event and no letter. A
// new try of a failed delivery is an explicit handed_over step
// (ApplyFulfillmentStep), not a note edit. Shipping an order parked in
// manual_review means the operator found the goods: they are taken off the
// shelf now, but only when they are free (stock left after every live hold);
// otherwise 409 shop.out_of_stock lists the short lines. actor names who did
// it and from where (its Tracking is ignored: trackingNote is the note).
func (s *Service) Ship(ctx context.Context, orgID, id uuid.UUID, trackingNote string, actor StepInput) (OrderView, error) {
	if err := s.ready(); err != nil {
		return OrderView{}, err
	}
	trackingNote = strings.TrimSpace(trackingNote)
	actor.Tracking = &trackingNote
	if err := validateStepInput(StepHandedOver, &actor); err != nil {
		return OrderView{}, err
	}
	if actor.ActorName == "" && actor.ActorUserID != nil {
		// Read on the pool BEFORE the transaction opens.
		actor.ActorName = s.authorName(ctx, StaffNoteAuthor{UserID: actor.ActorUserID})
	}
	var out gen.ShopOrderRow
	err := s.inTx(ctx, func(tx pgx.Tx, q *gen.Queries) error {
		o, err := q.GetShopOrderForUpdate(ctx, id, orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrOrderNotFound
		}
		if err != nil {
			return err
		}
		if o.Source == OrderSourceShopify {
			return ErrOrderHistoric
		}
		if trackingOnly(o) {
			out = o
			if o.DeliveryKind != DeliveryPickup && o.TrackingNote != trackingNote {
				out, err = q.SetShopOrderTracking(ctx, o.ID, trackingNote)
			}
			return err
		}
		res, err := s.SetFulfillmentStep(ctx, tx, orgID, id, StepHandedOver, actor)
		out = res.Order
		return err
	})
	if err != nil {
		return OrderView{}, err
	}
	return s.view(ctx, s.q, out)
}

// trackingOnly: the order was handed over already and sits at a step after
// that, so Ship can only edit a courier order's note. A closed order (refunded,
// cancelled, expired) goes through the step machine, which refuses it.
func trackingOnly(o gen.ShopOrderRow) bool {
	if o.ShippedAt == nil || o.DeliveryKind == DeliveryNone || OrderClosed(o) {
		return false
	}
	switch CurrentStep(o) {
	case StepHandedOver, StepDelivered, StepFailed:
		return true
	}
	return false
}

// Cancel cancels an order that is still waiting for its payment; its goods go
// back on sale. A paid order is not cancelled: it is refunded. After the
// commit the provider's hosted page is closed where the provider can do it,
// so a buyer who still has it open cannot pay for goods that went back on
// sale; a payment that slips through anyway is a late payment
// (FulfillPaidOrderTx). An order of a ticket cart (origin ticket_cart) is
// refused with 409 shop.order_linked_to_tickets: its hold ends with the
// tickets' checkout.
func (s *Service) Cancel(ctx context.Context, orgID, id uuid.UUID) (OrderView, error) {
	var (
		out  gen.ShopOrderRow
		page *gen.PaymentIntentRow
	)
	err := s.inTx(ctx, func(_ pgx.Tx, q *gen.Queries) error {
		o, err := q.GetShopOrderForUpdate(ctx, id, orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrOrderNotFound
		}
		if err != nil {
			return err
		}
		if o.Origin == "ticket_cart" {
			// Spec 71 section 6.5: the goods of a ticket cart are held and released
			// only together with the tickets' checkout, never on their own.
			return newErr(http.StatusConflict, "shop.order_linked_to_tickets",
				"this order belongs to a ticket purchase; its goods are released only together with the tickets")
		}
		if o.Origin == OriginSubscription && o.Status == StatusPendingPayment {
			// Spec 73 §5.4-§5.5: the order of a subscription attempt waits for
			// THAT attempt (a card charge whose answer may still come, a
			// payment link that may still be paid). Cancelling it here would
			// leave the attempt live and let a later payment pay a cancelled
			// order; the attempt is closed through the subscription
			// (cancel or pause it), which closes its order with it.
			return newErr(http.StatusConflict, "shop.order_linked_to_subscription",
				"this order is a payment of a subscription; cancel or pause the subscription instead")
		}
		if o.Status != StatusPendingPayment {
			return newErr(http.StatusConflict, "shop.order_not_cancellable",
				"only an order waiting for its payment can be cancelled; refund a paid one instead (this one is "+o.Status+")")
		}
		if o.PaymentIntentID != nil {
			pi, err := q.GetPaymentIntentByID(ctx, *o.PaymentIntentID)
			if err != nil {
				return err
			}
			if pi.State == "succeeded" || pi.State == "manual_review" {
				return newErr(http.StatusConflict, "shop.order_not_cancellable", "the buyer has already paid this order; refund it instead")
			}
			page = &pi
		}
		out, err = q.SetShopOrderStatus(ctx, o.ID, StatusCancelled, nil, nil)
		if err != nil {
			return err
		}
		if err := q.LockShopOrderVariants(ctx, o.ID); err != nil {
			return err
		}
		return q.JournalShopOrderHold(ctx, o.ID, o.OrgID, MoveRelease)
	})
	if err != nil {
		return OrderView{}, err
	}
	s.expirePage(ctx, orgID, out.ID, page)
	return s.view(ctx, s.q, out)
}

// expirePage closes the hosted page of a cancelled order, best effort.
func (s *Service) expirePage(ctx context.Context, orgID, orderID uuid.UUID, pi *gen.PaymentIntentRow) {
	if s.pages == nil || pi == nil || pi.ProviderPaymentID == nil || *pi.ProviderPaymentID == "" {
		return
	}
	if err := s.pages.ExpireHostedPage(refunds.WithPayment(ctx, pi.ID), orgID, pi.Provider, *pi.ProviderPaymentID); err != nil {
		s.logger.Warn("shop: could not close the cancelled order's payment page; a late payment is parked or paid by the webhook",
			"order_id", orderID.String(), "provider", pi.Provider, "error", err.Error())
	}
}

// RefundInput is one refund of a shop order. Amount nil refunds what is left.
type RefundInput struct {
	shortage    bool // set only by resolveRefund for a ticket cart
	OrgID       uuid.UUID
	OrderID     uuid.UUID
	Amount      *int64
	Reason      string
	RequestedBy string
	// IdempotencyKey is the Idempotency-Key of the call (1 to 255
	// characters, required): a repeat with the same key answers the first
	// refund and writes nothing, so a retry after a dropped answer can never
	// return the money twice.
	IdempotencyKey string
}

// RefundResult is the order after the refund and the refund itself.
type RefundResult struct {
	Order  OrderView
	Refund refunds.Refund
	// Replayed: the key had been used by an earlier call, whose refund this
	// is. Nothing new was written.
	Replayed bool
}

// MaxIdempotencyKeyLen is the longest Idempotency-Key a refund call accepts.
const MaxIdempotencyKeyLen = 255

// Refund returns money of a paid order through its payment provider. The
// refunds row is written on the order's payment intent and approved in one
// transaction under the payment's lock (the refund engine's rule: the sum
// of a payment's live refunds can never exceed it), then the engine drives it
// to the provider after the commit. The order's status and refunded amount
// follow what the provider accepted: refunded when all of it went back,
// partially_refunded when some did. Stock is never put back automatically
// (opened or shipped goods); the operator corrects it in the variant list.
func (s *Service) Refund(ctx context.Context, in RefundInput) (RefundResult, error) {
	key, reason, err := refundRequestChecks(in)
	if err != nil {
		return RefundResult{}, err
	}
	if err := s.ready(); err != nil {
		return RefundResult{}, err
	}
	// The payment's refund lock is taken before the order's row lock, the
	// order every refund writer follows (the engine's reversal projects the
	// order under the payment lock).
	peek, err := s.q.GetShopOrder(ctx, in.OrderID, in.OrgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return RefundResult{}, ErrOrderNotFound
	}
	if err != nil {
		return RefundResult{}, err
	}
	var res RefundTxResult
	err = s.inTx(ctx, func(tx pgx.Tx, q *gen.Queries) error {
		var lerr error
		res, lerr = s.refundLockedTx(ctx, tx, q, in, key, reason, peek)
		return lerr
	})
	refundID, amount, currency, replayed := res.RefundID, res.Amount, res.Currency, res.Replayed
	if err != nil {
		return RefundResult{}, err
	}

	var r refunds.Refund
	if s.refunds != nil {
		// On a replay Drive is the repeat's job too: it returns an answered
		// refund unchanged and sends one that was recorded but never reached
		// the provider (the first call's connection was cut).
		r, err = s.refunds.Drive(ctx, refundID)
		if err != nil {
			// The refund is recorded and approved; refund.sweep retries it.
			s.logger.Error("shop: driving the refund failed; refund.sweep retries it",
				"refund_id", refundID.String(), "order_id", in.OrderID.String(), "error", err.Error())
		}
	}
	if r.ID == uuid.Nil {
		r = refunds.Refund{ID: refundID, State: refunds.StateProviderPending, Amount: amount, Currency: currency}
		if replayed {
			if row, gerr := s.q.GetRefundByID(ctx, refundID); gerr == nil {
				r = refunds.Refund{ID: row.ID, State: row.State, Amount: row.Amount, Currency: row.Currency,
					ProviderRefundID: row.ProviderRefundID, FailureReason: row.FailureReason}
			}
		}
	}
	if _, err := s.SyncRefunds(ctx, in.OrgID, in.OrderID); err != nil {
		return RefundResult{}, err
	}
	view, err := s.GetOrder(ctx, in.OrgID, in.OrderID)
	if err != nil {
		return RefundResult{}, err
	}
	return RefundResult{Order: view, Refund: r, Replayed: replayed}, nil
}

// RefundTxResult is the refund RefundTx recorded (or found, on a replay of
// the same key) on the caller's transaction.
type RefundTxResult struct {
	RefundID uuid.UUID
	Amount   int64
	Currency string
	// Replayed: the key had been used by an earlier call, whose refund this
	// is. Nothing new was written.
	Replayed bool
}

// RefundTx records and approves a refund of a shop order on the CALLER's
// transaction (spec 73 §5.5: the subscription's late-charge decision refunds
// in the same transaction that decides the cycle). It runs exactly the
// checks and writes of Refund — the payment's refund lock (reentrant on the
// same transaction), a key-share lock on the payment intent, the order's row
// lock, the replay lookup by key, the balance under those locks — and drives
// nothing: after its COMMIT the caller calls FinishRefund, as Refund does
// after its own. Lock order (spec 73 §5.1): the caller may already hold the
// payment's refund lock and the payment intent; the order is locked here.
func (s *Service) RefundTx(ctx context.Context, tx pgx.Tx, in RefundInput) (RefundTxResult, error) {
	key, reason, err := refundRequestChecks(in)
	if err != nil {
		return RefundTxResult{}, err
	}
	if err := s.ready(); err != nil {
		return RefundTxResult{}, err
	}
	q := s.q.WithTx(tx)
	peek, err := q.GetShopOrder(ctx, in.OrderID, in.OrgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return RefundTxResult{}, ErrOrderNotFound
	}
	if err != nil {
		return RefundTxResult{}, err
	}
	return s.refundLockedTx(ctx, tx, q, in, key, reason, peek)
}

// FinishRefund is what Refund does after its commit, for a refund recorded
// with RefundTx: the engine drives it to the provider (a failure is left to
// refund.sweep) and the order takes in what already went back.
func (s *Service) FinishRefund(ctx context.Context, orgID, orderID, refundID uuid.UUID) (refunds.Refund, error) {
	var r refunds.Refund
	if s.refunds != nil {
		var err error
		r, err = s.refunds.Drive(ctx, refundID)
		if err != nil {
			s.logger.Error("shop: driving the refund failed; refund.sweep retries it",
				"refund_id", refundID.String(), "order_id", orderID.String(), "error", err.Error())
		}
	}
	if r.ID == uuid.Nil {
		row, err := s.q.GetRefundByID(ctx, refundID)
		if err != nil {
			return refunds.Refund{}, err
		}
		r = refunds.Refund{ID: row.ID, State: row.State, Amount: row.Amount, Currency: row.Currency,
			ProviderRefundID: row.ProviderRefundID, FailureReason: row.FailureReason}
	}
	if _, err := s.SyncRefunds(ctx, orgID, orderID); err != nil {
		return r, err
	}
	return r, nil
}

// refundRequestChecks validates the key and the reason of a refund request
// before anything is read (Refund and RefundTx share it).
func refundRequestChecks(in RefundInput) (key, reason string, err error) {
	key = strings.TrimSpace(in.IdempotencyKey)
	if suffix, reserved := strings.CutPrefix(key, "shortage:"); reserved && !in.shortage {
		if id, err := uuid.Parse(suffix); err == nil && id.String() == suffix {
			return "", "", errKeyReused()
		}
	}
	if key == "" || len(key) > MaxIdempotencyKeyLen {
		return "", "", newErr(http.StatusBadRequest, "shop.idempotency_key_required",
			"an Idempotency-Key header of 1 to 255 characters is required")
	}
	reason = strings.TrimSpace(in.Reason)
	if !textOK(reason, MaxNoteLen) {
		return "", "", invalid("shop.text_too_long", "reason is limited to 2000 characters")
	}
	return key, reason, nil
}

// refundLockedTx is the transactional part of a refund: the payment's refund
// lock, the order's row lock, the replay lookup, the checks, the refund row
// and its approval, all on tx. peek is the order as read before the locks.
func (s *Service) refundLockedTx(ctx context.Context, tx pgx.Tx, q *gen.Queries, in RefundInput, key, reason string,
	peek gen.ShopOrderRow) (RefundTxResult, error) {
	var (
		refundID uuid.UUID
		amount   int64
		currency string
		replayed bool
	)
	err := func() error {
		if peek.PaymentIntentID != nil {
			if err := refunds.LockPayment(ctx, tx, *peek.PaymentIntentID); err != nil {
				return err
			}
			// The refund insert takes a key-share lock through its payment FK.
			// Take it before the shop order, in the same order as settlement.
			if _, err := tx.Exec(ctx, `SELECT 1 FROM payment_intents WHERE id = $1 FOR KEY SHARE`, *peek.PaymentIntentID); err != nil {
				return err
			}
		}
		o, err := q.GetShopOrderForUpdate(ctx, in.OrderID, in.OrgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrOrderNotFound
		}
		if err != nil {
			return err
		}
		if !sameUUID(o.PaymentIntentID, peek.PaymentIntentID) {
			return newErr(http.StatusConflict, "shop.order_changed", "the order changed while the refund was being prepared; try again")
		}
		// Release the shared key only after a definitive refusal. The order
		// lock serializes retries and rollback restores the old key.
		if in.shortage {
			if _, err := tx.Exec(ctx, `UPDATE refunds SET idempotency_key = NULL
				WHERE org_id = $1 AND shop_order_id = $2 AND idempotency_key = $3 AND state = 'failed'`,
				in.OrgID, o.ID, key); err != nil {
				return err
			}
		}
		// A repeated call finds its refund before any other check: the
		// first call may have used up what was left of the order.
		prior, perr := q.GetShopRefundByKey(ctx, in.OrgID, key)
		if perr != nil && !errors.Is(perr, pgx.ErrNoRows) {
			return perr
		}
		if perr == nil {
			if prior.ShopOrderID == nil || *prior.ShopOrderID != in.OrderID || (in.Amount != nil && *in.Amount != prior.Amount) {
				return errKeyReused()
			}
			refundID, amount, replayed = prior.ID, prior.Amount, true
			return nil
		}
		// Only a replay can follow a completed decision. Check under the
		// same lock as fulfil, after looking up the shared refund key.
		if in.shortage && !reviewReasonIs(o, ReviewLatePaymentNoStock) {
			return notInReview(o)
		}
		if o.Source == OrderSourceShopify {
			return ErrOrderHistoric
		}
		switch o.Status {
		case StatusPaid, StatusShipped, StatusPartiallyRefunded, StatusManualReview:
		default:
			return newErr(http.StatusConflict, "shop.order_not_refundable", "only a paid order can be refunded; this one is "+o.Status)
		}
		if o.PaymentIntentID == nil {
			return newErr(http.StatusConflict, "shop.order_not_refundable", "this order was not paid through arena and cannot be refunded here")
		}
		pi, err := q.GetPaymentIntentByID(ctx, *o.PaymentIntentID)
		if err != nil {
			return err
		}
		if pi.State != "succeeded" {
			return newErr(http.StatusConflict, "shop.order_not_refundable", "the payment of this order is "+pi.State+", not succeeded")
		}
		remaining, err := RefundBalance(ctx, q, o, pi.ID, pi.Amount)
		if err != nil {
			return err
		}
		amount, currency = remaining, o.Currency
		if in.Amount != nil {
			amount = *in.Amount
		}
		if remaining <= 0 {
			return newErr(http.StatusConflict, "shop.nothing_to_refund", "No refundable amount remains on this order.")
		}
		if amount <= 0 || amount > remaining {
			e := invalid("shop.invalid_refund_amount",
				fmt.Sprintf("amount_minor must be between 1 and %d (what is left of the order)", remaining))
			e.Details = map[string]any{"refundable_minor": remaining}
			return e
		}
		// A dispute at the buyer's bank refuses the refund (refunds/disputed.go).
		if err := refunds.CheckDisputesTx(ctx, tx, pi.ID, amount); err != nil {
			return disputeErr(err)
		}
		var reasonPtr, byPtr *string
		if reason != "" {
			reasonPtr = &reason
		}
		if in.RequestedBy != "" {
			by := in.RequestedBy
			byPtr = &by
		}
		row, err := q.InsertRefund(ctx, pi.ID, o.OrgID, amount, o.Currency, reasonPtr, byPtr)
		if err != nil {
			return err
		}
		if err := q.SetShopRefundKey(ctx, row.ID, o.ID, key); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				// The key was taken by a refund of another payment between
				// the lookup and the write (that payment's lock is not ours).
				return errKeyReused()
			}
			return err
		}
		if _, err := refunds.MarkApprovedTx(ctx, tx, row.ID, pi.Provider); err != nil {
			return fmt.Errorf("shop: approve refund: %w", err)
		}
		refundID = row.ID
		return nil
	}()
	return RefundTxResult{RefundID: refundID, Amount: amount, Currency: currency, Replayed: replayed}, err
}

// RefundBalance reads the remaining balance under the order's row lock and
// the payment's refund lock. The amount is in the payment's minor units.
func RefundBalance(ctx context.Context, q *gen.Queries, o gen.ShopOrderRow, paymentID uuid.UUID, paymentAmount int64) (int64, error) {
	if o.Origin == "ticket_cart" {
		totals, err := q.SumShopOrderPaymentRefunds(ctx, o.ID)
		if err != nil {
			return 0, err
		}
		paymentLive, err := q.SumNonFailedRefundsByIntent(ctx, paymentID)
		if err != nil {
			return 0, err
		}
		orderTotal := o.Total
		if deliveryWithheld(o) {
			orderTotal -= o.ShippingFee
		}
		return shopRefundBalance(orderTotal, totals.Live, paymentAmount, paymentLive), nil
	}

	_, live, liveGoods, err := q.SumShopPaymentRefunds(ctx, paymentID)
	if err != nil {
		return 0, err
	}
	remaining := min(o.Total, paymentAmount) - live
	if deliveryWithheld(o) {
		remaining = min(remaining, o.Total-o.ShippingFee-liveGoods)
	}
	return max(remaining, 0), nil
}

// deliveryWithheld reports whether a refund of o keeps its delivery fee back:
// only when the order was shipped (ShippedAt set) and charged a fee, whatever
// its lines (a sale line or not). An order never shipped (paid with no stock,
// cancelled before sending) refunds everything paid, delivery included, and
// becomes refunded only when its whole total went back.
func deliveryWithheld(o gen.ShopOrderRow) bool {
	return o.ShippedAt != nil && o.ShippingFee > 0
}

// disputeErr turns a refunds dispute refusal into the shop's error with the
// same status, code (refund.payment_disputed) and details; any other error
// passes through.
func disputeErr(err error) error {
	if ref, ok := refunds.AsDisputeRefusal(err); ok {
		e := newErr(ref.Status, ref.Code, ref.Message)
		e.Details = ref.Details
		return e
	}
	return err
}

func errKeyReused() *Error {
	return newErr(http.StatusConflict, "shop.idempotency_key_reused",
		"this Idempotency-Key was already used for a different refund request")
}

func shopRefundBalance(orderTotal, orderLive, paymentTotal, paymentLive int64) int64 {
	return max(min(orderTotal-orderLive, paymentTotal-paymentLive), 0)
}

// SyncRefunds folds the order's succeeded refunds into it (see
// syncRefundsTx), in a transaction of its own.
func (s *Service) SyncRefunds(ctx context.Context, orgID, id uuid.UUID) (gen.ShopOrderRow, error) {
	var out gen.ShopOrderRow
	err := s.inTx(ctx, func(tx pgx.Tx, q *gen.Queries) error {
		o, err := q.GetShopOrderForUpdate(ctx, id, orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrOrderNotFound
		}
		if err != nil {
			return err
		}
		out, err = s.syncRefundsTx(ctx, tx, q, o)
		return err
	})
	return out, err
}

// ProjectPaymentTx is the refund engine's projection hook
// (refunds.Options.ProjectPayment): on the engine's transaction it folds the
// payment's succeeded refunds into the shop order the payment paid for. A
// payment of no shop order is left alone.
func (s *Service) ProjectPaymentTx(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID) error {
	q := gen.New(tx)
	o, err := q.GetShopOrderByPaymentIntentForUpdate(ctx, paymentIntentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.syncRefundsTx(ctx, tx, q, o)
	return err
}

// syncRefundsTx sets refunded_minor to what the order's payment got back
// through SUCCEEDED refunds (a pending refund may still fail) and the status
// that follows (refundStatus); o must be locked. When more went back than the
// order knew, v1.shop.order.refunded is written; when less (a succeeded
// refund the provider reversed), the order returns to the status it had.
func (s *Service) syncRefundsTx(ctx context.Context, tx pgx.Tx, q *gen.Queries, o gen.ShopOrderRow) (gen.ShopOrderRow, error) {
	if o.PaymentIntentID == nil {
		return o, nil
	}
	totals, err := q.SumShopOrderPaymentRefunds(ctx, o.ID)
	if err != nil {
		return o, err
	}
	accepted := min(totals.Accepted, o.Total)
	status := refundStatus(o, accepted, totals.Cashback)
	if (status == StatusPartiallyRefunded || status == StatusManualReview) &&
		deliveryWithheld(o) && accepted > 0 && accepted >= o.Total-o.ShippingFee {
		// A shipped order refunded down to its delivery fee has given back
		// all it can (see deliveryWithheld).
		status = StatusRefunded
	}
	if accepted == o.RefundedMinor && status == o.Status {
		return o, nil
	}
	out, err := q.SetShopOrderRefunded(ctx, o.ID, status, accepted)
	if err != nil {
		return o, err
	}
	// A fully refunded order puts its goods back on the shelf, once
	// (restock.go); a partial refund or goods already handed over restock
	// nothing.
	if err := s.restockRefundedTx(ctx, q, out); err != nil {
		return o, err
	}
	if accepted < o.RefundedMinor {
		s.logger.Warn("shop: a refund the order counted did not go through; its refunded amount went down",
			"order_id", o.ID.String(), "was", o.RefundedMinor, "now", accepted, "status", status)
		return out, nil
	}
	if accepted > o.RefundedMinor {
		if err := s.appendEvent(ctx, tx, EventOrderRefunded, out, map[string]any{
			"refunded_now": accepted - o.RefundedMinor,
		}); err != nil {
			return out, err
		}
		// The buyer is told in the same transaction that records the refund
		// as accepted, so a refund always has its letter queued and a rolled
		// back one never does. The letter can never fail the refund.
		s.enqueueRefundEmailTx(ctx, tx, out)
		return out, nil
	}
	return out, nil
}

// requireSucceededPayment refuses with 409 shop.payment_unconfirmed unless the
// order's payment intent succeeded.
func requireSucceededPayment(ctx context.Context, q *gen.Queries, o gen.ShopOrderRow) error {
	state := "missing"
	if o.PaymentIntentID != nil {
		pi, err := q.GetPaymentIntentByID(ctx, *o.PaymentIntentID)
		if err != nil {
			return err
		}
		state = pi.State
	}
	if state != "succeeded" {
		return newErr(http.StatusConflict, "shop.payment_unconfirmed",
			"the payment of this order is "+state+", not succeeded; settle the payment before shipping")
	}
	return nil
}

// Why a refund keeps an order's goods on the shelf (OrderView.RefundHold).
const (
	// RefundHoldInProgress: a refund of the goods is not settled yet; the
	// money may still go back (409 shop.refund_in_progress).
	RefundHoldInProgress = "in_progress"
	// RefundHoldPartialRefund: the order is parked in manual_review and part
	// of its money already went back; the operator refunds the rest or
	// reviews the order (409 shop.partial_refund_review). Also an order whose
	// whole payment went back while no refund names it (wholePaymentReturned).
	RefundHoldPartialRefund = "partial_refund"
	RefundHoldShipping      = "shipping_refunded"
)

// refundHold tells why a refund of the order keeps its goods on the shelf, ""
// when none does: RefundHoldInProgress for a refund of the goods that is not
// settled yet (the money may still go back), RefundHoldPartialRefund for an
// order parked in manual_review of which part of the money already went back
// (a succeeded refund), and for goods of a cart whose whole payment went back
// although no refund names them. A "Refer a friend" cashback never holds the goods. A
// paid order can ship after a settled refund up to the goods value (SA-10).
func refundHold(ctx context.Context, q *gen.Queries, o gen.ShopOrderRow) (string, error) {
	if o.PaymentIntentID == nil {
		return "", nil
	}
	totals, err := q.SumShopOrderPaymentRefunds(ctx, o.ID)
	if err != nil {
		return "", err
	}
	if totals.Pending > 0 {
		return RefundHoldInProgress, nil
	}
	// Read settled refunds directly, even before the order projection catches up.
	if totals.Accepted > 0 && o.ShippedAt == nil && o.ShippingFee > 0 &&
		o.Status != StatusRefunded && totals.Accepted > o.Total-o.ShippingFee {
		return RefundHoldShipping, nil
	}
	if o.Status == StatusManualReview && totals.Accepted > 0 {
		return RefundHoldPartialRefund, nil
	}
	if o.CheckoutSessionID != nil && o.Status != StatusRefunded && totals.Accepted < o.Total {
		returned, err := wholePaymentReturned(ctx, q, *o.PaymentIntentID)
		if err != nil {
			return "", err
		}
		if returned {
			return RefundHoldPartialRefund, nil
		}
	}
	return "", nil
}

// wholePaymentReturned: nothing is left of the payment, whatever its refunds
// name. In a cart with tickets a refund made in the provider's dashboard can
// take the goods' money along without naming their order.
func wholePaymentReturned(ctx context.Context, q *gen.Queries, paymentID uuid.UUID) (bool, error) {
	var returned bool
	err := q.DB().QueryRow(ctx, `SELECT pi.amount > 0 AND pi.amount <= COALESCE((SELECT SUM(r.amount) FROM refunds r
			WHERE r.payment_intent_id = pi.id AND r.settlement = 'provider' AND r.state = 'succeeded'), 0)
		FROM payment_intents pi WHERE pi.id = $1`, paymentID).Scan(&returned)
	return returned, err
}

// requireNoRefundHold returns 409 while refundHold names a reason. Call it under
// the order's row lock, after the status checks of the action.
//
// Why the row lock is enough although not every refund writer takes it. The
// shop's own refund (Refund, also behind resolve refund_and_cancel) takes the
// payment's refund lock and then this row lock, so it is strictly before or
// after the check. The flat POST /v1/refunds takes the same two locks for a
// shop order. A refund made in the provider's dashboard
// (refunds.RecordDashboardRefund) takes only the payment's refund lock. For
// it: the count runs after this row lock is held and, under READ
// COMMITTED, sees every refund committed before it started; a refund that
// commits later is ordered after the goods left, the same as a refund asked
// for a moment after the hand-over, which arena allows for a shipped order
// anyway. A dashboard refund is money the provider already returned, which
// no lock in arena could stop, and it arrives settled. The projection of
// those refunds onto the order (ProjectPaymentTx) does take this row lock
// after the payment lock, so the status and refunded_minor never race the
// hand-over.
func requireNoRefundHold(ctx context.Context, q *gen.Queries, o gen.ShopOrderRow) error {
	hold, err := refundHold(ctx, q, o)
	if err != nil {
		return err
	}
	switch hold {
	case RefundHoldShipping:
		return newErr(http.StatusConflict, "shop.shipping_refunded",
			"the refund includes part of the shipping fee. Refund the balance before closing the order")
	case RefundHoldInProgress:
		return newErr(http.StatusConflict, "shop.refund_in_progress",
			"a refund of this order is in progress; the goods stay on the shelf until the provider settles it")
	case RefundHoldPartialRefund:
		return newErr(http.StatusConflict, "shop.partial_refund_review",
			"part of the money of this order already went back to the buyer; refund the rest or review the order before the goods leave")
	}
	return nil
}

func sameUUID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// CourierTextFor is the courier text of one order of the organization.
func (s *Service) CourierTextFor(ctx context.Context, orgID, id uuid.UUID) (string, error) {
	if err := s.ready(); err != nil {
		return "", err
	}
	o, err := s.q.GetShopOrder(ctx, id, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrOrderNotFound
	}
	if err != nil {
		return "", err
	}
	items, err := s.q.ListShopOrderItems(ctx, []uuid.UUID{o.ID})
	if err != nil {
		return "", err
	}
	return CourierText(o, items), nil
}
