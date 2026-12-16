package shopsub

// dunning.go — what happens to a month that was not paid (spec 73 §6.1,
// stage S5): retries of the saved card, one payment link, and finally the
// month unpaid and the subscription paused.
//
// The rules are a pure function of the cycle's attempts (DunningDecision):
//
//   - a technical refusal ("can be retried") is retried with the SAME card and
//     a NEW order reference on the plan's retry days, counted from the first
//     failed charge (default {2,4}: at most three card charges a month);
//   - a refusal that asks for another card, a dead card, retries that ran out
//     and a subscription paid by link get ONE payment link through the
//     cycle's single link slot (paylink.go);
//   - a link that closed unpaid sends the month back to the card while retry
//     days are left, otherwise the month is unpaid and the subscription is
//     paused (unpaid). From the first refusal to the pause: at most 9 days
//     with the defaults (0, 2, 4, then a 5-day link);
//   - a month never waits for ever: DunningMaxAge after its charge time it is
//     unpaid whatever is left, so it cannot hold the later months back.
//
// A new (pending) card the provider declares dead becomes invalid and the
// month's retries go to the old active card (spec 73 §3.3).

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Dunning bounds.
const (
	// DunningMaxAge: a month still unpaid this long after its charge time is
	// unpaid, whatever retries or links are left.
	DunningMaxAge = 14 * 24 * time.Hour
	// RetryMinGap keeps two card charges of a month apart even when the
	// retry day has already passed (a link closed late).
	RetryMinGap = 12 * time.Hour
)

// Dunning steps (DunningDecision).
const (
	DunningWait   = "wait"
	DunningRetry  = "retry_token"
	DunningLink   = "send_link"
	DunningUnpaid = "unpaid"
)

// Journal event kinds of the retry rules.
const (
	EventDunning    = "dunning"
	EventLinkClosed = "link_closed"
	EventLinkRevoke = "link_revoke_requested"
)

// DunningFacts is what the retry rules know about one month.
type DunningFacts struct {
	// CycleState is the cycle's state: dunning, or scheduled / blocked(no_card)
	// for a month that is paid by link from the start.
	CycleState  string
	ChargeAt    time.Time
	PaymentMode string
	// Attempts are the cycle's attempts in order (none of them live).
	Attempts  []gen.ShopSubscriptionChargeRow
	RetryDays []int16
	// CardLeft: a card that can be charged under the current configuration
	// is left (pending or active, not invalid, not expired).
	CardLeft bool
	// FallbackToActive: the last refusal killed the new (pending) card and
	// the old active card is still there; the retries go to it.
	FallbackToActive bool
	// OperatorRetryAt is when an operator last asked to retry the month now
	// (RequestRetry, spec 73 §9); a request newer than the last attempt
	// brings a same-card retry forward to RetryMinGap after that attempt.
	OperatorRetryAt time.Time
	Now             time.Time
}

// DunningStep is the next step of a month: Kind and, for a retry, when.
type DunningStep struct {
	Kind   string
	At     time.Time
	Reason string
}

// failedTokenState: a token attempt that ended without money.
func failedTokenState(c gen.ShopSubscriptionChargeRow) bool {
	return c.Kind == ChargeToken && (c.State == ChargeDeclined || c.State == ChargeNotSent)
}

func finishedAt(c gen.ShopSubscriptionChargeRow) time.Time {
	if c.FinishedAt != nil {
		return *c.FinishedAt
	}
	return c.CreatedAt
}

