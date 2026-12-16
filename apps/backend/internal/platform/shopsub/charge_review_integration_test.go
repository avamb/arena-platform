//go:build integration

package shopsub

// S4 review fixes of spec 73: a closed attempt read back as refunded, one
// charge per subscription per pass, a stale prepared attempt whose card is
// no longer usable, an attempt arena itself did not send, and the
// operator's "count as not charged".

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay/allpaytest"
)

// TestShopSub_ClosedAttemptRefunded34NeverCreditable: a declined attempt
// later read back as paid-and-refunded (AllPay 3/4) becomes
// refunded_before_confirm, never late_success, so the operator cannot count
// it for its cycle.
func TestShopSub_ClosedAttemptRefunded34NeverCreditable(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	c.stub.Enqueue("getpayment", allpaytest.Decline(20004, "ask for another card"))
	c.dispatch(ref)
	if c.charge(ref).State != ChargeDeclined {
		t.Fatalf("decline: %s", c.charge(ref).State)
	}
	c.exec(`UPDATE shop_subscription_charges SET next_check_at = now() - interval '1 second' WHERE id = $1`, ref.ChargeID)
	c.stub.Enqueue("paymentstatus", allpaytest.Status(ref.ChargeID.String(), 3, major(c.orderOf(ref.ChargeID).Total), allpaytest.StatusOptions{TestMode: "1"}))
	c.reconcile(ref)
	if c.charge(ref).State != ChargeRefundedBeforeConfirm {
		t.Fatalf("closed attempt read back 3: %s", c.charge(ref).State)
	}
	if _, err := c.svc.ResolveLateCharge(context.Background(), ResolveLateChargeRequest{
		OrgID: c.org, ChargeID: ref.ChargeID, Decision: LateCredit, Actor: Actor{Type: ActorOperator, ID: "op"},
	}); err == nil {
		t.Fatal("a payment refunded by the provider was credited")
	}
	if got := c.cycle(cy.ID); got.CreditedChargeID != nil {
		t.Fatalf("cycle credited %+v", got)
	}
}

// TestShopSub_OnePassChargesOneCycleOldestFirst: after an outage two cycles
// of one subscription are due; one pass charges only the older one.
func TestShopSub_OnePassChargesOneCycleOldestFirst(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	older := c.dueCycle()
	newer := c.addCycle(c.sub, c.first, 2)
	c.exec(`UPDATE shop_subscription_cycles SET charge_at = now() - interval '30 minutes' WHERE id = $1`, newer.ID)
	c.exec(`UPDATE shop_subscription_cycles SET charge_at = now() - interval '2 hours' WHERE id = $1`, older.ID)
	if _, err := c.sweep.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if n := c.tokenCalls(); n > 1 {
		t.Fatalf("one pass sent %d card charges for one subscription", n)
	}
	count := func(cycleID uuid.UUID) int {
		var n int
		if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM shop_subscription_charges WHERE cycle_id = $1`, cycleID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count(older.ID) != 1 || count(newer.ID) != 0 {
		t.Fatalf("attempts: older %d newer %d", count(older.ID), count(newer.ID))
	}
}

// TestShopSub_StalePreparedWithUnusableCardIsClosed: a prepared attempt
// whose card configuration changed before step B is closed unsent, the cycle
// is blocked for a card, nothing is sent and the subscription stays active.
func TestShopSub_StalePreparedWithUnusableCardIsClosed(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	other := c.mod
	other.ConfigID = uuid.New()
	if _, err := c.sweep.dispatch(context.Background(), ref, other); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if c.tokenCalls() != 0 {
		t.Fatalf("token charges %d", c.tokenCalls())
	}
	got := c.cycle(cy.ID)
	if c.charge(ref).State != ChargeCancelledUnsent || got.State != CycleBlocked || got.BlockReason == nil || *got.BlockReason != BlockNoCard {
		t.Fatalf("attempt %s cycle %+v", c.charge(ref).State, got)
	}
	if pi := c.intent(ref); pi.State != "failed" {
		t.Fatalf("intent %s", pi.State)
	}
	if sub := c.subscription(c.sub.ID); sub.Status != StatusActive {
		t.Fatalf("subscription %s", sub.Status)
	}
}

// TestShopSub_NotSentByUsReturnsCycle: a charge arena did not send (its
// context ended before the call) closes the attempt unsent and puts the
// cycle back to be charged; the subscription never becomes past_due.
func TestShopSub_NotSentByUsReturnsCycle(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	p, ok, _, err := c.sweep.permitTx(context.Background(), ref, c.mod)
	if err != nil || !ok {
		t.Fatalf("permit: %v %v", ok, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.sweep.send(ctx, ref, c.mod, p); err != nil {
		t.Fatalf("send: %v", err)
	}
	if c.tokenCalls() != 0 {
		t.Fatalf("token charges %d", c.tokenCalls())
	}
	if c.charge(ref).State != ChargeCancelledUnsent || c.cycle(cy.ID).State != CycleScheduled {
		t.Fatalf("attempt %s cycle %s", c.charge(ref).State, c.cycle(cy.ID).State)
	}
	if sub := c.subscription(c.sub.ID); sub.Status != StatusActive {
		t.Fatalf("subscription %s", sub.Status)
	}
}

// TestShopSub_MarkChargeNotSent: an unknown attempt (error 6 not final) is
// counted as not charged only with a reason and only after the settle time;
// a second press is a no-op.
func TestShopSub_MarkChargeNotSent(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	c.stub.Enqueue("getpayment", allpaytest.HTTPFailure(502, "bad gateway"))
	c.dispatch(ref)
	if c.charge(ref).State != ChargeUnknown {
		t.Fatalf("attempt %s", c.charge(ref).State)
	}
	req := MarkChargeNotSentRequest{OrgID: c.org, ChargeID: ref.ChargeID, Actor: Actor{Type: ActorOperator, ID: "op"}, Reason: "provider support: no such order"}
	if err := c.svc.MarkChargeNotSent(context.Background(), req); err == nil {
		t.Fatal("marked before the settle time")
	}
	c.exec(`UPDATE shop_subscription_charges SET dispatched_at = now() - interval '1 hour' WHERE id = $1`, ref.ChargeID)
	if err := c.svc.MarkChargeNotSent(context.Background(), req); err != nil {
		t.Fatalf("mark: %v", err)
	}
	ch := c.charge(ref)
	if ch.State != ChargeNotSent || ch.WatchUntil == nil || c.cycle(cy.ID).State != CycleDunning || c.intent(ref).State != "failed" {
		t.Fatalf("attempt %+v cycle %s intent %s", ch, c.cycle(cy.ID).State, c.intent(ref).State)
	}
	if err := c.svc.MarkChargeNotSent(context.Background(), req); err != nil {
		t.Fatalf("second press: %v", err)
	}
	if n := c.countEvents(EventChargeResolved); n != 1 {
		t.Fatalf("journal rows %d", n)
	}
}
