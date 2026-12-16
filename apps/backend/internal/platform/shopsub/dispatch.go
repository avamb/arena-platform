package shopsub

// dispatch.go — steps A to В of a token attempt (spec 73 §5.3, stage S4).
//
// A (charge.go) prepares the attempt and commits. B gives it a short-lived
// permit in its own transaction: the subscription must still be active or
// past_due in the SAME lifecycle, and the attempt must still be prepared;
// otherwise nothing is sent. The call happens after B's commit, outside any
// transaction, and only before the permit's deadline. So a cancellation or a
// pause committed before B means no call at all, and one committed after B
// means at most one call, within the deadline. В applies the answer: "paid"
// is first read back (PaymentStatusV16: amount, currency, test mode) and then
// applied through the payment webhook's state machine; a refusal is applied
// the same way; anything else leaves the attempt unknown for step Г.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// Event types arena uses for the outcomes it applies itself (the
// idempotency key half of payment_intent_events).
const (
	eventTypeTokenPaid     = "shop_subscription.token.paid"
	eventTypeTokenReview   = "shop_subscription.token.review"
	eventTypeTokenDeclined = "shop_subscription.token.declined"
)

// reconcileDelays is the read-back schedule of an attempt without an answer
// (spec 73 §5.3 Г): +2, +5, +15, +30 minutes after the permit, then hourly.
var reconcileDelays = []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute}

// NextReconcileAt is when an attempt permitted at dispatchedAt is read back
// next, given now.
func NextReconcileAt(dispatchedAt, now time.Time) time.Time {
	for _, d := range reconcileDelays {
		if at := dispatchedAt.Add(d); at.After(now) {
			return at
		}
	}
	return now.Add(time.Hour)
}

// chargeCycle runs steps A, B and the call for one due cycle. The answer is
// "blocked", "prepared" (A done, nothing sent), "dispatched" or "skipped".
func (w *Sweeper) chargeCycle(ctx context.Context, d gen.ShopSubscriptionDue) (string, error) {
	mod, err := w.o.Modules.CurrentTokenModule(ctx, d.OrgID)
	if errors.Is(err, ErrNoTokenModule) {
		// No configuration can charge a card: the cycle waits for a person.
		blocked, berr := w.blockDueCycle(ctx, d, BlockMerchantConfig)
		if berr != nil {
			return "", berr
		}
		if blocked {
			return "blocked", nil
		}
		return "skipped", nil
	}
	if err != nil {
		return "", err
	}
	var prep preparedCharge
	if err := w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
		var perr error
		prep, perr = w.o.Service.prepareChargeTx(ctx, tx, d, mod, w.o.Now())
		return perr
	}); err != nil {
		if errors.Is(err, ErrCycleBusy) {
			return "skipped", nil
		}
		return "", err
	}
	switch {
	case prep.blocked != nil:
		return "blocked", nil
	case prep.skipped != "":
		return "skipped", nil
	}
	ref := gen.ShopSubscriptionChargeRef{ChargeID: prep.charge.ID, CycleID: prep.charge.CycleID, SubscriptionID: d.SubscriptionID,
		OrgID: d.OrgID, PaymentIntentID: prep.charge.PaymentIntentID, ShopOrderID: prep.charge.ShopOrderID, Kind: ChargeToken}
	sent, err := w.dispatch(ctx, ref, mod)
	if err != nil {
		return "prepared", err
	}
	if sent {
		return "dispatched", nil
	}
	return "prepared", nil
}

// blockDueCycle blocks a due cycle that cannot be charged before any
// attempt exists.
func (w *Sweeper) blockDueCycle(ctx context.Context, d gen.ShopSubscriptionDue, reason string) (bool, error) {
	blocked := false
	err := w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		sub, err := lockSubscription(ctx, q, d.SubscriptionID, d.OrgID)
		if err != nil {
			return err
		}
		if sub.Status != StatusActive && sub.Status != StatusPastDue {
			return nil
		}
		cycle, err := q.GetShopSubscriptionCycleForUpdate(ctx, d.CycleID, sub.ID)
		if err != nil {
			return err
		}
		if cycle.State != CycleScheduled && cycle.State != CycleDunning {
			return nil
		}
		if _, err := SetCycleStateTx(ctx, tx, cycle, CycleBlocked, reason, Actor{Type: ActorSystem}); err != nil {
			return err
		}
		blocked = true
		return nil
	})
	return blocked, err
}

