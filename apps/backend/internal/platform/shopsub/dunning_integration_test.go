//go:build integration

package shopsub

// Stage S5 of spec 73: refusals and retries, the payment link and its
// closing, cancellation, pause, resume, missing goods, the card rules and the
// removal of saved cards. The AllPay side is the allpaytest stub behind the
// real adapter (chargeEnv, charge_integration_test.go). Every step is driven
// for THIS fixture's rows only (dunningCycle, closeLink, blockedCycle,
// deleteCard), never a whole sweep over the shared database; the selections
// are only read to prove the rows are found.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay/allpaytest"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// dunning runs the retry step for one month of a subscription.
func (c *chargeEnv) dunning(subID uuid.UUID, cy gen.ShopSubscriptionCycleRow) {
	c.t.Helper()
	var st SweepStats
	if err := c.sweep.dunningCycle(context.Background(), gen.ShopSubscriptionDue{CycleID: cy.ID, SubscriptionID: subID, OrgID: c.org},
		&st, map[uuid.UUID]int32{}); err != nil {
		c.t.Fatalf("dunning: %v", err)
	}
}

// declined runs a due month's first charge into the given refusal.
func (c *chargeEnv) declined(answer allpaytest.Response) (gen.ShopSubscriptionChargeRef, gen.ShopSubscriptionCycleRow) {
	c.t.Helper()
	cy := c.dueCycle()
	ref := c.prepare(cy)
	c.stub.Enqueue("getpayment", answer)
	c.dispatch(ref)
	return ref, cy
}

// attempts reads a month's attempts in order.
func (c *chargeEnv) attempts(cycleID uuid.UUID) []gen.ShopSubscriptionChargeRow {
	c.t.Helper()
	rows, err := gen.New(c.pool).ListShopSubscriptionChargesOfCycle(context.Background(), cycleID)
	if err != nil {
		c.t.Fatal(err)
	}
	return rows
}

func (c *chargeEnv) cardState(id uuid.UUID) string {
	c.t.Helper()
	var s string
	if err := c.pool.QueryRow(context.Background(), `SELECT state FROM shop_subscription_cards WHERE id = $1`, id).Scan(&s); err != nil {
		c.t.Fatal(err)
	}
	return s
}

func (c *chargeEnv) activeCard(subID uuid.UUID) gen.ShopSubscriptionCardRow {
	c.t.Helper()
	var card gen.ShopSubscriptionCardRow
	if err := c.inTx(func(tx pgx.Tx) error {
		var err error
		card, err = gen.New(tx).GetShopSubscriptionCardInStateForUpdate(context.Background(), subID, CardActive)
		return err
	}); err != nil {
		c.t.Fatalf("active card: %v", err)
	}
	return card
}

// linkPages counts the payment pages the stub created (getpayment without a
// card token).
func (c *chargeEnv) linkPages() int {
	n := 0
	for _, r := range c.stub.Requests("getpayment") {
		if r.Str("allpay_token") == "" {
			n++
		}
	}
	return n
}

func (c *chargeEnv) listed(cycleID uuid.UUID) bool {
	c.t.Helper()
	work, err := gen.New(c.pool).ListShopSubscriptionDunningWork(context.Background(), 10000)
	if err != nil {
		c.t.Fatal(err)
	}
	for _, d := range work {
		if d.CycleID == cycleID {
			return true
		}
	}
	return false
}

