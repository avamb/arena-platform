package shopsub

// operator.go — the two operator actions of spec 73 §9 that have no buyer
// twin (stage S8a): "retry now" for a month whose card refused it in a way
// that may be retried, and replacing one position of one month's box. Both
// lock the subscription first (spec 73 §5.1) and move no money: a retry only
// brings the sweep's own retry forward (DunningFacts.OperatorRetryAt), a
// replacement only writes box versions.

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Journal entries of the operator actions.
const (
	EventOperatorRetry    = "operator_retry"
	EventCycleItemReplace = "cycle_item_replaced"
)

// OperatorRetryEvery is how often an operator may ask to retry one month.
const OperatorRetryEvery = 24 * time.Hour

// Operator action refusals.
var (
	ErrRetryNotAllowed = newErr(http.StatusConflict, "shop_subscription.retry_not_allowed",
		"this month cannot be retried now: only a month whose card refusal allows a retry, once a day")
	ErrOperatorReasonRequired = newErr(http.StatusUnprocessableEntity, "shop_subscription.reason_required",
		"this change needs a reason")
)

// RetryRequest is an operator's "retry now" of one month.
type RetryRequest struct {
	OrgID          uuid.UUID
	SubscriptionID uuid.UUID
	CycleID        uuid.UUID
	Actor          Actor
	Now            time.Time
}

// RetryRefusal says why a month may NOT be retried now ("" when it may): the
// subscription waits for payments by card, the month is in dunning with no
// attempt under way, its last attempt (of this lifecycle) was a card refusal
// a retry is allowed for, retries are left, RetryMinGap has passed since
// that refusal, and no operator retry of it was asked for in the last
// OperatorRetryEvery.
func RetryRefusal(sub gen.ShopSubscriptionRow, plan gen.ShopSubscriptionPlanRow, cycle gen.ShopSubscriptionCycleRow,
	attempts []gen.ShopSubscriptionChargeRow, lastRetry *time.Time, now time.Time) string {
	switch {
	case sub.Status != StatusActive && sub.Status != StatusPastDue:
		return "subscription_not_running"
	case sub.PaymentMode != PaymentToken:
		return "link_mode"
	case cycle.State != CycleDunning:
		return "cycle_not_in_dunning"
	case lastRetry != nil && now.Sub(*lastRetry) < OperatorRetryEvery:
		return "retried_today"
	}
	var last *gen.ShopSubscriptionChargeRow
	fails := 0
	for i := range attempts {
		a := attempts[i]
		if liveLinkState(a.State) || tokenChargeOpen(a.State) {
			return "attempt_under_way"
		}
		if a.LifecycleNo != sub.LifecycleNo {
			continue
		}
		if failedTokenState(a) {
			fails++
		}
		if a.State != ChargeCancelledUnsent {
			last = &attempts[i]
		}
	}
	switch {
	case last == nil || !RetryableRefusal(*last):
		return "refusal_not_retryable"
	case fails >= 1+len(plan.RetryDays):
		return "retries_exhausted"
	case now.Before(finishedAt(*last).Add(RetryMinGap)):
		return "too_soon_after_refusal"
	}
	return ""
}

// RequestRetry records an operator's "retry now" of a month: the sweep's next
// retry step charges the same card at once instead of on its retry day. No
// call is made here.
func (s *Service) RequestRetry(ctx context.Context, req RetryRequest) error {
	if err := s.wired(); err != nil {
		return err
	}
	now := req.Now
	if now.IsZero() {
		now = s.o.Now()
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		sub, err := lockSubscription(ctx, q, req.SubscriptionID, req.OrgID)
		if err != nil {
			return err
		}
		cycle, err := q.GetShopSubscriptionCycleForUpdate(ctx, req.CycleID, sub.ID)
		if isNoRows(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
		if err != nil {
			return err
		}
		attempts, err := q.ListShopSubscriptionChargesOfCycle(ctx, cycle.ID)
		if err != nil {
			return err
		}
		last, err := q.LatestShopSubscriptionCycleEventAt(ctx, sub.ID, EventOperatorRetry, cycle.ID)
		if err != nil {
			return err
		}
		if why := RetryRefusal(sub, plan, cycle, attempts, last, now); why != "" {
			e := *ErrRetryNotAllowed
			e.Details = map[string]any{"reason": why}
			return &e
		}
		return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventOperatorRetry, Actor: req.Actor,
			Data: map[string]any{"cycle_id": cycle.ID.String(), "cycle_no": cycle.CycleNo}})
	})
}

// ReplaceItemRequest replaces one position of one month's box.
type ReplaceItemRequest struct {
	OrgID           uuid.UUID
	SubscriptionID  uuid.UUID
	CycleID         uuid.UUID
	ExpectedVersion int32
	VariantID       uuid.UUID
	ReplacementID   uuid.UUID
	Actor           Actor
	Reason          string
}

