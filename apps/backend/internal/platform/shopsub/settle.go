package shopsub

// settle.go — the outcome of a TOKEN attempt, applied on the payment event's
// transaction (spec 73 §5.3 В-Г, §5.4, §5.5, stage S4).
//
// A token attempt's outcome reaches the subscription through the payment
// webhook's own state machine (hcheckout.ApplyProviderEventTx): the payment
// intent moves first, then ApplyLinkPaymentTx hands the attempt here. Two
// sources feed it:
//
//   - arena itself (dispatch.go, reconcile.go): the charge answer and the
//     order read back with PaymentStatusV16. Such an event carries a
//     tokenOutcome in its context — what arena verified (amount, currency,
//     the test mode of a live configuration) and the provider's refusal;
//   - the provider's webhook. A webhook "paid" for an attempt that is still
//     open is NOT settled from the webhook alone: the test mode of the
//     payment is not in it (spec 73 §4.1), so the webhook is answered with an
//     error and redelivered while arena reads the charge back itself; the
//     read-back then settles it once and the redelivery finds the intent
//     final. A webhook for an attempt that is already closed is a late
//     payment and goes to the operator without shipping anything, so it is
//     safe to take as is.
//
// Lock order (spec 73 §5.1): the payment intent (locked by the state change)
// → the subscription → the cycle → the attempt → the cards → the shop order
// and its goods (inside the shop's own calls).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// ErrTokenChargeUnconfirmed: a "paid" event of an open token attempt arrived
// without arena's own read-back (the provider's webhook ahead of the
// charge's answer). Nothing is applied; the webhook is answered 5xx and
// redelivered, and the read-back settles the attempt in the meantime.
var ErrTokenChargeUnconfirmed = errors.New("shopsub: a token attempt is settled only after arena read the charge back; the event is redelivered")

// Failure codes a token attempt's payment intent carries.
const (
	// FailureRefundedBeforeConfirm: the provider reports the charge paid and
	// already refunded (AllPay status 3/4) before arena confirmed it. The
	// AllPay module writes the same code (confirmedEvent).
	FailureRefundedBeforeConfirm = "allpay_refunded_before_confirmed"
	// failureEarlyRefund: hcheckout's own code for a refund seen before the
	// payment's success (money-checks D2).
	failureEarlyRefund = "refunded_before_payment"
	// FailureTestModeMismatch: a live configuration's charge that the
	// provider does not state as a live one (spec 73 §4.1).
	FailureTestModeMismatch = "subscription_test_mode"
	// FailureNotSettleable: the charge was read back paid but not in a form
	// that can settle it (another charge currency, no amount, a reservation).
	FailureNotSettleable = "subscription_charge_not_settleable"
)

// Journal event kinds of token attempts and late payments.
const (
	EventChargeDispatched = "charge_dispatched"
	EventChargeUnknown    = "charge_unknown"
	EventChargeResolved   = "charge_resolved"
)

// LateWatchFor is how long a closed token attempt is still read back for a
// late "paid" (spec 73 §5.3 Г: 48 hours, hourly).
const (
	LateWatchFor   = 48 * time.Hour
	LateWatchEvery = time.Hour
)

// tokenOutcome is what arena itself learned about one token attempt: the
// charge's answer and the order read back. It travels to the settlement in
// the context of the payment event arena applies.
type tokenOutcome struct {
	ChargeID uuid.UUID
	// Confirmed: a read back (PaymentStatusV16) states the charge paid with
	// the right amount and currency and, for a live configuration, as a live
	// payment.
	Confirmed bool
	// NotSent: the provider has no such order (the charge never reached it).
	NotSent bool
	// Refunded: the provider reports the charge paid and already refunded
	// (AllPay status 3/4). Such money is never counted for a cycle, also when
	// the attempt was closed before (the intent's own failure code then says
	// paid_after_failure).
	Refunded bool
	// Decline is the provider's refusal; Action what to do next
	// (payments.TokenAction*).
	Decline gen.ShopSubscriptionChargeDecline
	Action  string
	// Detail is a short operator text for the journal.
	Detail string
}

type tokenOutcomeKey struct{}

func withTokenOutcome(ctx context.Context, o tokenOutcome) context.Context {
	return context.WithValue(ctx, tokenOutcomeKey{}, o)
}

// tokenOutcomeFor returns arena's own outcome of THIS attempt, if the event
// being applied carries one.
func tokenOutcomeFor(ctx context.Context, chargeID uuid.UUID) (tokenOutcome, bool) {
	o, ok := ctx.Value(tokenOutcomeKey{}).(tokenOutcome)
	if !ok || o.ChargeID != chargeID {
		return tokenOutcome{}, false
	}
	return o, true
}