// TestShopSub_DeclineActions: each kind of refusal of spec 73 §6.1 leads to
// its own next step.
func TestShopSub_DeclineActions(t *testing.T) {
	t.Run("technical refusal waits for its retry day, then charges the same card again", func(t *testing.T) {
		c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
		ref, cy := c.declined(allpaytest.Decline(20001, "temporary error"))
		if ch := c.charge(ref); ch.State != ChargeDeclined || ch.Retryable == nil || !*ch.Retryable {
			t.Fatalf("attempt %+v", ch)
		}
		if c.cycle(cy.ID).State != CycleDunning || c.subscription(c.sub.ID).Status != StatusPastDue {
			t.Fatalf("cycle %s subscription %s", c.cycle(cy.ID).State, c.subscription(c.sub.ID).Status)
		}
		if !c.listed(cy.ID) {
			t.Fatal("the month in dunning is not listed for the retry step")
		}
		c.dunning(c.sub.ID, cy)
		if n := len(c.attempts(cy.ID)); n != 1 || c.tokenCalls() != 1 || c.linkPages() != 1 {
			t.Fatalf("before the retry day: attempts %d, charges %d, pages %d", n, c.tokenCalls(), c.linkPages())
		}
		c.exec(`UPDATE shop_subscription_charges SET finished_at = now() - interval '3 days' WHERE id = $1`, ref.ChargeID)
		c.dunning(c.sub.ID, cy)
		at := c.attempts(cy.ID)
		if len(at) != 2 || at[1].Kind != ChargeToken || c.tokenCalls() != 2 || c.linkPages() != 1 {
			t.Fatalf("after the retry day: attempts %d, charges %d, pages %d", len(at), c.tokenCalls(), c.linkPages())
		}
	})
	t.Run("another card wanted sends one link", func(t *testing.T) {
		c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
		_, cy := c.declined(allpaytest.Decline(20004, "ask for another card"))
		c.dunning(c.sub.ID, cy)
		at := c.attempts(cy.ID)
		if len(at) != 2 || at[1].Kind != ChargeLink || at[1].State != ChargeLinkOpen || c.cycle(cy.ID).State != CycleLinkOpen {
			t.Fatalf("attempts %+v cycle %s", at, c.cycle(cy.ID).State)
		}
	})
	t.Run("a dead card becomes invalid and the month goes to a link", func(t *testing.T) {
		c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
		card := c.activeCard(c.sub.ID)
		ref, cy := c.declined(allpaytest.Decline(600, "card expired"))
		if !c.charge(ref).CardInvalid {
			t.Fatal("the refusal did not mark the card dead")
		}
		c.dunning(c.sub.ID, cy)
		if c.cardState(card.ID) != CardInvalid {
			t.Fatalf("card %s", c.cardState(card.ID))
		}
		at := c.attempts(cy.ID)
		if len(at) != 2 || at[1].Kind != ChargeLink || c.tokenCalls() != 1 {
			t.Fatalf("attempts %d charges %d", len(at), c.tokenCalls())
		}
	})
	t.Run("a merchant refusal blocks the month and sends nothing to the buyer", func(t *testing.T) {
		c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
		_, cy := c.declined(allpaytest.Decline(352, "merchant limit"))
		got := c.cycle(cy.ID)
		if got.State != CycleBlocked || got.BlockReason == nil || *got.BlockReason != BlockMerchantConfig {
			t.Fatalf("cycle %+v", got)
		}
		if c.listed(cy.ID) {
			t.Fatal("a month blocked by the merchant is listed for a link")
		}
		c.dunning(c.sub.ID, cy)
		if len(c.attempts(cy.ID)) != 1 || c.linkPages() != 1 {
			t.Fatalf("attempts %d pages %d", len(c.attempts(cy.ID)), c.linkPages())
		}
	})
}