// ReplaceCycleItem gives ONE month a box version where one position is
// replaced by another good of the plan, at the replaced position's price, so
// the month's amount does not change; the months after it keep the box they
// had (a version restoring it starts at the next cycle, unless one starts
// there already). The subscriber gets the sub_item_replaced letter. Only a month that no attempt pinned yet can change (a
// pinned cycle never changes); the subscription's version moves.
func (s *Service) ReplaceCycleItem(ctx context.Context, req ReplaceItemRequest) (gen.ShopSubscriptionItemSetRow, error) {
	if err := s.wired(); err != nil {
		return gen.ShopSubscriptionItemSetRow{}, err
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		return gen.ShopSubscriptionItemSetRow{}, ErrOperatorReasonRequired
	}
	var out gen.ShopSubscriptionItemSetRow
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		sub, err := lockSubscription(ctx, q, req.SubscriptionID, req.OrgID)
		if err != nil {
			return err
		}
		if sub.Version != req.ExpectedVersion {
			return ErrVersionConflict
		}
		if sub.Status == StatusEnded || sub.Status == StatusCancelled {
			return ErrTransitionRefused
		}
		cycle, err := q.GetShopSubscriptionCycleForUpdate(ctx, req.CycleID, sub.ID)
		if isNoRows(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if cycle.ItemSetID != nil || (cycle.State != CycleScheduled && cycle.State != CycleBlocked) {
			e := *ErrTransitionRefused
			e.Details = map[string]any{"cycle_state": cycle.State, "pinned": cycle.ItemSetID != nil}
			return &e
		}
		plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
		if err != nil {
			return err
		}
		planVariants, current, err := planPrices(ctx, q, plan)
		if err != nil {
			return err
		}
		invalid := func(why string) error {
			e := *ErrInvalidItems
			e.Details = map[string]any{"reason": why}
			return &e
		}
		if req.ReplacementID == req.VariantID {
			return invalid("same_variant")
		}
		if _, onSale := current[req.ReplacementID]; !planVariants[req.ReplacementID] || !onSale {
			return invalid("replacement_not_in_plan")
		}
		inForce, err := q.GetShopSubscriptionItemSetAt(ctx, sub.ID, cycle.CycleNo)
		if isNoRows(err) {
			return invalid("no_box")
		}
		if err != nil {
			return err
		}
		items, err := q.ListShopSubscriptionItems(ctx, inForce.ID)
		if err != nil {
			return err
		}
		found := false
		next := make([]gen.ShopSubscriptionItemRow, 0, len(items))
		for _, it := range items {
			if it.VariantID == req.ReplacementID {
				return invalid("replacement_already_in_box")
			}
			if it.VariantID == req.VariantID {
				found = true
				it.VariantID = req.ReplacementID
			}
			next = append(next, it)
		}
		if !found {
			return invalid("variant_not_in_box")
		}
		// The months after this one keep the box they had: a version with the
		// old positions starts at the next cycle unless one starts there.
		if _, err := q.GetShopSubscriptionItemSetByFrom(ctx, sub.ID, cycle.CycleNo+1); isNoRows(err) {
			restore, err := q.InsertShopSubscriptionItemSet(ctx, sub.ID, cycle.CycleNo+1, inForce.BoxSize, inForce.ShippingFeeMinor)
			if err != nil {
				return err
			}
			for _, it := range items {
				it.ItemSetID = restore.ID
				if err := q.InsertShopSubscriptionItem(ctx, it); err != nil {
					return err
				}
			}
		} else if err != nil {
			return err
		}
		set, err := upsertItemSet(ctx, q, sub.ID, cycle.CycleNo, inForce.BoxSize, inForce.ShippingFeeMinor)
		if err != nil {
			return err
		}
		for _, it := range next {
			it.ItemSetID = set.ID
			if err := q.InsertShopSubscriptionItem(ctx, it); err != nil {
				return err
			}
		}
		if _, err := q.BumpShopSubscriptionVersion(ctx, sub.ID, sub.Version); isNoRows(err) {
			return ErrVersionConflict
		} else if err != nil {
			return err
		}
		out = set
		eventID, err := appendID(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventCycleItemReplace, Actor: req.Actor, Data: map[string]any{
			"cycle_id": cycle.ID.String(), "cycle_no": cycle.CycleNo, "period_month": cycle.PeriodMonth.UTC(),
			"variant_id": req.VariantID.String(), "replacement_variant_id": req.ReplacementID.String(), "reason": reason,
		}})
		if err != nil {
			return err
		}
		// The subscriber hears of the new box of that month (spec 73 §6.5).
		queueEventLetterTx(ctx, tx, sub, EmailKindItemReplaced, eventID)
		return nil
	})
	return out, err
}