// DunningDecision is the next step of an unpaid month (spec 73 §6.1). It is a
// pure function of the facts.
func DunningDecision(f DunningFacts) DunningStep {
	if !f.Now.Before(f.ChargeAt.Add(DunningMaxAge)) {
		return DunningStep{Kind: DunningUnpaid, Reason: "dunning_too_long"}
	}
	var fails []gen.ShopSubscriptionChargeRow
	var last *gen.ShopSubscriptionChargeRow
	var lastUnsent time.Time
	linkSent := false
	for i := range f.Attempts {
		a := f.Attempts[i]
		switch {
		case a.Kind == ChargeLink:
			linkSent = true
		case failedTokenState(a):
			fails = append(fails, a)
		}
		if a.State == ChargeCancelledUnsent {
			// Not sent by arena: no refusal, only the wait before the next try.
			lastUnsent = finishedAt(a)
			continue
		}
		last = &f.Attempts[i]
	}
	link := func(reason string) DunningStep {
		if linkSent {
			return DunningStep{Kind: DunningUnpaid, Reason: "link_not_paid"}
		}
		return DunningStep{Kind: DunningLink, Reason: reason}
	}
	if f.CycleState != CycleDunning {
		// Scheduled or blocked for want of a card: paid by link from the start.
		if f.PaymentMode == PaymentLink {
			return link("link_mode")
		}
		return link("no_card")
	}
	if f.PaymentMode == PaymentLink {
		return link("link_mode")
	}
	if !f.CardLeft {
		return link("no_card")
	}
	maxCharges := 1 + len(f.RetryDays)
	retry := func(reason string, at time.Time) DunningStep {
		if !lastUnsent.IsZero() && at.Before(lastUnsent.Add(UnsentRetryDelay)) {
			at = lastUnsent.Add(UnsentRetryDelay)
		}
		if at.Before(f.Now) {
			at = f.Now
		}
		return DunningStep{Kind: DunningRetry, At: at, Reason: reason}
	}
	if last == nil || len(fails) == 0 {
		// Nothing refused the card yet (only attempts arena did not send).
		return retry("not_charged_yet", f.Now)
	}
	if len(fails) >= maxCharges {
		return link("retries_exhausted")
	}
	scheduled := finishedAt(fails[0]).Add(time.Duration(f.RetryDays[len(fails)-1]) * 24 * time.Hour)
	if gap := finishedAt(*last).Add(RetryMinGap); scheduled.Before(gap) {
		scheduled = gap
	}
	lastFail := fails[len(fails)-1]
	if last.Kind == ChargeLink {
		// The link closed unpaid: back to the card only while retries are
		// left AND the card's own refusal allowed a retry (§6.1: "ask for
		// another card" and dead cards are never charged again).
		if RetryableRefusal(lastFail) {
			return retry("link_closed_retry", scheduled)
		}
		return link("card_refused")
	}
	if f.FallbackToActive {
		// The new card is dead; the old one has not been tried this month.
		return retry("pending_card_invalid", f.Now)
	}
	if RetryableRefusal(*last) {
		if f.OperatorRetryAt.After(finishedAt(*last)) {
			// Brought forward, never closer to the refusal than RetryMinGap.
			return retry("operator_retry", finishedAt(*last).Add(RetryMinGap))
		}
		return retry("retryable_refusal", scheduled)
	}
	return link("card_refused")
}

// retryDeclineCodes are the provider refusals spec 73 §6.1 allows a retry
// with the same card for (temporary, "can be retried"). 20004 / 420 ("ask
// for another card") wait for VERIFY-10 and are NOT here.
var retryDeclineCodes = map[string]bool{"20001": true, "20002": true, "991": true, "21017": true}

// RetryableRefusal tells whether a failed token attempt may be retried with
// the same card: the provider confirmed the order never reached it
// (not_sent), or it refused with a decline code of §6.1's retry row. The
// stored decline code decides, not the retryable flag alone.
func RetryableRefusal(c gen.ShopSubscriptionChargeRow) bool {
	switch {
	case c.Kind != ChargeToken || c.CardInvalid:
		return false
	case c.State == ChargeNotSent:
		return true
	case c.State == ChargeDeclined && c.DeclineCode != nil:
		return retryDeclineCodes[strings.TrimSpace(*c.DeclineCode)]
	}
	return false
}

