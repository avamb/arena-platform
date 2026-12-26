// operator_decision_ticket.go: how an operator settles a parked payment of a
// ticket order (a shared cart with goods has operator_decision_linked.go).
//
//   - succeeded: the money is there. The tickets are issued when the places
//     are still held, or can all be taken again at the prices the buyer paid.
//     Otherwise nothing changes. A date or an event that is cancelled, deleted
//     or over is refused first (date_still_on.go).
//   - failed: there is no money (the provider declined it, or returned it on
//     its own side). The checkout and the order are closed, the hold is freed.
//   - a full refund through POST /v1/refunds closes them the same way when it
//     is approved (closeReviewForRefundTx).
//
// Locks, as the webhook takes them: payment, checkout, reservation, order, then
// the sessions row.
package hcheckout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// ReviewConflictError refuses a decision about a ticket payment. Nothing was
// written; the caller answers 409 with the code.
type ReviewConflictError struct{ Code, Message string }

func (e *ReviewConflictError) Error() string { return e.Code + ": " + e.Message }

func reviewConflict(code, message string) error {
	return &ReviewConflictError{Code: "payment_intent." + code, Message: message}
}

// errNotTicketReview: the row is not a ticket payment this file decides.
var errNotTicketReview = errors.New("not a parked ticket payment")

const (
	eventOperatorTicketSucceeded = "operator.ticket.succeeded"
	eventOperatorTicketFailed    = "operator.ticket.failed"
	eventOperatorTicketRefunded  = "operator.ticket.refunded"

	reasonOperatorPaymentFailed   = "operator_payment_failed"
	reasonOperatorPaymentRefunded = "operator_payment_refunded"
)

// errNoMoney refuses every way out but "failed" for a payment with no money
// behind it. As a succeeded one, or with a refund the provider can only
// refuse, it would block the other payment of its checkout for good.
var errNoMoney = reviewConflict("no_money",
	"no money was charged for this payment, there is nothing to sell or to return: set the payment to failed")

// noMoneyBehind reports a parked payment the provider took no money for: a
// test card on a live account, or an order the provider did not know and has
// not just reported paid (askUnknownOrder).
func noMoneyBehind(ctx context.Context, pi gen.PaymentIntentRow) bool {
	if pi.State != "manual_review" {
		return false
	}
	switch derefStr(pi.FailureCode) {
	case allpay.FailureTestPayment:
		return true
	case allpay.FailureOrderNotFound:
		return !foundPaid(ctx, pi.ID)
	}
	return false
}

// ticketReview is a ticket payment with everything its decision touches,
// locked.
type ticketReview struct {
	pi   gen.PaymentIntentRow
	cs   gen.CheckoutSessionRow
	hold gen.HoldCheckoutRow
	ord  *gen.OrderRow
}

// second reports an extra payment of a checkout another payment completed.
func (t ticketReview) second() bool {
	return derefStr(t.pi.FailureCode) == failureCodeDoublePayment || t.cs.State == "completed"
}

// lockTicketReviewTx locks the checkout, the reservation and the order of a
// payment the caller has locked. A cart with goods is errNotTicketReview.
func (h *Handler) lockTicketReviewTx(ctx context.Context, tx pgx.Tx, q *gen.Queries, pi gen.PaymentIntentRow) (ticketReview, error) {
	t := ticketReview{pi: pi}
	if pi.CheckoutSessionID == nil {
		return t, errNotTicketReview
	}
	goods, err := paysForGoodsTx(ctx, tx, pi)
	if err != nil {
		return t, err
	}
	if goods {
		return t, errNotTicketReview
	}
	if t.cs, err = q.LockCheckoutSessionForPayment(ctx, *pi.CheckoutSessionID); err != nil {
		return t, fmt.Errorf("lock checkout: %w", err)
	}
	if t.cs.OrgID != pi.OrgID {
		return t, errNotTicketReview
	}
	if t.hold, err = q.LockHoldAfterCheckout(ctx, t.cs.ReservationID); err != nil {
		if isLockNotAvailable(err) {
			return t, reviewConflict("busy", "the hold is being changed right now, try again")
		}
		return t, fmt.Errorf("lock reservation: %w", err)
	}
	ord, err := q.GetOrderByCheckoutSession(ctx, t.cs.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, nil
	}
	if err == nil {
		ord, err = q.LockOrderForUpdate(ctx, ord.ID, pi.OrgID)
	}
	if err != nil {
		return t, fmt.Errorf("lock order: %w", err)
	}
	t.ord = &ord
	return t, nil
}

