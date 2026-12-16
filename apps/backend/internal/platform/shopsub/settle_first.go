package shopsub

// settle_first.go — the outcome of a LINK attempt, applied on the payment
// webhook's transaction (spec 73 §5.4, §6.1, stage S2).
//
// The payment webhook advances the payment intent exactly as for any shop
// order and then, for an intent without a checkout session, asks the shop to
// follow. An intent of a subscription attempt is handed here first: the
// subscription core decides; FulfillPaidOrderTx is never called directly by
// the webhook for origin 'subscription' (spec 73 §5.5). In this stage only
// link attempts exist (the first payment and any payment link); a token
// attempt is settled by stage S4 and is refused here, so its webhook is
// redelivered rather than applied by the wrong rules.
//
// Lock order (spec 73 §5.1): the payment intent (already locked by the
// webhook's state change) → the subscription → the cycle → the attempt →
// the shop order and its goods (inside the shop's own calls).

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// ShopSettler is the part of the shop the outcome of an attempt uses
// (*shop.Service; the webhook passes its own shop hand-off).
type ShopSettler interface {
	FulfillPaidOrderTx(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID, meta map[string]any) (handled bool, err error)
	MarkPaymentFailedTx(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID) (handled bool, err error)
	MarkPaymentReviewTx(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID, meta map[string]any) (handled bool, err error)
}

// ErrTokenChargeSettlement: a token attempt's payment event arrived before
// stage S4 can settle it. The webhook answers 500 and the provider
// redelivers; nothing is applied by the link rules.
var ErrTokenChargeSettlement = fmt.Errorf("shopsub: token attempts are settled by the charge path, not by the link rules")

// liveLinkState tells whether a link attempt can still be paid.
func liveLinkState(state string) bool {
	switch state {
	case ChargeLinkCreating, ChargeLinkOpen, ChargeLinkRevoking:
		return true
	}
	return false
}

// LinkSuccessApplies is the decision for a paid link attempt: it pays its
// cycle and moves the subscription only when the attempt is still live, the
// cycle still waits for it and the outcome rule holds (spec 73 §3.8). The
// cycle waits in link_open, or in review when THIS live attempt's payment was
// parked in manual_review and an operator (or the provider) then confirmed
// it: a live attempt never coexists with a late one, so review with a live
// link can only be that park. Anything else is a late or disputed payment
// for an operator.
func LinkSuccessApplies(charge gen.ShopSubscriptionChargeRow, cycle gen.ShopSubscriptionCycleRow, sub gen.ShopSubscriptionRow) bool {
	return liveLinkState(charge.State) && cycleAwaitsLink(cycle) && cycle.CreditedChargeID == nil &&
		OutcomeAppliesToSubscription(charge.LifecycleNo, sub.LifecycleNo, sub.Status)
}

// cycleAwaitsLink: the cycle still waits for its live link attempt (link_open,
// or review after that attempt's payment was parked in manual_review).
func cycleAwaitsLink(cycle gen.ShopSubscriptionCycleRow) bool {
	return cycle.State == CycleLinkOpen || cycle.State == CycleReview
}