// dispatchPrepared permits and sends an attempt a stopped worker left
// prepared, with the organization's CURRENT card configuration: step B
// checks the card against it again and closes the attempt, unsent, when the
// card or the configuration no longer fit.
func (w *Sweeper) dispatchPrepared(ctx context.Context, ref gen.ShopSubscriptionChargeRef) error {
	q := gen.New(w.db())
	charge, err := q.GetShopSubscriptionCharge(ctx, ref.ChargeID, ref.CycleID)
	if err != nil {
		return err
	}
	if charge.State != ChargePrepared {
		return nil
	}
	mod, err := w.o.Modules.CurrentTokenModule(ctx, ref.OrgID)
	if errors.Is(err, ErrNoTokenModule) {
		return w.closeUnsent(ctx, ref, BlockMerchantConfig, "no_card_configuration")
	}
	if err != nil {
		return err
	}
	_, err = w.dispatch(ctx, ref, mod)
	return err
}

// permitted is what step B hands to the call.
type permitted struct {
	charge gen.ShopSubscriptionChargeRow
	card   gen.ShopSubscriptionCardRow
	order  gen.ShopOrderRow
	items  []gen.ShopOrderItemRow
	number int32
}

// permitTx is step B: the subscription, the cycle, the attempt and its card
// locked in that order (spec 73 §5.1); the permit only when the
// subscription still takes payments in the attempt's lifecycle, the attempt
// is prepared, it is inside the charging hours, and its card is still
// usable with mod (state pending or active, the same configuration, its
// mode, not expired). ok=false: nothing may be sent; closeReason, when set,
// is the block reason the attempt must be closed with (the card no longer
// fits); outside the charging hours the attempt simply waits.
func (w *Sweeper) permitTx(ctx context.Context, ref gen.ShopSubscriptionChargeRef, mod TokenModule) (permitted, bool, string, error) {
	var p permitted
	ok := false
	closeReason := ""
	err := w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		sub, err := lockSubscription(ctx, q, ref.SubscriptionID, ref.OrgID)
		if err != nil {
			return err
		}
		if _, err := q.GetShopSubscriptionCycleForUpdate(ctx, ref.CycleID, sub.ID); err != nil {
			return err
		}
		charge, err := q.GetShopSubscriptionChargeForUpdate(ctx, ref.ChargeID, ref.CycleID)
		if err != nil {
			return err
		}
		if (sub.Status != StatusActive && sub.Status != StatusPastDue) || sub.LifecycleNo != charge.LifecycleNo ||
			charge.State != ChargePrepared || charge.Kind != ChargeToken || charge.CardID == nil {
			return nil
		}
		now := w.o.Now()
		plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
		if err != nil {
			return err
		}
		loc, err := LoadLocation(plan.Timezone)
		if err != nil {
			return err
		}
		if !InChargeWindow(now, loc) {
			return nil
		}
		if p.card, err = q.GetShopSubscriptionCardForUpdate(ctx, *charge.CardID, sub.ID); err != nil {
			return err
		}
		if (p.card.State != CardPending && p.card.State != CardActive) || p.card.ProviderConfigID != mod.ConfigID ||
			p.card.TestMode == mod.Live || CardExpired(p.card.CardExp, now) {
			closeReason = BlockNoCard
			return nil
		}
		if p.charge, err = q.PermitShopSubscriptionCharge(ctx, charge.ID, DispatchWindow); err != nil {
			if isNoRows(err) {
				return nil
			}
			return err
		}
		if p.order, err = q.GetShopOrder(ctx, charge.ShopOrderID, sub.OrgID); err != nil {
			return err
		}
		if p.items, err = q.ListShopOrderItems(ctx, []uuid.UUID{charge.ShopOrderID}); err != nil {
			return err
		}
		p.number = sub.Number
		ok = true
		return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeDispatched, Actor: Actor{Type: ActorSystem}, Data: map[string]any{
			"charge_id": charge.ID.String(), "cycle_id": ref.CycleID.String(), "dispatch_deadline": p.charge.DispatchDeadline,
		}})
	})
	return p, ok, closeReason, err
}

