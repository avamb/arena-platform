package shopsub

// late.go — money that arrived for an attempt that can no longer pay its
// cycle, and the operator's decision on it (spec 73 §5.5, stage S4).
//
// A late payment (a closed attempt paid after all, a charge permitted after
// the buyer's cancellation, a payment the provider reports in a way that
// cannot settle a cycle) never ships by itself and never moves the
// subscription: the attempt becomes late_success, its order is parked in
// manual_review as subscription_late_charge (paid_at set, stock untouched)
// and the cycle waits in review. ResolveLateCharge is the operator's way out:
// give the money back, or — when the cycle is still unpaid and the goods are
// there — count it as the cycle's payment.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// lateChargeTx records a late payment of an attempt on the payment event's
// transaction, which holds the intent, the subscription, the cycle and the
// attempt (spec 73 §5.1). The cycle goes to review only when no OTHER
// attempt is live on it: a newer live attempt and its cycle are left alone,
// the operator finds the payment by the late_success attempt and the journal.
func lateChargeTx(ctx context.Context, tx pgx.Tx, sub gen.ShopSubscriptionRow, cycle gen.ShopSubscriptionCycleRow,
	charge gen.ShopSubscriptionChargeRow, meta map[string]any, reason string) error {
	q := gen.New(tx)
	system := Actor{Type: ActorSystem}
	slog.Default().Error("SHOP SUBSCRIPTION LATE PAYMENT: money arrived for an attempt that can no longer pay its cycle; parked for an operator",
		slog.String("charge_id", charge.ID.String()), slog.String("charge_state", charge.State),
		slog.String("cycle_state", cycle.State), slog.String("subscription_status", sub.Status),
		slog.String("reason", reason))
	orderMeta := map[string]any{}
	for k, v := range meta {
		orderMeta[k] = v
	}
	orderMeta["subscription_late_charge"] = true
	orderMeta["subscription_charge_id"] = charge.ID.String()
	orderMeta["late_reason"] = reason
	if _, err := shop.ParkSubscriptionLateChargeTx(ctx, tx, charge.ShopOrderID, sub.OrgID, orderMeta); err != nil {
		return err
	}
	// An attempt refunded before it was confirmed keeps its state: its slot
	// stays taken and its money can never be credited (spec 73 §5.5).
	if charge.State != ChargeLateSuccess && charge.State != ChargeSucceeded && charge.State != ChargeRefundedBeforeConfirm {
		if _, err := q.SetShopSubscriptionChargeState(ctx, charge.ID, charge.State, ChargeLateSuccess, true); err != nil {
			return fmt.Errorf("shopsub: mark attempt %s late: %w", charge.ID, err)
		}
	}
	if err := q.SetShopSubscriptionChargeCheck(ctx, charge.ID, nil, nil); err != nil {
		return err
	}
	otherLive := false
	live, err := q.GetLiveShopSubscriptionChargeOfCycleForUpdate(ctx, cycle.ID)
	switch {
	case err == nil:
		otherLive = live.ID != charge.ID
	case !isNoRows(err):
		return err
	}
	if !otherLive {
		if err := cycleToReviewTx(ctx, tx, cycle, system); err != nil {
			return err
		}
	}
	return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeReview, Actor: system, Data: map[string]any{
		"charge_id": charge.ID.String(), "cycle_id": cycle.ID.String(), "reason": "subscription_late_charge",
		"late_reason": reason, "charge_state": charge.State, "cycle_left_alone": otherLive,
	}})
}

// Late-charge decisions of an operator.
const (
	// LateRefund gives the money back (a refund of the whole remaining
	// amount, keyed sub_late:<charge_id>).
	LateRefund = "refund"
	// LateCredit counts the money as the cycle's payment: the order is paid
	// and ships when its goods are there.
	LateCredit = "credit"
)