// runDunning is the retry step of the sweep: each listed month gets its next
// step. charged counts the card charges of this run per organization (the
// cap of spec 73 §4.1 is shared with the due charges).
func (w *Sweeper) runDunning(ctx context.Context, st *SweepStats, charged map[uuid.UUID]int32) error {
	work, err := gen.New(w.db()).ListShopSubscriptionDunningWork(ctx, w.o.Batch)
	if err != nil {
		return err
	}
	for _, d := range work {
		if err := w.dunningCycle(ctx, d, st, charged); err != nil {
			st.Failed++
			w.o.Logger.Error("shop subscription: the retry step of a month failed",
				slog.String("cycle_id", d.CycleID.String()), slog.String("error", err.Error()))
		}
	}
	return nil
}

// dunningCycle decides and takes the next step of one month.
func (w *Sweeper) dunningCycle(ctx context.Context, d gen.ShopSubscriptionDue, st *SweepStats, charged map[uuid.UUID]int32) error {
	var mod *TokenModule
	if w.o.Modules != nil {
		m, err := w.o.Modules.CurrentTokenModule(ctx, d.OrgID)
		switch {
		case err == nil:
			mod = &m
		case !errors.Is(err, ErrNoTokenModule):
			// The month's age limit still applies without a module: the
			// decision runs, a retry then fails to find the module and the
			// month is blocked for the merchant (an operator alert), and a
			// month past DunningMaxAge is unpaid either way.
			w.o.Logger.Warn("shop subscription: the card configuration could not be read for the retry step",
				slog.String("org_id", d.OrgID.String()), slog.String("error", err.Error()))
		}
	}
	now := w.o.Now()
	var step DunningStep
	acted := false
	err := w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		system := Actor{Type: ActorSystem}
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
		blockedNoCard := cycle.State == CycleBlocked && cycle.BlockReason != nil && *cycle.BlockReason == BlockNoCard
		if cycle.State != CycleDunning && cycle.State != CycleScheduled && !blockedNoCard {
			return nil
		}
		if cycle.ChargeAt.After(now) {
			return nil
		}
		attempts, err := q.ListShopSubscriptionChargesOfCycle(ctx, cycle.ID)
		if err != nil {
			return err
		}
		var current []gen.ShopSubscriptionChargeRow
		for _, a := range attempts {
			if liveLinkState(a.State) || tokenChargeOpen(a.State) {
				return nil // under way since the selection
			}
		}
		// Money in for this month (paid, paid late and not given back,
		// refunded before confirmed): it is never retried, unpaid or paused;
		// it waits in review for the operator. Late money the operator gave
		// back does not count: the month goes on by the usual rules.
		if paid, err := q.ShopSubscriptionCycleHasPaidCharge(ctx, cycle.ID); err != nil {
			return err
		} else if paid {
			acted = true
			if err := cycleToReviewTx(ctx, tx, cycle, system); err != nil {
				return err
			}
			// A month the table keeps where it is goes to the back of the list.
			return q.TouchShopSubscriptionCycle(ctx, cycle.ID)
		}
		for _, a := range attempts {
			// Only the attempts of the current lifecycle count: a month
			// reopened by a resume starts its retries afresh.
			if a.LifecycleNo == sub.LifecycleNo {
				current = append(current, a)
			}
		}
		plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
		if err != nil {
			return err
		}
		facts := DunningFacts{CycleState: cycle.State, ChargeAt: cycle.ChargeAt, PaymentMode: sub.PaymentMode,
			Attempts: current, RetryDays: plan.RetryDays, Now: now}
		if at, err := q.LatestShopSubscriptionCycleEventAt(ctx, sub.ID, EventOperatorRetry, cycle.ID); err != nil {
			return err
		} else if at != nil {
			facts.OperatorRetryAt = *at
		}
		if blockedNoCard {
			facts.CycleState = CycleBlocked
		}
		if sub.PaymentMode == PaymentToken {
			if facts.FallbackToActive, err = applyDeclinedCardTx(ctx, q, sub.ID, current, now); err != nil {
				return err
			}
			if facts.CardLeft, err = retireUnfitCardsTx(ctx, q, sub.ID, mod, now); err != nil {
				return err
			}
			if !w.chargingEnabled() {
				// No card can be charged by this worker: the month is paid by link.
				facts.CardLeft = false
			}
		}
		step = DunningDecision(facts)
		if step.Kind == DunningRetry && step.At.After(now) {
			// A refusal with a retry ahead: the buyer hears once per refused
			// attempt (spec 73 §7 sub_payment_failed).
			if refused, ok := lastRefusal(current); ok {
				queuePaymentFailedLetterTx(ctx, tx, sub, refused, step.At)
			}
		}
		switch step.Kind {
		case DunningUnpaid:
			acted = true
			return endCycleUnpaidTx(ctx, tx, sub, cycle, step.Reason)
		case DunningLink:
			if blockedNoCard {
				if _, err := SetCycleStateTx(ctx, tx, cycle, UnblockTarget(len(current) > 0), "", system); err != nil {
					return err
				}
				return nil
			}
		}
		// The month goes to the back of the list (a later retry, a link that
		// cannot be created yet), so it cannot starve newer months.
		return q.TouchShopSubscriptionCycle(ctx, cycle.ID)
	})
	if err != nil || acted {
		return err
	}
	switch step.Kind {
	case DunningRetry:
		if now.Before(step.At) || !w.chargingEnabled() {
			return nil
		}
		if charged[d.OrgID] >= w.o.PerOrgCharges {
			return nil
		}
		charged[d.OrgID]++
		outcome, err := w.chargeCycle(ctx, d)
		if err != nil {
			return err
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
		st.Retried++
	case DunningLink:
		return w.sendLink(ctx, d, step.Reason)
	}
	return nil
}

