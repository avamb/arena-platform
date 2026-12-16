package shopsub

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Cycle states (shop_subscription_cycles.state, migration 0246; spec 73 §3.4).
const (
	CycleScheduled = "scheduled"
	CycleSkipped   = "skipped"
	CycleCharging  = "charging"
	CyclePaid      = "paid"
	CycleDunning   = "dunning"
	CycleLinkOpen  = "link_open"
	CycleUnpaid    = "unpaid"
	CycleBlocked   = "blocked"
	CycleReview    = "review"
	CycleCancelled = "cancelled"
)

// CycleStates lists every cycle state.
var CycleStates = []string{CycleScheduled, CycleSkipped, CycleCharging, CyclePaid, CycleDunning,
	CycleLinkOpen, CycleUnpaid, CycleBlocked, CycleReview, CycleCancelled}

// Block reasons (shop_subscription_cycles.block_reason). The first four equal
// the shop.SubscriptionBlock* reasons of an order that cannot be built.
const (
	BlockOutOfStock        = "out_of_stock"
	BlockModuleClosed      = "module_closed"
	BlockShopDisabled      = "shop_disabled"
	BlockCurrencyChanged   = "currency_changed"
	BlockOverLimit         = "over_limit"
	BlockNoCard            = "no_card"
	BlockMerchantConfig    = "merchant_config"
	BlockCountryNotAllowed = "country_not_allowed"
	BlockAgeReconfirm      = "age_reconfirm"
	// BlockInvalidAddress: the pinned address no longer passes the shop's
	// shipping rules (shop.ValidateShippingAddress). Not in spec 73 §3.4;
	// added so a bad address blocks the cycle instead of failing every
	// attempt with a plain 422.
	BlockInvalidAddress = "invalid_address"
)

// BlockReasons lists every block reason.
var BlockReasons = []string{BlockOutOfStock, BlockModuleClosed, BlockShopDisabled, BlockCurrencyChanged,
	BlockOverLimit, BlockNoCard, BlockMerchantConfig, BlockCountryNotAllowed, BlockAgeReconfirm, BlockInvalidAddress}

// CycleTransition is one row of the cycle table: From -> To, and, when
// OnlyReason is set, only with that block reason: the CURRENT reason of a
// cycle leaving blocked, the NEW reason of a cycle entering blocked.
type CycleTransition struct {
	From, To   string
	OnlyReason string
}

// cycleTransitions is the table of spec 73 §3.4.
var cycleTransitions = []CycleTransition{
	{From: CycleScheduled, To: CycleSkipped},
	{From: CycleSkipped, To: CycleScheduled},
	{From: CycleScheduled, To: CycleCharging},
	{From: CycleDunning, To: CycleCharging},
	{From: CycleScheduled, To: CycleLinkOpen},
	{From: CycleDunning, To: CycleLinkOpen},
	{From: CycleScheduled, To: CycleBlocked},
	{From: CycleDunning, To: CycleBlocked},
	{From: CycleCharging, To: CycleBlocked, OnlyReason: BlockMerchantConfig},
	// A prepared or permitted attempt closed by arena before anything reached
	// the provider (spec 73 §5.3, S4 review): the saved card is no longer
	// usable (no_card), or the cycle goes back to be charged again.
	{From: CycleCharging, To: CycleBlocked, OnlyReason: BlockNoCard},
	{From: CycleCharging, To: CycleScheduled},
	{From: CycleBlocked, To: CycleScheduled},
	{From: CycleBlocked, To: CycleDunning},
	{From: CycleBlocked, To: CycleSkipped, OnlyReason: BlockOutOfStock},
	{From: CycleBlocked, To: CycleUnpaid},
	{From: CycleCharging, To: CyclePaid},
	{From: CycleLinkOpen, To: CyclePaid},
	{From: CycleCharging, To: CycleDunning},
	{From: CycleLinkOpen, To: CycleDunning},
	{From: CycleCharging, To: CycleUnpaid},
	{From: CycleLinkOpen, To: CycleUnpaid},
	{From: CycleDunning, To: CycleUnpaid},
	{From: CycleCharging, To: CycleReview},
	{From: CycleLinkOpen, To: CycleReview},
	{From: CycleUnpaid, To: CycleReview},
	{From: CycleDunning, To: CycleReview},
	{From: CycleReview, To: CyclePaid},
	{From: CycleReview, To: CycleUnpaid},
	{From: CycleReview, To: CycleCancelled},
	{From: CycleScheduled, To: CycleCancelled},
	{From: CycleDunning, To: CycleCancelled},
	{From: CycleBlocked, To: CycleCancelled},
	{From: CycleSkipped, To: CycleCancelled},
	{From: CycleCharging, To: CycleCancelled},
	// A cycle whose payment link was closed after the subscription was
	// cancelled or paused (spec 73 §6.1 step 6, §6.2; stage S5): the link's
	// closing is confirmed by the provider only after the stop, so the cycle
	// leaves link_open then.
	{From: CycleLinkOpen, To: CycleCancelled},
	// A month left unpaid by a stop is reopened by the resume's "pay now"
	// (spec 73 §6.4; stage S5 review): the one cycle of the month is charged
	// again instead of a second one.
	{From: CycleUnpaid, To: CycleScheduled},
	// Late money an operator counts for a month that the late success left
	// where it was (spec 73 §5.5, stage S8a): a month sent back to scheduled
	// after its attempt was not sent, or a blocked month, never reaches
	// review, so ResolveLateCharge pays it from there.
	{From: CycleScheduled, To: CyclePaid},
	{From: CycleBlocked, To: CyclePaid},
}

