package shopsub

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Skip refusals.
var (
	ErrSkipTooLate = newErr(http.StatusConflict, "shop_subscription.skip_too_late",
		"this month can no longer be skipped: the payment is too close")
	ErrSkipLimit = newErr(http.StatusConflict, "shop_subscription.skip_limit",
		"no skips are left this year")
	ErrSkipNotAllowed = newErr(http.StatusConflict, "shop_subscription.skip_not_allowed",
		"this month cannot be skipped in its current state")
	ErrSkipReasonRequired = newErr(http.StatusUnprocessableEntity, "shop_subscription.reason_required",
		"a skip that does not use the yearly allowance needs a reason")
)

// localDate is the calendar date of t in loc, as midnight UTC.
func localDate(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
}

// SkipAllowedAt tells whether a cycle charged at chargeAt may still be
// skipped at now: the local date of the request is not after the local date
// of the charge minus noticeDays (spec 73 §3.5).
func SkipAllowedAt(now, chargeAt time.Time, loc *time.Location, noticeDays int) bool {
	return !localDate(now, loc).After(localDate(chargeAt, loc).AddDate(0, 0, -noticeDays))
}

// CountedSkipsInYear counts the skips that use the allowance of the calendar
// year: counted and not revoked; the year is the calendar year of the period
// month, which is already the month in the plan's zone. Cancelling or resuming the subscription
// never removes a row, so it never gives a skip back.
func CountedSkipsInYear(skips []gen.ShopSubscriptionSkipRow, year int) int {
	n := 0
	for _, s := range skips {
		if s.Counted && s.RevokedAt == nil && s.PeriodMonth.Year() == year {
			n++
		}
	}
	return n
}

// usedSkips reads the skip rows of the subscription on the caller's
// transaction (the subscription is locked) and counts the year's allowance
// with CountedSkipsInYear: one implementation for the rule and its tests.
func usedSkips(ctx context.Context, q *gen.Queries, subscriptionID uuid.UUID, year int) (int, error) {
	rows, err := q.ListShopSubscriptionSkips(ctx, subscriptionID)
	if err != nil {
		return 0, err
	}
	return CountedSkipsInYear(rows, year), nil
}

// SkipInput is one skip request.
type SkipInput struct {
	OrgID          uuid.UUID
	SubscriptionID uuid.UUID
	CycleID        uuid.UUID
	Actor          Actor
	Channel        string
	// Counted false is an operator's skip beyond the allowance (with Reason)
	// or a skip because of missing goods; neither uses the allowance.
	Counted bool
	Reason  string
	Now     time.Time
}

// SkipResult is the skipped cycle and how many skips are left this year.
type SkipResult struct {
	Cycle gen.ShopSubscriptionCycleRow
	Left  int
}

