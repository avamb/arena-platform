// late_payment.go — a payment that arrived after its order stopped waiting
// for it (spec 62 §5.4 п. 4, П-15).
//
// The payment webhook completes a checkout only from pricing_confirmed. When
// the provider confirms money for a checkout that is no longer there —
// abandoned by the buyer (П-2), or expired with its hold — the money has been
// taken all the same. Until П-15 every such payment was parked in
// manual_review in silence. Now, on the webhook's own transaction:
//
//	case (latepayment.Classify)  what arena does
//	buyer_cancelled              full refund, no tickets — the buyer said no
//	delayed_notice               the SAME places/categories at the SAME prices
//	                             and promo are taken again when every one of
//	                             them is still free and the order total equals
//	                             the money taken: the order is paid and the
//	                             tickets go out; otherwise a full refund —
//	                             never a partial delivery
//	after_window                 full refund
//
// A payment for a date or an event that was cancelled or deleted normally never
// gets here: it is recorded and the organizer decides (date_gone.go). Places of
// such a date, and of one that is over, are never taken again whoever asks
// (date_still_on.go).
//
// The seat links of a closed hold are gone, so the numbered seats are read
// from the order's items (held_units.go) and all of them are taken again, or
// none: a list that does not describe exactly the old hold is a refund.
//
// A checkout that /recover gave a new hold while a payment of the old page was
// on its way is settled here too (recovered_payment.go): the live hold is
// completed or released, never joined by a second one.
//
// Each part of a mixed cart gets its own provider_pending refund. The
// ticket refund keeps the late_payment:<intent> key. refund.sweep sends
// these refunds to the provider through the refund engine. A provider arena
// cannot refund through parks the order in manual_review instead (outcome
// operator_review) — and in every case a late_payments row records what
// happened and the buyer gets a letter (latepayment.JobTypeEmail).
//
// Both refund inserts share a SAVEPOINT so neither part survives alone.
// A re-acquisition that loses a seat
// rolls back to its savepoint and falls through to the refund.
package hcheckout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// lateReholdMinTTL is the shortest life of a re-acquired hold. The hold only
// has to last until the reservation conversion the same webhook queues turns
// it into a sale, but that is a worker job: a busy or restarting worker must
// not let the hold expire under a payment already taken.
const lateReholdMinTTL = 15 * time.Minute

// WithLatePaymentHold sets the life of a re-acquired hold to the widget
// payment window plus its grace, the expiry the normal path gives a hold
// (hfeed checkout/start), never below lateReholdMinTTL. Returns the receiver
// for chaining.
func (h *Handler) WithLatePaymentHold(window, grace time.Duration) *Handler {
	h.lateHoldTTL = window + grace
	return h
}

// lateReholdTTL is the life of a re-acquired hold for a configured
// window-plus-grace: max(lateReholdMinTTL, configured).
func lateReholdTTL(configured time.Duration) time.Duration {
	return max(lateReholdMinTTL, configured)
}

// errSeatsUnknown: the hold had numbered seats, and which ones cannot be told
// for sure.
var errSeatsUnknown = errors.New("hcheckout: the seats of the closed hold are not known")

// errLateAmountMismatch: the re-priced order does not equal the money taken.
var errLateAmountMismatch = errors.New("hcheckout: the re-acquired order total differs from the payment")

// lateSettlement is what settleLatePaymentTx decided.
type lateSettlement struct {
	// handled is false when the checkout's state is not a late payment; the
	// caller then parks it as before.
	handled bool
	// completed: the places were taken again and the checkout completed on
	// this transaction; the caller runs the normal fulfilment tail.
	completed bool
	lateCase  string
	outcome   string
	reason    string
}

