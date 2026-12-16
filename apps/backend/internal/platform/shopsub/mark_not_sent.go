package shopsub

// mark_not_sent.go — the operator's "count as not charged" (spec 73 §5.3 Г,
// core in stage S4, route POST /subscription-charges/{id}/mark-not-sent in
// S8a). When the provider answers error 6 ("no such order") for an attempt
// but that answer is not known to be final (VERIFY-5), the read back waits
// forever and the cycle stays closed to new payments; only an operator, with
// a reason in the journal, may declare the attempt not charged.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// FailureMarkedNotSent is the failure code of an attempt's payment intent an
// operator declared not charged.
const FailureMarkedNotSent = "subscription_charge_marked_not_sent"

// Errors of MarkChargeNotSent.
var (
	ErrNotSentReasonRequired = newErr(http.StatusUnprocessableEntity, "shop_subscription.reason_required",
		"a reason is required to count a payment attempt as not charged")
	ErrNotSentRefused = newErr(http.StatusConflict, "shop_subscription.charge_not_markable",
		"this payment attempt cannot be counted as not charged")
)

// MarkChargeNotSentRequest is the operator's "count as not charged".
type MarkChargeNotSentRequest struct {
	OrgID    uuid.UUID
	ChargeID uuid.UUID
	Actor    Actor
	// Reason is required and goes to the journal.
	Reason string
}

// MarkNotSentRefusal says why an attempt may not be counted as not charged
// at now, or "" when it may: only a token attempt still waiting for the
// provider's word (dispatched or unknown), sent at least settle ago.
func MarkNotSentRefusal(charge gen.ShopSubscriptionChargeRow, now time.Time, settle time.Duration) string {
	if charge.Kind != ChargeToken {
		return "not_a_card_charge"
	}
	if charge.State != ChargeDispatched && charge.State != ChargeUnknown {
		return "charge_not_waiting"
	}
	if charge.DispatchedAt == nil {
		return "charge_not_dispatched"
	}
	if now.Before(charge.DispatchedAt.Add(settle)) {
		return "too_early"
	}
	return ""
}

// MarkChargeNotSent closes an attempt as not_sent on the operator's word, in
// ONE transaction and the lock order of §5.1: the intent becomes failed
// (guarded on its state), the order expires, the attempt is not_sent and is
// still read back for 48 hours (a late "paid" then goes to §5.5), the cycle
// goes to dunning like any other unpaid attempt. Repeating the press on an
// attempt already not_sent is a no-op.
func (s *Service) MarkChargeNotSent(ctx context.Context, req MarkChargeNotSentRequest) error {
	if strings.TrimSpace(req.Reason) == "" {
		return ErrNotSentReasonRequired
	}
	if s == nil || s.o.DB == nil || s.o.Shop == nil {
		return ErrRefundUnavailable
	}
	actor := req.Actor
	if actor.Type == "" {
		actor = Actor{Type: ActorOperator}
	}
	ref, err := gen.New(s.o.DB).GetShopSubscriptionChargeRef(ctx, req.ChargeID, req.OrgID)
	if isNoRows(err) {
		return ErrLateChargeNotFound
	}
	if err != nil {
		return err
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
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
		if charge.State == ChargeNotSent {
			return nil
		}
		if why := MarkNotSentRefusal(charge, time.Now(), DefaultUnknownSettle); why != "" {
			e := *ErrNotSentRefused
			e.Details = map[string]any{"reason": why, "charge_state": charge.State}
			return &e
		}
		switch pi.State {
		case "failed":
		case "succeeded", "manual_review", "cancelled", "refunded", "partially_refunded":
			e := *ErrNotSentRefused
			e.Details = map[string]any{"reason": "payment_decided", "payment_state": pi.State}
			return &e
		default:
			code, msg := FailureMarkedNotSent, "counted as not charged by an operator: "+req.Reason
			if pi, err = q.UpdatePaymentIntentStateGuarded(ctx, pi.ID, pi.State, "failed",
				nil, nil, &code, &msg, nil, nil); err != nil {
				return fmt.Errorf("shopsub: fail the attempt's intent: %w", err)
			}
		}
		if err := tokenFailedTx(ctx, tx, s.o.Shop, pi, sub, cycle, charge,
			tokenOutcome{ChargeID: charge.ID, NotSent: true, Detail: req.Reason}, true); err != nil {
			return err
		}
		return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeResolved, Actor: actor, Data: map[string]any{
			"charge_id": charge.ID.String(), "cycle_id": cycle.ID.String(), "decision": "not_sent", "reason": req.Reason,
		}})
	})
}
