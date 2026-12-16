//go:build integration

package shopsub

// S4 review fixes of spec 73: a closed attempt read back as refunded, the
// acknowledgement of a refunded attempt, the read-back before a credit, the
// bound on unsent retries, one
// charge per subscription per pass, a stale prepared attempt whose card is
// no longer usable, an attempt arena itself did not send, and the
// operator's "count as not charged".

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay/allpaytest"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// TestShopSub_ClosedAttemptRefunded34KeepsCycle: a declined attempt later
// read back as paid-and-refunded (AllPay 3/4) stays declined (S4 delta
// review): it never takes the cycle's live slot, never moves the cycle and is
// never late_success, so the operator cannot count it for its cycle; its
// intent is parked with the refunded code and its watch stops.
func TestShopSub_ClosedAttemptRefunded34KeepsCycle(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	c.stub.Enqueue("getpayment", allpaytest.Decline(20004, "ask for another card"))
	c.dispatch(ref)
	if c.charge(ref).State != ChargeDeclined {
		t.Fatalf("decline: %s", c.charge(ref).State)
	}
	before := c.cycle(cy.ID).State
	c.exec(`UPDATE shop_subscription_charges SET next_check_at = now() - interval '1 second' WHERE id = $1`, ref.ChargeID)
	c.stub.Enqueue("paymentstatus", allpaytest.Status(ref.ChargeID.String(), 3, major(c.orderOf(ref.ChargeID).Total), allpaytest.StatusOptions{TestMode: "1"}))
	c.reconcile(ref)
	ch := c.charge(ref)
	if ch.State != ChargeDeclined || ch.NextCheckAt != nil {
		t.Fatalf("closed attempt read back 3: %s next %v", ch.State, ch.NextCheckAt)
	}
	if got := c.cycle(cy.ID).State; got != before {
		t.Fatalf("cycle moved %s -> %s", before, got)
	}
	if pi := c.intent(ref); pi.State != "manual_review" || pi.FailureCode == nil || *pi.FailureCode != FailureRefundedBeforeConfirm {
		t.Fatalf("intent %s %v", pi.State, pi.FailureCode)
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

// TestShopSub_AcknowledgeRefundedReleasesSlot: an OPEN attempt read back as
// 3/4 holds the cycle in review; the operator's acknowledgement releases the
// slot and the cycle is unpaid; a second press is a no-op; the subscription
// stays active.
func TestShopSub_AcknowledgeRefundedReleasesSlot(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	c.stub.Enqueue("paymentstatus", allpaytest.Status(ref.ChargeID.String(), 3, major(c.orderOf(ref.ChargeID).Total), allpaytest.StatusOptions{TestMode: "1"}))
	c.dispatch(ref)
	if c.charge(ref).State != ChargeRefundedBeforeConfirm || c.cycle(cy.ID).State != CycleReview {
		t.Fatalf("attempt %s cycle %s", c.charge(ref).State, c.cycle(cy.ID).State)
	}
	req := AcknowledgeRefundedRequest{OrgID: c.org, ChargeID: ref.ChargeID, Actor: Actor{Type: ActorOperator, ID: "op"}, Reason: "refund seen in the provider's report"}
	if err := c.svc.AcknowledgeRefundedCharge(context.Background(), AcknowledgeRefundedRequest{OrgID: c.org, ChargeID: ref.ChargeID}); err == nil {
		t.Fatal("acknowledged without a reason")
	}
	if err := c.svc.AcknowledgeRefundedCharge(context.Background(), req); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	if c.charge(ref).State != ChargeDeclined || c.cycle(cy.ID).State != CycleUnpaid || c.intent(ref).State != "manual_review" {
		t.Fatalf("attempt %s cycle %s intent %s", c.charge(ref).State, c.cycle(cy.ID).State, c.intent(ref).State)
	}
	if err := c.svc.AcknowledgeRefundedCharge(context.Background(), req); err != nil {
		t.Fatalf("second press: %v", err)
	}
	if sub := c.subscription(c.sub.ID); sub.Status != StatusActive {
		t.Fatalf("subscription %s", sub.Status)
	}
}

// TestShopSub_CreditReadsBackFirst: a late payment the provider now reports
// as refunded is never credited, and a failed read-back refuses the credit;
// the cycle keeps waiting in review.
func TestShopSub_CreditReadsBackFirst(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	ref, cy := c.latePaid()
	req := ResolveLateChargeRequest{OrgID: c.org, ChargeID: ref.ChargeID, Decision: LateCredit, Actor: Actor{Type: ActorOperator, ID: "op"}}
	// Status 4 (partly refunded) carries the refunded amount; without it the
	// adapter cannot read the answer and the credit is refused as a failed
	// read-back (checked below).
	c.stub.Enqueue("paymentstatus", allpaytest.Status(ref.ChargeID.String(), 4, major(c.orderOf(ref.ChargeID).Total),
		allpaytest.StatusOptions{TestMode: "1", Refunded: "1.00"}))
	if _, err := c.svc.ResolveLateCharge(context.Background(), req); !errors.Is(err, ErrCreditRefundedAtProvider) {
		t.Fatalf("refunded at the provider: %v", err)
	}
	c.stub.Enqueue("paymentstatus", allpaytest.HTTPFailure(502, "bad gateway"))
	if _, err := c.svc.ResolveLateCharge(context.Background(), req); !errors.Is(err, ErrCreditReadBackFailed) {
		t.Fatalf("read-back failed: %v", err)
	}
	if got := c.cycle(cy.ID); got.State != CycleReview || got.CreditedChargeID != nil {
		t.Fatalf("cycle %+v", got)
	}
}

// TestShopSub_NotSentRetriesAreBounded: an attempt arena did not send puts
// its cycle back, the next pass waits UnsentRetryDelay, and after
// MaxUnsentRetries the cycle is blocked for the merchant's configuration.
func TestShopSub_NotSentRetriesAreBounded(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	for i := 1; i <= MaxUnsentRetries; i++ {
		ref := c.prepare(c.cycle(cy.ID))
		p, ok, _, err := c.sweep.permitTx(context.Background(), ref, c.mod)
		if err != nil || !ok {
			t.Fatalf("permit %d: %v %v", i, ok, err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := c.sweep.send(ctx, ref, c.mod, p); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		if i == 1 {
			due, err := gen.New(c.pool).ListDueShopSubscriptionCycles(context.Background(), 1000, 100000)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range due {
				if d.CycleID == cy.ID {
					t.Fatal("the cycle is due again at once after an unsent attempt")
				}
			}
		}
	}
	got := c.cycle(cy.ID)
	if got.State != CycleBlocked || got.BlockReason == nil || *got.BlockReason != BlockMerchantConfig {
		t.Fatalf("cycle after %d unsent attempts %+v", MaxUnsentRetries, got)
	}
	if sub := c.subscription(c.sub.ID); sub.Status != StatusActive {
		t.Fatalf("subscription %s", sub.Status)
	}
	if c.tokenCalls() != 0 {
		t.Fatalf("token charges %d", c.tokenCalls())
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