// ApplyLinkPaymentTx applies the new state of a payment intent to the
// subscription attempt it pays, on the webhook's transaction tx. handled is
// false when the intent pays no subscription attempt (the caller goes on with
// the ordinary shop order). meta is what the shop records on the order.
// configID is the payment configuration whose webhook confirmed the payment
// (nil for an operator's transition); the card is read with it.
func ApplyLinkPaymentTx(ctx context.Context, tx pgx.Tx, settler ShopSettler, pi gen.PaymentIntentRow, configID *uuid.UUID, meta map[string]any) (bool, error) {
	if pi.CheckoutSessionID != nil {
		return false, nil
	}
	q := gen.New(tx)
	ref, err := q.GetShopSubscriptionChargeRefByIntent(ctx, pi.ID)
	if isNoRows(err) {
		return false, nil
	}
	if err != nil {
		return true, fmt.Errorf("shopsub: find the attempt of payment %s: %w", pi.ID, err)
	}
	if ref.OrgID != pi.OrgID {
		return true, fmt.Errorf("shopsub: payment %s and its attempt belong to different organizations", pi.ID)
	}
	if settler == nil {
		return true, fmt.Errorf("shopsub: the shop is not wired, the payment of attempt %s cannot be applied", ref.ChargeID)
	}
	if ref.Kind != ChargeLink {
		return true, ErrTokenChargeSettlement
	}
	switch pi.State {
	case "succeeded", "failed", "manual_review":
	default:
		return true, nil
	}

	sub, err := lockSubscription(ctx, q, ref.SubscriptionID, ref.OrgID)
	if err != nil {
		return true, err
	}
	cycle, err := q.GetShopSubscriptionCycleForUpdate(ctx, ref.CycleID, sub.ID)
	if err != nil {
		return true, err
	}
	charge, err := q.GetShopSubscriptionChargeForUpdate(ctx, ref.ChargeID, ref.CycleID)
	if err != nil {
		return true, err
	}
	system := Actor{Type: ActorSystem}
	switch pi.State {
	case "succeeded":
		if !LinkSuccessApplies(charge, cycle, sub) {
			return true, lateLinkPaymentTx(ctx, tx, settler, pi, sub, cycle, charge, meta)
		}
		return true, linkPaidTx(ctx, tx, settler, pi, sub, cycle, charge, configID, meta)
	case "manual_review":
		// The provider's report is not trusted (amount, status): the order is
		// parked (payment_unconfirmed), the slot stays taken, the cycle waits
		// in review. A later succeeded pays it through linkPaidTx (the shop's
		// FulfillPaidOrderTx moves exactly this parked order), a later failed
		// closes it through linkFailedTx.
		//
		// Only for the cycle's LIVE attempt: a payment parked for a closed
		// attempt (paid after failure) is a late payment. It must not park the
		// cycle under a newer live attempt, whose own outcome would then clear
		// or misread the flag.
		if !liveLinkState(charge.State) {
			return true, lateLinkPaymentTx(ctx, tx, settler, pi, sub, cycle, charge, meta)
		}
		if _, err := settler.MarkPaymentReviewTx(ctx, tx, pi.ID, meta); err != nil {
			return true, err
		}
		if err := cycleToReviewTx(ctx, tx, cycle, system); err != nil {
			return true, err
		}
		return true, Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeReview, Actor: system, Data: map[string]any{
			"charge_id": charge.ID.String(), "cycle_id": cycle.ID.String(), "reason": derefString(pi.FailureCode),
		}})
	default: // failed
		return true, linkFailedTx(ctx, tx, settler, pi, sub, cycle, charge)
	}
}

// linkPaidTx pays the attempt's order and, when the goods are there, the
// cycle; the subscription becomes active with its next charge date. A paid
// order whose goods are gone is parked by the shop; the cycle then goes to
// review and the subscription does not move.
func linkPaidTx(ctx context.Context, tx pgx.Tx, settler ShopSettler, pi gen.PaymentIntentRow, sub gen.ShopSubscriptionRow,
	cycle gen.ShopSubscriptionCycleRow, charge gen.ShopSubscriptionChargeRow, configID *uuid.UUID, meta map[string]any) error {
	q := gen.New(tx)
	system := Actor{Type: ActorSystem}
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
	if order.Status != shop.StatusPaid {
		// The money is in, the goods are not (late_payment_no_stock): an
		// operator ships late or refunds; the cycle waits in review.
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
	if sub.Status != StatusActive {
		plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
		if err != nil {
			return err
		}
		loc, err := LoadLocation(plan.Timezone)
		if err != nil {
			return err
		}
		next := NextCycleChargeAt(cycle.PeriodMonth, int(sub.AnchorDay), int(plan.ChargeHourLocal), loc)
		if sub, err = TransitionTx(ctx, tx, sub, StatusChange{To: StatusActive, Actor: system, NextChargeAt: &next}); err != nil {
			return err
		}
	}
	if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeSucceeded, Actor: system, Data: map[string]any{
		"charge_id": charge.ID.String(), "cycle_id": cycle.ID.String(), "cycle_no": cycle.CycleNo,
		"order_id": order.ID.String(), "amount_minor": order.Total, "currency": order.Currency,
	}}); err != nil {
		return err
	}
	if sub.PaymentMode == PaymentToken {
		// Mandatory follow-up on the same transaction: read the card of this
		// payment and save it (spec 73 §8.1 step 6).
		return EnqueueCaptureCardTx(ctx, tx, CaptureCardPayload{OrgID: sub.OrgID, SubscriptionID: sub.ID, ChargeID: charge.ID, ConfigID: configID})
	}
	return nil
}

