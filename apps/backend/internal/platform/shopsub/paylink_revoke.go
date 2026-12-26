package shopsub

// paylink_revoke.go — closing a month's payment link (spec 73 §6.1 steps
// 5-6, stage S5).
//
// A link attempt leaves its slot only when the provider confirms the page
// can no longer be paid. Two cases reach here:
//
//   - the page's time is over (the order's hold minus LinkHoldExtra), or its
//     order stopped waiting for payment;
//   - the subscription was cancelled or paused: the stop moved the attempt
//     to link_revoking (cancel.go).
//
// Both ask the provider to close the order (cancelpayment, same reference):
// closed or already closed (or no such order) closes the attempt — order
// expired, goods back on sale, the month to dunning (the retry rules decide
// next) or cancelled when the subscription was stopped; "the buyer is paying
// right now" asks again in two minutes with the slot still taken; "already
// paid" reads the order back and applies the payment through the webhook's
// state machine (a stopped subscription's money goes to the operator, §5.5).
// A failure before or after the call is simply retried with the same
// reference; until the closing is confirmed no new charge is made for the
// month.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// Link closing timings.
const (
	// LinkCloseRetry is when a link whose closing is not confirmed yet is
	// asked about again (the buyer paying now, a failed call).
	LinkCloseRetry = 2 * time.Minute
	// linkNoConfigRetry: no configuration can ask the provider now.
	linkNoConfigRetry = time.Hour
	// LinkReopenAfter: a page still not created this long after its slot was
	// taken is asked for again under the same reference; each failure waits
	// longer (as long as the slot is old, at most LinkReopenMaxWait).
	LinkReopenAfter   = 2 * time.Minute
	LinkReopenMaxWait = time.Hour
	// linkNotClosedAlert: a link whose closing is not confirmed this long
	// after it was due is reported to the operator (alerts.go).
	linkNotClosedAlert = time.Hour
	// linkPageMissingAlert: a page still not created this long after its slot
	// was taken is reported to the operator (alerts.go).
	linkPageMissingAlert = 30 * time.Minute
)

// LinkReopenBackoff is how long a page that again could not be created waits
// before the next try: as long as its slot already exists, between
// LinkReopenAfter and LinkReopenMaxWait.
func LinkReopenBackoff(slotAge time.Duration) time.Duration {
	switch {
	case slotAge < LinkReopenAfter:
		return LinkReopenAfter
	case slotAge > LinkReopenMaxWait:
		return LinkReopenMaxWait
	}
	return slotAge
}

// FailureLinkClosed is the failure code of a link attempt's payment intent
// closed unpaid.
const FailureLinkClosed = "subscription_link_closed"

