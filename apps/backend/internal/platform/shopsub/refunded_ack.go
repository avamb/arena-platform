package shopsub

// refunded_ack.go — the operator's way out of refunded_before_confirm (spec
// 73 §4.4, S4 delta review): the provider paid and already refunded the
// charge before arena confirmed it, the attempt keeps the cycle's slot and
// the cycle waits in review. "Acknowledge refund" (core here, route in S8a)
// releases the slot and closes the cycle as unpaid; nothing is charged,
// shipped or refunded by it.

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// Errors of AcknowledgeRefundedCharge.
var (
	ErrAckReasonRequired = newErr(http.StatusUnprocessableEntity, "shop_subscription.reason_required",
		"a reason is required to acknowledge a refunded payment")
	ErrNotRefundedCharge = newErr(http.StatusConflict, "shop_subscription.charge_not_refunded_before_confirm",
		"this payment attempt is not a payment refunded before it was confirmed")
)

// AcknowledgeRefundedRequest is the operator's "acknowledge refund".
type AcknowledgeRefundedRequest struct {
	OrgID    uuid.UUID
	ChargeID uuid.UUID
	Actor    Actor
	// Reason is required and goes to the journal.
	Reason string
}

// AcknowledgeRefundedCharge closes a refunded_before_confirm attempt in ONE
// transaction and the lock order of §5.1: the attempt becomes declined (it
// no longer holds the cycle's live slot) and is no longer read back; the
// cycle, when it still waits in review with nothing credited, becomes
// unpaid. The payment intent stays parked in manual_review with its
// refunded code (a payment event applied again cannot move it) and the
// order stays parked as the record of the refunded money. The
// subscription's status and schedule never change. A second press is a
// no-op.
func (s *Service) AcknowledgeRefundedCharge(ctx context.Context, req AcknowledgeRefundedRequest) error {
	if strings.TrimSpace(req.Reason) == "" {
		return ErrAckReasonRequired
	}
	if s == nil || s.o.DB == nil {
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
		refundedCode := derefString(pi.FailureCode) == FailureRefundedBeforeConfirm
		if charge.State == ChargeDeclined && refundedCode {
			return nil // acknowledged before (or a closed attempt that never held the slot)
		}
		if charge.State != ChargeRefundedBeforeConfirm {
			e := *ErrNotRefundedCharge
			e.Details = map[string]any{"charge_state": charge.State}
			return &e
		}
		if _, err := q.SetShopSubscriptionChargeState(ctx, charge.ID, charge.State, ChargeDeclined, true); err != nil {
			return fmt.Errorf("shopsub: release the refunded attempt %s: %w", charge.ID, err)
		}
		if err := q.SetShopSubscriptionChargeCheck(ctx, charge.ID, nil, nil); err != nil {
			return err
		}
		if pi.State == "manual_review" && !refundedCode {
			code, msg := FailureRefundedBeforeConfirm, "paid and refunded at the provider before arena confirmed it"
			if _, err := q.UpdatePaymentIntentStateGuarded(ctx, pi.ID, "manual_review", "manual_review",
				nil, nil, &code, &msg, nil, nil); err != nil {
				return fmt.Errorf("shopsub: mark the refunded payment's intent: %w", err)
			}
		}
		cycleState := cycle.State
		if cycle.State == CycleReview && cycle.CreditedChargeID == nil {
			if _, err := SetCycleStateTx(ctx, tx, cycle, CycleUnpaid, "", actor); err != nil {
				return err
			}
			cycleState = CycleUnpaid
		}
		return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeResolved, Actor: actor, Data: map[string]any{
			"charge_id": charge.ID.String(), "cycle_id": cycle.ID.String(), "decision": "refund_acknowledged",
			"cycle_state": cycleState, "note": req.Reason,
		}})
	})
}