// tokenChargeOpen tells whether a token attempt can still be paid by its
// own charge: no final answer yet.
func tokenChargeOpen(state string) bool {
	switch state {
	case ChargePrepared, ChargeDispatched, ChargeUnknown:
		return true
	}
	return false
}

// What a confirmed "paid" of a token attempt does (TokenSuccessDecision).
const (
	// TokenSuccessApplies: the cycle is paid and the subscription moves
	// (active, next charge date, the new card becomes the active one).
	TokenSuccessApplies = "applies"
	// TokenSuccessShipOnly: the attempt was permitted before the
	// subscription was stopped (cancelled after the permit, paused, resumed
	// since). The order is paid and ships, the cycle is paid; the
	// subscription's status, schedule and cards stay as they are (spec 73
	// §5.5, О-3).
	TokenSuccessShipOnly = "ship_only"
	// TokenSuccessLate: the money cannot count for the cycle (the attempt is
	// closed, the cycle is paid by another attempt, the cancellation came
	// before the permit): the order goes to the operator, nothing ships.
	TokenSuccessLate = "late"
)

// TokenSuccessDecision decides a confirmed "paid" of a token attempt (spec 73
// §3.8 outcome rule, §5.4, §5.5). It is a pure function of the locked rows.
func TokenSuccessDecision(charge gen.ShopSubscriptionChargeRow, cycle gen.ShopSubscriptionCycleRow, sub gen.ShopSubscriptionRow) string {
	if !tokenChargeOpen(charge.State) || cycle.CreditedChargeID != nil || cycle.State != CycleCharging {
		return TokenSuccessLate
	}
	if OutcomeAppliesToSubscription(charge.LifecycleNo, sub.LifecycleNo, sub.Status) {
		return TokenSuccessApplies
	}
	if charge.DispatchedAt == nil {
		// Never permitted: nothing should have been charged at all.
		return TokenSuccessLate
	}
	switch sub.Status {
	case StatusCancelled:
		// The buyer's notice decides (spec 73 §5.5): a charge permitted
		// before the buyer said "cancel" ships; one permitted after it (an
		// operator dated the call earlier than its record) goes to review.
		if sub.CancelNoticeAt != nil && charge.DispatchedAt.Before(*sub.CancelNoticeAt) {
			return TokenSuccessShipOnly
		}
		return TokenSuccessLate
	case StatusEnded:
		return TokenSuccessLate
	}
	// Paused, or resumed since the permit: the permit came first.
	return TokenSuccessShipOnly
}

// applyTokenPaymentTx applies the new state of a token attempt's payment
// intent (spec 73 §5.3 В-Г). ref names the attempt; pi is the intent after
// the event.
func applyTokenPaymentTx(ctx context.Context, tx pgx.Tx, settler ShopSettler, pi gen.PaymentIntentRow,
	ref gen.ShopSubscriptionChargeRef, meta map[string]any) error {
	switch pi.State {
	case "succeeded", "failed", "manual_review":
	default:
		return nil
	}
	q := gen.New(tx)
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
	own, hasOwn := tokenOutcomeFor(ctx, charge.ID)
	switch pi.State {
	case "succeeded":
		switch {
		case charge.State == ChargeSucceeded:
			return nil // a replay: already settled
		case tokenChargeOpen(charge.State):
			if !hasOwn || !own.Confirmed {
				return ErrTokenChargeUnconfirmed
			}
			return tokenPaidTx(ctx, tx, settler, pi, sub, cycle, charge, meta)
		}
		return lateChargeTx(ctx, tx, sub, cycle, charge, meta, "closed_attempt_paid")
	case "manual_review":
		switch charge.State {
		case ChargeSucceeded, ChargeLateSuccess, ChargeRefundedBeforeConfirm:
			return nil
		}
		code := derefString(pi.FailureCode)
		if (hasOwn && own.Refunded) || code == FailureRefundedBeforeConfirm || code == failureEarlyRefund {
			return refundedBeforeConfirmTx(ctx, tx, settler, pi, sub, cycle, charge, meta)
		}
		// An open attempt whose payment is not trusted (another amount, a
		// test payment on a live configuration) or a closed attempt paid
		// after it failed: money may have moved, nothing ships.
		if code == "" {
			code = "payment_review"
		}
		return lateChargeTx(ctx, tx, sub, cycle, charge, meta, code)
	default: // failed
		return tokenFailedTx(ctx, tx, settler, pi, sub, cycle, charge, own, hasOwn)
	}
}