// Late-charge refusals.
var (
	ErrLateChargeNotFound = newErr(http.StatusNotFound, "shop_subscription.charge_not_found", "payment attempt not found")
	ErrNotLateCharge      = newErr(http.StatusConflict, "shop_subscription.charge_not_in_review",
		"this payment attempt does not wait for a decision")
	ErrLateDecision = newErr(http.StatusUnprocessableEntity, "shop_subscription.invalid_decision",
		"the decision is refund or credit")
	ErrCreditRefused = newErr(http.StatusConflict, "shop_subscription.credit_refused",
		"this payment cannot be counted for its cycle; only a refund is possible")
	ErrCreditOutOfStock = newErr(http.StatusConflict, "shop_subscription.credit_out_of_stock",
		"the goods of this payment are no longer in stock; only a refund is possible")
	ErrRefundUnavailable = newErr(http.StatusServiceUnavailable, "shop_subscription.refund_unavailable",
		"refunds cannot be made right now")
)

// ResolveLateChargeRequest is an operator's decision on a late payment.
type ResolveLateChargeRequest struct {
	OrgID    uuid.UUID
	ChargeID uuid.UUID
	Decision string
	Actor    Actor
	// Reason is the operator's note (journal, refund reason).
	Reason string
}

// LateResolution is what the decision did.
type LateResolution struct {
	Decision string
	// Refund is the refund of LateRefund (the same one on a repeated press).
	Refund *refunds.Refund
	// Replayed: the same decision had been taken before; nothing new was
	// written.
	Replayed bool
	// CyclePaid: LateCredit paid the cycle.
	CyclePaid bool
}

// lateRefundKey is the idempotency key of a late payment's refund.
func lateRefundKey(chargeID uuid.UUID) string { return "sub_late:" + chargeID.String() }

// lateRefundRetryKey is the key of the n-th refund of a late payment (n >= 2),
// made after the one before it ended without moving money.
func lateRefundRetryKey(chargeID uuid.UUID, n int) string {
	return lateRefundKey(chargeID) + ":" + strconv.Itoa(n)
}

// LateRefundRetryable tells whether a late payment's refund ended without
// moving any money (the provider refused it, or it was rejected, and it
// carries no provider refund id), so a new refund may be made: one the
// provider accepted, or whose outcome is not known, is never made again.
func LateRefundRetryable(r gen.ShopLateRefundRow) bool {
	return (r.State == refunds.StateFailed || r.State == "rejected") && r.ProviderRefundID == nil
}