// dispatch runs step B, the call and step В for one prepared attempt.
// sent=false: no permit, nothing was sent.
func (w *Sweeper) dispatch(ctx context.Context, ref gen.ShopSubscriptionChargeRef, mod TokenModule) (bool, error) {
	p, ok, closeReason, err := w.permitTx(ctx, ref, mod)
	if err != nil {
		return false, err
	}
	if closeReason != "" {
		return false, w.closeUnsent(ctx, ref, closeReason, "card_no_longer_usable")
	}
	if !ok {
		return false, nil
	}
	return w.send(ctx, ref, mod, p)
}

// send is the call after step B and step В: nothing is sent at or after the
// permit's deadline.
func (w *Sweeper) send(ctx context.Context, ref gen.ShopSubscriptionChargeRef, mod TokenModule, p permitted) (bool, error) {
	if p.charge.DispatchDeadline == nil || p.charge.DispatchedAt == nil {
		return false, fmt.Errorf("shopsub: attempt %s was permitted without a deadline", ref.ChargeID)
	}
	notAfter := p.charge.DispatchDeadline.Add(-dispatchMargin)
	if !w.o.Now().Before(notAfter) {
		// The permit ran out before the call: nothing is sent; step Г reads
		// the attempt back (it was never sent, but only the provider can
		// say so).
		return false, w.markUnknown(ctx, ref, NextReconcileAt(*p.charge.DispatchedAt, w.o.Now()), "permit_expired")
	}
	callback := ""
	if w.o.WebhookURL != nil {
		callback = w.o.WebhookURL(mod.ConfigID)
	}
	res, err := chargeSavedCard(ctx, w.o.Service.o.Vault, mod.Charger, cardChargeRequest{
		Charge: p.charge, Card: p.card, Order: p.order, Items: p.items,
		ProductName: "Subscription " + strconv.Itoa(int(p.number)), CallbackURL: callback, NotAfter: notAfter,
	})
	if err != nil {
		w.o.Logger.Warn("shop subscription: a card charge was not sent",
			slog.String("charge_id", ref.ChargeID.String()), slog.String("error", err.Error()))
		if errors.Is(err, payments.ErrTokenChargeNotSent) {
			// The module's contract: nothing left the process, no money
			// moved. The cause is on arena's side, never the buyer's, so the
			// subscription does not become past_due (S4 review): the attempt
			// is closed unsent and the cycle is blocked or charged again.
			block, why := NotSentBlock(err)
			return false, w.closeUnsent(context.WithoutCancel(ctx), ref, block, why)
		}
		return true, w.markUnknown(ctx, ref, NextReconcileAt(*p.charge.DispatchedAt, w.o.Now()), "charge_error")
	}
	switch res.Outcome {
	case payments.TokenChargeSucceeded:
		return true, w.readBackAndApply(ctx, ref, mod, p.charge)
	case payments.TokenChargeDeclined:
		return true, w.applyDecline(ctx, ref, mod, res)
	}
	next := NextReconcileAt(*p.charge.DispatchedAt, w.o.Now())
	if res.RetryAfter > 0 && w.o.Now().Add(res.RetryAfter).After(next) {
		next = w.o.Now().Add(res.RetryAfter)
	}
	return true, w.markUnknown(ctx, ref, next, "no_answer")
}

// markUnknown records that the outcome of a permitted attempt is not known:
// unknown, read back at next (spec 73 §5.3 Г). The cycle stays charging.
func (w *Sweeper) markUnknown(ctx context.Context, ref gen.ShopSubscriptionChargeRef, next time.Time, why string) error {
	return w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		sub, err := lockSubscription(ctx, q, ref.SubscriptionID, ref.OrgID)
		if err != nil {
			return err
		}
		if _, err := q.GetShopSubscriptionCycleForUpdate(ctx, ref.CycleID, sub.ID); err != nil {
			return err
		}
		charge, err := q.GetShopSubscriptionChargeForUpdate(ctx, ref.ChargeID, ref.CycleID)
		if err != nil {
			return err
		}
		switch charge.State {
		case ChargeDispatched:
			if _, err := q.SetShopSubscriptionChargeState(ctx, charge.ID, ChargeDispatched, ChargeUnknown, false); err != nil {
				return err
			}
			if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeUnknown, Actor: Actor{Type: ActorSystem}, Data: map[string]any{
				"charge_id": charge.ID.String(), "reason": why,
			}}); err != nil {
				return err
			}
		case ChargeUnknown:
		default:
			return nil // settled in the meantime
		}
		return q.SetShopSubscriptionChargeCheck(ctx, charge.ID, &next, charge.WatchUntil)
	})
}