// SkipTx skips a cycle on the caller's transaction. The subscription is
// locked first and the count and the write happen under that lock, so two
// requests cannot both take the last skip. A buyer may skip a scheduled cycle
// up to skip_notice_days before its charge; an operator may also skip a cycle
// blocked for missing goods, without using the allowance.
func SkipTx(ctx context.Context, tx pgx.Tx, in SkipInput) (SkipResult, error) {
	q := gen.New(tx)
	sub, err := lockSubscription(ctx, q, in.SubscriptionID, in.OrgID)
	if err != nil {
		return SkipResult{}, err
	}
	switch sub.Status {
	case StatusActive, StatusPastDue:
	default:
		return SkipResult{}, ErrSkipNotAllowed
	}
	plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
	if err != nil {
		return SkipResult{}, err
	}
	loc, err := LoadLocation(plan.Timezone)
	if err != nil {
		return SkipResult{}, err
	}
	cycle, err := q.GetShopSubscriptionCycleForUpdate(ctx, in.CycleID, sub.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return SkipResult{}, ErrNotFound
	}
	if err != nil {
		return SkipResult{}, err
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	reason := ""
	if cycle.BlockReason != nil {
		reason = *cycle.BlockReason
	}
	switch {
	case cycle.State == CycleScheduled:
		if !SkipAllowedAt(now, cycle.ChargeAt, loc, int(plan.SkipNoticeDays)) {
			return SkipResult{}, ErrSkipTooLate
		}
	case cycle.State == CycleBlocked && reason == BlockOutOfStock && in.Actor.Type == ActorOperator && !in.Counted:
	default:
		return SkipResult{}, ErrSkipNotAllowed
	}
	if in.Actor.Type == ActorBuyer {
		// The buyer always uses the allowance.
		in.Counted = true
	}
	if !in.Counted && in.Actor.Type != ActorSystem && in.Reason == "" {
		return SkipResult{}, ErrSkipReasonRequired
	}
	used, err := usedSkips(ctx, q, sub.ID, cycle.PeriodMonth.Year())
	if err != nil {
		return SkipResult{}, err
	}
	if in.Counted && used >= int(plan.MaxSkipsPerYear) {
		return SkipResult{}, ErrSkipLimit
	}
	// written is false when the month already had a live skip (a cycle created
	// again for it after a resume): nothing new is counted then.
	written, err := q.UpsertShopSubscriptionSkip(ctx, sub.ID, cycle.PeriodMonth, in.Counted, in.Channel)
	if err != nil {
		return SkipResult{}, err
	}
	next, err := SetCycleStateTx(ctx, tx, cycle, CycleSkipped, "", in.Actor)
	if err != nil {
		return SkipResult{}, err
	}
	if written && in.Counted {
		used++
	}
	left := int(plan.MaxSkipsPerYear) - used
	if left < 0 {
		left = 0
	}
	data := map[string]any{"cycle_id": cycle.ID.String(), "period_month": cycle.PeriodMonth,
		"counted": written && in.Counted, "skip_written": written, "skips_left": left}
	if in.Reason != "" {
		data["reason"] = in.Reason
	}
	eventID, err := appendID(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventSkipped, Actor: in.Actor, Channel: in.Channel, Data: data})
	if err != nil {
		return SkipResult{}, err
	}
	queueEventLetterTx(ctx, tx, sub, EmailKindSkipped, eventID)
	return SkipResult{Cycle: next, Left: left}, nil
}

// UnskipTx takes a skip back before its deadline: the cycle is scheduled
// again and the allowance is given back (the skip row is revoked, never
// deleted).
func UnskipTx(ctx context.Context, tx pgx.Tx, in SkipInput) (SkipResult, error) {
	q := gen.New(tx)
	sub, err := lockSubscription(ctx, q, in.SubscriptionID, in.OrgID)
	if err != nil {
		return SkipResult{}, err
	}
	switch sub.Status {
	case StatusActive, StatusPastDue:
	default:
		return SkipResult{}, ErrSkipNotAllowed
	}
	plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
	if err != nil {
		return SkipResult{}, err
	}
	loc, err := LoadLocation(plan.Timezone)
	if err != nil {
		return SkipResult{}, err
	}
	cycle, err := q.GetShopSubscriptionCycleForUpdate(ctx, in.CycleID, sub.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return SkipResult{}, ErrNotFound
	}
	if err != nil {
		return SkipResult{}, err
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	if cycle.State != CycleSkipped {
		return SkipResult{}, ErrSkipNotAllowed
	}
	if !SkipAllowedAt(now, cycle.ChargeAt, loc, int(plan.SkipNoticeDays)) {
		return SkipResult{}, ErrSkipTooLate
	}
	if _, err := q.RevokeShopSubscriptionSkip(ctx, sub.ID, cycle.PeriodMonth); err != nil {
		return SkipResult{}, err
	}
	next, err := SetCycleStateTx(ctx, tx, cycle, CycleScheduled, "", in.Actor)
	if err != nil {
		return SkipResult{}, err
	}
	used, err := usedSkips(ctx, q, sub.ID, cycle.PeriodMonth.Year())
	if err != nil {
		return SkipResult{}, err
	}
	left := int(plan.MaxSkipsPerYear) - used
	eventID, err := appendID(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventUnskipped, Actor: in.Actor, Channel: in.Channel,
		Data: map[string]any{"cycle_id": cycle.ID.String(), "period_month": cycle.PeriodMonth, "skips_left": max(left, 0)}})
	if err != nil {
		return SkipResult{}, err
	}
	queueEventLetterTx(ctx, tx, sub, EmailKindSkipped, eventID)
	if left < 0 {
		left = 0
	}
	return SkipResult{Cycle: next, Left: left}, nil
}