// paysForGoodsTx reports whether the payment settles goods of its cart, by the
// rule of the other linked paths (linkedGoodsOfTicketPaymentSQL): goods closed
// before a tickets-only payment do not count.
func paysForGoodsTx(ctx context.Context, tx pgx.Tx, pi gen.PaymentIntentRow) (goods bool, err error) {
	if pi.ShopAmount > 0 {
		return true, nil
	}
	if err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM shop_orders o JOIN shop_order_items i ON i.order_id = o.id
		WHERE o.checkout_session_id = $1 AND o.org_id = $2 AND o.origin = 'ticket_cart' AND `+linkedGoodsOfTicketPaymentSQL+`)`,
		*pi.CheckoutSessionID, pi.OrgID).Scan(&goods); err != nil {
		return false, fmt.Errorf("look for goods of the checkout: %w", err)
	}
	return goods, nil
}

func isLockNotAvailable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03"
}

// DecideTicketPaymentTx settles a parked ticket payment on the caller's
// transaction, which must be rolled back on an error. A repeat of a decision
// already taken returns changed=false.
func (h *Handler) DecideTicketPaymentTx(ctx context.Context, tx pgx.Tx, intentID uuid.UUID, outcome string, operatorID uuid.UUID) (gen.PaymentIntentRow, bool, error) {
	q := gen.New(tx)
	// The lock every refund of the payment takes first.
	if err := refunds.LockPayment(ctx, tx, intentID); err != nil {
		return gen.PaymentIntentRow{}, false, fmt.Errorf("lock payment: %w", err)
	}
	pi, err := q.GetPaymentIntentByIDForUpdate(ctx, intentID)
	if err != nil {
		return pi, false, err
	}
	eventType := eventOperatorTicketSucceeded
	if outcome == "failed" {
		eventType = eventOperatorTicketFailed
	} else if outcome != "succeeded" {
		return pi, false, errNotTicketReview
	}
	if pi.State == outcome {
		var decided bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_intent_events
			WHERE payment_intent_id = $1 AND event_type = $2)`, pi.ID, eventType).Scan(&decided); err != nil {
			return pi, false, err
		}
		if decided {
			return pi, false, nil
		}
		return pi, false, errNotTicketReview
	}
	if isTerminalPaymentIntentState(pi.State) || pi.CheckoutSessionID == nil {
		return pi, false, errNotTicketReview
	}
	if pi.State != "manual_review" {
		// Only the provider says whether its own payment went through. Money
		// taken outside arena is what the operator says it is.
		if outcome == "failed" || !validPaymentIntentTransitions[pi.State][outcome] {
			return pi, false, errNotTicketReview
		}
		if e, ok := paymodules.Registry().Get(pi.Provider); ok && e.Implemented() {
			return pi, false, reviewConflict("provider_confirms", "the payment provider has not confirmed this payment yet")
		}
	}
	if operatorID == uuid.Nil {
		return pi, false, reviewConflict("operator_required", "a signed-in person decides about a payment")
	}
	t, err := h.lockTicketReviewTx(ctx, tx, q, pi)
	if err != nil {
		return pi, false, err
	}
	if outcome == "succeeded" {
		if err := h.canIssueTx(ctx, tx, t); err != nil {
			return pi, false, err
		}
	}
	updated, err := q.UpdatePaymentIntentStateGuarded(ctx, pi.ID, pi.State, outcome, nil, nil, nil, nil, nil, nil)
	if err != nil {
		return pi, false, err
	}
	if err := recordOperatorDecisionTx(ctx, q, pi, updated.State, eventType, operatorID); err != nil {
		return pi, false, err
	}
	if outcome == "succeeded" {
		err = h.issueReviewedTicketsTx(ctx, tx, t, updated, eventType)
	} else {
		err = closeTicketReviewTx(ctx, tx, t, reasonOperatorPaymentFailed)
	}
	return updated, err == nil, err
}

func recordOperatorDecisionTx(ctx context.Context, q *gen.Queries, before gen.PaymentIntentRow, state, eventType string, operatorID uuid.UUID) error {
	providerID := derefStr(before.ProviderPaymentID)
	if providerID == "" {
		providerID = "operator:" + before.ID.String()
	}
	payload, err := json.Marshal(map[string]string{
		"operator_id": operatorID.String(), "from": before.State,
		"failure_code": derefStr(before.FailureCode), "outcome": eventType[strings.LastIndex(eventType, ".")+1:],
	})
	if err != nil {
		return err
	}
	_, err = q.InsertPaymentIntentEvent(ctx, before.ID, providerID, eventType, payload, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		// The payment came back to review after the same decision (closed as
		// failed, then reported paid): the new decision is a new record.
		_, err = q.InsertPaymentIntentEvent(ctx, before.ID, "operator:"+uuid.NewString(), eventType, payload, &state)
	}
	if err != nil {
		return fmt.Errorf("record the decision: %w", err)
	}
	return nil
}

