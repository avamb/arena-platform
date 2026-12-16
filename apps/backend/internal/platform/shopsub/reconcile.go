package shopsub

// reconcile.go — step Г of a token attempt: reading an attempt back from the
// provider (spec 73 §5.3 Г, §4.1 test mode, §4.4 statuses 3/4, stage S4).
//
// Read back (PaymentStatusV16, the order reference is the attempt id):
//
//   - a permit that ran out and an unknown answer: +2, +5, +15, +30 minutes
//     after the permit, then hourly, until the provider says how it ended;
//   - a closed attempt (declined, not sent): hourly for 48 hours, for a late
//     "paid", which is never shipped by itself (spec 73 §5.5).
//
// "No such order" closes an attempt as not sent only when the gate G0 has
// shown that answer is final (SweepOptions.NotFoundIsFinal, VERIFY-5) and the
// permit is older than UnknownSettle; until then the attempt stays unknown,
// its cycle closed for new payments, and the operator decides.

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// Read-back verdicts (ReadBackDecision).
const (
	// ReadBackWait: nothing is known yet; ask again later.
	ReadBackWait = "wait"
	// ReadBackSettle: paid, confirmed (amount, currency, test mode).
	ReadBackSettle = "settle"
	// ReadBackReview: paid, but not in a form that can settle the cycle by
	// itself (FailureCode says why); an operator decides, nothing ships.
	ReadBackReview = "review"
	// ReadBackRefunded: paid and already refunded at the provider (3/4).
	ReadBackRefunded = "refunded"
	// ReadBackDeclined: the provider refused the charge.
	ReadBackDeclined = "declined"
	// ReadBackNotSent: the provider has no such order, for good.
	ReadBackNotSent = "not_sent"
)

// ReadBack is the verdict on one read-back.
type ReadBack struct {
	Kind        string
	FailureCode string
}

// ReadBackDecision decides what a read-back of a token attempt says (spec 73
// §5.3 Г, §4.1). It is a pure function: st and err are PaymentStatusV16's
// answer, configLive the mode of the configuration the attempt was charged
// with, notFoundFinal whether "no such order" is final (VERIFY-5),
// dispatchedAt the permit's time.
func ReadBackDecision(st payments.TokenPaymentStatus, err error, configLive, notFoundFinal bool,
	dispatchedAt *time.Time, settle time.Duration, now time.Time) ReadBack {
	notFound := st.NotFound || errors.Is(err, payments.ErrPaymentOrderNotFound)
	if notFound {
		if notFoundFinal && dispatchedAt != nil && now.Sub(*dispatchedAt) >= settle {
			return ReadBack{Kind: ReadBackNotSent}
		}
		return ReadBack{Kind: ReadBackWait}
	}
	if err != nil {
		return ReadBack{Kind: ReadBackWait}
	}
	switch st.Status {
	case 3, 4:
		return ReadBack{Kind: ReadBackRefunded, FailureCode: FailureRefundedBeforeConfirm}
	case 1:
		if st.Reservation {
			return ReadBack{Kind: ReadBackWait}
		}
		if !st.Settleable() {
			return ReadBack{Kind: ReadBackReview, FailureCode: FailureNotSettleable}
		}
		// A live configuration counts only a payment the provider states as
		// live; a test payment, or one whose mode is not stated, is reviewed.
		if configLive && (st.TestMode == nil || *st.TestMode) {
			return ReadBack{Kind: ReadBackReview, FailureCode: FailureTestModeMismatch}
		}
		return ReadBack{Kind: ReadBackSettle}
	case 0:
		if st.DeclineCode != "" {
			return ReadBack{Kind: ReadBackDeclined}
		}
	}
	return ReadBack{Kind: ReadBackWait}
}