// settleLatePaymentTx handles a succeeded payment whose checkout csID could
// not be completed. cur is the checkout as re-read on tx.
func (h *Handler) settleLatePaymentTx(
	ctx context.Context,
	tx pgx.Tx,
	txq *gen.Queries,
	pi gen.PaymentIntentRow,
	cur gen.CheckoutSessionRow,
	paidAt *time.Time,
	linkedShop bool,
) (lateSettlement, error) {
	var ord *gen.OrderRow
	if o, err := txq.GetOrderByCheckoutSession(ctx, cur.ID); err == nil {
		ord = &o
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return lateSettlement{}, fmt.Errorf("late payment: load order: %w", err)
	}
	live, err := loadLiveHold(ctx, tx, txq, pi, cur)
	if err != nil {
		return lateSettlement{}, fmt.Errorf("late payment: %w", err)
	}
	orderStatus, windowEnd := "", time.Time{}
	if ord != nil {
		orderStatus = ord.Status
		// The window ends at the latest of the order's expiry, the hold's
		// "payment in progress" mark and the provider page's own expiry
		// (spec 67 section 5.2): a payment inside it is never after_window.
		// Old rows carry neither mark, so the order's expiry alone decides.
		payingUntil, pageExpiresAt, err := txq.GetLatePaymentWindowBounds(ctx, pi.ID, ord.ReservationID)
		if err != nil {
			return lateSettlement{}, fmt.Errorf("late payment: load window bounds: %w", err)
		}
		windowEnd = latepayment.WindowEnd(ord.ExpiresAt, payingUntil, pageExpiresAt)
		if live.open {
			// The checkout holds places now (/recover): a payment made while
			// it does is in time.
			windowEnd = latepayment.WindowEnd(&windowEnd, &live.expiresAt)
		}
	}
	lateCase, ok := latepayment.Classify(cur.State, orderStatus, paidAt, windowEnd)
	if !ok && live.open && live.newerThanPayment && orderStatus == ordering.StatusPendingPayment {
		// The hold this payment was for has ended and /recover made another.
		lateCase, ok = latepayment.CaseDelayedNotice, true
	}
	if !ok {
		return lateSettlement{}, nil
	}
	out := lateSettlement{handled: true, lateCase: lateCase}
	reason := ""

	if lateCase == latepayment.CaseDelayedNotice && ord != nil {
		err := savepoint(ctx, tx, func(sp pgx.Tx) error {
			if live.open {
				return completeOnLiveHoldTx(ctx, sp, pi, cur, *ord, live)
			}
			return h.reholdForLatePaymentTx(ctx, sp, pi, cur, *ord, linkedShop)
		})
		if err == nil {
			out.completed, out.outcome = true, latepayment.OutcomeReacquired
		} else {
			reason = reholdRefusalReason(err)
			h.logger.Warn("late payment: the places could not be taken again; the payment is refunded",
				slog.String("payment_intent_id", pi.ID.String()),
				slog.String("checkout_session_id", cur.ID.String()),
				slog.String("reason", reason),
				slog.String("error", err.Error()))
		}
	}

	if !out.completed && live.open && lateCase != latepayment.CaseBuyerCancelled {
		// The money goes back, so the hold must not keep the places. This is
		// part of the settlement: the caller answers a failure with 500, and
		// the whole event is rolled back.
		if err := closeLiveHoldTx(ctx, txq, cur, ord, live); err != nil {
			return lateSettlement{}, fmt.Errorf("%w: %w", errLiveHoldNotClosed, err)
		}
	}

	var refundID *uuid.UUID
	if !out.completed {
		var orderID *uuid.UUID
		source := ""
		if ord != nil {
			id := ord.ID
			orderID, source = &id, ord.Source
		}
		if refunds.RouteFor(registryModules{}, pi.Provider, source) == refunds.RouteArenaProvider {
			err := savepoint(ctx, tx, func(sp pgx.Tx) error {
				id, ierr := insertLateRefund(ctx, sp, pi, orderID, lateCase)
				if ierr == nil && linkedShop {
					ierr = refundLateLinkedOrderTx(ctx, sp, pi, lateCase)
				}
				refundID = id
				return ierr
			})
			if err == nil {
				out.outcome = latepayment.OutcomeRefundRequested
			} else {
				refundID = nil
				if linkedShop {
					reason = "late_refund_failed"
				}
				h.logger.Error("late payment: the refund could not be recorded; parked for the operator",
					slog.String("payment_intent_id", pi.ID.String()), slog.String("error", err.Error()))
			}
		}
		if out.outcome == "" {
			out.outcome = latepayment.OutcomeOperatorReview
			if linkedShop && reason == "" {
				reason = latepayment.ReasonProviderRefundUnavailable
			}
			if err := h.parkCheckoutForManualReview(ctx, tx, cur.ID); err != nil {
				if linkedShop {
					return lateSettlement{}, err
				}
				h.logger.Error("late payment: park for manual_review failed; payment state kept",
					slog.String("checkout_session_id", cur.ID.String()), slog.String("error", err.Error()))
			}
		}
	}

	out.reason = reason
	if err := savepoint(ctx, tx, func(sp pgx.Tx) error {
		return recordLatePayment(ctx, sp, pi, cur, ord, out, reason, refundID)
	}); err != nil {
		if linkedShop && !out.completed {
			return lateSettlement{}, err
		}
		h.logger.Error("late payment: recording it failed; the buyer letter is not queued",
			slog.String("payment_intent_id", pi.ID.String()), slog.String("error", err.Error()))
	}
	h.logger.Warn("late payment settled",
		slog.String("payment_intent_id", pi.ID.String()),
		slog.String("checkout_session_id", cur.ID.String()),
		slog.String("case", out.lateCase),
		slog.String("outcome", out.outcome))
	return out, nil
}