// canIssueTx refuses "succeeded" for a payment that did not bring exactly the
// order's money, or whose money is on its way back.
func (h *Handler) canIssueTx(ctx context.Context, tx pgx.Tx, t ticketReview) error {
	if noMoneyBehind(ctx, t.pi) {
		return errNoMoney
	}
	if t.second() {
		return reviewConflict("second_payment", "another payment paid this checkout, this one can only be returned")
	}
	switch derefStr(t.pi.FailureCode) {
	case "", failureCodePaidAfterFailure, allpay.FailureOrderNotFound: // the last one is found by now
	case failureCodeRefundedBeforePayment:
		return reviewConflict("already_refunded", "the provider has returned this money, set the payment to failed")
	default:
		return reviewConflict("refund_only", "this payment does not match its order ("+*t.pi.FailureCode+"), it can only be returned")
	}
	return h.checkPaysOrderTx(ctx, tx, t)
}

// checkPaysOrderTx: the payment is exactly the price of the checkout and of
// its order, nothing of it was returned, and no other payment may pay it.
func (h *Handler) checkPaysOrderTx(ctx context.Context, tx pgx.Tx, t ticketReview) error {
	if t.cs.Total == nil || t.cs.Currency == nil || *t.cs.Total != t.pi.Amount || !sameCurrency(*t.cs.Currency, t.pi.Currency) ||
		(t.ord != nil && (t.ord.Total != t.pi.Amount || !sameCurrency(t.ord.Currency, t.pi.Currency))) {
		return reviewConflict("amount_differs", "the payment differs from the order, it can only be returned")
	}
	var returned bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM refunds
		WHERE payment_intent_id = $1 AND state NOT IN ('failed', 'rejected'))`, t.pi.ID).Scan(&returned); err != nil {
		return err
	}
	if returned {
		return reviewConflict("refund_exists", "this payment has a refund")
	}
	// Money a lost dispute took is gone the same way. An open dispute decides
	// nothing: a later loss cancels the tickets (disputes/tickets_after_loss.go).
	hold, err := refunds.DisputeHoldOf(ctx, tx, t.pi.ID)
	if err != nil {
		return fmt.Errorf("read the disputes: %w", err)
	}
	if hold.Lost > 0 {
		return errLostToDispute
	}
	// Another payment under review does not keep this one from selling: it is
	// then the second payment of a completed checkout. A refund that is still
	// being sent does: it was made while no payment had bought the checkout,
	// and its last steps may close the order next to this decision.
	others, err := loadOtherPayments(ctx, tx, []uuid.UUID{t.cs.ID}, t.pi.ID)
	if err != nil {
		return err
	}
	if others.canPay || others.returning {
		return errAnotherPayment
	}
	return nil
}

var errLostToDispute = reviewConflict("already_refunded",
	"the buyer's bank has returned this money through a lost dispute, set the payment to failed")

var errAnotherPayment = reviewConflict("another_payment",
	"another payment of this checkout is open, has succeeded or is being returned, settle it first")

// issueReviewedTicketsTx completes the checkout with the payment. A live hold
// is sold; an ended one is taken again whole, as for a payment whose notice
// came late.
func (h *Handler) issueReviewedTicketsTx(ctx context.Context, tx pgx.Tx, t ticketReview, pi gen.PaymentIntentRow, eventType string) error {
	q := gen.New(tx)
	ord := t.ord
	if ord != nil {
		if err := refuseClosedDateTx(ctx, tx, ord.SessionID); err != nil {
			return err
		}
	}
	if ord != nil && ord.Status == ordering.StatusManualReview {
		err := savepoint(ctx, tx, func(sp pgx.Tx) error {
			moved, uerr := gen.New(sp).UpdateOrderStatus(ctx, ord.ID, pi.OrgID, ordering.StatusPendingPayment, nil, nil)
			ord = &moved
			return uerr
		})
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
			return reviewConflict("another_open_order", "the buyer has another open order for this session")
		}
		if err != nil {
			return fmt.Errorf("reopen order: %w", err)
		}
	}
	live := t.hold.State == "draft" || t.hold.State == "active"
	switch {
	case live && (ord == nil || ord.Status == ordering.StatusPendingPayment) &&
		(t.cs.State == "manual_review" || t.cs.State == "pricing_confirmed"):
		if _, err := tx.Exec(ctx, `UPDATE checkout_sessions SET state = 'pricing_confirmed', updated_at = now()
			WHERE id = $1 AND state = 'manual_review'`, t.cs.ID); err != nil {
			return err
		}
		if _, err := q.CompleteCheckoutSession(ctx, t.cs.ID, pi.ID.String(), pi.Provider); err != nil {
			return fmt.Errorf("complete checkout: %w", err)
		}
	case !live && t.hold.State != "converted" && ord != nil:
		if err := h.reholdReviewedTx(ctx, tx, t, pi, *ord); err != nil {
			return err
		}
	default:
		return reviewConflict("order_closed", "the order is closed, the payment can only be returned")
	}
	if _, err := FulfillCompletedCheckoutTx(ctx, tx, q, t.cs.ID, map[string]any{
		"payment_intent_id": pi.ID.String(), "provider_payment_id": derefStr(pi.ProviderPaymentID), "event_type": eventType,
	}); err != nil {
		return err
	}
	return nil
}

func (h *Handler) reholdReviewedTx(ctx context.Context, tx pgx.Tx, t ticketReview, pi gen.PaymentIntentRow, ord gen.OrderRow) error {
	if ord.Status != ordering.StatusPendingPayment && ord.Status != ordering.StatusExpired {
		return reviewConflict("order_closed", "the order is closed, the payment can only be returned")
	}
	err := savepoint(ctx, tx, func(sp pgx.Tx) error {
		return h.reholdForLatePaymentTx(ctx, sp, pi, t.cs, ord, false)
	})
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code != pgUniqueViolation {
		return fmt.Errorf("take the places again: %w", err) // a database failure decides nothing
	}
	h.logger.Warn("payment review: the places could not be taken again",
		slog.String("payment_intent_id", pi.ID.String()), slog.String("error", err.Error()))
	return reviewConflict("places_unavailable",
		"the places cannot be taken again ("+reholdRefusalReason(err)+"), the payment can only be returned")
}

// closeTicketReviewTx closes the checkout, the order and the hold of a payment
// that ends without tickets. They are left alone for a second payment (another
// one bought the tickets) and while another payment of the checkout waits for
// an operator: the last of them closes them. Two decisions at once are put in
// order by the lock of the checkout.
func closeTicketReviewTx(ctx context.Context, tx pgx.Tx, t ticketReview, reason string) error {
	if t.second() {
		return nil
	}
	others, err := loadOtherPayments(ctx, tx, []uuid.UUID{t.cs.ID}, t.pi.ID)
	if err != nil {
		return err
	}
	if others.canPay {
		return errAnotherPayment
	}
	if others.inReview {
		return nil
	}
	q := gen.New(tx)
	if t.ord != nil {
		switch t.ord.Status {
		case ordering.StatusManualReview:
			// ordering.Cancel closes a pending order only. Straight to
			// cancelled, through no pending state that the one-open-order
			// index could refuse.
			now := time.Now().UTC()
			if _, err := q.UpdateOrderStatus(ctx, t.ord.ID, t.ord.OrgID, ordering.StatusCancelled, nil, &now); err != nil {
				return fmt.Errorf("cancel order: %w", err)
			}
			payload, _ := json.Marshal(map[string]string{"reason": reason})
			if _, err := q.InsertOrderEvent(ctx, t.ord.ID, ordering.EventCancelled, ordering.ActorSystem, payload); err != nil {
				return fmt.Errorf("record the order's cancellation: %w", err)
			}
		case ordering.StatusPendingPayment:
			if _, err := ordering.Cancel(ctx, q, ordering.CancelInput{
				OrderID: t.ord.ID, OrgID: t.ord.OrgID, Actor: ordering.ActorSystem, Reason: reason,
			}); err != nil {
				return fmt.Errorf("cancel order: %w", err)
			}
		}
	}
	if _, err := q.AbandonCheckoutSession(ctx, t.cs.ID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("close checkout: %w", err)
	}
	if t.hold.State == "draft" || t.hold.State == "active" {
		var shared bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM checkout_sessions
			WHERE reservation_id = $1 AND id <> $2 AND state NOT IN ('abandoned', 'expired'))`,
			t.cs.ReservationID, t.cs.ID).Scan(&shared); err != nil {
			return err
		}
		if !shared {
			if _, err := releaseHoldTx(ctx, q, t.cs.ReservationID); err != nil {
				return fmt.Errorf("release hold: %w", err)
			}
		}
	}
	// A payment for goods never gets here; the rule holds for every checkout
	// that ends without a purchase.
	return shop.CloseLinkedShopOrderTx(ctx, q, t.cs.ID, shop.StatusCancelled)
}