// tokenPaidTx settles a confirmed charge: the card is promoted, the order is
// paid (the goods taken off the shelf), the attempt succeeds, the cycle is
// paid and credited, and — when the outcome rule holds — the subscription is
// active with its next charge date (spec 73 §5.4).
func tokenPaidTx(ctx context.Context, tx pgx.Tx, settler ShopSettler, pi gen.PaymentIntentRow, sub gen.ShopSubscriptionRow,
	cycle gen.ShopSubscriptionCycleRow, charge gen.ShopSubscriptionChargeRow, meta map[string]any) error {
	decision := TokenSuccessDecision(charge, cycle, sub)
	if decision == TokenSuccessLate {
		return lateChargeTx(ctx, tx, sub, cycle, charge, meta, "subscription_stopped_before_permit")
	}
	q := gen.New(tx)
	system := Actor{Type: ActorSystem}
	if decision == TokenSuccessApplies && charge.CardID != nil {
		// Cards are locked after the attempt and before the order (§5.1).
		if err := promoteChargedCardTx(ctx, q, sub.ID, *charge.CardID); err != nil {
			return err
		}
	}
	if _, err := settler.FulfillPaidOrderTx(ctx, tx, pi.ID, meta); err != nil {
		return err
	}
	order, err := q.GetShopOrder(ctx, charge.ShopOrderID, sub.OrgID)
	if err != nil {
		return err
	}
	if _, err := q.SetShopSubscriptionChargeState(ctx, charge.ID, charge.State, ChargeSucceeded, true); err != nil {
		return fmt.Errorf("shopsub: mark attempt %s succeeded: %w", charge.ID, err)
	}
	if err := q.SetShopSubscriptionChargeCheck(ctx, charge.ID, nil, nil); err != nil {
		return err
	}
	if order.Status != shop.StatusPaid {
		// The money is in, the goods are not: an operator ships late or
		// refunds; the cycle waits in review.
		if err := cycleToReviewTx(ctx, tx, cycle, system); err != nil {
			return err
		}
		return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeReview, Actor: system, Data: map[string]any{
			"charge_id": charge.ID.String(), "cycle_id": cycle.ID.String(), "order_status": order.Status,
			"reason": "paid_without_stock",
		}})
	}
	if _, err := SetCycleStateTx(ctx, tx, cycle, CyclePaid, "", system); err != nil {
		return err
	}
	if ok, err := q.CreditShopSubscriptionCycle(ctx, cycle.ID, charge.ID); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("shopsub: cycle %s is already credited to another attempt", cycle.ID)
	}
	if cycle.CycleNo == 1 {
		if err := q.GrantShopSubscriptionGift(ctx, sub.ID); err != nil {
			return err
		}
	}
	moved := false
	if decision == TokenSuccessApplies {
		if sub, err = scheduleAfterPaymentTx(ctx, tx, sub); err != nil {
			return err
		}
		moved = true
	}
	queuePaidLetterTx(ctx, tx, sub, cycle, charge.ID)
	return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeSucceeded, Actor: system, Data: map[string]any{
		"charge_id": charge.ID.String(), "kind": ChargeToken, "cycle_id": cycle.ID.String(), "cycle_no": cycle.CycleNo,
		"order_id": order.ID.String(), "amount_minor": order.Total, "currency": order.Currency,
		"subscription_moved": moved, "next_charge_at": sub.NextChargeAt,
	}})
}

// promoteChargedCardTx: a pending card whose first charge succeeded becomes
// the active one; the card it replaces is retired (spec 73 §3.3).
func promoteChargedCardTx(ctx context.Context, q *gen.Queries, subscriptionID, cardID uuid.UUID) error {
	card, err := q.GetShopSubscriptionCardForUpdate(ctx, cardID, subscriptionID)
	if err != nil {
		return err
	}
	if card.State != CardPending {
		return nil
	}
	prev, err := q.GetShopSubscriptionCardInStateForUpdate(ctx, subscriptionID, CardActive)
	switch {
	case err == nil:
		if err := q.SetShopSubscriptionCardState(ctx, prev.ID, CardReplaced); err != nil {
			return err
		}
	case !isNoRows(err):
		return err
	}
	if err := q.SetShopSubscriptionCardState(ctx, card.ID, CardActive); err != nil {
		return err
	}
	data := map[string]any{"card_id": card.ID.String(), "state": CardActive}
	if prev.ID != uuid.Nil {
		data["replaced_card_id"] = prev.ID.String()
	}
	return Append(ctx, q, Event{SubscriptionID: subscriptionID, Kind: EventCardSaved, Actor: Actor{Type: ActorSystem}, Data: data})
}