// sendLink opens the month's payment link through its one slot.
func (w *Sweeper) sendLink(ctx context.Context, d gen.ShopSubscriptionDue, reason string) error {
	if w.o.Service.o.Links == nil {
		w.o.Logger.Warn("shop subscription: a month should be paid by link but this worker cannot create payment pages",
			slog.String("cycle_id", d.CycleID.String()), slog.String("reason", reason))
		return nil
	}
	_, err := w.o.Service.StartCyclePayLink(ctx, PayLinkRequest{OrgID: d.OrgID, SubscriptionID: d.SubscriptionID,
		CycleID: d.CycleID, Actor: Actor{Type: ActorSystem}})
	if err == nil {
		return nil
	}
	e, ok := AsError(err)
	switch {
	case ok && e.Code == ErrCycleBlocked.Code:
		return nil // the cycle was blocked with its reason (goods, address...)
	case ok && e.Code == ErrPaymentPageUnavailable.Code:
		return nil // the slot is taken; the page is asked for again later
	case ok && e.Code == ErrPaymentNotSupported.Code:
		// The shop takes no payments that can carry a subscription: an
		// operator must fix the configuration.
		_, berr := w.blockDueCycle(ctx, d, BlockMerchantConfig)
		return berr
	}
	return err
}

// applyDeclinedCardTx makes the card of the month's LAST refused charge
// invalid when the provider said the card is dead (spec 73 §3.3), and tells
// whether that was the new (pending) card while the old active card is still
// there to retry with. Repeating it changes nothing.
func applyDeclinedCardTx(ctx context.Context, q *gen.Queries, subscriptionID uuid.UUID, attempts []gen.ShopSubscriptionChargeRow, now time.Time) (bool, error) {
	var last *gen.ShopSubscriptionChargeRow
	for i := range attempts {
		if attempts[i].State != ChargeCancelledUnsent {
			last = &attempts[i]
		}
	}
	if last == nil || !failedTokenState(*last) || !last.CardInvalid || last.CardID == nil {
		return false, nil
	}
	dead := *last.CardID
	if _, err := invalidateCardTx(ctx, q, subscriptionID, dead, CardInvalidDeclined, Actor{Type: ActorSystem}); err != nil {
		return false, err
	}
	// The dead card was the new one exactly when an active card other than it
	// is left (a dead active card leaves none: there is one active at most).
	// A refusal of that old card is then the newest attempt, so it is tried
	// once.
	active, err := q.GetShopSubscriptionCardInStateForUpdate(ctx, subscriptionID, CardActive)
	if isNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return active.ID != dead && CardUsable(active, now), nil
}

