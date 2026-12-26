//go:build integration

package shopsub

// Stage S4 of spec 73: the token attempt (steps A-Г), its outcomes, the stock
// held until the outcome is final and the operator's decision on a late
// payment. The AllPay side is the allpaytest stub behind the real adapter;
// the payment webhook's state machine is stood in for by chargeApplier,
// which moves the payment intent the way hcheckout does for these cases and
// hands the attempt to ApplyLinkPaymentTx exactly as the webhook does.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay/allpaytest"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// chargeModules is the organization's card module (the stub's adapter).
type chargeModules struct{ m TokenModule }

func (c chargeModules) TokenModule(_ context.Context, _, configID uuid.UUID) (TokenModule, error) {
	if configID != c.m.ConfigID {
		return TokenModule{}, fmt.Errorf("%w: another configuration", ErrNoTokenModule)
	}
	return c.m, nil
}

func (c chargeModules) CurrentTokenModule(context.Context, uuid.UUID) (TokenModule, error) {
	return c.m, nil
}

func (c chargeModules) IssuedLinkModule(context.Context, uuid.UUID, uuid.UUID) (TokenModule, error) {
	return c.m, nil
}

// chargeApplier moves the payment intent like the webhook's state machine
// for the cases these tests drive (a terminal intent ignores the event, a
// paid event of a failed intent parks it as paid after failure, one row per
// (provider id, event type)), then hands the attempt over.
type chargeApplier struct{ e *payEnv }

func (a chargeApplier) ApplyChargeEventTx(ctx context.Context, tx pgx.Tx, orgID, configID uuid.UUID, ev payments.NormalizedEvent) (bool, error) {
	q := gen.New(tx)
	pi, err := q.GetPaymentIntentByProviderID(ctx, ev.ProviderPaymentID)
	if err != nil {
		return false, err
	}
	if pi.OrgID != orgID {
		return false, nil
	}
	target := map[payments.EventKind]string{
		payments.EventPaymentSucceeded:    "succeeded",
		payments.EventPaymentFailed:       "failed",
		payments.EventPaymentManualReview: "manual_review",
	}[ev.Kind]
	var code *string
	if ev.FailureCode != "" {
		c := ev.FailureCode
		code = &c
	}
	switch {
	case pi.State == "failed" && target == "succeeded":
		target = "manual_review"
		c := "paid_after_failure"
		code = &c
	case pi.State == "succeeded" || pi.State == "failed":
		return false, nil
	case pi.State == "manual_review" && pi.FailureCode != nil && *pi.FailureCode == "paid_after_failure":
		return false, nil
	}
	if _, err := q.InsertPaymentIntentEvent(ctx, pi.ID, ev.ProviderPaymentID, ev.Type, nil, &target); errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	updated, err := q.UpdatePaymentIntentState(ctx, pi.ID, target, nil, nil, code, nil, nil, nil)
	if err != nil {
		return false, err
	}
	handled, err := ApplyLinkPaymentTx(ctx, tx, a.e.shop, updated, &configID, map[string]any{"event_type": ev.Type})
	if err == nil && !handled {
		return false, errors.New("the attempt's payment was not handed to the subscription")
	}
	return err == nil, err
}

// chargeEnv is an active token-mode subscription with a saved card whose
// plan zone puts "now" at local noon (inside the charging hours).
type chargeEnv struct {
	*payEnv
	sub   gen.ShopSubscriptionRow
	first gen.ShopSubscriptionCycleRow
	mod   TokenModule
	sweep *Sweeper
}

// noonZone is a fixed zone in which now is between 12:00 and 13:00.
func noonZone(now time.Time) string {
	off := 12 - now.UTC().Hour()
	switch {
	case off == 0:
		return "Etc/GMT"
	case off > 0:
		return fmt.Sprintf("Etc/GMT-%d", off)
	}
	return fmt.Sprintf("Etc/GMT+%d", -off)
}