// CycleTransitions returns a copy of the cycle table (tests, documentation).
func CycleTransitions() []CycleTransition {
	return append([]CycleTransition(nil), cycleTransitions...)
}

// CycleTransitionAllowed tells whether a cycle in from may move to to.
// blockReason is the cycle's current reason when it leaves blocked, and the
// new reason when it enters blocked (which then must be a valid one).
func CycleTransitionAllowed(from, to, blockReason string) bool {
	if to == CycleBlocked && !ValidBlockReason(blockReason) {
		return false
	}
	for _, t := range cycleTransitions {
		if t.From == from && t.To == to && (t.OnlyReason == "" || t.OnlyReason == blockReason) {
			return true
		}
	}
	return false
}

// CycleFinal tells whether no ordinary transition leaves the state. unpaid is
// final except for the late success that sends it to review and a resume's
// "pay now" that reopens it.
func CycleFinal(state string) bool {
	switch state {
	case CyclePaid, CycleUnpaid, CycleCancelled:
		return true
	}
	return false
}

// ValidBlockReason tells whether r is a block reason.
func ValidBlockReason(r string) bool {
	for _, x := range BlockReasons {
		if x == r {
			return true
		}
	}
	return false
}

// UnblockTarget is where a blocked cycle returns once its reason is gone:
// dunning when a payment attempt of the cycle failed before, else scheduled.
func UnblockTarget(hadAttempt bool) string {
	if hadAttempt {
		return CycleDunning
	}
	return CycleScheduled
}

// UnpaidAfterBlockKeepsActive tells whether a cycle that stayed blocked too
// long returns the subscription to active: out of stock is not the buyer's
// fault (spec 73 §3.4, §6.5).
func UnpaidAfterBlockKeepsActive(blockReason string) bool {
	return blockReason == BlockOutOfStock
}