// refundReview says whether a refund of pi is the way out of a review, and
// refuses one that would leave the review half closed. The caller holds the
// payment's locks. inReview=false: an ordinary refund.
//
// The second payment of a paid checkout is returned like any other: only the
// payment that bought the tickets decides about them (refunds.PaidByAnother).
func (h *Handler) refundReview(ctx context.Context, tx pgx.Tx, pi gen.PaymentIntentRow, amount int64) (inReview bool, err error) {
	if noMoneyBehind(ctx, pi) {
		return false, errNoMoney
	}
	if pi.CheckoutSessionID == nil || (pi.State != "manual_review" && pi.State != "succeeded") {
		return false, nil
	}
	goods, err := paysForGoodsTx(ctx, tx, pi)
	if err != nil || goods {
		return false, err
	}
	var parked bool
	if err := tx.QueryRow(ctx, `SELECT state = 'manual_review' FROM checkout_sessions WHERE id = $1`,
		*pi.CheckoutSessionID).Scan(&parked); err != nil {
		return false, fmt.Errorf("load checkout of the refund: %w", err)
	}
	if pi.State == "succeeded" {
		// A payment already taken whose checkout waits for a person: only a
		// full refund answers the question.
		return parked && amount == pi.Amount, nil
	}
	switch code := derefStr(pi.FailureCode); {
	case code == failureCodeRefundedBeforePayment || code == "allpay_refunded_before_confirmed":
		return false, reviewConflict("already_refunded", "the provider has returned this money, set the payment to failed")
	case code == failureCodeAmountMismatch && !paidAtLeast(pi):
		// Nobody returns the money at the provider next to a dispute either:
		// the buyer would get it twice.
		hold, err := refunds.DisputeHoldOf(ctx, tx, pi.ID)
		if err != nil {
			return false, fmt.Errorf("read the disputes: %w", err)
		}
		if hold.Open {
			return false, refunds.DisputeRefusal(hold, 0, 0, pi.Amount)
		}
		if hold.Lost > 0 {
			return false, errLostToDispute
		}
		// The provider refuses to return more than it charged.
		return false, reviewConflict("refund_at_provider",
			"the provider charged less than this payment is for, or another currency: return the money in the provider's dashboard, then set the payment to failed")
	case amount != pi.Amount:
		return false, reviewConflict("full_refund_only", "a payment under review is returned in full")
	}
	return true, nil
}