// TestShopSub_LinkSingleSlot: a month has one payment link: the retry step,
// a manual "send link" and a second pass all get the same page; once its
// time is over the provider confirms the closing, the goods go back on sale
// and the month goes back to dunning.
func TestShopSub_LinkSingleSlot(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	_, cy := c.declined(allpaytest.Decline(20004, "ask for another card"))
	c.dunning(c.sub.ID, cy)
	pages := c.linkPages()
	link, err := c.svc.StartCyclePayLink(context.Background(), PayLinkRequest{OrgID: c.org, SubscriptionID: c.sub.ID, CycleID: cy.ID,
		Actor: Actor{Type: ActorOperator, ID: "op"}})
	if err != nil || link.URL == "" {
		t.Fatalf("manual link: %+v %v", link, err)
	}
	c.dunning(c.sub.ID, cy)
	at := c.attempts(cy.ID)
	if len(at) != 2 || at[1].ID != link.ChargeID || c.linkPages() != pages {
		t.Fatalf("attempts %d (link %s, got %s), pages %d -> %d", len(at), link.ChargeID, at[len(at)-1].ID, pages, c.linkPages())
	}
	if c.held(c.a) == 0 {
		t.Fatal("the open link holds no goods")
	}
	// The page's time is over.
	c.exec(`UPDATE shop_orders SET expires_at = now() WHERE id = $1`, at[1].ShopOrderID)
	refs, err := gen.New(c.pool).ListShopSubscriptionLinksToClose(context.Background(), 10000, LinkHoldExtra)
	if err != nil {
		t.Fatal(err)
	}
	var ref gen.ShopSubscriptionChargeRef
	for _, r := range refs {
		if r.ChargeID == link.ChargeID {
			ref = r
		}
	}
	if ref.ChargeID == uuid.Nil {
		t.Fatal("the expired link is not listed to close")
	}
	if closed, err := c.sweep.closeLink(context.Background(), ref); err != nil || !closed {
		t.Fatalf("close: %v %v", closed, err)
	}
	if c.stub.Count("cancelpayment") != 1 {
		t.Fatalf("cancelpayment calls %d", c.stub.Count("cancelpayment"))
	}
	if ch := c.attempts(cy.ID)[1]; ch.State != ChargeLinkClosed || c.held(c.a) != 0 || c.cycle(cy.ID).State != CycleDunning {
		t.Fatalf("attempt %s held %d cycle %s", ch.State, c.held(c.a), c.cycle(cy.ID).State)
	}
	if o := c.orderOf(link.ChargeID); o.Status != shop.StatusExpired {
		t.Fatalf("order %s", o.Status)
	}
	// One link per month: the card's refusal ("another card") allows no
	// retry, so the month is unpaid and the subscription paused — never a
	// second link.
	c.dunning(c.sub.ID, cy)
	if n := len(c.attempts(cy.ID)); n != 2 || c.linkPages() != pages {
		t.Fatalf("a second link was opened: attempts %d pages %d", n, c.linkPages())
	}
	if c.cycle(cy.ID).State != CycleUnpaid || c.subscription(c.sub.ID).Status != StatusPaused {
		t.Fatalf("cycle %s subscription %s", c.cycle(cy.ID).State, c.subscription(c.sub.ID).Status)
	}
}

// openLinkOf declines a due month and opens its link.
func (c *chargeEnv) openLinkOf() (gen.ShopSubscriptionChargeRef, gen.ShopSubscriptionCycleRow) {
	c.t.Helper()
	_, cy := c.declined(allpaytest.Decline(20004, "ask for another card"))
	c.dunning(c.sub.ID, cy)
	at := c.attempts(cy.ID)
	if len(at) != 2 || at[1].State != ChargeLinkOpen {
		c.t.Fatalf("no open link: %+v", at)
	}
	return gen.ShopSubscriptionChargeRef{ChargeID: at[1].ID, CycleID: cy.ID, SubscriptionID: c.sub.ID, OrgID: c.org,
		PaymentIntentID: at[1].PaymentIntentID, ShopOrderID: at[1].ShopOrderID, Kind: ChargeLink}, cy
}