func newChargeEnv(t *testing.T, st stocks) *chargeEnv {
	t.Helper()
	e := newPayEnv(t, st)
	ctx := context.Background()
	// Runs before the payment cleanup (LIFO): refunds name the intents.
	t.Cleanup(func() {
		if _, err := e.pool.Exec(ctx, `DELETE FROM refunds WHERE org_id = $1`, e.org); err != nil {
			t.Logf("refund cleanup: %v", err)
		}
	})
	zone := noonZone(time.Now())
	e.exec(`UPDATE shop_subscription_plans SET timezone = $2 WHERE id = $1`, e.plan.ID, zone)
	e.plan.Timezone = zone

	res, err := e.svc.Subscribe(ctx, e.subscribeInput("key-"+uuid.NewString()))
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	e.pay(res.Link.ChargeID, "succeeded")
	e.stub.Enqueue("gettoken", allpaytest.Token(res.Link.ChargeID.String(), "tok-"+e.suffix, "465901******7049", "Visa", "1239", 1, 0))
	if err := e.captureJob(res.Subscription.ID); err != nil {
		t.Fatalf("capture_card: %v", err)
	}
	c := &chargeEnv{payEnv: e, sub: e.subscription(res.Subscription.ID), first: res.Cycle,
		mod: TokenModule{Charger: e.adapter, ConfigID: e.configID, Live: false}}
	if c.sub.Status != StatusActive || c.sub.PaymentMode != PaymentToken {
		t.Fatalf("fixture subscription %+v", c.sub)
	}
	// A credit reads the late payment back first (S4 delta review).
	e.svc.o.Modules = chargeModules{m: c.mod}
	c.sweep = NewSweeper(SweepOptions{Service: e.svc, Modules: chargeModules{m: c.mod}, Events: chargeApplier{e: e},
		DeclineAction: allpay.DeclineAction})
	return c
}

// dueCycle is cycle 2, due an hour ago.
func (c *chargeEnv) dueCycle() gen.ShopSubscriptionCycleRow {
	c.t.Helper()
	cy := c.addCycle(c.sub, c.first, 1)
	c.exec(`UPDATE shop_subscription_cycles SET charge_at = now() - interval '1 hour' WHERE id = $1`, cy.ID)
	return cy
}

// prepare is step A for a cycle.
func (c *chargeEnv) prepare(cy gen.ShopSubscriptionCycleRow) gen.ShopSubscriptionChargeRef {
	c.t.Helper()
	ctx := context.Background()
	var prep preparedCharge
	if err := c.svc.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		prep, err = c.svc.prepareChargeTx(ctx, tx, gen.ShopSubscriptionDue{CycleID: cy.ID, SubscriptionID: c.sub.ID, OrgID: c.org}, c.mod, time.Now())
		return err
	}); err != nil {
		c.t.Fatalf("prepare: %v", err)
	}
	if prep.charge.ID == uuid.Nil {
		c.t.Fatalf("nothing prepared: skipped %q blocked %+v", prep.skipped, prep.blocked)
	}
	return gen.ShopSubscriptionChargeRef{ChargeID: prep.charge.ID, CycleID: cy.ID, SubscriptionID: c.sub.ID, OrgID: c.org,
		PaymentIntentID: prep.charge.PaymentIntentID, ShopOrderID: prep.charge.ShopOrderID, Kind: ChargeToken}
}

func (c *chargeEnv) charge(ref gen.ShopSubscriptionChargeRef) gen.ShopSubscriptionChargeRow {
	c.t.Helper()
	ch, err := gen.New(c.pool).GetShopSubscriptionCharge(context.Background(), ref.ChargeID, ref.CycleID)
	if err != nil {
		c.t.Fatal(err)
	}
	return ch
}

func (c *chargeEnv) cycle(id uuid.UUID) gen.ShopSubscriptionCycleRow {
	c.t.Helper()
	cy, err := gen.New(c.pool).GetShopSubscriptionCycle(context.Background(), id, c.sub.ID)
	if err != nil {
		c.t.Fatal(err)
	}
	return cy
}

