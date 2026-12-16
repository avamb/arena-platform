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
// prepared. The module is the one of the card the attempt names.
func (w *Sweeper) dispatchPrepared(ctx context.Context, ref gen.ShopSubscriptionChargeRef) error {
	q := gen.New(w.db())
	charge, err := q.GetShopSubscriptionCharge(ctx, ref.ChargeID, ref.CycleID)
	if err != nil {
		return err
	}
	if charge.State != ChargePrepared || charge.CardID == nil {
		return nil
	}
	card, err := q.GetShopSubscriptionCard(ctx, *charge.CardID, ref.SubscriptionID)
	if err != nil {
		return err
	}
	mod, err := w.o.Modules.TokenModule(ctx, ref.OrgID, card.ProviderConfigID)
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

// permitTx is step B: the subscription, the cycle and the attempt locked in
// that order (spec 73 §5.1); the permit only when the subscription still
// takes payments in the attempt's lifecycle and the attempt is prepared.
// ok=false: nothing may be sent.
func (w *Sweeper) permitTx(ctx context.Context, ref gen.ShopSubscriptionChargeRef) (permitted, bool, error) {
	var p permitted
	ok := false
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
		if p.charge, err = q.PermitShopSubscriptionCharge(ctx, charge.ID, DispatchWindow); err != nil {
			if isNoRows(err) {
				return nil
			}
			return err
		}
		if p.card, err = q.GetShopSubscriptionCard(ctx, *charge.CardID, sub.ID); err != nil {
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
	return p, ok, err
}

// dispatch runs step B, the call and step В for one prepared attempt.
// sent=false: no permit, nothing was sent.
func (w *Sweeper) dispatch(ctx context.Context, ref gen.ShopSubscriptionChargeRef, mod TokenModule) (bool, error) {
	p, ok, err := w.permitTx(ctx, ref)
	if err != nil || !ok {
		return false, err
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
			// moved. The attempt is closed as not sent and the cycle follows
			// the retry rules.
			out := tokenOutcome{ChargeID: ref.ChargeID, NotSent: true, Action: payments.TokenActionRetryToken,
				Detail: "the charge was not sent"}
			retry := true
			out.Decline.Retryable = &retry
			return false, w.applyEvent(ctx, ref, mod, out, payments.EventPaymentFailed, eventTypeTokenDeclined, 0, "", "not_sent_by_module")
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