// readBackAndApply reads a charged attempt back and applies what the
// provider states (sync answer "paid", spec 73 §5.3 В).
func (w *Sweeper) readBackAndApply(ctx context.Context, ref gen.ShopSubscriptionChargeRef, mod TokenModule, charge gen.ShopSubscriptionChargeRow) error {
	st, err := mod.Charger.PaymentStatusV16(ctx, ref.ChargeID.String())
	rb := ReadBackDecision(st, err, mod.Live, false, charge.DispatchedAt, w.o.UnknownSettle, w.o.Now())
	if rb.Kind == ReadBackWait {
		// The charge answered "paid" but the read-back does not (yet): read
		// it again shortly.
		next := w.o.Now().Add(reconcileDelays[0])
		return w.markUnknown(ctx, ref, next, "paid_not_confirmed")
	}
	return w.applyReadBack(ctx, ref, mod, rb, st)
}

// applyDecline applies a refusal from the charge's own answer.
func (w *Sweeper) applyDecline(ctx context.Context, ref gen.ShopSubscriptionChargeRef, mod TokenModule, res payments.TokenChargeResult) error {
	out := tokenOutcome{ChargeID: ref.ChargeID, Action: res.Action, Detail: res.Detail}
	// The code is parsed from the provider answer: one outside int32 is not
	// stored rather than truncated.
	if res.ErrorCode != 0 && res.ErrorCode >= math.MinInt32 && res.ErrorCode <= math.MaxInt32 {
		ec := int32(res.ErrorCode) //nolint:gosec // bounded just above
		out.Decline.ErrorCode = &ec
	}
	if res.DeclineCode != "" {
		dc := res.DeclineCode
		out.Decline.DeclineCode = &dc
	}
	if res.DeclineReason != "" {
		dr := res.DeclineReason
		out.Decline.DeclineReason = &dr
	}
	retry := res.Action == payments.TokenActionRetryToken
	out.Decline.Retryable = &retry
	out.Decline.CardInvalid = res.CardInvalid
	code := res.DeclineCode
	if code == "" && res.ErrorCode != 0 {
		code = "allpay_error_" + strconv.Itoa(res.ErrorCode)
	}
	return w.applyEvent(ctx, ref, mod, out, payments.EventPaymentFailed, eventTypeTokenDeclined, 0, "", code)
}

// applyEvent applies one outcome of an attempt through the payment webhook's
// state machine on a fresh transaction; the attempt's own settlement
// (settle.go) runs inside it.
func (w *Sweeper) applyEvent(ctx context.Context, ref gen.ShopSubscriptionChargeRef, mod TokenModule, out tokenOutcome,
	kind payments.EventKind, eventType string, amount int64, currency, failureCode string) error {
	raw, err := json.Marshal(map[string]any{
		"source": "shop_subscription_read_back", "order_id": ref.ChargeID.String(), "kind": string(kind),
	})
	if err != nil {
		return err
	}
	ev := payments.NormalizedEvent{
		Kind: kind, Type: eventType, ProviderPaymentID: ref.ChargeID.String(), ProviderChargeRef: ref.ChargeID.String(),
		AmountMinor: amount, Currency: currency, FailureCode: failureCode, FailureMessage: out.Detail, Raw: raw,
	}
	ctx = withTokenOutcome(ctx, out)
	return w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
		_, err := w.o.Events.ApplyChargeEventTx(ctx, tx, ref.OrgID, mod.ConfigID, ev)
		return err
	})
}

// NotSentBlock decides where a charge arena did not send leaves its cycle:
// a card that cannot be charged blocks it for a card (no_card), a merchant
// configuration that cannot take it blocks it for the merchant
// (merchant_config), and anything else on arena's side (an ended context, a
// passed deadline, a malformed request) returns it to be tried again, within
// the bounds below. why names the cause for the journal.
func NotSentBlock(err error) (block, why string) {
	switch {
	case errors.Is(err, errCardUnreadable):
		return BlockNoCard, "card_unreadable"
	case errors.Is(err, payments.ErrTokenChargeCardUnusable):
		return BlockNoCard, "card_refused_by_module"
	case errors.Is(err, errNoCharger), errors.Is(err, payments.ErrTokenChargeMerchantConfig):
		return BlockMerchantConfig, "configuration_refused_by_module"
	}
	return "", "not_sent_by_arena"
}

