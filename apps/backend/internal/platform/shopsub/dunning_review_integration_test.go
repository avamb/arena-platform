//go:build integration

package shopsub

// Stage S5 review fixes: money that arrived for a month stops its retries
// (1), a failed link of a stopped subscription cancels its month (2), a link
// payment parked for an operator is never closed by the sweep (3), and a
// resume's "pay now" reopens the month the stop left unpaid (6).

import (
	"context"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay/allpaytest"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// lateOn reads a late "paid" for a declined token attempt.
func (c *chargeEnv) lateOn(ref gen.ShopSubscriptionChargeRef) {
	c.t.Helper()
	c.exec(`UPDATE shop_subscription_charges SET next_check_at = now() - interval '1 second' WHERE id = $1`, ref.ChargeID)
	c.paidStatus(ref, "1")
	c.reconcile(ref)
	if c.charge(ref).State != ChargeLateSuccess {
		c.t.Fatalf("late payment: %s", c.charge(ref).State)
	}
}

func (c *chargeEnv) linksToClose(chargeID gen.ShopSubscriptionChargeRef) bool {
	c.t.Helper()
	refs, err := gen.New(c.pool).ListShopSubscriptionLinksToClose(context.Background(), 10000, LinkHoldExtra)
	if err != nil {
		c.t.Fatal(err)
	}
	for _, r := range refs {
		if r.ChargeID == chargeID.ChargeID {
			return true
		}
	}
	return false
}

// TestShopSub_LateSuccessStopsDunning: once money arrived late for a month,
// the retry step never charges, links, unpays or pauses it, however old it
// is; the month waits in review.
func TestShopSub_LateSuccessStopsDunning(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	ref, cy := c.declined(allpaytest.Decline(20001, "temporary error"))
	c.lateOn(ref)
	// Whatever moved the month back to dunning, a month old enough to be
	// unpaid.
	c.exec(`UPDATE shop_subscription_cycles SET state = 'dunning', charge_at = now() - interval '20 days' WHERE id = $1`, cy.ID)
	// Listed, so it cannot stick in dunning: the step sends it to review.
	if !c.listed(cy.ID) {
		t.Fatal("a month with a late payment stuck in dunning is not listed")
	}
	c.dunning(c.sub.ID, cy)
	if c.cycle(cy.ID).State != CycleReview || len(c.attempts(cy.ID)) != 1 || c.tokenCalls() != 1 || c.linkPages() != 1 {
		t.Fatalf("cycle %s attempts %d charges %d pages %d", c.cycle(cy.ID).State, len(c.attempts(cy.ID)), c.tokenCalls(), c.linkPages())
	}
	if sub := c.subscription(c.sub.ID); sub.Status == StatusPaused {
		t.Fatal("a month that was paid late paused the subscription")
	}
}

// TestShopSub_LinkClosedWithLateMoneyGoesToReview: the month's link closes
// unpaid while an earlier attempt of the month was paid late: the month goes
// to review, not back to dunning.
func TestShopSub_LinkClosedWithLateMoneyGoesToReview(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	_, cy := c.declined(allpaytest.Decline(20004, "ask for another card"))
	first := c.attempts(cy.ID)[0]
	tokenRef := gen.ShopSubscriptionChargeRef{ChargeID: first.ID, CycleID: cy.ID, SubscriptionID: c.sub.ID, OrgID: c.org,
		PaymentIntentID: first.PaymentIntentID, ShopOrderID: first.ShopOrderID, Kind: ChargeToken}
	c.dunning(c.sub.ID, cy)
	at := c.attempts(cy.ID)
	if len(at) != 2 || at[1].State != ChargeLinkOpen {
		t.Fatalf("no link: %+v", at)
	}
	link := gen.ShopSubscriptionChargeRef{ChargeID: at[1].ID, CycleID: cy.ID, SubscriptionID: c.sub.ID, OrgID: c.org,
		PaymentIntentID: at[1].PaymentIntentID, ShopOrderID: at[1].ShopOrderID, Kind: ChargeLink}
	c.lateOn(tokenRef)
	if c.cycle(cy.ID).State != CycleLinkOpen {
		t.Fatalf("the live link's month moved: %s", c.cycle(cy.ID).State)
	}
	c.exec(`UPDATE shop_orders SET expires_at = now() WHERE id = $1`, link.ShopOrderID)
	if closed, err := c.sweep.closeLink(context.Background(), link); err != nil || !closed {
		t.Fatalf("close: %v %v", closed, err)
	}
	if c.cycle(cy.ID).State != CycleReview {
		t.Fatalf("cycle %s", c.cycle(cy.ID).State)
	}
	c.dunning(c.sub.ID, cy)
	if len(c.attempts(cy.ID)) != 2 || c.subscription(c.sub.ID).Status == StatusPaused {
		t.Fatalf("attempts %d status %s", len(c.attempts(cy.ID)), c.subscription(c.sub.ID).Status)
	}
}

// TestShopSub_LinkFailedAfterStopCancelsCycle: the provider reports a link
// failed after the subscription was cancelled: the attempt closes, its goods
// go back on sale and the month is cancelled, like a token attempt's.
func TestShopSub_LinkFailedAfterStopCancelsCycle(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	ref, cy := c.openLinkOf()
	if _, err := c.svc.Cancel(context.Background(), CancelRequest{OrgID: c.org, SubscriptionID: c.sub.ID,
		Actor: Actor{Type: ActorBuyer}, Channel: CancelBuyerPage}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	c.pay(ref.ChargeID, "failed")
	if ch := c.charge(ref); ch.State != ChargeLinkClosed {
		t.Fatalf("attempt %s", ch.State)
	}
	if c.cycle(cy.ID).State != CycleCancelled || c.held(c.a) != 0 {
		t.Fatalf("cycle %s held %d", c.cycle(cy.ID).State, c.held(c.a))
	}
}

// TestShopSub_ParkedLinkNotClosedBySweep: a link payment parked for an
// operator (manual_review) is never closed or polled by the sweep, not when
// its page's time is over and not after a cancellation.
func TestShopSub_ParkedLinkNotClosedBySweep(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	ref, cy := c.openLinkOf()
	c.pay(ref.ChargeID, "manual_review")
	if c.cycle(cy.ID).State != CycleReview {
		t.Fatalf("cycle %s", c.cycle(cy.ID).State)
	}
	c.exec(`UPDATE shop_orders SET expires_at = now() WHERE id = $1`, ref.ShopOrderID)
	if c.linksToClose(ref) {
		t.Fatal("a parked link payment is listed to close")
	}
	if _, err := c.svc.Cancel(context.Background(), CancelRequest{OrgID: c.org, SubscriptionID: c.sub.ID,
		Actor: Actor{Type: ActorBuyer}, Channel: CancelBuyerPage}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if c.linksToClose(ref) || c.stub.Count("cancelpayment") != 0 {
		t.Fatalf("a parked link payment is closed after the cancellation (%d calls)", c.stub.Count("cancelpayment"))
	}
	if c.cycle(cy.ID).State != CycleReview {
		t.Fatalf("cycle %s", c.cycle(cy.ID).State)
	}
}

// TestShopSub_ResumePayNowReopensUnpaidMonth: the month the retry rules left
// unpaid (and the subscription paused) is the month "pay now" charges again:
// the same cycle is reopened, no second cycle of the month is created.
func TestShopSub_ResumePayNowReopensUnpaidMonth(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	loc, err := LoadLocation(c.plan.Timezone)
	if err != nil {
		t.Fatal(err)
	}
	cy := c.dueCycle()
	thisMonth := PeriodMonthOf(time.Now(), loc)
	c.exec(`UPDATE shop_subscription_cycles SET period_month = (period_month - interval '1 month')::date WHERE id = $1`, c.first.ID)
	c.exec(`UPDATE shop_subscription_cycles SET period_month = $2 WHERE id = $1`, cy.ID, thisMonth)
	ref := c.prepare(cy)
	c.stub.Enqueue("getpayment", allpaytest.Decline(20004, "ask for another card"))
	c.dispatch(ref)
	c.dunning(c.sub.ID, cy) // the link
	at := c.attempts(cy.ID)
	link := gen.ShopSubscriptionChargeRef{ChargeID: at[1].ID, CycleID: cy.ID, SubscriptionID: c.sub.ID, OrgID: c.org,
		PaymentIntentID: at[1].PaymentIntentID, ShopOrderID: at[1].ShopOrderID, Kind: ChargeLink}
	c.exec(`UPDATE shop_orders SET expires_at = now() WHERE id = $1`, link.ShopOrderID)
	if closed, err := c.sweep.closeLink(context.Background(), link); err != nil || !closed {
		t.Fatalf("close: %v %v", closed, err)
	}
	c.dunning(c.sub.ID, cy) // link sent and closed: unpaid, paused
	if c.cycle(cy.ID).State != CycleUnpaid || c.subscription(c.sub.ID).Status != StatusPaused {
		t.Fatalf("cycle %s subscription %s", c.cycle(cy.ID).State, c.subscription(c.sub.ID).Status)
	}
	res, err := c.svc.Resume(context.Background(), ResumeRequest{OrgID: c.org, SubscriptionID: c.sub.ID, Actor: Actor{Type: ActorBuyer},
		Consent:         Consent{At: time.Now(), TermsVersion: c.plan.TermsVersion, TextSHA256: RequestFingerprint("again")},
		AgeConfirmedMin: 18, PaymentChoice: PayWithLink, PayNow: true})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if res.PageURL == "" {
		t.Fatal("pay now opened no page")
	}
	got := c.cycle(cy.ID)
	if got.State != CycleLinkOpen || time.Since(got.ChargeAt) > time.Minute {
		t.Fatalf("the unpaid month was not reopened: %+v", got)
	}
	var n int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM shop_subscription_cycles
		WHERE subscription_id = $1 AND period_month = $2`, c.sub.ID, thisMonth).Scan(&n); err != nil || n != 1 {
		t.Fatalf("cycles of the month %d %v", n, err)
	}
	if at := c.attempts(cy.ID); len(at) != 3 || at[2].Kind != ChargeLink || at[2].State != ChargeLinkOpen {
		t.Fatalf("attempts %+v", at)
	}
}

// TestShopSub_FailedRetryWithLateMoneyGoesToReview: a retry of a month fails
// after an earlier attempt of the month was paid late: the month goes to
// review, not back to dunning (S5 delta review).
func TestShopSub_FailedRetryWithLateMoneyGoesToReview(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	first, cy := c.declined(allpaytest.Decline(20001, "temporary error"))
	retry := c.prepare(cy)
	c.lateOn(first)
	if c.cycle(cy.ID).State != CycleCharging {
		t.Fatalf("the live retry's month moved: %s", c.cycle(cy.ID).State)
	}
	c.stub.Enqueue("getpayment", allpaytest.Decline(20001, "temporary error"))
	c.dispatch(retry)
	if c.charge(retry).State != ChargeDeclined || c.cycle(cy.ID).State != CycleReview {
		t.Fatalf("retry %s cycle %s", c.charge(retry).State, c.cycle(cy.ID).State)
	}
	c.dunning(c.sub.ID, cy)
	if len(c.attempts(cy.ID)) != 2 || c.subscription(c.sub.ID).Status == StatusPaused {
		t.Fatalf("attempts %d status %s", len(c.attempts(cy.ID)), c.subscription(c.sub.ID).Status)
	}
}

// TestShopSub_RefundedLateMoneyDoesNotHoldMonth: late money the operator gave
// back no longer counts for its month: the month goes on by the usual rules
// (here a retry of the card) instead of waiting in review for ever.
func TestShopSub_RefundedLateMoneyDoesNotHoldMonth(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	ref, cy := c.declined(allpaytest.Decline(20001, "temporary error"))
	c.lateOn(ref)
	paid := func() bool {
		t.Helper()
		ok, err := gen.New(c.pool).ShopSubscriptionCycleHasPaidCharge(context.Background(), cy.ID)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !paid() {
		t.Fatal("late money that was not given back does not count")
	}
	if _, err := c.svc.ResolveLateCharge(context.Background(), ResolveLateChargeRequest{OrgID: c.org, ChargeID: ref.ChargeID,
		Decision: LateRefund, Actor: Actor{Type: ActorOperator, ID: "op"}, Reason: "late"}); err != nil {
		t.Fatalf("refund: %v", err)
	}
	if paid() {
		t.Fatal("refunded late money still counts for the month")
	}
	// The month is still open (as if the refund came before it closed).
	c.exec(`UPDATE shop_subscription_cycles SET state = 'dunning' WHERE id = $1`, cy.ID)
	if !c.listed(cy.ID) {
		t.Fatal("the month is not listed for the retry step")
	}
	c.dunning(c.sub.ID, cy)
	if got := c.cycle(cy.ID).State; got == CycleReview {
		t.Fatal("refunded late money sent the month to review")
	}
	if at := c.attempts(cy.ID); len(at) != 2 || at[1].Kind != ChargeToken || c.tokenCalls() != 2 {
		t.Fatalf("attempts %d charges %d", len(at), c.tokenCalls())
	}
}