// closeReviewForRefundTx closes the review of a payment whose full refund is
// being approved: the payment becomes succeeded (the money was taken, the
// refund engine returns it), the checkout and the order are closed. For the
// second payment of a paid checkout nothing else changes. It returns the
// payment as it is now.
func (h *Handler) closeReviewForRefundTx(ctx context.Context, tx pgx.Tx, pi gen.PaymentIntentRow) (gen.PaymentIntentRow, error) {
	q := gen.New(tx)
	t, err := h.lockTicketReviewTx(ctx, tx, q, pi)
	if err != nil {
		return pi, err
	}
	if t.second() {
		// An old checkout may not say who paid it: the refund would then take
		// the tickets along.
		if other, err := refunds.PaidByAnotherPaymentTx(ctx, tx, pi.ID); err != nil {
			return pi, fmt.Errorf("look for the payment of the tickets: %w", err)
		} else if !other {
			return pi, reviewConflict("second_payment", "arena does not know which payment bought the tickets of this checkout, ask the developers")
		}
	}
	actor, _ := auth.ActorFromContext(ctx)
	operatorID, _ := uuid.Parse(actor.ID)
	updated := pi
	if pi.State == "manual_review" {
		if updated, err = q.UpdatePaymentIntentStateGuarded(ctx, pi.ID, pi.State, "succeeded", nil, nil, nil, nil, nil, nil); err != nil {
			return pi, err
		}
	}
	if err := recordOperatorDecisionTx(ctx, q, pi, updated.State, eventOperatorTicketRefunded, operatorID); err != nil {
		return pi, err
	}
	return updated, closeTicketReviewTx(ctx, tx, t, reasonOperatorPaymentRefunded)
}