// endCycleUnpaidTx closes a month that was not paid (spec 73 §3.4, §3.8): the
// cycle is unpaid; a subscription whose first month this was ends; a month
// that stood blocked for missing goods leaves the subscription active (the
// buyer is not at fault); otherwise the subscription is paused (unpaid) and
// its other open months are cancelled. Only when the outcome rule holds for
// the current lifecycle; the caller holds the subscription and the cycle.
func endCycleUnpaidTx(ctx context.Context, tx pgx.Tx, sub gen.ShopSubscriptionRow, cycle gen.ShopSubscriptionCycleRow, reason string) error {
	q := gen.New(tx)
	system := Actor{Type: ActorSystem}
	// A month money arrived for (paid late, refunded before confirmed) is
	// the operator's: never unpaid, never a pause (S5 review).
	if paid, err := q.ShopSubscriptionCycleHasPaidCharge(ctx, cycle.ID); err != nil {
		return err
	} else if paid {
		return cycleToReviewTx(ctx, tx, cycle, system)
	}
	blockReason := ""
	if cycle.State == CycleBlocked && cycle.BlockReason != nil {
		blockReason = *cycle.BlockReason
	}
	if _, err := SetCycleStateTx(ctx, tx, cycle, CycleUnpaid, "", system); err != nil {
		return err
	}
	if err := Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventDunning, Actor: system, Data: map[string]any{
		"cycle_id": cycle.ID.String(), "cycle_no": cycle.CycleNo, "step": DunningUnpaid, "reason": reason,
		"block_reason": blockReason,
	}}); err != nil {
		return err
	}
	switch {
	case sub.Status == StatusPendingPayment:
		_, err := TransitionTx(ctx, tx, sub, StatusChange{To: StatusEnded, Actor: system, Reason: reason})
		return err
	case UnpaidAfterBlockKeepsActive(blockReason):
		// Out of stock: the subscription goes on with its next month.
		_, err := scheduleAfterPaymentTx(ctx, tx, sub)
		return err
	case sub.Status != StatusActive && sub.Status != StatusPastDue:
		return nil
	}
	var err error
	if sub.Status == StatusActive {
		if sub, err = TransitionTx(ctx, tx, sub, StatusChange{To: StatusPastDue, Actor: system}); err != nil {
			return err
		}
	}
	if _, err = TransitionTx(ctx, tx, sub, StatusChange{To: StatusPaused, Actor: system, Reason: "unpaid"}); err != nil {
		return err
	}
	return cancelOpenCyclesTx(ctx, tx, sub.ID, cycle.ID, system)
}

// cancelOpenCyclesTx cancels the months of a stopped subscription that have
// no attempt (scheduled, skipped, dunning, blocked), except one; the skip
// rows stay, so the year's allowance is unchanged (spec 73 §6.2).
func cancelOpenCyclesTx(ctx context.Context, tx pgx.Tx, subscriptionID, except uuid.UUID, actor Actor) error {
	q := gen.New(tx)
	cycles, err := q.ListShopSubscriptionCycles(ctx, subscriptionID)
	if err != nil {
		return err
	}
	for _, c := range cycles {
		if c.ID == except {
			continue
		}
		switch c.State {
		case CycleScheduled, CycleSkipped, CycleDunning, CycleBlocked:
		default:
			continue
		}
		locked, err := q.GetShopSubscriptionCycleForUpdate(ctx, c.ID, subscriptionID)
		if err != nil {
			return err
		}
		if !CycleTransitionAllowed(locked.State, CycleCancelled, "") {
			continue
		}
		if _, err := SetCycleStateTx(ctx, tx, locked, CycleCancelled, "", actor); err != nil {
			return err
		}
	}
	return nil
}