// ResolveLateCharge applies an operator's decision on a late payment (spec 73
// §5.5) in ONE transaction, in the lock order of §5.1 starting with the
// payment's refund lock: the payment intent, the subscription, the cycle, the
// attempt, then the order and its goods (in the shop's calls).
//
//   - LateRefund: the intent (parked in manual_review) becomes succeeded and
//     shop.RefundTx records and approves the refund of what is left on the
//     order on the same transaction; the engine drives it after the commit.
//     The cycle becomes unpaid unless another attempt paid it. A repeated
//     press returns the same refund, unless that refund ended without moving
//     money (failed or rejected, no provider id): then a new one is made
//     under the next key of the chain (sub_late:<charge>:<n>).
//   - LateCredit: allowed only while the cycle is in review, unpaid, or left
//     scheduled or blocked by the late success, has no other live attempt and
//     no credited payment, no refund of this payment was decided, and the
//     subscription was not cancelled before this attempt was permitted. The
//     order is paid when its goods are there
//     (shop.PayReviewedSubscriptionOrderTx) and the cycle is paid, with the
//     paid letter; when they are not, nothing is written and only a refund
//     is left. Under the outcome rule, and while no other month is being
//     paid, the subscription becomes active with a next charge date at least
//     CreditNextChargeLead ahead (CreditSchedule); otherwise its status and
//     schedule stay.
func (s *Service) ResolveLateCharge(ctx context.Context, req ResolveLateChargeRequest) (LateResolution, error) {
	if req.Decision != LateRefund && req.Decision != LateCredit {
		return LateResolution{}, ErrLateDecision
	}
	if s == nil || s.o.DB == nil || s.o.Shop == nil {
		return LateResolution{}, ErrRefundUnavailable
	}
	actor := req.Actor
	if actor.Type == "" {
		actor = Actor{Type: ActorOperator}
	}
	// Read without a lock which payment the attempt is, so the locks can be
	// taken in order.
	ref, err := gen.New(s.o.DB).GetShopSubscriptionChargeRef(ctx, req.ChargeID, req.OrgID)
	if isNoRows(err) {
		return LateResolution{}, ErrLateChargeNotFound
	}
	if err != nil {
		return LateResolution{}, err
	}
	if req.Decision == LateCredit {
		if err := s.creditReadBack(ctx, ref); err != nil {
			return LateResolution{}, err
		}
	}
	res := LateResolution{Decision: req.Decision}
	var refundID uuid.UUID
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		if err := refunds.LockPayment(ctx, tx, ref.PaymentIntentID); err != nil {
			return err
		}
		pi, err := q.GetPaymentIntentByIDForUpdate(ctx, ref.PaymentIntentID)
		if err != nil {
			return err
		}
		sub, err := lockSubscription(ctx, q, ref.SubscriptionID, ref.OrgID)
		if err != nil {
			return err
		}
		cycle, err := q.GetShopSubscriptionCycleForUpdate(ctx, ref.CycleID, sub.ID)
		if err != nil {
			return err
		}
		charge, err := q.GetShopSubscriptionChargeForUpdate(ctx, ref.ChargeID, ref.CycleID)
		if err != nil {
			return err
		}
		key := lateRefundKey(charge.ID)
		chain, err := q.ListShopLateRefunds(ctx, ref.OrgID, key)
		if err != nil {
			return err
		}
		refunded := len(chain) > 0
		retryOf := uuid.Nil
		if req.Decision == LateRefund && refunded {
			last := chain[len(chain)-1]
			if !LateRefundRetryable(last) {
				refundID, res.Replayed = last.ID, true
				return nil
			}
			// The last refund moved no money and ended: a new one is made
			// under the next key of the chain (S8a: a failed late refund
			// otherwise had no way out).
			key, retryOf = lateRefundRetryKey(charge.ID, len(chain)+1), last.ID
		}
		if charge.State != ChargeLateSuccess {
			e := *ErrNotLateCharge
			e.Details = map[string]any{"charge_state": charge.State}
			return &e
		}
		if req.Decision == LateCredit {
			if cycle.CreditedChargeID != nil && *cycle.CreditedChargeID == charge.ID {
				res.Replayed, res.CyclePaid = true, true
				return nil
			}
			if why := CreditRefusal(charge, cycle, sub, refunded); why != "" {
				e := *ErrCreditRefused
				e.Details = map[string]any{"reason": why}
				return &e
			}
			if _, err := q.GetLiveShopSubscriptionChargeOfCycleForUpdate(ctx, cycle.ID); err == nil {
				e := *ErrCreditRefused
				e.Details = map[string]any{"reason": "cycle_has_live_attempt"}
				return &e
			} else if !isNoRows(err) {
				return err
			}
		}
		if pi.State == "manual_review" {
			if pi, err = q.UpdatePaymentIntentStateGuarded(ctx, pi.ID, "manual_review", "succeeded",
				nil, nil, nil, nil, nil, nil); err != nil {
				return fmt.Errorf("shopsub: settle the late payment's intent: %w", err)
			}
		}
		if pi.State != "succeeded" {
			e := *ErrNotLateCharge
			e.Details = map[string]any{"payment_state": pi.State}
			return &e
		}
		if req.Decision == LateRefund {
			r, err := s.o.Shop.RefundTx(ctx, tx, shop.RefundInput{
				OrgID: ref.OrgID, OrderID: charge.ShopOrderID, Reason: req.Reason,
				RequestedBy: actor.ID, IdempotencyKey: key,
			})
			if err != nil {
				return err
			}
			refundID, res.Replayed = r.RefundID, r.Replayed
			if (cycle.State == CycleReview) && cycle.CreditedChargeID == nil {
				if _, err := SetCycleStateTx(ctx, tx, cycle, CycleUnpaid, "", actor); err != nil {
					return err
				}
			}
			data := map[string]any{
				"charge_id": charge.ID.String(), "cycle_id": cycle.ID.String(), "decision": LateRefund,
				"refund_id": r.RefundID.String(), "amount_minor": r.Amount, "currency": r.Currency, "note": req.Reason,
			}
			if retryOf != uuid.Nil {
				data["retry_of_refund_id"] = retryOf.String()
			}
			return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeResolved, Actor: actor, Data: data})
		}
		paid, order, err := s.o.Shop.PayReviewedSubscriptionOrderTx(ctx, tx, charge.ShopOrderID, ref.OrgID, map[string]any{
			"subscription_charge_id": charge.ID.String(), "resolved_by": actor.ID,
		})
		if err != nil {
			return err
		}
		if !paid {
			return ErrCreditOutOfStock
		}
		// A scheduled or blocked month (the late success left it there) is
		// paid straight away; an unpaid one goes through review.
		if cycle.State == CycleUnpaid {
			if cycle, err = SetCycleStateTx(ctx, tx, cycle, CycleReview, "", actor); err != nil {
				return err
			}
		}
		if _, err := SetCycleStateTx(ctx, tx, cycle, CyclePaid, "", actor); err != nil {
			return err
		}
		if ok, err := q.CreditShopSubscriptionCycle(ctx, cycle.ID, charge.ID); err != nil {
			return err
		} else if !ok {
			return ErrCreditRefused
		}
		if cycle.CycleNo == 1 {
			if err := q.GrantShopSubscriptionGift(ctx, sub.ID); err != nil {
				return err
			}
		}
		res.CyclePaid = true
		// The month is paid like a settled charge (spec 73 §5.4): the buyer
		// gets the paid letter, and — only under the outcome rule (§3.8) and
		// while no other month is still being paid — the subscription is
		// active with a next charge date never in the past
		// (creditScheduleTx). Otherwise its status stays.
		moved := false
		cycles, err := q.ListShopSubscriptionCycles(ctx, sub.ID)
		if err != nil {
			return err
		}
		if CreditMovesSubscription(charge, sub, cycle.ID, cycles) {
			if sub, err = creditScheduleTx(ctx, tx, sub, cycle.ID, s.o.Now()); err != nil {
				return err
			}
			moved = true
		}
		queuePaidLetterTx(ctx, tx, sub, cycle, charge.ID)
		return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeResolved, Actor: actor, Data: map[string]any{
			"charge_id": charge.ID.String(), "cycle_id": cycle.ID.String(), "decision": LateCredit,
			"order_id": order.ID.String(), "amount_minor": order.Total, "currency": order.Currency, "note": req.Reason,
			"subscription_moved": moved, "next_charge_at": sub.NextChargeAt,
		}})
	})
	if err != nil {
		var se *shop.Error
		if errors.As(err, &se) {
			return LateResolution{}, &Error{Status: se.Status, Code: se.Code, Message: se.Message, Details: se.Details}
		}
		return LateResolution{}, err
	}
	if refundID != uuid.Nil {
		r, err := s.o.Shop.FinishRefund(ctx, ref.OrgID, ref.ShopOrderID, refundID)
		if err != nil {
			s.o.Logger.Error("shop subscription: the late payment's refund is recorded; following it up failed",
				slog.String("refund_id", refundID.String()), slog.String("error", err.Error()))
		}
		if r.ID != uuid.Nil {
			res.Refund = &r
		}
	}
	return res, nil
}

