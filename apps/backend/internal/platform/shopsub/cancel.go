package shopsub

// cancel.go — stopping a subscription: the buyer's or an operator's
// cancellation, and (pause.go) an operator's pause (spec 73 §6.2, §6.3,
// stage S5).
//
// A stop acts at once for every future payment, in ONE transaction:
//
//   - the subscription is cancelled (or paused): lifecycle + 1, no next
//     charge date, the notice time of a cancellation recorded;
//   - months without an attempt (scheduled, skipped, dunning, blocked) are
//     cancelled; a skip keeps counting against the year's allowance;
//   - an attempt that was prepared but never permitted is withdrawn
//     (cancelled_unsent): its payment intent fails, its order expires, its
//     goods go back on sale, its month is cancelled — no call is ever made;
//   - a payment link is asked to close (link_revoking); the worker confirms
//     it with the provider (paylink_revoke.go) and until then its slot stays
//     taken;
//   - a charge already sent (dispatched, unknown) runs to its end; its
//     outcome follows the outcome rule (§5.5).
//
// Lock order (spec 73 §5.1, a path that needs the subscription's intents):
// the live attempts and their intents are read without a lock, the intents
// are locked, then the subscription, then its months and their attempts; if
// the set of live attempts changed in between, the whole transaction runs
// again.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/txretry"
)

// FailureStopped is the failure code of a withdrawn attempt's payment intent.
const FailureStopped = "subscription_stopped"

// EventPaymentsStopped is the journal entry of what a stop did to payments.
const EventPaymentsStopped = "payments_stopped"

// stopAttempts bounds the reruns of a stop whose live attempts moved under it.
const stopAttempts = 5

// errStopRaced: the live attempts changed between the unlocked read and the
// locks; the stop runs again.
var errStopRaced = errors.New("shopsub: the attempts changed while the subscription was being stopped")

var _ Canceller = (*Service)(nil)

// Cancel cancels a subscription at once for every future payment (spec 73
// §6.2). The buyer's press is dated now; an operator may name the time of
// the call (at most 3 days back) and must leave a note.
func (s *Service) Cancel(ctx context.Context, req CancelRequest) (CancelResult, error) {
	return s.stop(ctx, req.OrgID, req.SubscriptionID, StatusChange{
		To: StatusCancelled, Actor: req.Actor, CancelChannel: req.Channel, CancelNoticeAt: req.NoticeAt, CancelNote: req.Note,
	})
}

// stop runs one stop (cancellation or pause) in the lock order of §5.1.
func (s *Service) stop(ctx context.Context, orgID, subscriptionID uuid.UUID, ch StatusChange) (CancelResult, error) {
	if s == nil || s.o.DB == nil || s.o.Shop == nil {
		return CancelResult{}, errors.New("shopsub: the subscription service is not wired")
	}
	if _, err := gen.New(s.o.DB).GetShopSubscription(ctx, subscriptionID, orgID); err != nil {
		if isNoRows(err) {
			return CancelResult{}, ErrNotFound
		}
		return CancelResult{}, err
	}
	var res CancelResult
	for i := 0; i < stopAttempts; i++ {
		pre, err := gen.New(s.o.DB).ListShopSubscriptionStoppableCharges(ctx, subscriptionID)
		if err != nil {
			return CancelResult{}, err
		}
		err = txretry.Do(ctx, txretry.DefaultAttempts, func() error {
			res = CancelResult{}
			return s.inTx(ctx, func(tx pgx.Tx) error {
				return stopTx(ctx, tx, s, orgID, subscriptionID, pre, ch, &res)
			})
		})
		if errors.Is(err, errStopRaced) {
			continue
		}
		return res, err
	}
	return CancelResult{}, fmt.Errorf("shopsub: stop subscription %s: %w", subscriptionID, errStopRaced)
}