// runLinkClosing closes the links that must close, then asks again for the
// pages that were never created.
func (w *Sweeper) runLinkClosing(ctx context.Context, st *SweepStats) error {
	q := gen.New(w.db())
	if w.o.Modules != nil {
		refs, err := q.ListShopSubscriptionLinksToClose(ctx, w.o.Batch, LinkHoldExtra)
		if err != nil {
			return err
		}
		for _, ref := range refs {
			closed, err := w.closeLink(ctx, ref)
			if err != nil {
				st.Failed++
				w.o.Logger.Error("shop subscription: closing a payment link failed",
					slog.String("charge_id", ref.ChargeID.String()), slog.String("error", err.Error()))
				continue
			}
			if closed {
				st.LinksClosed++
			}
		}
	}
	if w.o.Service.o.Links == nil {
		return nil
	}
	reopen, err := q.ListShopSubscriptionLinksToReopen(ctx, w.o.Batch, LinkReopenAfter, LinkHoldExtra)
	if err != nil {
		return err
	}
	for _, ref := range reopen {
		if _, err := w.o.Service.StartCyclePayLink(ctx, PayLinkRequest{OrgID: ref.OrgID, SubscriptionID: ref.SubscriptionID,
			CycleID: ref.CycleID, Actor: Actor{Type: ActorSystem}}); err != nil {
			w.o.Logger.Warn("shop subscription: a payment page is still not created",
				slog.String("charge_id", ref.ChargeID.String()), slog.String("error", err.Error()))
			charge, gerr := q.GetShopSubscriptionCharge(ctx, ref.ChargeID, ref.CycleID)
			if gerr != nil {
				return gerr
			}
			if charge.State == ChargeLinkCreating {
				if err := w.checkLinkLater(ctx, ref, LinkReopenBackoff(w.o.Now().Sub(charge.CreatedAt))); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// closeLink asks the provider to close one link attempt and records the
// answer. closed: the attempt was closed now.
func (w *Sweeper) closeLink(ctx context.Context, ref gen.ShopSubscriptionChargeRef) (bool, error) {
	mod, err := w.o.Modules.IssuedLinkModule(ctx, ref.OrgID, ref.PaymentIntentID)
	if errors.Is(err, ErrNoTokenModule) {
		w.o.Logger.Warn("shop subscription: a payment link cannot be closed: the organization has no card configuration",
			slog.String("charge_id", ref.ChargeID.String()))
		return false, w.checkLinkLater(ctx, ref, linkNoConfigRetry)
	}
	if err != nil {
		return false, err
	}
	out, cerr := mod.Charger.CancelPayment(ctx, ref.ChargeID.String())
	switch {
	case errors.Is(cerr, payments.ErrPaymentOrderNotFound):
		// "No such order" closes the slot only once the gate G0 showed it is
		// final (VERIFY-5) and the slot is older than the settle time: a page
		// whose creation answer was lost may still appear under the same
		// reference. Until then it is read back again.
		charge, err := gen.New(w.db()).GetShopSubscriptionCharge(ctx, ref.ChargeID, ref.CycleID)
		if err != nil {
			return false, err
		}
		if w.o.NotFoundIsFinal && w.o.Now().Sub(charge.CreatedAt) >= w.o.UnknownSettle {
			return w.closeLinkTx(ctx, ref, "no_such_order")
		}
		return false, w.checkLinkLater(ctx, ref, LinkCloseRetry)
	case cerr != nil:
		if lerr := w.checkLinkLater(ctx, ref, LinkCloseRetry); lerr != nil {
			return false, lerr
		}
		return false, fmt.Errorf("shopsub: close the link of attempt %s: %w", ref.ChargeID, cerr)
	}
	switch out {
	case payments.CancelClosed, payments.CancelAlreadyClosed:
		return w.closeLinkTx(ctx, ref, string(out))
	case payments.CancelAlreadyPaid:
		if err := w.linkPaidAtProvider(ctx, ref, mod); err != nil {
			return false, err
		}
	}
	// In progress (the buyer pays now), or paid and not applied yet: the
	// slot stays taken; asked again shortly.
	return false, w.checkLinkLater(ctx, ref, LinkCloseRetry)
}

// linkPaidAtProvider reads a link the provider reports as paid and applies
// the payment through the webhook's state machine: the success path of a
// live link, or the operator's review for a stopped subscription (§5.5).
func (w *Sweeper) linkPaidAtProvider(ctx context.Context, ref gen.ShopSubscriptionChargeRef, mod TokenModule) error {
	if w.o.Events == nil {
		return nil
	}
	st, err := mod.Charger.PaymentStatusV16(ctx, ref.ChargeID.String())
	if err != nil {
		w.o.Logger.Warn("shop subscription: reading a paid link back failed; asked again later",
			slog.String("charge_id", ref.ChargeID.String()), slog.String("error", err.Error()))
		return nil
	}
	out := tokenOutcome{ChargeID: ref.ChargeID, Detail: "a payment link reported paid when it was being closed"}
	switch {
	case st.Status == 3 || st.Status == 4:
		out.Refunded = true
		return w.applyEvent(ctx, ref, mod, out, payments.EventPaymentManualReview, eventTypeTokenReview,
			st.ChargedMinor(), st.Currency, FailureRefundedBeforeConfirm)
	case st.Status == 1 && !st.Reservation && st.Settleable():
		return w.applyEvent(ctx, ref, mod, out, payments.EventPaymentSucceeded, eventTypeTokenPaid, st.ChargedMinor(), st.Currency, "")
	}
	return nil
}

// checkLinkLater moves a link attempt's next look.
func (w *Sweeper) checkLinkLater(ctx context.Context, ref gen.ShopSubscriptionChargeRef, after time.Duration) error {
	next := w.o.Now().Add(after)
	return gen.New(w.db()).SetShopSubscriptionChargeCheck(ctx, ref.ChargeID, &next, nil)
}

// closeLinkTx records a confirmed closing: the attempt is link_closed, its
// payment intent failed, its order expired and its goods back on sale. The
// month goes to dunning (the retry rules take the next step), the first
// month of a subscription never paid ends it, and a subscription stopped
// since the link was opened gets the month cancelled. Lock order (spec 73
// §5.1): the payment intent, the subscription, the cycle, the attempt, the
// order.
func (w *Sweeper) closeLinkTx(ctx context.Context, ref gen.ShopSubscriptionChargeRef, why string) (bool, error) {
	closed := false
	err := w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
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
		if !liveLinkState(charge.State) {
			return nil // settled in the meantime
		}
		switch pi.State {
		case "succeeded", "manual_review":
			// Money arrived: the payment's own path owns the attempt.
			return nil
		case "failed":
		default:
			code, msg := FailureLinkClosed, "the payment link was closed unpaid: "+why
			if _, err := q.UpdatePaymentIntentStateGuarded(ctx, pi.ID, pi.State, "failed", nil, nil, &code, &msg, nil, nil); err != nil {
				return fmt.Errorf("shopsub: fail the closed link's intent: %w", err)
			}
		}
		if _, err := q.SetShopSubscriptionChargeState(ctx, charge.ID, charge.State, ChargeLinkClosed, true); err != nil {
			return fmt.Errorf("shopsub: close link attempt %s: %w", charge.ID, err)
		}
		if err := q.SetShopSubscriptionChargeCheck(ctx, charge.ID, nil, nil); err != nil {
			return err
		}
		if _, err := w.o.Service.o.Shop.MarkPaymentFailedTx(ctx, tx, pi.ID); err != nil {
			return err
		}
		if cycle.CycleNo == 1 {
			if err := q.ReleaseShopSubscriptionGift(ctx, sub.ID); err != nil {
				return err
			}
		}
		closed = true
		if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventLinkClosed, Actor: system, Data: map[string]any{
			"charge_id": charge.ID.String(), "cycle_id": cycle.ID.String(), "previous_state": charge.State, "reason": why,
		}}); err != nil {
			return err
		}
		return linkClosedCycleTx(ctx, tx, sub, cycle, charge, "first_payment_link_closed")
	})
	return closed, err
}