// reholdRefusalReason is the stored reason of a failed re-acquisition.
func reholdRefusalReason(err error) string {
	var sc *SeatConflictsError
	var ce *CapacityError
	switch {
	case errors.As(err, &sc):
		return "seats_taken"
	case errors.As(err, &ce):
		return "sold_out"
	case errors.Is(err, errLateAmountMismatch):
		return "amount_mismatch"
	case errors.Is(err, errSeatsUnknown):
		return "seats_unknown"
	case errors.Is(err, errDateCancelled):
		return "date_cancelled"
	case errors.Is(err, errDateOver):
		return "date_over"
	}
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) && pgErr.SQLState() == pgUniqueViolation {
		return "another_open_order"
	}
	return "rehold_failed"
}

// reholdForLatePaymentTx takes the expired checkout's places again on a new
// reservation, at the prices the buyer paid, re-opens the order and
// completes the checkout. Lock order as every hold mutation: the sessions
// row (version bump) first, then inventory_ledger, then the places.
//
// A hold with numbered seats is taken again whole (every seat and every
// general admission place) or not at all. With goods in the same purchase
// (linkedShop) it is not taken again: that payment is refunded, as before.
func (h *Handler) reholdForLatePaymentTx(ctx context.Context, sp pgx.Tx, pi gen.PaymentIntentRow, cs gen.CheckoutSessionRow, ord gen.OrderRow, linkedShop bool) error {
	q := gen.New(sp)
	if cs.Subtotal == nil || cs.Total == nil || cs.Currency == nil {
		return errors.New("late payment: the checkout has no price snapshot")
	}
	if err := validateLatePaymentTicketAmount(*cs.Total, pi); err != nil {
		return err
	}
	orig, err := q.GetReservationByID(ctx, cs.ReservationID)
	if err != nil {
		return fmt.Errorf("load reservation: %w", err)
	}
	if orig.State != "expired" && orig.State != "cancelled" {
		// The old hold still owns its places: a second one would count them twice.
		return fmt.Errorf("late payment: the hold is %s", orig.State)
	}
	version, err := q.IncrementSessionSeatStatusVersion(ctx, orig.SessionID)
	if err != nil {
		return fmt.Errorf("bump seat_status_version: %w", err)
	}
	if err := checkDateStillOnTx(ctx, sp, orig.SessionID); err != nil {
		return err
	}
	gaLines, err := q.ListReservationGAItems(ctx, orig.ID)
	if err != nil {
		return fmt.Errorf("list GA lines: %w", err)
	}
	units, err := LoadHeldUnits(ctx, q, orig, &ord.ID)
	if err != nil {
		return err
	}
	var seats []HeldSeat
	gaUnits := make([]GAUnitLine, 0, len(gaLines))
	// The prices the buyer paid, per seat, from the order's own lines.
	seatPrices := map[uuid.UUID]int64{}
	if units.MayHaveSeats(gaLines, orig.Quantity) {
		if linkedShop {
			return errors.New("late payment: numbered seats bought together with goods")
		}
		if seats, gaUnits, err = units.seatedComposition(gaLines, orig.Quantity); err != nil {
			return err
		}
		if units.ItemsSubtotal != *cs.Subtotal {
			return errLateAmountMismatch
		}
		for _, s := range seats {
			seatPrices[s.ID] = s.UnitPrice
		}
	} else {
		for _, g := range gaLines {
			id := g.TierID
			gaUnits = append(gaUnits, GAUnitLine{TierID: &id, Quantity: g.Quantity})
		}
	}
	if len(seats) == 0 && len(gaUnits) == 0 {
		// A legacy hold without lines cannot be re-priced line by line.
		return errors.New("late payment: a legacy hold without lines")
	}

	var locked []gen.SessionSeatRow
	var seatQty int32
	if len(seats) > 0 {
		keys := make([]string, len(seats))
		for i, s := range seats {
			keys[i] = s.Key
		}
		normalized, _, nerr := NormalizeSeatKeys(keys)
		if nerr != nil || len(normalized) == 0 {
			return errors.New("late payment: unreadable seat keys")
		}
		seatQty = int32(len(normalized)) //nolint:gosec // bounded by the hold's seats
		if locked, err = q.LockSessionSeatsForHold(ctx, orig.SessionID, normalized); err != nil {
			return fmt.Errorf("lock seats: %w", err)
		}
		if conflicts := SeatConflicts(normalized, locked); len(conflicts) > 0 {
			return &SeatConflictsError{Conflicts: conflicts}
		}
		for _, s := range locked {
			if _, paid := seatPrices[s.ID]; !paid || s.Kind != seatKindSeat {
				return errSeatsUnknown
			}
		}
		if _, err := q.ReserveCapacity(ctx, orig.SessionID, nil, seatQty); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return &CapacityError{Requested: seatQty}
			}
			return fmt.Errorf("reserve seat capacity: %w", err)
		}
	}
	var gaQty int32
	for _, g := range gaUnits {
		gaQty += g.Quantity
	}
	if gaQty > 0 {
		if _, err := q.ReserveCapacity(ctx, orig.SessionID, nil, gaQty); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return &CapacityError{Requested: gaQty}
			}
			return fmt.Errorf("reserve GA capacity: %w", err)
		}
	}
	var tierID *uuid.UUID
	if len(seats) == 0 && len(gaLines) == 1 {
		id := gaLines[0].TierID
		tierID = &id
	}
	expires := time.Now().UTC().Add(lateReholdTTL(h.lateHoldTTL))
	newRes, err := q.InsertReservation(ctx, orig.OrgID, orig.ChannelID, orig.SessionID, tierID, nil, seatQty+gaQty, expires)
	if err != nil {
		return fmt.Errorf("insert reservation: %w", err)
	}
	if err := CopyHoldCustomerTx(ctx, q, newRes.ID, orig.ID, &ord.ID); err != nil {
		return err
	}
	for _, s := range locked {
		if _, err := q.HoldSessionSeat(ctx, s.ID, newRes.ID, version); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return &SeatConflictsError{Conflicts: []map[string]string{{"seat_key": s.SeatKey, "status": "unavailable"}}}
			}
			return fmt.Errorf("hold seat %s: %w", s.SeatKey, err)
		}
		if err := q.InsertReservationSeat(ctx, newRes.ID, s.ID); err != nil {
			return fmt.Errorf("link seat %s: %w", s.SeatKey, err)
		}
	}
	if len(gaUnits) > 0 {
		if _, err := AllocateGAUnitsTx(ctx, q, orig.SessionID, newRes.ID, version, gaUnits); err != nil {
			return err
		}
	}
	for _, g := range gaLines {
		if err := q.InsertReservationGAItem(ctx, newRes.ID, g.TierID, g.Quantity, g.UnitPrice); err != nil {
			return fmt.Errorf("insert GA line: %w", err)
		}
	}

	if _, err := q.UpdateCheckoutSessionReservationAndReset(ctx, cs.ID, newRes.ID); err != nil {
		return fmt.Errorf("re-point checkout: %w", err)
	}
	if _, err := q.ConfirmCheckoutSession(ctx, cs.ID,
		*cs.Subtotal, derefI64(cs.Discount), derefI64(cs.PlatformFee), derefI64(cs.ProviderFee),
		derefI64(cs.Tax), *cs.Total, *cs.Currency, cs.PromoCodeID); err != nil {
		return fmt.Errorf("re-confirm checkout: %w", err)
	}
	if ord.Status == ordering.StatusExpired {
		if err := ReopenExpiredOrderTx(ctx, sp, ord, newRes.ID); err != nil {
			return err
		}
	} else if ord.Status != ordering.StatusPendingPayment {
		return fmt.Errorf("late payment: order in status %s", ord.Status)
	}
	updated, err := ordering.UpdateOrderFromCheckout(ctx, q, ordering.UpdateInput{
		OrderID: ord.ID,
		OrgID:   ord.OrgID,
		CreateInput: ordering.CreateInput{
			CheckoutSessionID: cs.ID,
			EventID:           ord.EventID,
			Actor:             ordering.ActorSystem,
			ExternalRef:       ord.ExternalRef,
			ChargePercentBP:   ord.ChargePercentBP,
			SeatUnitPrices:    seatPrices,
			BuyerName:         ord.BuyerName,
			BuyerEmail:        ord.BuyerEmail,
			BuyerPhone:        ord.BuyerPhone,
		},
	})
	if err != nil {
		return fmt.Errorf("re-price order: %w", err)
	}
	if err := validateLatePaymentTicketAmount(updated.Order.Total, pi); err != nil {
		return err
	}
	if !sameCurrency(updated.Order.Currency, pi.Currency) {
		return errLateAmountMismatch
	}
	if _, err := q.CompleteCheckoutSession(ctx, cs.ID, pi.ID.String(), pi.Provider); err != nil {
		return fmt.Errorf("complete checkout: %w", err)
	}
	return nil
}