// Refusals of the read-back before a credit.
var (
	ErrCreditReadBackFailed = newErr(http.StatusServiceUnavailable, "shop_subscription.credit_read_back_failed",
		"the payment could not be read back from the provider; try again later")
	ErrCreditRefundedAtProvider = newErr(http.StatusConflict, "shop_subscription.credit_refunded_at_provider",
		"the provider reports this payment as refunded; it cannot be counted for its cycle")
	ErrCreditNotPaidAtProvider = newErr(http.StatusConflict, "shop_subscription.credit_not_paid_at_provider",
		"the provider does not report this payment as paid; it cannot be counted for its cycle")
)

// creditReadBack reads a late payment back from the provider before an
// operator credits it (S4 delta review): money the provider reports as
// refunded (3/4), or not as paid, is never counted; when the read-back
// fails the credit is refused with ErrCreditReadBackFailed. It runs before
// the transaction (no provider call holds a lock) and is skipped when this
// attempt already paid its cycle or its refund was decided, so a repeated
// press stays a replay and a refused one is refused by the usual rules.
func (s *Service) creditReadBack(ctx context.Context, ref gen.ShopSubscriptionChargeRef) error {
	q := gen.New(s.o.DB)
	charge, err := q.GetShopSubscriptionCharge(ctx, ref.ChargeID, ref.CycleID)
	if err != nil {
		return err
	}
	if charge.State != ChargeLateSuccess || charge.CardID == nil {
		return nil // refused inside the transaction (not a late card payment)
	}
	cycle, err := q.GetShopSubscriptionCycle(ctx, ref.CycleID, ref.SubscriptionID)
	if err != nil {
		return err
	}
	if cycle.CreditedChargeID != nil && *cycle.CreditedChargeID == charge.ID {
		return nil // a replay
	}
	if _, err := q.GetShopRefundByKey(ctx, ref.OrgID, lateRefundKey(charge.ID)); err == nil {
		return nil // refused inside the transaction (refund decided)
	} else if !isNoRows(err) {
		return err
	}
	if s.o.Modules == nil {
		return ErrCreditReadBackFailed
	}
	card, err := q.GetShopSubscriptionCard(ctx, *charge.CardID, ref.SubscriptionID)
	if err != nil {
		return err
	}
	mod, err := s.o.Modules.TokenModule(ctx, ref.OrgID, card.ProviderConfigID)
	if err != nil || mod.Charger == nil {
		e := *ErrCreditReadBackFailed
		e.Details = map[string]any{"reason": "no_card_module"}
		return &e
	}
	st, rerr := mod.Charger.PaymentStatusV16(ctx, ref.ChargeID.String())
	if why := CreditReadBackRefusal(st, rerr); why != nil {
		if why == ErrCreditReadBackFailed && rerr != nil {
			s.o.Logger.Warn("shop subscription: reading a late payment back before a credit failed",
				slog.String("charge_id", ref.ChargeID.String()), slog.String("error", rerr.Error()))
		}
		return why
	}
	return nil
}