// scheduleAfterPaymentTx makes a subscription whose cycle was just paid
// active and gives it its next charge date (spec 73 §5.4): the earliest open
// cycle's charge, else the month after the latest cycle (NextCycleChargeAt,
// never "the next anchor after now").
func scheduleAfterPaymentTx(ctx context.Context, tx pgx.Tx, sub gen.ShopSubscriptionRow) (gen.ShopSubscriptionRow, error) {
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
	next := NextChargeFromCycles(cycles, int(sub.AnchorDay), int(plan.ChargeHourLocal), loc)
	if sub.Status != StatusActive {
		return TransitionTx(ctx, tx, sub, StatusChange{To: StatusActive, Actor: Actor{Type: ActorSystem}, NextChargeAt: &next})
	}
	if _, err := q.SetShopSubscriptionNextChargeAt(ctx, sub.ID, &next); err != nil {
		return sub, err
	}
	sub.NextChargeAt = &next
	return sub, nil
}

// NextChargeFromCycles is the charge date a buyer sees next: the earliest
// charge of a cycle that still waits for a payment, else the anchor day of
// the month after the latest cycle that counts.
func NextChargeFromCycles(cycles []gen.ShopSubscriptionCycleRow, anchorDay, hour int, loc *time.Location) time.Time {
	var earliest time.Time
	for _, c := range cycles {
		switch c.State {
		case CycleScheduled, CycleDunning, CycleBlocked, CycleCharging, CycleLinkOpen:
			if earliest.IsZero() || c.ChargeAt.Before(earliest) {
				earliest = c.ChargeAt
			}
		}
	}
	if !earliest.IsZero() {
		return earliest
	}
	last, ok := lastPeriodMonth(cycles)
	if !ok {
		return NextChargeAt(time.Now(), anchorDay, hour, loc)
	}
	return NextCycleChargeAt(last, anchorDay, hour, loc)
}

// tokenFailedTx closes a token attempt that did not take money: its order
// expires and its goods go back on sale (the shop's MarkPaymentFailedTx),
// the attempt is declined (or not_sent) and watched for a late "paid", and
// the cycle goes to dunning — the subscription to past_due — when the
// outcome rule holds; to blocked when the refusal is about the merchant's
// configuration; to cancelled when the subscription was stopped since.
func tokenFailedTx(ctx context.Context, tx pgx.Tx, settler ShopSettler, pi gen.PaymentIntentRow, sub gen.ShopSubscriptionRow,
	cycle gen.ShopSubscriptionCycleRow, charge gen.ShopSubscriptionChargeRow, own tokenOutcome, hasOwn bool) error {
	q := gen.New(tx)
	system := Actor{Type: ActorSystem}
	if _, err := settler.MarkPaymentFailedTx(ctx, tx, pi.ID); err != nil {
		return err
	}
	if !tokenChargeOpen(charge.State) {
		return nil
	}
	to := ChargeDeclined
	if hasOwn && own.NotSent {
		to = ChargeNotSent
	}
	if _, err := q.SetShopSubscriptionChargeState(ctx, charge.ID, charge.State, to, true); err != nil {
		return fmt.Errorf("shopsub: close attempt %s: %w", charge.ID, err)
	}
	if hasOwn {
		if err := q.RecordShopSubscriptionChargeDecline(ctx, charge.ID, own.Decline); err != nil {
			return err
		}
	}
	now := time.Now()
	next, until := now.Add(LateWatchEvery), now.Add(LateWatchFor)
	if err := q.SetShopSubscriptionChargeCheck(ctx, charge.ID, &next, &until); err != nil {
		return err
	}
	if cycle.CycleNo == 1 {
		if err := q.ReleaseShopSubscriptionGift(ctx, sub.ID); err != nil {
			return err
		}
	}
	data := map[string]any{"charge_id": charge.ID.String(), "kind": ChargeToken, "cycle_id": cycle.ID.String(), "state": to}
	if hasOwn {
		data["action"] = own.Action
		if own.Decline.DeclineCode != nil {
			data["decline_code"] = *own.Decline.DeclineCode
		}
		if own.Decline.ErrorCode != nil {
			data["error_code"] = *own.Decline.ErrorCode
		}
		data["card_invalid"] = own.Decline.CardInvalid
	} else if pi.FailureCode != nil {
		data["reason"] = *pi.FailureCode
	}
	if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeFailed, Actor: system, Data: data}); err != nil {
		return err
	}
	if cycle.State != CycleCharging || cycle.CreditedChargeID != nil {
		return nil
	}
	if moved, err := moneyInToReviewTx(ctx, tx, cycle); err != nil || moved {
		return err
	}
	if !OutcomeAppliesToSubscription(charge.LifecycleNo, sub.LifecycleNo, sub.Status) {
		// The subscription was stopped (or resumed) after the permit: this
		// cycle's payment ended with it.
		_, err := SetCycleStateTx(ctx, tx, cycle, CycleCancelled, "", system)
		return err
	}
	if hasOwn && own.Action == payments.TokenActionMerchantConfig {
		slog.Default().Error("SHOP SUBSCRIPTION MERCHANT CONFIG: the provider refused a card charge for a reason in the merchant's account; the cycle is blocked",
			slog.String("charge_id", charge.ID.String()), slog.String("subscription_id", sub.ID.String()))
		_, err := SetCycleStateTx(ctx, tx, cycle, CycleBlocked, BlockMerchantConfig, system)
		return err
	}
	if _, err := SetCycleStateTx(ctx, tx, cycle, CycleDunning, "", system); err != nil {
		return err
	}
	if sub.Status == StatusActive {
		if _, err := TransitionTx(ctx, tx, sub, StatusChange{To: StatusPastDue, Actor: system}); err != nil {
			return err
		}
	}
	return nil
}