func (c *chargeEnv) intent(ref gen.ShopSubscriptionChargeRef) gen.PaymentIntentRow {
	c.t.Helper()
	pi, err := gen.New(c.pool).GetPaymentIntentByID(context.Background(), ref.PaymentIntentID)
	if err != nil {
		c.t.Fatal(err)
	}
	return pi
}

// tokenCalls counts the card charges the stub received.
func (c *chargeEnv) tokenCalls() int {
	n := 0
	for _, r := range c.stub.Requests("getpayment") {
		if r.Str("allpay_token") != "" {
			n++
		}
	}
	return n
}

func major(minor int64) string { return fmt.Sprintf("%d.%02d", minor/100, minor%100) }

// paidStatus queues a paymentstatus "paid" answer for the attempt.
func (c *chargeEnv) paidStatus(ref gen.ShopSubscriptionChargeRef, testMode string) {
	o := c.orderOf(ref.ChargeID)
	c.stub.Enqueue("paymentstatus", allpaytest.Status(ref.ChargeID.String(), 1, major(o.Total), allpaytest.StatusOptions{TestMode: testMode}))
}

// webhookPaid is the provider's paid webhook of the attempt, without
// arena's own read-back (what the payment webhook route hands over).
func (c *chargeEnv) webhookPaid(ref gen.ShopSubscriptionChargeRef) error {
	ctx := context.Background()
	return c.inTx(func(tx pgx.Tx) error {
		q := gen.New(tx)
		pi, err := q.GetPaymentIntentByID(ctx, ref.PaymentIntentID)
		if err != nil {
			return err
		}
		if pi.State == "succeeded" || pi.State == "failed" {
			return nil // terminal: the webhook route acknowledges and ignores it
		}
		updated, err := q.UpdatePaymentIntentState(ctx, pi.ID, "succeeded", nil, nil, nil, nil, nil, nil)
		if err != nil {
			return err
		}
		_, err = ApplyLinkPaymentTx(ctx, tx, c.shop, updated, &c.configID, map[string]any{"event_type": "allpay.payment.paid"})
		return err
	})
}

func (c *chargeEnv) dispatch(ref gen.ShopSubscriptionChargeRef) {
	c.t.Helper()
	if _, err := c.sweep.dispatch(context.Background(), ref, c.mod); err != nil {
		c.t.Fatalf("dispatch: %v", err)
	}
}

func (c *chargeEnv) reconcile(ref gen.ShopSubscriptionChargeRef) {
	c.t.Helper()
	if err := c.sweep.reconcileCharge(context.Background(), ref); err != nil {
		c.t.Fatalf("reconcile: %v", err)
	}
}

func (c *chargeEnv) cancelSub(noticeAt time.Time) {
	c.t.Helper()
	c.transition(c.sub.ID, StatusChange{To: StatusCancelled, Actor: Actor{Type: ActorOperator, ID: "op"},
		CancelChannel: CancelOperatorPhone, CancelNoticeAt: noticeAt, CancelNote: "called"})
}