// CreditReadBackRefusal decides a read-back before a credit: nil when the
// provider reports the payment paid, ErrCreditRefundedAtProvider for 3/4,
// ErrCreditReadBackFailed when the read-back failed, and
// ErrCreditNotPaidAtProvider otherwise (declined, no such order, a
// reservation, no status).
func CreditReadBackRefusal(st payments.TokenPaymentStatus, err error) *Error {
	if err != nil && !errors.Is(err, payments.ErrPaymentOrderNotFound) {
		return ErrCreditReadBackFailed
	}
	if err != nil || st.NotFound {
		return ErrCreditNotPaidAtProvider
	}
	switch st.Status {
	case 3, 4:
		return ErrCreditRefundedAtProvider
	case 1:
		if !st.Reservation {
			return nil
		}
	}
	return ErrCreditNotPaidAtProvider
}

// CreditMovesSubscription tells whether a credited late payment moves the
// subscription like a settled charge (active, next charge date): only under
// the outcome rule (the attempt belongs to the subscription's current
// lifecycle and the subscription still waits for payments) and while no
// OTHER month of it is still being paid (dunning, link_open, charging) — a
// past_due subscription with another unpaid month stays past_due.
func CreditMovesSubscription(charge gen.ShopSubscriptionChargeRow, sub gen.ShopSubscriptionRow, creditedCycle uuid.UUID,
	cycles []gen.ShopSubscriptionCycleRow) bool {
	if !OutcomeAppliesToSubscription(charge.LifecycleNo, sub.LifecycleNo, sub.Status) {
		return false
	}
	for _, c := range cycles {
		if c.ID == creditedCycle {
			continue
		}
		switch c.State {
		case CycleDunning, CycleLinkOpen, CycleCharging:
			return false
		}
	}
	return true
}

// CreditNextChargeLead is how far ahead of now the next charge after a late
// credit is set at the earliest: the month's 5-day reminder (spec 73 §7
// sub_upcoming) must still go out before it.
const CreditNextChargeLead = UpcomingLead

