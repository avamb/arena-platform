//go:build integration

package shopsub

// sweep_scoped_integration.go — a test hook, compiled ONLY with the
// `integration` build tag (never into a binary): RunOnceFor runs the steps of
// RunOnce for the named subscriptions only. Integration tests outside this
// package (the full-path test of stage S9 in httpserver) run against a
// database other packages use at the same time; a whole RunOnce there would
// create, charge, close and remove other tests' rows. The selections are the
// sweep's own queries, read without a lock over the whole table; only the
// rows of the named subscriptions are acted on, through the same per-row
// steps RunOnce calls.

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// scopedSweepLimit is the selection size of RunOnceFor: large enough that a
// shared database's other rows never push the named subscriptions' rows out.
const scopedSweepLimit int32 = 1 << 20

// RunOnceFor runs every step of RunOnce, in the same order, for the given
// subscriptions only. The reminder, card-expiry and operator-alert steps are
// left out (they only queue letters and messages). Test-only.
func (w *Sweeper) RunOnceFor(ctx context.Context, subscriptionIDs ...uuid.UUID) (SweepStats, error) {
	var st SweepStats
	if err := w.ready(); err != nil {
		return st, err
	}
	mine := make(map[uuid.UUID]bool, len(subscriptionIDs))
	for _, id := range subscriptionIDs {
		mine[id] = true
	}
	q := gen.New(w.db())
	fail := func(what string, err error) {
		st.Failed++
		w.o.Logger.Error("shop subscription (scoped sweep): "+what, slog.String("error", err.Error()))
	}

	// 1. Cycles less than 7 days ahead.
	subs, err := q.ListShopSubscriptionsNeedingCycle(ctx, scopedSweepLimit, CycleLeadTime)
	if err != nil {
		return st, err
	}
	for _, d := range subs {
		if !mine[d.SubscriptionID] {
			continue
		}
		created, err := w.createNextCycle(ctx, d)
		if err != nil {
			fail("creating the next cycle failed", err)
			continue
		}
		if created {
			st.CyclesCreated++
		}
	}

	// 5a. Links to close, links to open again, blocked months, retries.
	if w.o.Modules != nil {
		refs, err := q.ListShopSubscriptionLinksToClose(ctx, scopedSweepLimit, LinkHoldExtra)
		if err != nil {
			return st, err
		}
		for _, ref := range refs {
			if !mine[ref.SubscriptionID] {
				continue
			}
			closed, err := w.closeLink(ctx, ref)
			if err != nil {
				fail("closing a payment link failed", err)
				continue
			}
			if closed {
				st.LinksClosed++
			}
		}
	}
	if w.o.Service.o.Links != nil {
		reopen, err := q.ListShopSubscriptionLinksToReopen(ctx, scopedSweepLimit, LinkReopenAfter, LinkHoldExtra)
		if err != nil {
			return st, err
		}
		for _, ref := range reopen {
			if !mine[ref.SubscriptionID] {
				continue
			}
			if _, err := w.o.Service.StartCyclePayLink(ctx, PayLinkRequest{OrgID: ref.OrgID, SubscriptionID: ref.SubscriptionID,
				CycleID: ref.CycleID, Actor: Actor{Type: ActorSystem}}); err != nil {
				charge, gerr := q.GetShopSubscriptionCharge(ctx, ref.ChargeID, ref.CycleID)
				if gerr != nil {
					return st, gerr
				}
				if charge.State == ChargeLinkCreating {
					if err := w.checkLinkLater(ctx, ref, LinkReopenBackoff(w.o.Now().Sub(charge.CreatedAt))); err != nil {
						return st, err
					}
				}
			}
		}
	}
	blocked, err := q.ListBlockedShopSubscriptionCycles(ctx, scopedSweepLimit, OutOfStockRetryEvery, BlockedMaxAge)
	if err != nil {
		return st, err
	}
	for _, d := range blocked {
		if !mine[d.SubscriptionID] {
			continue
		}
		verdict, err := w.blockedCycle(ctx, d)
		if err != nil {
			fail("a blocked month could not be handled", err)
			continue
		}
		switch verdict {
		case BlockedRetry:
			st.Unblocked++
		case BlockedUnpaid:
			st.Unpaid++
		}
	}
	charged := map[uuid.UUID]int32{}
	work, err := q.ListShopSubscriptionDunningWork(ctx, scopedSweepLimit)
	if err != nil {
		return st, err
	}
	for _, d := range work {
		if !mine[d.SubscriptionID] {
			continue
		}
		if err := w.dunningCycle(ctx, d, &st, charged); err != nil {
			fail("the retry step of a month failed", err)
		}
	}

	// 3. Attempts left prepared, then the due cycles.
	if w.chargingEnabled() {
		stale, err := q.ListShopSubscriptionChargesToDispatch(ctx, scopedSweepLimit, 2*DispatchWindow)
		if err != nil {
			return st, err
		}
		for _, ref := range stale {
			if !mine[ref.SubscriptionID] {
				continue
			}
			if err := w.dispatchPrepared(ctx, ref); err != nil {
				fail("dispatching a prepared attempt failed", err)
				continue
			}
			st.Dispatched++
		}
		due, err := q.ListDueShopSubscriptionCycles(ctx, w.o.PerOrgCharges, scopedSweepLimit)
		if err != nil {
			return st, err
		}
		for _, d := range due {
			if !mine[d.SubscriptionID] || charged[d.OrgID] >= w.o.PerOrgCharges {
				continue
			}
			charged[d.OrgID]++
			outcome, err := w.chargeCycle(ctx, d)
			if err != nil {
				fail("charging a cycle failed", err)
				continue
			}
			switch outcome {
			case "blocked":
				st.Blocked++
			case "dispatched":
				st.Prepared++
				st.Dispatched++
			case "prepared":
				st.Prepared++
			}
		}
	}

	// 4. Read back what is not known.
	if w.o.Modules != nil && w.o.Events != nil {
		refs, err := q.ListShopSubscriptionChargesToReconcile(ctx, scopedSweepLimit)
		if err != nil {
			return st, err
		}
		for _, ref := range refs {
			if !mine[ref.SubscriptionID] {
				continue
			}
			if err := w.reconcileCharge(ctx, ref); err != nil {
				fail("reading an attempt back failed", err)
				continue
			}
			st.Reconciled++
		}
	}

	// 5b. Saved cards of stopped subscriptions.
	if w.o.Modules != nil && w.o.Service.o.Vault.Enabled() {
		cards, err := q.ListShopSubscriptionCardsToDelete(ctx, scopedSweepLimit)
		if err != nil {
			return st, err
		}
		for _, ref := range cards {
			if !mine[ref.SubscriptionID] {
				continue
			}
			if err := w.deleteCard(ctx, ref); err != nil {
				fail("removing a saved card failed", err)
				continue
			}
			st.CardsDeleted++
		}
	}
	return st, nil
}