func (c *chargeEnv) countEvents(kind string) int {
	c.t.Helper()
	var n int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM shop_subscription_events WHERE subscription_id = $1 AND kind = $2`,
		c.sub.ID, kind).Scan(&n); err != nil {
		c.t.Fatal(err)
	}
	return n
}

// TestShopSub_SyncSuccessPlusWebhookOnce: the charge answers paid, arena
// reads it back and settles it (order paid, goods off the shelf, cycle paid,
// next charge date); the provider's webhook that follows changes nothing.
func TestShopSub_SyncSuccessPlusWebhookOnce(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	c.paidStatus(ref, "1")
	stockA := c.stock(c.a)
	c.dispatch(ref)
	if c.tokenCalls() != 1 {
		t.Fatalf("token charges %d", c.tokenCalls())
	}
	if ch := c.charge(ref); ch.State != ChargeSucceeded {
		t.Fatalf("attempt %s", ch.State)
	}
	got := c.cycle(cy.ID)
	if got.State != CyclePaid || got.CreditedChargeID == nil || *got.CreditedChargeID != ref.ChargeID {
		t.Fatalf("cycle %+v", got)
	}
	if o := c.orderOf(ref.ChargeID); o.Status != shop.StatusPaid {
		t.Fatalf("order %s", o.Status)
	}
	sub := c.subscription(c.sub.ID)
	loc, _ := LoadLocation(c.plan.Timezone)
	want := NextCycleChargeAt(cy.PeriodMonth, int(sub.AnchorDay), int(c.plan.ChargeHourLocal), loc)
	if sub.Status != StatusActive || sub.NextChargeAt == nil || !sub.NextChargeAt.Equal(want) {
		t.Fatalf("subscription %s next %v want %v", sub.Status, sub.NextChargeAt, want)
	}
	if err := c.webhookPaid(ref); err != nil {
		t.Fatalf("webhook after the settlement: %v", err)
	}
	if c.stock(c.a) != stockA-2 || c.countEvents(EventChargeSucceeded) != 2 { // the first payment and this one
		t.Fatalf("stock a %d (was %d), charge_succeeded %d", c.stock(c.a), stockA, c.countEvents(EventChargeSucceeded))
	}
}

// TestShopSub_WebhookBeforeSyncOnce: the provider's webhook arrives before
// arena read the charge back: it is refused (redelivered) and nothing moves;
// the read-back then settles the attempt once.
func TestShopSub_WebhookBeforeSyncOnce(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	if err := c.webhookPaid(ref); !errors.Is(err, ErrTokenChargeUnconfirmed) {
		t.Fatalf("early webhook: %v", err)
	}
	if pi := c.intent(ref); pi.State != "created" {
		t.Fatalf("the refused webhook moved the intent to %s", pi.State)
	}
	c.paidStatus(ref, "1")
	c.dispatch(ref)
	if err := c.webhookPaid(ref); err != nil {
		t.Fatalf("redelivered webhook: %v", err)
	}
	if ch := c.charge(ref); ch.State != ChargeSucceeded || c.cycle(cy.ID).State != CyclePaid || c.countEvents(EventChargeSucceeded) != 2 {
		t.Fatalf("attempt %s cycle %s settlements %d", ch.State, c.cycle(cy.ID).State, c.countEvents(EventChargeSucceeded))
	}
}

// TestShopSub_DispatchDeadlinePassedNoCall: when the permit's deadline has
// passed before the call, nothing is sent and the attempt is unknown.
func TestShopSub_DispatchDeadlinePassedNoCall(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	ref := c.prepare(c.dueCycle())
	c.sweep.o.Now = func() time.Time { return time.Now().Add(2 * DispatchWindow) }
	c.dispatch(ref)
	if c.tokenCalls() != 0 {
		t.Fatalf("a charge was sent after its deadline (%d)", c.tokenCalls())
	}
	if ch := c.charge(ref); ch.State != ChargeUnknown || ch.NextCheckAt == nil {
		t.Fatalf("attempt %+v", ch)
	}
}

// TestShopSub_CancelBeforeDispatchZeroCalls: a cancellation committed before
// step B means no permit and no call.
func TestShopSub_CancelBeforeDispatchZeroCalls(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	ref := c.prepare(c.dueCycle())
	c.cancelSub(time.Now())
	c.dispatch(ref)
	if c.tokenCalls() != 0 {
		t.Fatalf("token charges after the cancellation: %d", c.tokenCalls())
	}
	if ch := c.charge(ref); ch.State != ChargePrepared || ch.DispatchedAt != nil {
		t.Fatalf("attempt %+v", ch)
	}
}

// TestShopSub_CancelAfterDispatchAtMostOneCall: a cancellation committed
// after step B leaves at most the one permitted call; its payment ships (the
// permit came before the buyer's notice), the cycle is paid, and the
// subscription stays cancelled without a next date. A second run sends
// nothing.
func TestShopSub_CancelAfterDispatchAtMostOneCall(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	p, ok, _, err := c.sweep.permitTx(context.Background(), ref, c.mod)
	if err != nil || !ok {
		t.Fatalf("permit: %v %v", ok, err)
	}
	// The buyer's own press, dated by the stop under the subscription lock.
	// An operator notice of time.Now() would compare this host's clock with
	// the database's (dispatched_at) and fail whenever the two drift apart.
	if err := c.buyerCancel(context.Background()); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	c.paidStatus(ref, "1")
	if _, err := c.sweep.send(context.Background(), ref, c.mod, p); err != nil {
		t.Fatalf("send: %v", err)
	}
	c.dispatch(ref)
	if c.tokenCalls() != 1 {
		t.Fatalf("token charges %d", c.tokenCalls())
	}
	sub := c.subscription(c.sub.ID)
	if sub.Status != StatusCancelled || sub.NextChargeAt != nil || c.cycle(cy.ID).State != CyclePaid ||
		c.orderOf(ref.ChargeID).Status != shop.StatusPaid {
		t.Fatalf("subscription %s next %v cycle %s order %s", sub.Status, sub.NextChargeAt, c.cycle(cy.ID).State, c.orderOf(ref.ChargeID).Status)
	}
}

// TestShopSub_SuccessAfterCancelKeepsCancelled: a charge permitted AFTER the
// buyer's notice (the operator dated the call earlier) is a late payment:
// the order goes to review, nothing ships, the subscription stays cancelled.
func TestShopSub_SuccessAfterCancelKeepsCancelled(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	p, ok, _, err := c.sweep.permitTx(context.Background(), ref, c.mod)
	if err != nil || !ok {
		t.Fatalf("permit: %v %v", ok, err)
	}
	c.cancelSub(time.Now().Add(-time.Hour))
	stockA := c.stock(c.a)
	c.paidStatus(ref, "1")
	if _, err := c.sweep.send(context.Background(), ref, c.mod, p); err != nil {
		t.Fatalf("send: %v", err)
	}
	o := c.orderOf(ref.ChargeID)
	if o.Status != shop.StatusManualReview || o.ReviewReason == nil || *o.ReviewReason != shop.ReviewSubscriptionLateCharge || o.PaidAt == nil {
		t.Fatalf("order %+v", o)
	}
	if c.charge(ref).State != ChargeLateSuccess || c.cycle(cy.ID).State != CycleReview || c.stock(c.a) != stockA {
		t.Fatalf("attempt %s cycle %s stock %d", c.charge(ref).State, c.cycle(cy.ID).State, c.stock(c.a))
	}
	if sub := c.subscription(c.sub.ID); sub.Status != StatusCancelled {
		t.Fatalf("subscription %s", sub.Status)
	}
}

// TestShopSub_SuccessAfterResumeKeepsNewSchedule: a charge permitted before a
// cancel-and-resume pays its cycle; the resumed subscription keeps its new
// schedule.
func TestShopSub_SuccessAfterResumeKeepsNewSchedule(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	p, ok, _, err := c.sweep.permitTx(context.Background(), ref, c.mod)
	if err != nil || !ok {
		t.Fatalf("permit: %v %v", ok, err)
	}
	c.cancelSub(time.Now())
	next := time.Now().Add(40 * 24 * time.Hour).Truncate(time.Second)
	c.transition(c.sub.ID, StatusChange{To: StatusActive, Actor: Actor{Type: ActorOperator, ID: "op"}, NextChargeAt: &next})
	c.paidStatus(ref, "1")
	if _, err := c.sweep.send(context.Background(), ref, c.mod, p); err != nil {
		t.Fatalf("send: %v", err)
	}
	sub := c.subscription(c.sub.ID)
	if c.cycle(cy.ID).State != CyclePaid || sub.Status != StatusActive || sub.NextChargeAt == nil || !sub.NextChargeAt.Equal(next) {
		t.Fatalf("cycle %s subscription %s next %v want %v", c.cycle(cy.ID).State, sub.Status, sub.NextChargeAt, next)
	}
}

// TestShopSub_UnknownKeepsStockInCatalog: while a charge's outcome is
// unknown its order keeps the last units held past expires_at (the catalog's
// availability and every new order see them taken, the expiry sweep leaves
// the order alone); a decline gives them back.
func TestShopSub_UnknownKeepsStockInCatalog(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 4, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	c.stub.Enqueue("getpayment", allpaytest.HTTPFailure(502, "bad gateway"))
	c.dispatch(ref)
	if ch := c.charge(ref); ch.State != ChargeUnknown {
		t.Fatalf("attempt %s", ch.State)
	}
	c.exec(`UPDATE shop_orders SET expires_at = now() - interval '1 minute' WHERE id = $1`, ref.ShopOrderID)
	if err := c.inTx(func(tx pgx.Tx) error {
		_, err := gen.New(tx).ExpireShopOrders(context.Background(), 10000)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if o := c.orderOf(ref.ChargeID); o.Status != shop.StatusPendingPayment {
		t.Fatalf("the expiry sweep closed an order whose charge is unknown: %s", o.Status)
	}
	if c.stock(c.a) != 2 || c.held(c.a) != 2 {
		t.Fatalf("stock a %d held %d", c.stock(c.a), c.held(c.a))
	}
	// The last two units are not for sale to anyone else.
	other := c.start("other-"+c.suffix+"@example.com", []ItemChoice{{c.a, 2}, {c.b, 1}})
	if _, err := c.placeOrder(context.Background(), other.Subscription, other.Cycle, false); err == nil {
		t.Fatal("the held units were sold again")
	} else if b, ok := shop.AsSubscriptionBlocked(err); !ok || b.Reason != shop.SubscriptionBlockOutOfStock {
		t.Fatalf("second buyer: %v", err)
	}
	c.stub.Enqueue("paymentstatus", allpaytest.Status(ref.ChargeID.String(), 0, major(c.orderOf(ref.ChargeID).Total),
		allpaytest.StatusOptions{DeclineCode: 20004, Reason: "ask for another card"}))
	c.reconcile(ref)
	if c.charge(ref).State != ChargeDeclined || c.held(c.a) != 0 || c.orderOf(ref.ChargeID).Status != shop.StatusExpired {
		t.Fatalf("after the decline: attempt %s held %d order %s", c.charge(ref).State, c.held(c.a), c.orderOf(ref.ChargeID).Status)
	}
	if c.cycle(cy.ID).State != CycleDunning || c.subscription(c.sub.ID).Status != StatusPastDue {
		t.Fatalf("cycle %s subscription %s", c.cycle(cy.ID).State, c.subscription(c.sub.ID).Status)
	}
}

// TestShopSub_Error6BeforeSettleKeepsUnknown: "no such order" closes an
// attempt as not sent only when it is known to be final AND the permit is
// older than the settle time; otherwise the attempt stays unknown and its
// cycle closed for new payments.
func TestShopSub_Error6BeforeSettleKeepsUnknown(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	c.stub.Enqueue("getpayment", allpaytest.HTTPFailure(502, "bad gateway"))
	c.dispatch(ref)
	// Not final (VERIFY-5 open): unknown, even an hour later.
	c.exec(`UPDATE shop_subscription_charges SET dispatched_at = now() - interval '1 hour' WHERE id = $1`, ref.ChargeID)
	c.reconcile(ref)
	if c.charge(ref).State != ChargeUnknown {
		t.Fatalf("not final: %s", c.charge(ref).State)
	}
	// Final but too early.
	c.sweep.o.NotFoundIsFinal = true
	c.exec(`UPDATE shop_subscription_charges SET dispatched_at = now() - interval '5 minutes' WHERE id = $1`, ref.ChargeID)
	c.reconcile(ref)
	if c.charge(ref).State != ChargeUnknown || c.cycle(cy.ID).State != CycleCharging {
		t.Fatalf("too early: %s, cycle %s", c.charge(ref).State, c.cycle(cy.ID).State)
	}
	// Final and settled.
	c.exec(`UPDATE shop_subscription_charges SET dispatched_at = now() - interval '1 hour' WHERE id = $1`, ref.ChargeID)
	c.reconcile(ref)
	if c.charge(ref).State != ChargeNotSent || c.cycle(cy.ID).State != CycleDunning {
		t.Fatalf("settled: %s, cycle %s", c.charge(ref).State, c.cycle(cy.ID).State)
	}
}

// TestShopSub_Refunded34ToReview: the provider reports the charge paid and
// already refunded before arena confirmed it: the attempt keeps the cycle's
// slot, the cycle waits in review, nothing ships, no refund is made.
func TestShopSub_Refunded34ToReview(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	cy := c.dueCycle()
	ref := c.prepare(cy)
	stockA := c.stock(c.a)
	c.stub.Enqueue("paymentstatus", allpaytest.Status(ref.ChargeID.String(), 3, major(c.orderOf(ref.ChargeID).Total), allpaytest.StatusOptions{TestMode: "1"}))
	c.dispatch(ref)
	if c.charge(ref).State != ChargeRefundedBeforeConfirm || c.cycle(cy.ID).State != CycleReview {
		t.Fatalf("attempt %s cycle %s", c.charge(ref).State, c.cycle(cy.ID).State)
	}
	if o := c.orderOf(ref.ChargeID); o.Status != shop.StatusManualReview || c.stock(c.a) != stockA || c.held(c.a) != 0 {
		t.Fatalf("order %s stock %d held %d", o.Status, c.stock(c.a), c.held(c.a))
	}
	var refunds int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM refunds WHERE org_id = $1`, c.org).Scan(&refunds); err != nil || refunds != 0 {
		t.Fatalf("refunds %d %v", refunds, err)
	}
}