// lateLinkPaymentTx records money that arrived for an attempt that may no
// longer be paid (closed, or the subscription moved on): the order is parked
// for an operator, nothing ships, the subscription does not move (spec 73
// §5.5). Stage S4 replaces the parking with ReopenShopOrderForReview and the
// operator's decision (ResolveLateCharge).
func lateLinkPaymentTx(ctx context.Context, tx pgx.Tx, settler ShopSettler, pi gen.PaymentIntentRow, sub gen.ShopSubscriptionRow,
	cycle gen.ShopSubscriptionCycleRow, charge gen.ShopSubscriptionChargeRow, meta map[string]any) error {
	q := gen.New(tx)
	system := Actor{Type: ActorSystem}
	slog.Default().Error("SHOP SUBSCRIPTION LATE PAYMENT: a link attempt was paid after it could no longer pay its cycle; parked for an operator",
		slog.String("charge_id", charge.ID.String()), slog.String("charge_state", charge.State),
		slog.String("cycle_state", cycle.State), slog.String("subscription_status", sub.Status))
	if meta == nil {
		meta = map[string]any{}
	}
	meta["subscription_late_charge"] = true
	if _, err := settler.MarkPaymentReviewTx(ctx, tx, pi.ID, meta); err != nil {
		return err
	}
	if charge.State != ChargeLateSuccess && charge.State != ChargeSucceeded {
		if _, err := q.SetShopSubscriptionChargeState(ctx, charge.ID, charge.State, ChargeLateSuccess, true); err != nil {
			return fmt.Errorf("shopsub: mark attempt %s late: %w", charge.ID, err)
		}
	}
	// The cycle goes to review only when no OTHER attempt is live on it: a
	// late payment of a closed attempt leaves a newer live attempt and its
	// cycle alone; the operator finds it by the late_success attempt and the
	// journal entry.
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
		"charge_state": charge.State, "cycle_left_alone": otherLive,
	}})
}

// linkFailedTx closes a link attempt whose payment failed for good: the
// order expires and its goods go back on sale. The first cycle of a
// subscription that was never paid ends the subscription; a later cycle goes
// back to dunning for the retry rules (stage S5), or to unpaid when it was
// parked in review (the table has no review -> dunning). A cycle that waited
// in review for this attempt (manual_review then failed) is closed the same
// way, so a subscription never stays in pending_payment behind it.
func linkFailedTx(ctx context.Context, tx pgx.Tx, settler ShopSettler, pi gen.PaymentIntentRow, sub gen.ShopSubscriptionRow,
	cycle gen.ShopSubscriptionCycleRow, charge gen.ShopSubscriptionChargeRow) error {
	q := gen.New(tx)
	system := Actor{Type: ActorSystem}
	if _, err := settler.MarkPaymentFailedTx(ctx, tx, pi.ID); err != nil {
		return err
	}
	if !liveLinkState(charge.State) {
		return nil
	}
	if _, err := q.SetShopSubscriptionChargeState(ctx, charge.ID, charge.State, ChargeLinkClosed, true); err != nil {
		return fmt.Errorf("shopsub: close attempt %s: %w", charge.ID, err)
	}
	if cycle.CycleNo == 1 {
		if err := q.ReleaseShopSubscriptionGift(ctx, sub.ID); err != nil {
			return err
		}
	}
	if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeFailed, Actor: system, Data: map[string]any{
		"charge_id": charge.ID.String(), "cycle_id": cycle.ID.String(), "reason": derefString(pi.FailureCode),
	}}); err != nil {
		return err
	}
	if !cycleAwaitsLink(cycle) || cycle.CreditedChargeID != nil || !OutcomeAppliesToSubscription(charge.LifecycleNo, sub.LifecycleNo, sub.Status) {
		return nil
	}
	if sub.Status == StatusPendingPayment || cycle.State == CycleReview {
		if _, err := SetCycleStateTx(ctx, tx, cycle, CycleUnpaid, "", system); err != nil {
			return err
		}
		if sub.Status != StatusPendingPayment {
			return nil
		}
		_, err := TransitionTx(ctx, tx, sub, StatusChange{To: StatusEnded, Actor: system, Reason: "first_payment_failed"})
		return err
	}
	_, err := SetCycleStateTx(ctx, tx, cycle, CycleDunning, "", system)
	return err
}

// cycleToReviewTx parks a cycle for an operator when the table allows it.
func cycleToReviewTx(ctx context.Context, tx pgx.Tx, cycle gen.ShopSubscriptionCycleRow, actor Actor) error {
	if cycle.State == CycleReview || !CycleTransitionAllowed(cycle.State, CycleReview, "") {
		return nil
	}
	_, err := SetCycleStateTx(ctx, tx, cycle, CycleReview, "", actor)
	return err
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