// SetCycleStateTx moves a cycle the caller locked (GetShopSubscriptionCycleForUpdate,
// after the subscription) and journals it. reason is required for blocked and
// ignored otherwise.
func SetCycleStateTx(ctx context.Context, tx pgx.Tx, cycle gen.ShopSubscriptionCycleRow, to, reason string, actor Actor) (gen.ShopSubscriptionCycleRow, error) {
	check := reason
	if cycle.State == CycleBlocked && cycle.BlockReason != nil {
		check = *cycle.BlockReason
	}
	if !CycleTransitionAllowed(cycle.State, to, check) {
		e := *ErrTransitionRefused
		e.Details = map[string]any{"from": cycle.State, "to": to, "cycle_id": cycle.ID.String()}
		return gen.ShopSubscriptionCycleRow{}, &e
	}
	var rp *string
	if to == CycleBlocked {
		if !ValidBlockReason(reason) {
			return gen.ShopSubscriptionCycleRow{}, fmt.Errorf("shopsub: block without a valid reason %q", reason)
		}
		rp = &reason
	}
	q := gen.New(tx)
	next, err := q.SetShopSubscriptionCycleState(ctx, cycle.ID, to, rp)
	if err != nil {
		return gen.ShopSubscriptionCycleRow{}, fmt.Errorf("shopsub: set cycle state: %w", err)
	}
	data := map[string]any{"cycle_id": cycle.ID.String(), "cycle_no": cycle.CycleNo, "from": cycle.State, "to": to}
	if rp != nil {
		data["block_reason"] = reason
	}
	if err := Append(ctx, q, Event{SubscriptionID: cycle.SubscriptionID, Kind: EventCycleState, Actor: actor, Data: data}); err != nil {
		return gen.ShopSubscriptionCycleRow{}, err
	}
	if to == CycleBlocked {
		queueBlockedLetterTx(ctx, tx, cycle, reason)
	}
	return next, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Schedule
// ─────────────────────────────────────────────────────────────────────────────

// CycleLeadTime is how long before its charge a cycle is created (spec 73
// §3.4).
const CycleLeadTime = 7 * 24 * time.Hour

// LoadLocation resolves a plan time zone; an unknown one is an error, never
// a silent UTC.
func LoadLocation(tz string) (*time.Location, error) {
	loc, err := time.LoadLocation(tz)
	if err != nil || tz == "" {
		return nil, fmt.Errorf("shopsub: unknown time zone %q", tz)
	}
	return loc, nil
}

// PeriodMonthOf is the month t falls in, in the plan's zone, as the first day
// of that month (a date: midnight UTC).
func PeriodMonthOf(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	return time.Date(l.Year(), l.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// ChargeAtFor is the charge time of a period month: the anchor day at the
// plan's local hour.
func ChargeAtFor(periodMonth time.Time, anchorDay, hour int, loc *time.Location) time.Time {
	return time.Date(periodMonth.Year(), periodMonth.Month(), anchorDay, hour, 0, 0, 0, loc)
}

// NextChargeAt is the first anchor-day charge strictly after `after`.
func NextChargeAt(after time.Time, anchorDay, hour int, loc *time.Location) time.Time {
	pm := PeriodMonthOf(after, loc)
	for i := 0; i < 3; i++ {
		c := ChargeAtFor(pm.AddDate(0, i, 0), anchorDay, hour, loc)
		if c.After(after) {
			return c
		}
	}
	return ChargeAtFor(pm.AddDate(0, 3, 0), anchorDay, hour, loc)
}

// NextCycleChargeAt is the charge of the cycle after the one of
// lastPeriodMonth: the anchor day of the following month at the plan's hour.
// This, not NextChargeAt(now), is how the next cycle is scheduled: the first
// cycle is charged at once, possibly before that day's anchor hour, and the
// next anchor time after it would fall in the same month.
func NextCycleChargeAt(lastPeriodMonth time.Time, anchorDay, hour int, loc *time.Location) time.Time {
	return ChargeAtFor(lastPeriodMonth.AddDate(0, 1, 0), anchorDay, hour, loc)
}

// AnchorDayOf is the anchor day of a subscription started at t: the local
// day of the month, at most 28 so every month has it.
func AnchorDayOf(t time.Time, loc *time.Location) int {
	d := t.In(loc).Day()
	if d > 28 {
		d = 28
	}
	return d
}

// CreateCycleTx creates the next cycle of a subscription the caller locked:
// cycle_no from cycle_seq on the same transaction. A month that keeps a live
// skip (the subscription was cancelled and resumed in between) starts
// skipped. A second open cycle of the same month is refused by the partial
// unique index; a cancelled one does not count.
func CreateCycleTx(ctx context.Context, tx pgx.Tx, sub gen.ShopSubscriptionRow, periodMonth, chargeAt time.Time, actor Actor) (gen.ShopSubscriptionCycleRow, error) {
	q := gen.New(tx)
	state := CycleScheduled
	skipped, err := q.ShopSubscriptionMonthSkipped(ctx, sub.ID, periodMonth)
	if err != nil {
		return gen.ShopSubscriptionCycleRow{}, err
	}
	if skipped {
		state = CycleSkipped
	}
	no, err := q.NextShopSubscriptionCycleNo(ctx, sub.ID)
	if err != nil {
		return gen.ShopSubscriptionCycleRow{}, err
	}
	c, err := q.InsertShopSubscriptionCycle(ctx, sub.ID, no, periodMonth, chargeAt, state)
	if err != nil {
		if isUniqueViolation(err) {
			return gen.ShopSubscriptionCycleRow{}, ErrCycleExists
		}
		return gen.ShopSubscriptionCycleRow{}, err
	}
	if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventCycleCreated, Actor: actor, Data: map[string]any{
		"cycle_id": c.ID.String(), "cycle_no": c.CycleNo, "period_month": periodMonth, "state": state,
	}}); err != nil {
		return gen.ShopSubscriptionCycleRow{}, err
	}
	return c, nil
}

// ErrCycleExists refuses a second open cycle of the same month.
var ErrCycleExists = newErr(http.StatusConflict, "shop_subscription.cycle_exists", "this month already has a cycle")

// CycleRef is what the version rules need to know about a cycle.
type CycleRef struct {
	No       int32
	ChargeAt time.Time
	State    string
	Pinned   bool
}

// cycleRefs turns rows into refs.
func cycleRefs(rows []gen.ShopSubscriptionCycleRow) []CycleRef {
	out := make([]CycleRef, 0, len(rows))
	for _, c := range rows {
		out = append(out, CycleRef{No: c.CycleNo, ChargeAt: c.ChargeAt, State: c.State, Pinned: c.ItemSetID != nil})
	}
	return out
}

// lockSubscription locks the subscription as the first statement of a path
// that holds no payment intent (spec 73 §5.1).
func lockSubscription(ctx context.Context, q *gen.Queries, id, orgID uuid.UUID) (gen.ShopSubscriptionRow, error) {
	sub, err := q.GetShopSubscriptionForUpdate(ctx, id, orgID)
	if err != nil {
		if isNoRows(err) {
			return gen.ShopSubscriptionRow{}, ErrNotFound
		}
		return gen.ShopSubscriptionRow{}, err
	}
	return sub, nil
}