// stopTx is the stop's transaction (see the file comment).
func stopTx(ctx context.Context, tx pgx.Tx, s *Service, orgID, subscriptionID uuid.UUID, pre []gen.ShopSubscriptionStoppable,
	ch StatusChange, res *CancelResult) error {
	q := gen.New(tx)
	sort.Slice(pre, func(i, j int) bool { return pre[i].PaymentIntentID.String() < pre[j].PaymentIntentID.String() })
	intents := map[uuid.UUID]gen.PaymentIntentRow{}
	expected := map[uuid.UUID]bool{}
	for _, p := range pre {
		pi, err := q.GetPaymentIntentByIDForUpdate(ctx, p.PaymentIntentID)
		if err != nil {
			return err
		}
		intents[pi.ID] = pi
		expected[p.ChargeID] = true
	}
	sub, err := lockSubscription(ctx, q, subscriptionID, orgID)
	if err != nil {
		return err
	}
	// The stop is dated by the database clock, read under the subscription's
	// lock — the clock and the moment a permit's dispatched_at (now() of the
	// permit's own transaction, which holds the same lock) come from. A permit
	// committed before this stop is therefore always dated strictly before
	// the buyer's notice and its payment ships (spec 73 §5.5, О-3). An
	// application clock read before the lock was both the wrong clock (a
	// database host a few seconds ahead turned every such payment into a late
	// one for the operator) and the wrong moment (a stop waiting on the lock
	// was dated before the permit it lost the race to).
	if ch.Now, err = databaseNow(ctx, tx); err != nil {
		return err
	}
	next, err := TransitionTx(ctx, tx, sub, ch)
	if err != nil {
		return err
	}
	res.Subscription = next
	actor := ch.Actor
	cycles, err := q.ListShopSubscriptionCycles(ctx, sub.ID)
	if err != nil {
		return err
	}
	seen := 0
	for _, c := range cycles {
		switch c.State {
		case CyclePaid, CycleUnpaid, CycleCancelled:
			continue
		}
		cycle, err := q.GetShopSubscriptionCycleForUpdate(ctx, c.ID, sub.ID)
		if err != nil {
			return err
		}
		live, err := q.GetLiveShopSubscriptionChargeOfCycleForUpdate(ctx, cycle.ID)
		switch {
		case isNoRows(err):
			if CycleTransitionAllowed(cycle.State, CycleCancelled, "") && cycle.State != CycleCharging &&
				cycle.State != CycleLinkOpen && cycle.State != CycleReview {
				if _, err := SetCycleStateTx(ctx, tx, cycle, CycleCancelled, "", actor); err != nil {
					return err
				}
			}
			continue
		case err != nil:
			return err
		}
		switch live.State {
		case ChargeSucceeded, ChargeRefundedBeforeConfirm:
			continue
		}
		if !expected[live.ID] {
			return errStopRaced
		}
		seen++
		pi, ok := intents[live.PaymentIntentID]
		if !ok {
			return errStopRaced
		}
		switch live.State {
		case ChargePrepared:
			if err := withdrawPreparedTx(ctx, tx, s, sub, cycle, live, pi, ch.To, actor); err != nil {
				return err
			}
			res.Unsent++
		case ChargeLinkCreating, ChargeLinkOpen:
			if _, err := q.SetShopSubscriptionChargeRevoking(ctx, live.ID, live.State); err != nil {
				return fmt.Errorf("shopsub: ask to close the link of attempt %s: %w", live.ID, err)
			}
			if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventLinkRevoke, Actor: actor, Data: map[string]any{
				"charge_id": live.ID.String(), "cycle_id": cycle.ID.String(), "previous_state": live.State,
			}}); err != nil {
				return err
			}
			res.Revoking++
		case ChargeLinkRevoking:
			res.Revoking++
		default: // dispatched, unknown: the one permitted call runs to its end
			res.InFlight++
		}
	}
	if seen != len(expected) {
		return errStopRaced
	}
	data := map[string]any{
		"status": next.Status, "lifecycle_no": next.LifecycleNo,
		"unsent": res.Unsent, "revoking": res.Revoking, "in_flight": res.InFlight,
	}
	if next.CancelNoticeAt != nil {
		data["cancel_notice_at"] = next.CancelNoticeAt.UTC()
	}
	eventID, err := appendID(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventPaymentsStopped, Actor: actor, Data: data})
	if err != nil {
		return err
	}
	if next.Status == StatusCancelled {
		queueCancelledLetterTx(ctx, tx, next, eventID)
	}
	return nil
}

// withdrawPreparedTx withdraws an attempt that was never permitted: nothing
// was sent, so its intent fails, its order expires and its goods go back on
// sale; its month is cancelled with the subscription.
func withdrawPreparedTx(ctx context.Context, tx pgx.Tx, s *Service, sub gen.ShopSubscriptionRow, cycle gen.ShopSubscriptionCycleRow,
	charge gen.ShopSubscriptionChargeRow, pi gen.PaymentIntentRow, to string, actor Actor) error {
	q := gen.New(tx)
	if _, err := q.SetShopSubscriptionChargeState(ctx, charge.ID, ChargePrepared, ChargeCancelledUnsent, true); err != nil {
		return fmt.Errorf("shopsub: withdraw attempt %s: %w", charge.ID, err)
	}
	if pi.State == "created" {
		code, msg := FailureStopped, "withdrawn before it was sent: the subscription is "+to
		if _, err := q.UpdatePaymentIntentStateGuarded(ctx, pi.ID, "created", "failed", nil, nil, &code, &msg, nil, nil); err != nil {
			return fmt.Errorf("shopsub: fail the withdrawn attempt's intent: %w", err)
		}
	}
	if _, err := s.o.Shop.MarkPaymentFailedTx(ctx, tx, pi.ID); err != nil {
		return err
	}
	if cycle.CycleNo == 1 {
		if err := q.ReleaseShopSubscriptionGift(ctx, sub.ID); err != nil {
			return err
		}
	}
	if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventChargeFailed, Actor: actor, Data: map[string]any{
		"charge_id": charge.ID.String(), "kind": charge.Kind, "cycle_id": cycle.ID.String(),
		"state": ChargeCancelledUnsent, "reason": "subscription_" + to,
	}}); err != nil {
		return err
	}
	if cycle.State != CycleCharging {
		return nil
	}
	_, err := SetCycleStateTx(ctx, tx, cycle, CycleCancelled, "", actor)
	return err
}

// databaseNow reads the database clock at this moment of the transaction
// (clock_timestamp, not the transaction's start).
func databaseNow(ctx context.Context, tx pgx.Tx) (time.Time, error) {
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("shopsub: read the database clock: %w", err)
	}
	return now, nil
}