// TestShopSub_LiveConfigTestModeToReview: on a live configuration a charge
// the provider states as a TEST payment is never counted: review, nothing
// ships.
func TestShopSub_LiveConfigTestModeToReview(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	c.exec(`UPDATE shop_subscription_cards SET test_mode = false WHERE subscription_id = $1`, c.sub.ID)
	c.mod.Live = true
	c.sweep.o.Modules = chargeModules{m: c.mod}
	cy := c.dueCycle()
	ref := c.prepare(cy)
	stockA := c.stock(c.a)
	c.paidStatus(ref, "1")
	c.dispatch(ref)
	o := c.orderOf(ref.ChargeID)
	if c.charge(ref).State != ChargeLateSuccess || c.cycle(cy.ID).State != CycleReview || o.Status != shop.StatusManualReview || c.stock(c.a) != stockA {
		t.Fatalf("attempt %s cycle %s order %s stock %d", c.charge(ref).State, c.cycle(cy.ID).State, o.Status, c.stock(c.a))
	}
	if pi := c.intent(ref); pi.State != "manual_review" || pi.FailureCode == nil || *pi.FailureCode != FailureTestModeMismatch {
		t.Fatalf("intent %s %v", pi.State, pi.FailureCode)
	}
}

// latePaid declines an attempt and then reads a late "paid" for it.
func (c *chargeEnv) latePaid() (gen.ShopSubscriptionChargeRef, gen.ShopSubscriptionCycleRow) {
	c.t.Helper()
	cy := c.dueCycle()
	ref := c.prepare(cy)
	c.stub.Enqueue("getpayment", allpaytest.Decline(20004, "ask for another card"))
	c.dispatch(ref)
	if c.charge(ref).State != ChargeDeclined {
		c.t.Fatalf("decline: %s", c.charge(ref).State)
	}
	c.exec(`UPDATE shop_subscription_charges SET next_check_at = now() - interval '1 second' WHERE id = $1`, ref.ChargeID)
	c.paidStatus(ref, "1")
	c.reconcile(ref)
	if c.charge(ref).State != ChargeLateSuccess || c.cycle(cy.ID).State != CycleReview {
		c.t.Fatalf("late payment: attempt %s cycle %s", c.charge(ref).State, c.cycle(cy.ID).State)
	}
	if o := c.orderOf(ref.ChargeID); o.Status != shop.StatusManualReview || o.ReviewReason == nil || *o.ReviewReason != shop.ReviewSubscriptionLateCharge {
		c.t.Fatalf("late order %+v", o)
	}
	return ref, cy
}