// refundedBeforeConfirmTx: the provider reports the charge paid and already
// refunded before arena confirmed it (spec 73 §4.4). The order is parked for
// review (its hold released, nothing ships) and no refund is made.
//
//   - An OPEN attempt becomes refunded_before_confirm: it keeps the cycle's
//     slot (no new attempt) and the cycle waits in review until an operator
//     acknowledges the refund (AcknowledgeRefundedCharge).
//   - A CLOSED attempt (declined, not sent) keeps its closed state (S4 delta
//     review): it never takes the cycle's live slot and never moves the
//     cycle, which already follows its own course (dunning, blocked, unpaid,
//     or a newer attempt). Its watch stops; the journal and the payment
//     intent parked in manual_review tell the operator. It is never
//     late_success, so its money can never be credited.
func refundedBeforeConfirmTx(ctx context.Context, tx pgx.Tx, settler ShopSettler, pi gen.PaymentIntentRow, sub gen.ShopSubscriptionRow,
	cycle gen.ShopSubscriptionCycleRow, charge gen.ShopSubscriptionChargeRow, meta map[string]any) error {
	q := gen.New(tx)
	system := Actor{Type: ActorSystem}
	slog.Default().Error("SHOP SUBSCRIPTION REFUNDED BEFORE CONFIRMED: a card charge was refunded at the provider before arena confirmed it; parked for an operator",
		slog.String("charge_id", charge.ID.String()), slog.String("subscription_id", sub.ID.String()))
	if _, err := settler.MarkPaymentReviewTx(ctx, tx, pi.ID, meta); err != nil {
		return err
	}
	// The intent says why it waits, so a payment event applied again never
	// reads it as an ordinary late payment (late_success, creditable).
	if pi.State == "manual_review" && derefString(pi.FailureCode) != FailureRefundedBeforeConfirm {
		code, msg := FailureRefundedBeforeConfirm, "paid and refunded at the provider before arena confirmed it"
		if _, err := q.UpdatePaymentIntentStateGuarded(ctx, pi.ID, "manual_review", "manual_review",
			nil, nil, &code, &msg, nil, nil); err != nil {
			return fmt.Errorf("shopsub: mark the refunded payment's intent: %w", err)
		}
	}
	open := tokenChargeOpen(charge.State)
	if open {
		if _, err := q.SetShopSubscriptionChargeState(ctx, charge.ID, charge.State, ChargeRefundedBeforeConfirm, true); err != nil {
			return fmt.Errorf("shopsub: mark attempt %s refunded before confirmed: %w", charge.ID, err)
		}
	}
	if err := q.SetShopSubscriptionChargeCheck(ctx, charge.ID, nil, nil); err != nil {
		return err
	}
	if open && cycle.CreditedChargeID == nil {
		if err := cycleToReviewTx(ctx, tx, cycle, system); err != nil {
			return err
		}
	}
	return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeReview, Actor: system, Data: map[string]any{
		"charge_id": charge.ID.String(), "cycle_id": cycle.ID.String(), "reason": ChargeRefundedBeforeConfirm,
		"charge_state": charge.State, "cycle_left_alone": !open,
	}})
}