// TestShopSub_CancelRevokesLinkSlotUntilConfirmed: a cancellation asks the
// open link to close; the month keeps its slot (no new link, no charge)
// until the provider confirms; then the order expires, the goods go back on
// sale and the month is cancelled.
func TestShopSub_CancelRevokesLinkSlotUntilConfirmed(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	ref, cy := c.openLinkOf()
	res, err := c.svc.Cancel(context.Background(), CancelRequest{OrgID: c.org, SubscriptionID: c.sub.ID,
		Actor: Actor{Type: ActorBuyer}, Channel: CancelBuyerPage})
	if err != nil || res.Revoking != 1 || res.Unsent != 0 || res.Subscription.Status != StatusCancelled {
		t.Fatalf("cancel: %+v %v", res, err)
	}
	if ch := c.charge(ref); ch.State != ChargeLinkRevoking || ch.RevokeRequestedAt == nil {
		t.Fatalf("attempt %+v", ch)
	}
	if c.cycle(cy.ID).State != CycleLinkOpen || c.held(c.a) == 0 {
		t.Fatalf("before the confirmation: cycle %s held %d", c.cycle(cy.ID).State, c.held(c.a))
	}
	if _, err := c.svc.StartCyclePayLink(context.Background(), PayLinkRequest{OrgID: c.org, SubscriptionID: c.sub.ID, CycleID: cy.ID}); err == nil {
		t.Fatal("a link was handed out while its closing is not confirmed")
	}
	if closed, err := c.sweep.closeLink(context.Background(), ref); err != nil || !closed {
		t.Fatalf("close: %v %v", closed, err)
	}
	if ch := c.charge(ref); ch.State != ChargeLinkClosed {
		t.Fatalf("attempt %s", ch.State)
	}
	if c.cycle(cy.ID).State != CycleCancelled || c.held(c.a) != 0 || c.orderOf(ref.ChargeID).Status != shop.StatusExpired {
		t.Fatalf("after the confirmation: cycle %s held %d order %s", c.cycle(cy.ID).State, c.held(c.a), c.orderOf(ref.ChargeID).Status)
	}
	if pi := c.intent(ref); pi.State != "failed" {
		t.Fatalf("intent %s", pi.State)
	}
}