// CreditSchedule moves the months that are still scheduled but due before
// floor (they waited behind the month that sat in review) to one charge per
// month starting at the first anchor time after floor, oldest first, so the
// months the subscription stood still are never charged in a burst. It
// returns the new charge time of each moved cycle and the subscription's
// next charge date, never before floor.
func CreditSchedule(cycles []gen.ShopSubscriptionCycleRow, creditedCycle uuid.UUID, floor time.Time,
	anchorDay, hour int, loc *time.Location) (map[uuid.UUID]time.Time, time.Time) {
	var overdue []gen.ShopSubscriptionCycleRow
	for _, c := range cycles {
		if c.ID != creditedCycle && c.State == CycleScheduled && c.ChargeAt.Before(floor) {
			overdue = append(overdue, c)
		}
	}
	sort.Slice(overdue, func(a, b int) bool { return overdue[a].ChargeAt.Before(overdue[b].ChargeAt) })
	moved := make(map[uuid.UUID]time.Time, len(overdue))
	at := NextChargeAt(floor, anchorDay, hour, loc)
	for _, c := range overdue {
		moved[c.ID] = at
		at = NextCycleChargeAt(PeriodMonthOf(at, loc), anchorDay, hour, loc)
	}
	after := make([]gen.ShopSubscriptionCycleRow, 0, len(cycles))
	for _, c := range cycles {
		if t, ok := moved[c.ID]; ok {
			c.ChargeAt = t
		}
		if c.ID == creditedCycle {
			c.State = CyclePaid
		}
		after = append(after, c)
	}
	next := NextChargeFromCycles(after, anchorDay, hour, loc)
	if next.Before(floor) {
		next = NextChargeAt(floor, anchorDay, hour, loc)
	}
	return moved, next
}

// creditScheduleTx applies CreditSchedule: the overdue months move (each
// journaled), the subscription becomes active (a past_due or pending one)
// with its next charge date.
func creditScheduleTx(ctx context.Context, tx pgx.Tx, sub gen.ShopSubscriptionRow, creditedCycle uuid.UUID, now time.Time) (gen.ShopSubscriptionRow, error) {
	q := gen.New(tx)
	plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
	if err != nil {
		return sub, err
	}
	loc, err := LoadLocation(plan.Timezone)
	if err != nil {
		return sub, err
	}
	cycles, err := q.ListShopSubscriptionCycles(ctx, sub.ID)
	if err != nil {
		return sub, err
	}
	moved, next := CreditSchedule(cycles, creditedCycle, now.Add(CreditNextChargeLead), int(sub.AnchorDay),
		int(plan.ChargeHourLocal), loc)
	for _, c := range cycles {
		at, ok := moved[c.ID]
		if !ok {
			continue
		}
		if _, err := q.SetShopSubscriptionCycleChargeAt(ctx, c.ID, at); err != nil {
			return sub, err
		}
		if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventCycleState, Actor: Actor{Type: ActorSystem},
			Data: map[string]any{"cycle_id": c.ID.String(), "cycle_no": c.CycleNo, "from_charge_at": c.ChargeAt.UTC(),
				"charge_at": at.UTC(), "reason": "late_credit_reschedule"}}); err != nil {
			return sub, err
		}
	}
	if sub.Status != StatusActive {
		return TransitionTx(ctx, tx, sub, StatusChange{To: StatusActive, Actor: Actor{Type: ActorSystem}, NextChargeAt: &next, Now: now})
	}
	if _, err := q.SetShopSubscriptionNextChargeAt(ctx, sub.ID, &next); err != nil {
		return sub, err
	}
	sub.NextChargeAt = &next
	return sub, nil
}

// CreditRefusal says why a late payment may NOT be counted for its cycle
// ("" when it may): the cycle must wait in review or unpaid with no payment
// credited, no refund of this payment may have been decided, and the
// subscription must not have been cancelled before this attempt was
// permitted (or, for a link, created).
func CreditRefusal(charge gen.ShopSubscriptionChargeRow, cycle gen.ShopSubscriptionCycleRow, sub gen.ShopSubscriptionRow, refunded bool) string {
	switch {
	case refunded:
		return "refund_decided"
	case cycle.State != CycleReview && cycle.State != CycleUnpaid && cycle.State != CycleScheduled && cycle.State != CycleBlocked:
		// scheduled / blocked: a late success leaves a month there when it
		// cannot go to review (S8a); the money may still pay it.
		return "cycle_not_in_review"
	case cycle.CreditedChargeID != nil:
		return "cycle_already_paid"
	}
	if sub.Status == StatusCancelled && sub.CancelNoticeAt != nil {
		permitted := charge.CreatedAt
		if charge.DispatchedAt != nil {
			permitted = *charge.DispatchedAt
		}
		if !permitted.Before(*sub.CancelNoticeAt) {
			return "cancelled_before_attempt"
		}
	}
	if sub.Status == StatusEnded {
		return "subscription_ended"
	}
	return ""
}