// reconcileCharge reads one attempt back and applies the verdict.
func (w *Sweeper) reconcileCharge(ctx context.Context, ref gen.ShopSubscriptionChargeRef) error {
	q := gen.New(w.db())
	charge, err := q.GetShopSubscriptionCharge(ctx, ref.ChargeID, ref.CycleID)
	if err != nil {
		return err
	}
	if charge.CardID == nil {
		return nil
	}
	card, err := q.GetShopSubscriptionCard(ctx, *charge.CardID, ref.SubscriptionID)
	if err != nil {
		return err
	}
	// The attempt is read back with the configuration it was charged with.
	mod, err := w.o.Modules.TokenModule(ctx, ref.OrgID, card.ProviderConfigID)
	if err != nil {
		return err
	}
	now := w.o.Now()
	open := tokenChargeOpen(charge.State)
	if open && charge.DispatchedAt != nil && now.Sub(*charge.DispatchedAt) > staleUnknownAlert {
		w.o.Logger.Error("SHOP SUBSCRIPTION CHARGE UNKNOWN: a card charge has had no outcome for more than 30 minutes; its cycle stays closed for new payments",
			slog.String("charge_id", charge.ID.String()), slog.String("org_id", ref.OrgID.String()))
	}
	st, rerr := mod.Charger.PaymentStatusV16(ctx, ref.ChargeID.String())
	rb := ReadBackDecision(st, rerr, mod.Live, w.o.NotFoundIsFinal, charge.DispatchedAt, w.o.UnknownSettle, now)
	if rerr != nil && rb.Kind == ReadBackWait && !errors.Is(rerr, payments.ErrPaymentOrderNotFound) {
		w.o.Logger.Warn("shop subscription: reading a card charge back failed; asked again later",
			slog.String("charge_id", charge.ID.String()), slog.String("error", rerr.Error()))
	}
	if !open {
		// A closed attempt watched for a late "paid": only money matters,
		// and any money of a closed attempt is a late payment (spec 73
		// §5.5). It is applied as "paid": on the failed payment intent the
		// state machine parks it in manual_review (paid after failure) and
		// the settlement sends it to the operator. Whatever happened, the
		// watch moves on (nextWatch leaves an attempt that changed alone).
		switch rb.Kind {
		case ReadBackSettle, ReadBackReview, ReadBackRefunded:
			// Paid and already refunded (3/4) becomes refunded_before_confirm,
			// never late_success: the operator cannot credit it.
			out := tokenOutcome{ChargeID: ref.ChargeID, Detail: "a late payment of a closed attempt: " + rb.Kind,
				Refunded: rb.Kind == ReadBackRefunded}
			if err := w.applyEvent(ctx, ref, mod, out, payments.EventPaymentSucceeded, eventTypeTokenPaid,
				st.ChargedMinor(), st.Currency, ""); err != nil {
				return err
			}
		}
		return w.nextWatch(ctx, ref, charge, now)
	}
	switch rb.Kind {
	case ReadBackWait:
		// A permit that ran out becomes unknown; an unknown one is asked
		// again on the schedule.
		return w.markUnknown(ctx, ref, NextReconcileAt(derefTime(charge.DispatchedAt, now), now), "read_back")
	case ReadBackDeclined:
		action, invalid := w.o.DeclineAction(st.DeclineCode)
		res := payments.TokenChargeResult{Outcome: payments.TokenChargeDeclined, DeclineCode: st.DeclineCode,
			DeclineReason: st.DeclineReason, Action: action, CardInvalid: invalid, ErrorCode: 12}
		return w.applyDecline(ctx, ref, mod, res)
	case ReadBackNotSent:
		out := tokenOutcome{ChargeID: ref.ChargeID, NotSent: true, Action: payments.TokenActionRetryToken, Detail: "the provider has no such order"}
		retry := true
		out.Decline.Retryable = &retry
		return w.applyEvent(ctx, ref, mod, out, payments.EventPaymentFailed, eventTypeTokenDeclined, 0, "", "allpay_order_not_found")
	}
	return w.applyReadBack(ctx, ref, mod, rb, st)
}

// applyReadBack applies a read-back that found money (settle, review,
// refunded) through the payment webhook's state machine.
func (w *Sweeper) applyReadBack(ctx context.Context, ref gen.ShopSubscriptionChargeRef, mod TokenModule, rb ReadBack, st payments.TokenPaymentStatus) error {
	out := tokenOutcome{ChargeID: ref.ChargeID}
	switch rb.Kind {
	case ReadBackSettle:
		out.Confirmed = true
		return w.applyEvent(ctx, ref, mod, out, payments.EventPaymentSucceeded, eventTypeTokenPaid, st.ChargedMinor(), st.Currency, "")
	case ReadBackReview, ReadBackRefunded:
		out.Refunded = rb.Kind == ReadBackRefunded
		out.Detail = "the provider's report cannot settle this payment by itself: " + rb.FailureCode
		return w.applyEvent(ctx, ref, mod, out, payments.EventPaymentManualReview, eventTypeTokenReview, st.ChargedMinor(), st.Currency, rb.FailureCode)
	case ReadBackDeclined:
		action, invalid := w.o.DeclineAction(st.DeclineCode)
		return w.applyDecline(ctx, ref, mod, payments.TokenChargeResult{Outcome: payments.TokenChargeDeclined,
			DeclineCode: st.DeclineCode, DeclineReason: st.DeclineReason, Action: action, CardInvalid: invalid, ErrorCode: 12})
	}
	return nil
}

// nextWatch moves a watched closed attempt to its next hourly read-back, or
// stops watching it once the 48 hours are over.
func (w *Sweeper) nextWatch(ctx context.Context, ref gen.ShopSubscriptionChargeRef, charge gen.ShopSubscriptionChargeRow, now time.Time) error {
	return w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		sub, err := lockSubscription(ctx, q, ref.SubscriptionID, ref.OrgID)
		if err != nil {
			return err
		}
		if _, err := q.GetShopSubscriptionCycleForUpdate(ctx, ref.CycleID, sub.ID); err != nil {
			return err
		}
		locked, err := q.GetShopSubscriptionChargeForUpdate(ctx, ref.ChargeID, ref.CycleID)
		if err != nil {
			return err
		}
		if locked.State != charge.State {
			return nil
		}
		next := now.Add(LateWatchEvery)
		if locked.WatchUntil == nil || !next.Before(*locked.WatchUntil) {
			return q.SetShopSubscriptionChargeCheck(ctx, locked.ID, nil, locked.WatchUntil)
		}
		return q.SetShopSubscriptionChargeCheck(ctx, locked.ID, &next, locked.WatchUntil)
	})
}

func derefTime(t *time.Time, def time.Time) time.Time {
	if t == nil {
		return def
	}
	return *t
}