// TestShopSub_Cancel27KeepsSlot: while the buyer is paying (AllPay error 27)
// the closing is asked again later and the slot stays taken; when AllPay then
// says the link was paid (error 15), the money goes to the operator — the
// subscription stays cancelled, nothing ships (spec 73 §5.5, §6.1 step 6).
func TestShopSub_Cancel27KeepsSlot(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	ref, cy := c.openLinkOf()
	if _, err := c.svc.Cancel(context.Background(), CancelRequest{OrgID: c.org, SubscriptionID: c.sub.ID,
		Actor: Actor{Type: ActorBuyer}, Channel: CancelBuyerPage}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	c.stub.Enqueue("cancelpayment", allpaytest.APIError(27, "payment in progress"))
	if closed, err := c.sweep.closeLink(context.Background(), ref); err != nil || closed {
		t.Fatalf("close while paying: %v %v", closed, err)
	}
	ch := c.charge(ref)
	if ch.State != ChargeLinkRevoking || ch.NextCheckAt == nil || !ch.NextCheckAt.After(time.Now()) {
		t.Fatalf("attempt %+v", ch)
	}
	live, err := c.inTxLive(cy.ID)
	if err != nil || live != ref.ChargeID {
		t.Fatalf("the slot is not kept: %v %v", live, err)
	}
	stockA := c.stock(c.a)
	c.stub.Enqueue("cancelpayment", allpaytest.APIError(15, "already paid"))
	c.stub.Enqueue("paymentstatus", allpaytest.Status(ref.ChargeID.String(), 1, major(c.orderOf(ref.ChargeID).Total), allpaytest.StatusOptions{TestMode: "1"}))
	if closed, err := c.sweep.closeLink(context.Background(), ref); err != nil || closed {
		t.Fatalf("close after the payment: %v %v", closed, err)
	}
	if ch := c.charge(ref); ch.State != ChargeLateSuccess || c.cycle(cy.ID).State != CycleReview {
		t.Fatalf("attempt %s cycle %s", ch.State, c.cycle(cy.ID).State)
	}
	if o := c.orderOf(ref.ChargeID); o.Status != shop.StatusManualReview || c.stock(c.a) != stockA {
		t.Fatalf("order %s stock %d (was %d)", o.Status, c.stock(c.a), stockA)
	}
	if sub := c.subscription(c.sub.ID); sub.Status != StatusCancelled {
		t.Fatalf("subscription %s", sub.Status)
	}
}

func (c *chargeEnv) inTxLive(cycleID uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := c.inTx(func(tx pgx.Tx) error {
		live, err := gen.New(tx).GetLiveShopSubscriptionChargeOfCycleForUpdate(context.Background(), cycleID)
		id = live.ID
		return err
	})
	return id, err
}

// TestShopSub_OperatorPause: an operator's pause withdraws a prepared charge
// before anything is sent, cancels the months ahead and moves the lifecycle;
// only an operator may pause, and only with a reason.
func TestShopSub_OperatorPause(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	later := c.addCycle(c.sub, c.first, 2)
	ctx := context.Background()
	if _, err := c.svc.Pause(ctx, PauseRequest{OrgID: c.org, SubscriptionID: c.sub.ID, Actor: Actor{Type: ActorBuyer}, Reason: "x"}); err == nil {
		t.Fatal("a buyer paused the subscription")
	}
	if _, err := c.svc.Pause(ctx, PauseRequest{OrgID: c.org, SubscriptionID: c.sub.ID, Actor: Actor{Type: ActorOperator, ID: "op"}}); err == nil {
		t.Fatal("a pause without a reason was accepted")
	}
	before := c.subscription(c.sub.ID)
	sub, err := c.svc.Pause(ctx, PauseRequest{OrgID: c.org, SubscriptionID: c.sub.ID, Actor: Actor{Type: ActorOperator, ID: "op"}, Reason: "buyer abroad"})
	if err != nil {
		t.Fatalf("pause: %v", err)
	}
	if sub.Status != StatusPaused || sub.PauseReason == nil || *sub.PauseReason != PauseOperator ||
		sub.LifecycleNo != before.LifecycleNo+1 || sub.NextChargeAt != nil {
		t.Fatalf("subscription %+v", sub)
	}
	if ch := c.charge(ref); ch.State != ChargeCancelledUnsent {
		t.Fatalf("attempt %s", ch.State)
	}
	if pi := c.intent(ref); pi.State != "failed" {
		t.Fatalf("intent %s", pi.State)
	}
	if c.orderOf(ref.ChargeID).Status != shop.StatusExpired || c.held(c.a) != 0 {
		t.Fatalf("order %s held %d", c.orderOf(ref.ChargeID).Status, c.held(c.a))
	}
	if c.cycle(cy.ID).State != CycleCancelled || c.cycle(later.ID).State != CycleCancelled {
		t.Fatalf("cycles %s %s", c.cycle(cy.ID).State, c.cycle(later.ID).State)
	}
	c.dispatch(ref)
	if c.tokenCalls() != 0 {
		t.Fatalf("a charge was sent after the pause (%d)", c.tokenCalls())
	}
}

// TestShopSub_ResumeNeedsCodeAgeCurrency: a resume is the buyer's (with the
// code) or an operator's; it needs the current terms, the plan's current
// minimum age and an unchanged currency; it clears the stop and starts a
// new lifecycle on a new anchor day.
func TestShopSub_ResumeNeedsCodeAgeCurrency(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	c.cancelSub(time.Now())
	ctx := context.Background()
	ok := ResumeRequest{OrgID: c.org, SubscriptionID: c.sub.ID, Actor: Actor{Type: ActorBuyer},
		Consent:         Consent{At: time.Now(), TermsVersion: c.plan.TermsVersion, TextSHA256: RequestFingerprint("again")},
		AgeConfirmedMin: 18, PaymentChoice: PayWithLink}
	refused := func(name string, req ResumeRequest, want string) {
		t.Helper()
		_, err := c.svc.Resume(ctx, req)
		if code(err) != want {
			t.Fatalf("%s: %v, want %s", name, err, want)
		}
	}
	sys := ok
	sys.Actor = Actor{Type: ActorSystem}
	refused("the system", sys, ErrTransitionRefused.Code)
	young := ok
	young.AgeConfirmedMin = 16
	refused("under age", young, ErrResumeAgeRequired.Code)
	old := ok
	old.Consent.TermsVersion = c.plan.TermsVersion + 1
	refused("other terms", old, ErrResumeConsentRequired.Code)
	payNow := ok
	payNow.Actor, payNow.PayNow = Actor{Type: ActorOperator, ID: "op"}, true
	refused("pay now by an operator", payNow, ErrResumePayNowBuyerOnly.Code)
	c.exec(`UPDATE shop_subscription_plans SET currency = 'USD' WHERE id = $1`, c.plan.ID)
	refused("another currency", ok, ErrResumeResubscribe.Code)
	c.exec(`UPDATE shop_subscription_plans SET currency = 'ILS' WHERE id = $1`, c.plan.ID)
	if sub := c.subscription(c.sub.ID); sub.Status != StatusCancelled {
		t.Fatalf("a refused resume changed the subscription: %s", sub.Status)
	}
	before := c.subscription(c.sub.ID)
	res, err := c.svc.Resume(ctx, ok)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	sub := c.subscription(c.sub.ID)
	loc, _ := LoadLocation(c.plan.Timezone)
	if sub.Status != StatusActive || sub.PaymentMode != PaymentLink || sub.LifecycleNo != before.LifecycleNo+1 ||
		sub.CancelNoticeAt != nil || sub.CancelChannel != nil || sub.NextChargeAt == nil ||
		int(sub.AnchorDay) != AnchorDayOf(time.Now(), loc) || res.Subscription.ID != sub.ID {
		t.Fatalf("subscription %+v", sub)
	}
}

// TestShopSub_OutOfStockSkipNotCounted: a month blocked for missing goods
// may be skipped by an operator without using the yearly allowance.
func TestShopSub_OutOfStockSkipNotCounted(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	c.exec(`UPDATE shop_variants SET stock = 0 WHERE id = $1`, c.a)
	outcome, err := c.sweep.chargeCycle(context.Background(), gen.ShopSubscriptionDue{CycleID: cy.ID, SubscriptionID: c.sub.ID, OrgID: c.org})
	if err != nil || outcome != "blocked" {
		t.Fatalf("charge without goods: %s %v", outcome, err)
	}
	got := c.cycle(cy.ID)
	if got.State != CycleBlocked || got.BlockReason == nil || *got.BlockReason != BlockOutOfStock || c.tokenCalls() != 0 {
		t.Fatalf("cycle %+v charges %d", got, c.tokenCalls())
	}
	var res SkipResult
	if err := c.inTx(func(tx pgx.Tx) error {
		var err error
		res, err = SkipTx(context.Background(), tx, SkipInput{OrgID: c.org, SubscriptionID: c.sub.ID, CycleID: cy.ID,
			Actor: Actor{Type: ActorOperator, ID: "op"}, Channel: "operator", Counted: false, Reason: "no stock this month"})
		return err
	}); err != nil {
		t.Fatalf("skip: %v", err)
	}
	if res.Cycle.State != CycleSkipped || res.Left != int(c.plan.MaxSkipsPerYear) {
		t.Fatalf("skip result %+v", res)
	}
	var counted bool
	if err := c.pool.QueryRow(context.Background(), `SELECT counted FROM shop_subscription_skips WHERE subscription_id = $1 AND period_month = $2`,
		c.sub.ID, cy.PeriodMonth).Scan(&counted); err != nil || counted {
		t.Fatalf("skip row counted=%v %v", counted, err)
	}
}

// TestShopSub_OutOfStockOnRetryDoesNotPause: a retry that finds the goods
// gone blocks the month without pausing the subscription; a block that
// stands a week makes the month unpaid and the subscription active again.
func TestShopSub_OutOfStockOnRetryDoesNotPause(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	ref, cy := c.declined(allpaytest.Decline(20001, "temporary error"))
	c.exec(`UPDATE shop_variants SET stock = 0 WHERE id = $1`, c.a)
	c.exec(`UPDATE shop_subscription_charges SET finished_at = now() - interval '3 days' WHERE id = $1`, ref.ChargeID)
	c.dunning(c.sub.ID, cy)
	got := c.cycle(cy.ID)
	if got.State != CycleBlocked || got.BlockReason == nil || *got.BlockReason != BlockOutOfStock || c.tokenCalls() != 1 {
		t.Fatalf("cycle %+v charges %d", got, c.tokenCalls())
	}
	if sub := c.subscription(c.sub.ID); sub.Status != StatusPastDue {
		t.Fatalf("subscription %s", sub.Status)
	}
	c.exec(`UPDATE shop_subscription_cycles SET charge_at = now() - interval '8 days' WHERE id = $1`, cy.ID)
	list, err := gen.New(c.pool).ListBlockedShopSubscriptionCycles(context.Background(), 10000, OutOfStockRetryEvery, BlockedMaxAge)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range list {
		found = found || d.CycleID == cy.ID
	}
	if !found {
		t.Fatal("the long-blocked month is not listed")
	}
	verdict, err := c.sweep.blockedCycle(context.Background(), gen.ShopSubscriptionDue{CycleID: cy.ID, SubscriptionID: c.sub.ID, OrgID: c.org})
	if err != nil || verdict != BlockedUnpaid {
		t.Fatalf("blocked step: %s %v", verdict, err)
	}
	if c.cycle(cy.ID).State != CycleUnpaid {
		t.Fatalf("cycle %s", c.cycle(cy.ID).State)
	}
	if sub := c.subscription(c.sub.ID); sub.Status != StatusActive || sub.NextChargeAt == nil {
		t.Fatalf("subscription %s next %v", sub.Status, sub.NextChargeAt)
	}
}

// TestShopSub_PendingCardInvalidFallsBackToOld: a new card the provider
// declares dead becomes invalid; the month is retried at once with the old
// active card, no link is sent.
func TestShopSub_PendingCardInvalidFallsBackToOld(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	old := c.activeCard(c.sub.ID)
	var pending gen.ShopSubscriptionCardRow
	if err := c.inTx(func(tx pgx.Tx) error {
		ctx := context.Background()
		if _, err := lockSubscription(ctx, gen.New(tx), c.sub.ID, c.org); err != nil {
			return err
		}
		var err error
		pending, _, err = SaveCardTx(ctx, tx, c.vault, SaveCardInput{OrgID: c.org, SubscriptionID: c.sub.ID, ConfigID: c.configID,
			Card: payments.SavedCard{Token: payments.CardToken("tok-new-" + c.suffix), Mask: "411111******1111", Brand: "Visa",
				ExpMMYY: "1239", TestMode: true, TestModeKnown: true},
			State: CardPending, Source: CardFromCapture, SourceOrderRef: uuid.NewString(), Actor: Actor{Type: ActorBuyer}})
		return err
	}); err != nil {
		t.Fatalf("pending card: %v", err)
	}
	cy := c.dueCycle()
	ref := c.prepare(cy)
	if ch := c.charge(ref); ch.CardID == nil || *ch.CardID != pending.ID {
		t.Fatalf("the new card was not charged first: %+v", ch)
	}
	c.stub.Enqueue("getpayment", allpaytest.Decline(600, "card expired"))
	c.dispatch(ref)
	c.dunning(c.sub.ID, cy)
	if c.cardState(pending.ID) != CardInvalid || c.cardState(old.ID) != CardActive {
		t.Fatalf("cards: new %s old %s", c.cardState(pending.ID), c.cardState(old.ID))
	}
	at := c.attempts(cy.ID)
	if len(at) != 2 || at[1].Kind != ChargeToken || at[1].CardID == nil || *at[1].CardID != old.ID {
		t.Fatalf("attempts %+v", at)
	}
	reqs := c.stub.Requests("getpayment")
	if last := reqs[len(reqs)-1]; last.Str("allpay_token") != "tok-"+c.suffix {
		t.Fatal("the retry did not charge the old card")
	}
	if c.linkPages() != 1 {
		t.Fatalf("a link was sent (%d pages)", c.linkPages())
	}
}

// TestShopSub_DeleteTokenSkipsSharedFingerprint: the saved cards of a
// cancelled subscription are removed token_keep_days later; the provider's
// token is deleted only when no other live card of the organization holds it.
func TestShopSub_DeleteTokenSkipsSharedFingerprint(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 4})
	ctx := context.Background()
	// A second subscription of the same buyer saves the SAME card.
	res, err := c.svc.Subscribe(ctx, SubscribeInput{Start: c.startInput("key2-"+uuid.NewString(), "second-"+c.suffix+"@example.com",
		[]ItemChoice{{c.a, 2}, {c.b, 1}})})
	if err != nil {
		t.Fatalf("second subscribe: %v", err)
	}
	c.pay(res.Link.ChargeID, "succeeded")
	c.stub.Enqueue("gettoken", allpaytest.Token(res.Link.ChargeID.String(), "tok-"+c.suffix, "465901******7049", "Visa", "1239", 1, 0))
	if err := c.captureJob(res.Subscription.ID); err != nil {
		t.Fatalf("second capture: %v", err)
	}
	second := res.Subscription.ID
	firstCard, secondCard := c.activeCard(c.sub.ID), c.activeCard(second)
	if firstCard.TokenFingerprint != secondCard.TokenFingerprint {
		t.Fatal("the same token has two fingerprints")
	}
	cancelLongAgo := func(subID uuid.UUID) {
		t.Helper()
		if _, err := c.svc.Cancel(ctx, CancelRequest{OrgID: c.org, SubscriptionID: subID, Actor: Actor{Type: ActorBuyer},
			Channel: CancelBuyerPage}); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		c.exec(`UPDATE shop_subscriptions SET cancel_recorded_at = now() - interval '31 days' WHERE id = $1`, subID)
	}
	listed := func(cardID uuid.UUID) bool {
		refs, err := gen.New(c.pool).ListShopSubscriptionCardsToDelete(ctx, 10000)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range refs {
			if r.CardID == cardID {
				return true
			}
		}
		return false
	}
	if listed(firstCard.ID) {
		t.Fatal("a live subscription's card is listed for removal")
	}
	cancelLongAgo(c.sub.ID)
	if !listed(firstCard.ID) || listed(secondCard.ID) {
		t.Fatal("the removal list is wrong after the first cancellation")
	}
	if err := c.sweep.deleteCard(ctx, gen.ShopSubscriptionCardRef{CardID: firstCard.ID, SubscriptionID: c.sub.ID, OrgID: c.org}); err != nil {
		t.Fatalf("delete the first card: %v", err)
	}
	if c.cardState(firstCard.ID) != CardDeleted || c.stub.Count("deletetoken") != 0 {
		t.Fatalf("first card %s, deletetoken calls %d", c.cardState(firstCard.ID), c.stub.Count("deletetoken"))
	}
	var sealed string
	if err := c.pool.QueryRow(ctx, `SELECT token_sealed FROM shop_subscription_cards WHERE id = $1`, firstCard.ID).Scan(&sealed); err != nil || sealed != "" {
		t.Fatalf("arena's copy was kept: %d bytes, %v", len(sealed), err)
	}
	cancelLongAgo(second)
	if err := c.sweep.deleteCard(ctx, gen.ShopSubscriptionCardRef{CardID: secondCard.ID, SubscriptionID: second, OrgID: c.org}); err != nil {
		t.Fatalf("delete the second card: %v", err)
	}
	if c.cardState(secondCard.ID) != CardDeleted || c.stub.Count("deletetoken") != 1 {
		t.Fatalf("second card %s, deletetoken calls %d", c.cardState(secondCard.ID), c.stub.Count("deletetoken"))
	}
	if last, _ := c.stub.Last("deletetoken"); last.Str("allpay_token") != "tok-"+c.suffix {
		t.Fatal("another token was deleted")
	}
}