// Bounds of the retry after arena itself did not send a charge: the cycle
// waits UnsentRetryDelay before the next attempt (the due query), and after
// MaxUnsentRetries such closings within UnsentRetryWindow it is blocked
// (merchant_config) for an operator.
const (
	UnsentRetryDelay  = gen.ShopSubscriptionUnsentRetryDelay
	MaxUnsentRetries  = 3
	UnsentRetryWindow = 24 * time.Hour
)

// FailureNotSent is the failure code of an attempt's payment intent closed by
// arena before anything reached the provider.
const FailureNotSent = "subscription_charge_not_sent"

// closeUnsent closes a prepared or permitted attempt that arena itself did
// not send (spec 73 §5.3, S4 review): the attempt becomes cancelled_unsent,
// its payment intent failed (guarded on created), its order expires and its
// goods go back on sale. The cycle is blocked with blockReason, or — when
// blockReason is empty — returns where it came from (scheduled, or dunning
// after an earlier attempt) to be charged again; the subscription's status
// never moves, the buyer is not at fault. Lock order (§5.1): the payment
// intent, the subscription, the cycle, the attempt, then the order.
func (w *Sweeper) closeUnsent(ctx context.Context, ref gen.ShopSubscriptionChargeRef, blockReason, why string) error {
	return w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		system := Actor{Type: ActorSystem}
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
		if charge.State != ChargePrepared && charge.State != ChargeDispatched {
			return nil // decided in the meantime
		}
		if _, err := q.SetShopSubscriptionChargeState(ctx, charge.ID, charge.State, ChargeCancelledUnsent, true); err != nil {
			return fmt.Errorf("shopsub: close attempt %s unsent: %w", charge.ID, err)
		}
		retries := 0
		if blockReason == "" {
			// Retried after UnsentRetryDelay (the due query waits); after
			// MaxUnsentRetries within UnsentRetryWindow the cycle is blocked
			// for the merchant's configuration and an operator is told.
			n, err := q.CountRecentUnsentShopSubscriptionCharges(ctx, cycle.ID, w.o.Now().Add(-UnsentRetryWindow))
			if err != nil {
				return err
			}
			retries = n
			if n >= MaxUnsentRetries {
				blockReason, why = BlockMerchantConfig, why+"; unsent_retries_exhausted"
				slog.Default().Error("SHOP SUBSCRIPTION CHARGE NOT SENT: arena failed to send a card charge several times; the cycle is blocked",
					slog.String("charge_id", charge.ID.String()), slog.String("subscription_id", sub.ID.String()), slog.Int("attempts", n))
			}
		}
		if pi.State == "created" {
			code, msg := FailureNotSent, "closed by arena before it reached the provider: "+why
			if _, err := q.UpdatePaymentIntentStateGuarded(ctx, pi.ID, "created", "failed", nil, nil, &code, &msg, nil, nil); err != nil {
				return fmt.Errorf("shopsub: fail the unsent attempt's intent: %w", err)
			}
		}
		if _, err := w.o.Service.o.Shop.MarkPaymentFailedTx(ctx, tx, pi.ID); err != nil {
			return err
		}
		if cycle.CycleNo == 1 {
			if err := q.ReleaseShopSubscriptionGift(ctx, sub.ID); err != nil {
				return err
			}
		}
		if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeFailed, Actor: system, Data: map[string]any{
			"charge_id": charge.ID.String(), "kind": ChargeToken, "cycle_id": cycle.ID.String(),
			"state": ChargeCancelledUnsent, "reason": why, "block_reason": blockReason, "unsent_recently": retries,
		}}); err != nil {
			return err
		}
		if cycle.State != CycleCharging || cycle.CreditedChargeID != nil {
			return nil
		}
		if moved, err := moneyInToReviewTx(ctx, tx, cycle); err != nil || moved {
			return err
		}
		if !OutcomeAppliesToSubscription(charge.LifecycleNo, sub.LifecycleNo, sub.Status) {
			_, err := SetCycleStateTx(ctx, tx, cycle, CycleCancelled, "", system)
			return err
		}
		if blockReason != "" {
			_, err := SetCycleStateTx(ctx, tx, cycle, CycleBlocked, blockReason, system)
			return err
		}
		_, err = SetCycleStateTx(ctx, tx, cycle, UnblockTarget(charge.AttemptNo > 1), "", system)
		return err
	})
}