// decideTicketPayment runs DecideTicketPaymentTx for the transition route and
// answers it. handled=false: not a ticket payment under review, the ordinary
// transition goes on.
func (h *Handler) decideTicketPayment(w http.ResponseWriter, r *http.Request, id uuid.UUID, outcome string) (handled bool) {
	ctx := r.Context()
	actor, _ := auth.ActorFromContext(ctx)
	operatorID, _ := uuid.Parse(actor.ID)
	var pi gen.PaymentIntentRow
	var changed bool
	err := retryOnSerializationFailure(ctx, holdMutationRetryAttempts, func() error {
		tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if pi, changed, err = h.DecideTicketPaymentTx(ctx, tx, id, outcome, operatorID); err != nil || !changed {
			return err
		}
		return tx.Commit(ctx)
	})
	switch {
	case errors.Is(err, errNotTicketReview):
		return false
	case h.writeReviewConflict(w, r, err):
		return true
	case err != nil:
		h.logger.Error("payment review: the decision failed", slog.String("id", id.String()), slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("payment_intent.transition_failed", "failed to transition payment intent", r))
		return true
	}
	if changed {
		h.afterTicketsPaid(ctx, pi)
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"payment_intent": paymentIntentFromRow(pi)})
	return true
}

// afterTicketsPaid is the best-effort tail of a payment an operator settled:
// the hold is sold now rather than by the queued job, the checkout's other
// pages are closed and the receipt is archived.
func (h *Handler) afterTicketsPaid(ctx context.Context, pi gen.PaymentIntentRow) {
	if pi.State != "succeeded" {
		return
	}
	h.AfterProviderEventCommit(ctx, ApplyResult{
		Outcome: ApplyProcessed, EventType: eventOperatorTicketSucceeded, ProviderPaymentID: derefStr(pi.ProviderPaymentID),
		PreviousState: "manual_review", PaymentIntent: pi, CheckoutCompleted: true,
	})
	h.queueReceiptArchiveAfterTransition(ctx, "manual_review", pi)
}

// writeReviewConflict answers a ReviewConflictError, or the refusal of a
// disputed payment, with 409.
func (h *Handler) writeReviewConflict(w http.ResponseWriter, r *http.Request, err error) bool {
	if ref, ok := refunds.AsDisputeRefusal(err); ok {
		writeRefundError(w, r, ref)
		return true
	}
	var c *ReviewConflictError
	if !errors.As(err, &c) {
		return false
	}
	httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(c.Code, c.Message, r))
	return true
}

// completeWithPaymentTx completes a checkout with a payment that has already
// succeeded, and does what the payment's own notice would have done.
func (h *Handler) completeWithPaymentTx(ctx context.Context, tx pgx.Tx, checkoutID, intentID uuid.UUID) (gen.PaymentIntentRow, gen.CheckoutSessionRow, error) {
	q := gen.New(tx)
	var cs gen.CheckoutSessionRow
	if err := refunds.LockPayment(ctx, tx, intentID); err != nil {
		return gen.PaymentIntentRow{}, cs, fmt.Errorf("lock payment: %w", err)
	}
	pi, err := q.GetPaymentIntentByIDForUpdate(ctx, intentID)
	if err != nil {
		return pi, cs, err
	}
	if pi.CheckoutSessionID == nil || *pi.CheckoutSessionID != checkoutID || pi.State != "succeeded" {
		return pi, cs, errPaymentNotSettled
	}
	t, err := h.lockTicketReviewTx(ctx, tx, q, pi)
	if err != nil {
		return pi, cs, err
	}
	live := t.hold.State == "draft" || t.hold.State == "active"
	if t.cs.State != "pricing_confirmed" || !live || (t.ord != nil && t.ord.Status != ordering.StatusPendingPayment) {
		return pi, cs, pgx.ErrNoRows
	}
	if err := h.checkPaysOrderTx(ctx, tx, t); err != nil {
		return pi, cs, err
	}
	if err := h.issueReviewedTicketsTx(ctx, tx, t, pi, "checkout.complete"); err != nil {
		return pi, cs, err
	}
	cs, err = q.GetCheckoutSessionByID(ctx, checkoutID)
	return pi, cs, err
}

// errPaymentNotSettled: the payment named for a completion is not a succeeded
// payment of that checkout.
var errPaymentNotSettled = errors.New("the payment is not a succeeded payment of this checkout")