func validateLatePaymentTicketAmount(amount int64, pi gen.PaymentIntentRow) error {
	if amount != pi.TicketAmount() {
		return errLateAmountMismatch
	}
	return nil
}

func derefI64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func sameCurrency(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// lateRefundKey is the ticket refund's idempotency key.
func lateRefundKey(paymentIntentID uuid.UUID) string {
	return "late_payment:" + paymentIntentID.String()
}

// insertLateRefund records the ticket portion in provider_pending, once.
func insertLateRefund(ctx context.Context, tx pgx.Tx, pi gen.PaymentIntentRow, orderID *uuid.UUID, lateCase string) (*uuid.UUID, error) {
	amount := pi.TicketAmount()
	if amount < 0 || pi.ShopAmount < 0 {
		return nil, errLateAmountMismatch
	}
	if amount == 0 {
		return nil, nil
	}
	return insertLateRefundPart(ctx, tx, pi, orderID, nil, amount, lateCase, lateRefundKey(pi.ID))
}

func insertLateRefundPart(ctx context.Context, tx pgx.Tx, pi gen.PaymentIntentRow, orderID, shopOrderID *uuid.UUID, amount int64, lateCase, key string) (*uuid.UUID, error) {
	reason := "Late payment: " + lateCase
	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		INSERT INTO refunds (payment_intent_id, org_id, order_id, shop_order_id, amount, currency, reason,
		                     state, approved_at, settlement, provider, origin, cancel_ticket, idempotency_key)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'provider_pending', now(), 'provider', $8, 'arena', false, $9)
		ON CONFLICT (org_id, idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING
		RETURNING id`,
		pi.ID, pi.OrgID, orderID, shopOrderID, amount, pi.Currency, reason, pi.Provider, key).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `
			SELECT id FROM refunds
			WHERE org_id = $1 AND idempotency_key = $2 AND payment_intent_id = $3
			  AND order_id IS NOT DISTINCT FROM $4 AND shop_order_id IS NOT DISTINCT FROM $5
			  AND amount = $6 AND currency = $7 AND provider = $8 AND settlement = 'provider'`,
			pi.OrgID, key, pi.ID, orderID, shopOrderID, amount, pi.Currency, pi.Provider).Scan(&id)
	}
	if err != nil {
		return nil, fmt.Errorf("insert late refund: %w", err)
	}
	return &id, nil
}

// recordLatePayment writes the late_payments row and queues the buyer's
// letter, once per payment.
func recordLatePayment(ctx context.Context, tx pgx.Tx, pi gen.PaymentIntentRow, cs gen.CheckoutSessionRow,
	ord *gen.OrderRow, out lateSettlement, reason string, refundID *uuid.UUID) error {
	var orderID *uuid.UUID
	if ord != nil {
		id := ord.ID
		orderID = &id
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO late_payments (payment_intent_id, org_id, checkout_session_id, order_id,
		                           late_case, outcome, reason, refund_id, amount, currency)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (payment_intent_id) DO NOTHING`,
		pi.ID, pi.OrgID, cs.ID, orderID, out.lateCase, out.outcome, reason, refundID, pi.Amount, pi.Currency)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	payload, _ := json.Marshal(latepayment.JobPayload{PaymentIntentID: pi.ID.String()})
	// A re-acquired order's ticket letter says everything; the buyer gets
	// the late-payment letter only when the money goes back.
	if out.outcome == latepayment.OutcomeReacquired {
		return nil
	}
	_, err = tx.Exec(ctx, insertWorkerJobSQL, latepayment.JobTypeEmail, payload, worker.LetterMaxAttempts)
	return err
}