// TestShopSub_LateSuccessRefundOnce: the operator gives a late payment back:
// one refund, keyed by the attempt; a second press returns the same refund;
// the cycle is unpaid.
func TestShopSub_LateSuccessRefundOnce(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	ref, cy := c.latePaid()
	req := ResolveLateChargeRequest{OrgID: c.org, ChargeID: ref.ChargeID, Decision: LateRefund, Actor: Actor{Type: ActorOperator, ID: "op"}, Reason: "late"}
	first, err := c.svc.ResolveLateCharge(context.Background(), req)
	if err != nil || first.Refund == nil {
		t.Fatalf("refund: %+v %v", first, err)
	}
	again, err := c.svc.ResolveLateCharge(context.Background(), req)
	if err != nil || !again.Replayed || again.Refund == nil || again.Refund.ID != first.Refund.ID {
		t.Fatalf("second press: %+v %v", again, err)
	}
	var n int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM refunds WHERE org_id = $1 AND idempotency_key = $2`,
		c.org, lateRefundKey(ref.ChargeID)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("refunds %d %v", n, err)
	}
	if c.cycle(cy.ID).State != CycleUnpaid || c.intent(ref).State != "succeeded" {
		t.Fatalf("cycle %s intent %s", c.cycle(cy.ID).State, c.intent(ref).State)
	}
	if _, err := c.svc.ResolveLateCharge(context.Background(), ResolveLateChargeRequest{OrgID: c.org, ChargeID: ref.ChargeID, Decision: LateCredit}); err == nil {
		t.Fatal("a refunded payment was credited")
	}
}

// TestShopSub_LateSuccessCreditNeedsStockAndNoLiveAttempt: counting a late
// payment for its cycle needs the goods: out of stock it is refused and
// nothing changes; with the goods back the order is paid and ships and the
// cycle is paid by this attempt.
func TestShopSub_LateSuccessCreditNeedsStockAndNoLiveAttempt(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	ref, cy := c.latePaid()
	c.exec(`UPDATE shop_variants SET stock = 0 WHERE id = $1`, c.a)
	req := ResolveLateChargeRequest{OrgID: c.org, ChargeID: ref.ChargeID, Decision: LateCredit, Actor: Actor{Type: ActorOperator, ID: "op"}}
	c.paidStatus(ref, "1") // the read-back before the credit
	if _, err := c.svc.ResolveLateCharge(context.Background(), req); !errors.Is(err, ErrCreditOutOfStock) {
		t.Fatalf("credit without stock: %v", err)
	}
	if c.cycle(cy.ID).State != CycleReview || c.intent(ref).State != "manual_review" {
		t.Fatalf("a refused credit changed the cycle (%s) or the intent (%s)", c.cycle(cy.ID).State, c.intent(ref).State)
	}
	c.exec(`UPDATE shop_variants SET stock = 10 WHERE id = $1`, c.a)
	c.paidStatus(ref, "1")
	res, err := c.svc.ResolveLateCharge(context.Background(), req)
	if err != nil || !res.CyclePaid {
		t.Fatalf("credit: %+v %v", res, err)
	}
	got := c.cycle(cy.ID)
	if got.State != CyclePaid || got.CreditedChargeID == nil || *got.CreditedChargeID != ref.ChargeID || c.orderOf(ref.ChargeID).Status != shop.StatusPaid {
		t.Fatalf("cycle %+v order %s", got, c.orderOf(ref.ChargeID).Status)
	}
	if again, err := c.svc.ResolveLateCharge(context.Background(), req); err != nil || !again.Replayed {
		t.Fatalf("second credit: %+v %v", again, err)
	}
}

// The order of a subscription attempt cannot be cancelled in the shop while
// it waits for its attempt: a later payment would pay a cancelled order.
func TestShopSub_ChargeOrderNotCancellableInShop(t *testing.T) {
	c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
	ref := c.prepare(c.dueCycle())
	_, err := c.shop.Cancel(context.Background(), c.org, ref.ShopOrderID)
	if e, ok := shop.AsError(err); !ok || e.Code != "shop.order_linked_to_subscription" {
		t.Fatalf("cancel: %v", err)
	}
}
