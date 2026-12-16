package shopsub

// stock.go — months that wait for goods, and every other blocked month that
// waits too long (spec 73 §6.5, §3.4, stage S5).
//
// A month blocked because the goods are missing is never charged. The
// organizer refills the stock (the sweep tries the month again: it goes back
// where it came from and is charged by the usual steps, or blocked again),
// replaces the item for this subscriber (a new box version) or skips the
// month without using the yearly allowance (SkipTx, operator, counted=false).
// A month blocked for any reason that still stands BlockedMaxAge after its
// charge time is unpaid: for missing goods the subscription stays — or
// becomes again — active (the buyer is not at fault); otherwise it follows
// the subscription table (§3.8): paused (unpaid).

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Blocked-month timings.
const (
	// OutOfStockRetryEvery is how often a month blocked for missing goods is
	// tried again.
	OutOfStockRetryEvery = time.Hour
	// BlockedMaxAge: a month still blocked this long after its charge time
	// is unpaid.
	BlockedMaxAge = 7 * 24 * time.Hour
)

// Blocked-month verdicts (BlockedDecision).
const (
	BlockedWait   = "wait"
	BlockedRetry  = "retry"
	BlockedUnpaid = "unpaid"
	eventStockTry = "stock_retry"
	reasonTooLong = "blocked_too_long"
)

// BlockedDecision decides a blocked month: unpaid once it stood
// BlockedMaxAge past its charge time, tried again when it waits for goods
// and was last touched OutOfStockRetryEvery ago, otherwise left alone.
func BlockedDecision(blockReason string, chargeAt, updatedAt, now time.Time) string {
	switch {
	case !now.Before(chargeAt.Add(BlockedMaxAge)):
		return BlockedUnpaid
	case blockReason == BlockOutOfStock && !now.Before(updatedAt.Add(OutOfStockRetryEvery)):
		return BlockedRetry
	}
	return BlockedWait
}

// failedBefore: a payment attempt of the month ended without money (it then
// goes back to dunning, not to scheduled).
func failedBefore(attempts []gen.ShopSubscriptionChargeRow) bool {
	for _, a := range attempts {
		switch a.State {
		case ChargeDeclined, ChargeNotSent, ChargeLinkClosed:
			return true
		}
	}
	return false
}

// runBlocked is the blocked-month step of the sweep.
func (w *Sweeper) runBlocked(ctx context.Context, st *SweepStats) error {
	list, err := gen.New(w.db()).ListBlockedShopSubscriptionCycles(ctx, w.o.Batch, OutOfStockRetryEvery, BlockedMaxAge)
	if err != nil {
		return err
	}
	for _, d := range list {
		verdict, err := w.blockedCycle(ctx, d)
		if err != nil {
			st.Failed++
			w.o.Logger.Error("shop subscription: a blocked month could not be handled",
				slog.String("cycle_id", d.CycleID.String()), slog.String("error", err.Error()))
			continue
		}
		switch verdict {
		case BlockedRetry:
			st.Unblocked++
		case BlockedUnpaid:
			st.Unpaid++
		}
	}
	return nil
}

// blockedCycle handles one blocked month under the subscription's lock.
func (w *Sweeper) blockedCycle(ctx context.Context, d gen.ShopSubscriptionDue) (string, error) {
	verdict := BlockedWait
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
		if cycle.State != CycleBlocked {
			return nil
		}
		reason := ""
		if cycle.BlockReason != nil {
			reason = *cycle.BlockReason
		}
		verdict = BlockedDecision(reason, cycle.ChargeAt, cycle.UpdatedAt, w.o.Now())
		switch verdict {
		case BlockedUnpaid:
			return endCycleUnpaidTx(ctx, tx, sub, cycle, reasonTooLong)
		case BlockedRetry:
			attempts, err := q.ListShopSubscriptionChargesOfCycle(ctx, cycle.ID)
			if err != nil {
				return err
			}
			to := UnblockTarget(failedBefore(attempts))
			if _, err := SetCycleStateTx(ctx, tx, cycle, to, "", Actor{Type: ActorSystem}); err != nil {
				return err
			}
			return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: eventStockTry, Actor: Actor{Type: ActorSystem}, Data: map[string]any{
				"cycle_id": cycle.ID.String(), "cycle_no": cycle.CycleNo, "to": to,
			}})
		}
		return nil
	})
	return verdict, err
}
