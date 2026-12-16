//go:build integration

package shopsub

// Stage S9 of spec 73: the races of the shop subscription. Each test starts
// two (or three) writers at once on the rows of ONE fresh fixture
// organization and then checks what must hold whatever the order was:
//
//   - at most one successful charge per cycle, and its goods taken once;
//   - no card call after a cancellation committed before step Б, at most one
//     after it;
//   - the money of one payment refunded at most once, and never both refunded
//     and credited for its cycle;
//   - the gift given once per buyer;
//   - the last unit never sold twice while a charge's outcome is unknown;
//   - no deadlock (40P01) and no other database error.
//
// The AllPay side is the allpaytest stub behind the real adapter (chargeEnv).
// Nothing here sweeps the shared database: every step is driven for this
// fixture's rows only, and every fixture removes only its own rows, its
// worker_jobs and its outbox_events (payEnv.cleanupPayments).
//
// One run of each pair per test by default (CI); SHOPSUB_RACE_N=50 repeats
// each pair 50 times in one run, and so does -count=50:
//
//	DATABASE_URL=... go test -count=50 -p 1 -v -tags integration -run 'TestShopSubRace' ./apps/backend/internal/platform/shopsub/

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay/allpaytest"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// raceTimeout bounds one race: a writer still waiting after it is a lock
// cycle the database did not break (or a hung call), reported as a failure.
const raceTimeout = 60 * time.Second

// raceRuns is how many times each pair runs in one test (SHOPSUB_RACE_N,
// default 1).
func raceRuns() int {
	if n, err := strconv.Atoi(os.Getenv("SHOPSUB_RACE_N")); err == nil && n > 0 {
		return n
	}
	return 1
}

// raceLoop runs body raceRuns() times, each in its own subtest (its own
// fixture and cleanup).
func raceLoop(t *testing.T, name string, body func(t *testing.T)) {
	t.Helper()
	for i := 1; i <= raceRuns(); i++ {
		t.Run(fmt.Sprintf("%s/%d", name, i), body)
	}
}

// together starts every writer at the same moment and waits for all of them
// (at most raceTimeout); errs[i] is writer i's error.
func together(t *testing.T, writers ...func(ctx context.Context) error) []error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), raceTimeout)
	defer cancel()
	errs := make([]error, len(writers))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, w := range writers {
		wg.Add(1)
		go func(i int, w func(ctx context.Context) error) {
			defer wg.Done()
			<-start
			errs[i] = w(ctx)
		}(i, w)
	}
	close(start)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(raceTimeout + 5*time.Second):
		t.Fatal("the writers did not finish: a lock cycle or a hung call")
	}
	if ctx.Err() != nil {
		t.Fatalf("the race ran into its %s limit: a lock wait that never ended", raceTimeout)
	}
	return errs
}

// dbFailure is a database error (a deadlock, a serialization failure, a
// broken constraint) or a timeout: never an acceptable outcome of a race.
func dbFailure(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) || errors.Is(err, context.DeadlineExceeded)
}

// refusalOnly: err is nil or one of the core's or the shop's own typed
// refusals (a 409 "already decided", "nothing left to refund", ...).
func refusalOnly(err error) bool {
	if err == nil {
		return true
	}
	if dbFailure(err) {
		return false
	}
	if _, ok := AsError(err); ok {
		return true
	}
	_, ok := shop.AsError(err)
	return ok
}

// jitter waits up to d, so the two orders of a pair both happen over the
// runs.
func jitter(d time.Duration) {
	time.Sleep(time.Duration(rand.Int64N(int64(d))))
}

// waitFor polls cond until it holds or the context ends.
func waitFor(ctx context.Context, cond func() bool) {
	for !cond() && ctx.Err() == nil {
		time.Sleep(2 * time.Millisecond)
	}
}

// payErr is payEnv.pay without t.Fatal (safe in a goroutine): the provider's
// webhook for a LINK attempt moves the intent and hands it to the core.
func (e *payEnv) payErr(ctx context.Context, chargeID uuid.UUID, state string) error {
	return e.inTx(func(tx pgx.Tx) error {
		q := gen.New(tx)
		pi, err := q.GetPaymentIntentByProviderID(ctx, chargeID.String())
		if err != nil {
			return err
		}
		if pi.State == "succeeded" || pi.State == "failed" {
			return nil // terminal: the webhook route acknowledges and ignores it
		}
		updated, err := q.UpdatePaymentIntentState(ctx, pi.ID, state, nil, nil, nil, nil, nil, nil)
		if err != nil {
			return err
		}
		handled, err := ApplyLinkPaymentTx(ctx, tx, e.shop, updated, &e.configID, map[string]any{"event_type": "allpay.payment.paid"})
		if err == nil && !handled {
			return errors.New("the subscription payment was not handled")
		}
		return err
	})
}

func (c *chargeEnv) buyerCancel(ctx context.Context) error {
	_, err := c.svc.Cancel(ctx, CancelRequest{OrgID: c.org, SubscriptionID: c.sub.ID, Actor: Actor{Type: ActorBuyer}, Channel: CancelBuyerPage})
	return err
}

// settledOnce checks one cycle paid by exactly one attempt (ref), its order
// paid and its goods (2 of A) taken off the shelf exactly once.
func (c *chargeEnv) settledOnce(ref gen.ShopSubscriptionChargeRef, cy gen.ShopSubscriptionCycleRow, stockA int) {
	c.t.Helper()
	got := c.cycle(cy.ID)
	if got.State != CyclePaid || got.CreditedChargeID == nil || *got.CreditedChargeID != ref.ChargeID {
		c.t.Fatalf("cycle %s credited %v; want paid by %s", got.State, got.CreditedChargeID, ref.ChargeID)
	}
	if o := c.orderOf(ref.ChargeID); o.Status != shop.StatusPaid {
		c.t.Fatalf("order %s; want paid", o.Status)
	}
	if c.stock(c.a) != stockA-2 || c.held(c.a) != 0 {
		c.t.Fatalf("stock a %d (was %d), held %d; the box must leave the shelf exactly once", c.stock(c.a), stockA, c.held(c.a))
	}
	var credits int
	if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM shop_subscription_cycles WHERE id = $1 AND credited_charge_id IS NOT NULL`,
		cy.ID).Scan(&credits); err != nil || credits != 1 {
		c.t.Fatalf("credited rows %d %v", credits, err)
	}
}

// TestShopSubRace_SweepAndWebhook: the sweep's charge with its own read-back
// and the provider's webhook of the same charge, in both orders. The charge
// is sent once and settled once; an early webhook is refused (redelivered)
// and its redelivery changes nothing.
func TestShopSubRace_SweepAndWebhook(t *testing.T) {
	for _, first := range []string{"sweep_first", "webhook_first"} {
		raceLoop(t, first, func(t *testing.T) {
			c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
			cy := c.dueCycle()
			ref := c.prepare(cy)
			c.paidStatus(ref, "1")
			stockA := c.stock(c.a)
			sweepDone := make(chan struct{})
			errs := together(t,
				func(ctx context.Context) error {
					defer close(sweepDone)
					if first == "webhook_first" {
						jitter(5 * time.Millisecond)
					}
					_, err := c.sweep.dispatch(ctx, ref, c.mod)
					return err
				},
				func(ctx context.Context) error {
					if first == "sweep_first" {
						// The webhook arrives once AllPay took the charge, racing
						// arena's read-back of it.
						waitFor(ctx, func() bool {
							select {
							case <-sweepDone:
								return true
							default:
								return c.tokenCalls() > 0
							}
						})
					}
					return c.webhookPaid(ref)
				})
			if errs[0] != nil {
				t.Fatalf("sweep: %v", errs[0])
			}
			switch {
			case errs[1] == nil:
			case errors.Is(errs[1], ErrTokenChargeUnconfirmed):
				// Answered 5xx: AllPay delivers it again.
				if err := c.webhookPaid(ref); err != nil {
					t.Fatalf("redelivered webhook: %v", err)
				}
			default:
				t.Fatalf("webhook: %v", errs[1])
			}
			if n := c.tokenCalls(); n != 1 {
				t.Fatalf("card charges %d; want 1", n)
			}
			if ch := c.charge(ref); ch.State != ChargeSucceeded {
				t.Fatalf("attempt %s", ch.State)
			}
			if pi := c.intent(ref); pi.State != "succeeded" {
				t.Fatalf("intent %s", pi.State)
			}
			c.settledOnce(ref, cy, stockA)
			if n := c.countEvents(EventChargeSucceeded); n != 2 { // the first payment and this charge
				t.Fatalf("charge_succeeded entries %d; want 2", n)
			}
		})
	}
}

// TestShopSubRace_WebhookAndCancel: the buyer pays the month's link while
// cancelling. Either the payment came first (the month is paid and ships,
// then the subscription is cancelled) or the cancellation did (the money
// goes to the operator, nothing ships). Never both, never neither.
func TestShopSubRace_WebhookAndCancel(t *testing.T) {
	raceLoop(t, "link_paid_vs_cancel", func(t *testing.T) {
		c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
		ref, cy := c.openLinkOf()
		stockA := c.stock(c.a)
		errs := together(t,
			func(ctx context.Context) error {
				jitter(3 * time.Millisecond)
				return c.payErr(ctx, ref.ChargeID, "succeeded")
			},
			func(ctx context.Context) error { jitter(3 * time.Millisecond); return c.buyerCancel(ctx) })
		for i, err := range errs {
			if err != nil {
				t.Fatalf("writer %d: %v", i, err)
			}
		}
		if sub := c.subscription(c.sub.ID); sub.Status != StatusCancelled || sub.NextChargeAt != nil {
			t.Fatalf("subscription %s next %v; want cancelled without a next charge", sub.Status, sub.NextChargeAt)
		}
		got, o, ch := c.cycle(cy.ID), c.orderOf(ref.ChargeID), c.charge(ref)
		switch {
		case got.CreditedChargeID != nil:
			// The payment first.
			if ch.State != ChargeSucceeded {
				t.Fatalf("paid first: attempt %s", ch.State)
			}
			c.settledOnce(ref, cy, stockA)
		default:
			// The cancellation first: a late payment for the operator.
			if ch.State != ChargeLateSuccess || got.State != CycleReview || o.Status != shop.StatusManualReview {
				t.Fatalf("cancelled first: attempt %s cycle %s order %s", ch.State, got.State, o.Status)
			}
			if c.stock(c.a) != stockA {
				t.Fatalf("stock a %d (was %d): goods of a late payment shipped", c.stock(c.a), stockA)
			}
		}
	})
}

// TestShopSubRace_ReconcileAndCancel: arena reads back a charge whose answer
// was lost while the buyer cancels. The charge was permitted before the
// notice, so in both orders it ships and pays its cycle; the subscription
// stays cancelled; no second call is made.
func TestShopSubRace_ReconcileAndCancel(t *testing.T) {
	raceLoop(t, "read_back_vs_cancel", func(t *testing.T) {
		c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
		cy := c.dueCycle()
		ref := c.prepare(cy)
		c.stub.Enqueue("getpayment", allpaytest.HTTPFailure(502, "bad gateway"))
		c.dispatch(ref)
		if ch := c.charge(ref); ch.State != ChargeUnknown {
			t.Fatalf("attempt %s; want unknown", ch.State)
		}
		stockA := c.stock(c.a)
		c.paidStatus(ref, "1")
		errs := together(t,
			func(ctx context.Context) error {
				jitter(3 * time.Millisecond)
				return c.sweep.reconcileCharge(ctx, ref)
			},
			func(ctx context.Context) error { jitter(3 * time.Millisecond); return c.buyerCancel(ctx) })
		for i, err := range errs {
			if err != nil {
				t.Fatalf("writer %d: %v", i, err)
			}
		}
		if n := c.tokenCalls(); n != 1 {
			t.Fatalf("card charges %d; want 1", n)
		}
		if ch := c.charge(ref); ch.State != ChargeSucceeded {
			t.Fatalf("attempt %s; want succeeded", ch.State)
		}
		c.settledOnce(ref, cy, stockA)
		if sub := c.subscription(c.sub.ID); sub.Status != StatusCancelled || sub.NextChargeAt != nil {
			t.Fatalf("subscription %s next %v", sub.Status, sub.NextChargeAt)
		}
	})
}

// TestShopSubRace_CancelBetweenPermitAndCall: the sweep's step Б and its
// call race a cancellation. A cancellation committed before Б leaves no call
// at all (the attempt is withdrawn, its goods back on sale); one committed
// after Б leaves at most the one permitted call, whose payment ships.
func TestShopSubRace_CancelBetweenPermitAndCall(t *testing.T) {
	raceLoop(t, "permit_vs_cancel", func(t *testing.T) {
		c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
		cy := c.dueCycle()
		ref := c.prepare(cy)
		c.paidStatus(ref, "1")
		stockA := c.stock(c.a)
		errs := together(t,
			func(ctx context.Context) error {
				jitter(3 * time.Millisecond)
				_, err := c.sweep.dispatch(ctx, ref, c.mod)
				return err
			},
			func(ctx context.Context) error { jitter(3 * time.Millisecond); return c.buyerCancel(ctx) })
		for i, err := range errs {
			if err != nil {
				t.Fatalf("writer %d: %v", i, err)
			}
		}
		// A second pass of the sweep never sends anything more.
		if _, err := c.sweep.dispatch(context.Background(), ref, c.mod); err != nil {
			t.Fatalf("second dispatch: %v", err)
		}
		calls, ch := c.tokenCalls(), c.charge(ref)
		if sub := c.subscription(c.sub.ID); sub.Status != StatusCancelled {
			t.Fatalf("subscription %s", sub.Status)
		}
		if ch.DispatchedAt == nil {
			// The cancellation committed before step Б.
			if calls != 0 {
				t.Fatalf("%d card calls without a permit", calls)
			}
			if ch.State != ChargeCancelledUnsent || c.orderOf(ref.ChargeID).Status != shop.StatusExpired ||
				c.held(c.a) != 0 || c.stock(c.a) != stockA || c.cycle(cy.ID).State != CycleCancelled {
				t.Fatalf("withdrawn attempt %s order %s held %d stock %d cycle %s", ch.State, c.orderOf(ref.ChargeID).Status,
					c.held(c.a), c.stock(c.a), c.cycle(cy.ID).State)
			}
			return
		}
		// Step Б committed first: the one permitted call, shipped.
		if calls != 1 {
			t.Fatalf("card calls after the permit %d; want exactly 1", calls)
		}
		if ch.State != ChargeSucceeded {
			t.Fatalf("attempt %s", ch.State)
		}
		c.settledOnce(ref, cy, stockA)
	})
}

// TestShopSubRace_RefundsAndCredit: an ordinary refund of the cycle's order,
// the operator's "refund" of the late payment and "credit the cycle", all at
// once. One payment budget: the money goes back at most once; a credit never
// follows a decided refund; a credited cycle's goods leave the shelf once.
func TestShopSubRace_RefundsAndCredit(t *testing.T) {
	raceLoop(t, "refund_refund_credit", func(t *testing.T) {
		c := newChargeEnv(t, stocks{a: 10, b: 10, gift: 2})
		ref, cy := c.latePaid()
		stockA := c.stock(c.a)
		c.paidStatus(ref, "1") // the credit's read-back
		op := Actor{Type: ActorOperator, ID: "op"}
		errs := together(t,
			func(ctx context.Context) error {
				jitter(3 * time.Millisecond)
				_, err := c.shop.Refund(ctx, shop.RefundInput{OrgID: c.org, OrderID: ref.ShopOrderID, Reason: "buyer asked",
					RequestedBy: "op", IdempotencyKey: "ordinary-" + uuid.NewString()})
				return err
			},
			func(ctx context.Context) error {
				jitter(3 * time.Millisecond)
				_, err := c.svc.ResolveLateCharge(ctx, ResolveLateChargeRequest{OrgID: c.org, ChargeID: ref.ChargeID,
					Decision: LateRefund, Actor: op, Reason: "late"})
				return err
			},
			func(ctx context.Context) error {
				jitter(3 * time.Millisecond)
				_, err := c.svc.ResolveLateCharge(ctx, ResolveLateChargeRequest{OrgID: c.org, ChargeID: ref.ChargeID,
					Decision: LateCredit, Actor: op})
				return err
			})
		for i, err := range errs {
			if !refusalOnly(err) {
				t.Fatalf("writer %d: %v (only a typed refusal may lose a race)", i, err)
			}
		}
		ctx := context.Background()
		pi := c.intent(ref)
		var refunded int64
		if err := c.pool.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0)::bigint FROM refunds
			WHERE payment_intent_id = $1 AND state NOT IN ('failed', 'rejected')`, pi.ID).Scan(&refunded); err != nil {
			t.Fatal(err)
		}
		if refunded > pi.Amount {
			t.Fatalf("refunds %d over the payment %d", refunded, pi.Amount)
		}
		decisionSeq := func(decision string) int64 {
			var seq int64
			if err := c.pool.QueryRow(ctx, `SELECT COALESCE(min(seq), 0)::bigint FROM shop_subscription_events
				WHERE subscription_id = $1 AND kind = $2 AND data->>'decision' = $3 AND data->>'charge_id' = $4`,
				c.sub.ID, EventChargeResolved, decision, ref.ChargeID.String()).Scan(&seq); err != nil {
				t.Fatal(err)
			}
			return seq
		}
		creditAt, refundAt := decisionSeq(LateCredit), decisionSeq(LateRefund)
		got := c.cycle(cy.ID)
		credited := got.CreditedChargeID != nil && *got.CreditedChargeID == ref.ChargeID
		if credited != (creditAt != 0) {
			t.Fatalf("cycle credited %v but the journal's credit seq is %d", credited, creditAt)
		}
		if creditAt == 0 && refundAt == 0 {
			t.Fatal("neither the late refund nor the credit went through")
		}
		if creditAt != 0 && refundAt != 0 && refundAt < creditAt {
			t.Fatalf("a credit (seq %d) followed a decided refund (seq %d)", creditAt, refundAt)
		}
		if credited {
			if got.State != CyclePaid || c.orderOf(ref.ChargeID).PaidAt == nil || c.stock(c.a) != stockA-2 {
				t.Fatalf("credited: cycle %s stock %d (was %d)", got.State, c.stock(c.a), stockA)
			}
			return
		}
		if got.State != CycleUnpaid || c.stock(c.a) != stockA || refunded != pi.Amount {
			t.Fatalf("refunded: cycle %s stock %d (was %d) refunded %d of %d", got.State, c.stock(c.a), stockA, refunded, pi.Amount)
		}
	})
}

// TestShopSubRace_TwoSubscribesOneGift: two subscriptions of the same buyer
// (same e-mail and phone, two Idempotency-Keys) at once, both paid: the gift
// is claimed, put in an order and given once.
func TestShopSubRace_TwoSubscribesOneGift(t *testing.T) {
	raceLoop(t, "two_subscribes", func(t *testing.T) {
		e := newPayEnv(t, stocks{a: 20, b: 20, gift: 5})
		// The fixture's link starter records its references unguarded.
		e.svc.o.Links = &serialLinks{inner: e.links}
		email := e.email()
		results := make([]SubscribeResult, 2)
		errs := together(t,
			func(ctx context.Context) error {
				var err error
				results[0], err = e.svc.Subscribe(ctx, SubscribeInput{Start: e.startInput("k1-"+uuid.NewString(), email, []ItemChoice{{e.a, 2}, {e.b, 1}})})
				return err
			},
			func(ctx context.Context) error {
				var err error
				results[1], err = e.svc.Subscribe(ctx, SubscribeInput{Start: e.startInput("k2-"+uuid.NewString(), email, []ItemChoice{{e.a, 1}, {e.b, 2}})})
				return err
			})
		for i, err := range errs {
			if err != nil {
				t.Fatalf("subscribe %d: %v", i, err)
			}
		}
		if results[0].Subscription.ID == results[1].Subscription.ID {
			t.Fatal("two keys made one subscription")
		}
		pays := make([]func(ctx context.Context) error, 0, 2)
		for _, r := range results {
			pays = append(pays, func(ctx context.Context) error { return e.payErr(ctx, r.Link.ChargeID, "succeeded") })
		}
		for i, err := range together(t, pays...) {
			if err != nil {
				t.Fatalf("pay %d: %v", i, err)
			}
		}
		ctx := context.Background()
		var giftLines, holders, granted int
		if err := e.pool.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM shop_order_items i JOIN shop_orders o ON o.id = i.order_id
			  WHERE o.org_id = $1 AND i.is_gift AND o.status <> 'expired'),
			(SELECT count(DISTINCT subscription_id) FROM shop_subscription_gift_claims WHERE org_id = $1),
			(SELECT count(DISTINCT subscription_id) FROM shop_subscription_gift_claims WHERE org_id = $1 AND state = 'granted')`,
			e.org).Scan(&giftLines, &holders, &granted); err != nil {
			t.Fatal(err)
		}
		if giftLines != 1 || holders != 1 || granted != 1 {
			t.Fatalf("gift lines %d, claiming subscriptions %d, granted %d; want 1, 1, 1", giftLines, holders, granted)
		}
		if g := e.stock(e.gift); g != 4 {
			t.Fatalf("gift stock %d; want 4 (one given)", g)
		}
		for _, r := range results {
			if s := e.subscription(r.Subscription.ID); s.Status != StatusActive {
				t.Fatalf("subscription %s is %s", s.ID, s.Status)
			}
		}
	})
}

// serialLinks lets concurrent subscribes share the fixture's link starter.
type serialLinks struct {
	mu    sync.Mutex
	inner LinkStarter
}

func (l *serialLinks) PrepareLink(ctx context.Context, org uuid.UUID) (LinkChannel, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inner.PrepareLink(ctx, org)
}

func (l *serialLinks) StartLinkPage(ctx context.Context, req LinkPageRequest) (LinkPage, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inner.StartLinkPage(ctx, req)
}

// sharedCart is a ticket cart of the fixture's organization (spec 71) that
// may take shop goods: a session of a published event offering the product
// of variant A, a live hold and its checkout.
type sharedCart struct {
	session  uuid.UUID
	checkout gen.CheckoutSessionRow
}

func (c *chargeEnv) newSharedCart() sharedCart {
	c.t.Helper()
	ctx := context.Background()
	venue, event, session, res, cs := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	var product, tier uuid.UUID
	if err := c.pool.QueryRow(ctx, `SELECT product_id FROM shop_variants WHERE id = $1`, c.a).Scan(&product); err != nil {
		c.t.Fatal(err)
	}
	// Runs before the payment and organization cleanups (LIFO).
	c.t.Cleanup(func() {
		for _, sql := range []string{
			`DELETE FROM shop_stock_moves WHERE order_id IN (SELECT id FROM shop_orders WHERE checkout_session_id = $1)`,
			`DELETE FROM shop_order_items WHERE order_id IN (SELECT id FROM shop_orders WHERE checkout_session_id = $1)`,
			`DELETE FROM shop_orders WHERE checkout_session_id = $1`,
			`DELETE FROM checkout_sessions WHERE id = $1`,
		} {
			if _, err := c.pool.Exec(ctx, sql, cs); err != nil {
				c.t.Logf("shared cart cleanup %.60q: %v", sql, err)
			}
		}
		for _, st := range []struct {
			sql string
			arg uuid.UUID
		}{
			{`DELETE FROM reservations WHERE id = $1`, res},
			{`DELETE FROM event_shop_offers WHERE event_id = $1`, event},
			{`DELETE FROM inventory_ledger WHERE session_id = $1`, session},
			{`DELETE FROM ticket_tiers WHERE session_id = $1`, session},
			{`DELETE FROM sessions WHERE id = $1`, session},
			{`DELETE FROM events WHERE id = $1`, event},
			{`DELETE FROM venues WHERE id = $1`, venue},
		} {
			if _, err := c.pool.Exec(ctx, st.sql, st.arg); err != nil {
				c.t.Logf("shared cart cleanup %.60q: %v", st.sql, err)
			}
		}
	})
	c.exec(`INSERT INTO venues (id, org_id, name, timezone) VALUES ($1, $2, $3, 'Asia/Jerusalem')`, venue, c.org, "Hall "+c.suffix)
	c.exec(`INSERT INTO events (id, org_id, name, status, visibility) VALUES ($1, $2, $3, 'published', 'public')`, event, c.org, "Show "+c.suffix)
	start := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Minute)
	c.exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, currency, currency_source)
	        VALUES ($1, $2, $3, $4, $4::timestamptz + interval '2 hours', 50, 'scheduled', 'ILS', 'override')`, session, event, venue, start)
	if err := c.pool.QueryRow(ctx, `INSERT INTO ticket_tiers (session_id, name, pricing_mode, price_amount, currency, capacity, is_open)
	        VALUES ($1, 'Standing', 'fixed', 9000, 'ILS', 50, true) RETURNING id`, session).Scan(&tier); err != nil {
		c.t.Fatalf("tier: %v", err)
	}
	c.exec(`INSERT INTO inventory_ledger (session_id, tier_id, capacity_total) VALUES ($1, NULL, 50)`, session)
	c.exec(`INSERT INTO event_shop_offers (org_id, event_id, product_id, max_per_order, cutoff_minutes) VALUES ($1, $2, $3, 6, 60)`,
		c.org, event, product)
	c.exec(`INSERT INTO reservations (id, org_id, channel_id, session_id, tier_id, quantity, state, expires_at)
	        VALUES ($1, $2, $3, $4, $5, 1, 'active', now() + interval '1 hour')`, res, c.org, c.channel, session, tier)
	c.exec(`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state) VALUES ($1, $2, $3, $4, 'created')`,
		cs, c.org, c.channel, res)
	row, err := gen.New(c.pool).GetCheckoutSessionByID(ctx, cs)
	if err != nil {
		c.t.Fatalf("checkout: %v", err)
	}
	return sharedCart{session: session, checkout: row}
}

// take puts qty of variant A into the shared cart (its goods are held).
func (c *chargeEnv) take(ctx context.Context, cart sharedCart, qty int) error {
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := shop.UpsertLinkedShopOrderTx(ctx, tx, cart.checkout, cart.session,
		[]shop.LinkedItem{{SessionID: cart.session, VariantID: c.a, Qty: qty}}, false); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// TestShopSubRace_UnknownLastUnitAndSharedCart: a charge whose outcome is
// unknown holds the last units of A; a shared cart asks for one of them while
// arena reads the charge back. A "paid" read-back: the cart never gets it. A
// decline: the cart gets it only once the attempt's order has let it go. A
// unit is never held or sold twice.
func TestShopSubRace_UnknownLastUnitAndSharedCart(t *testing.T) {
	for _, outcome := range []string{"paid", "declined"} {
		raceLoop(t, outcome, func(t *testing.T) {
			// The first payment takes 2 of the 4: the next cycle's box holds
			// the last 2.
			c := newChargeEnv(t, stocks{a: 4, b: 10, gift: 2})
			cart := c.newSharedCart()
			cy := c.dueCycle()
			ref := c.prepare(cy)
			c.stub.Enqueue("getpayment", allpaytest.HTTPFailure(502, "bad gateway"))
			c.dispatch(ref)
			if ch := c.charge(ref); ch.State != ChargeUnknown || c.stock(c.a) != 2 || c.held(c.a) != 2 {
				t.Fatalf("attempt %s stock %d held %d; want unknown holding the last 2", ch.State, c.stock(c.a), c.held(c.a))
			}
			// While the outcome is unknown the units stay taken.
			if err := c.take(context.Background(), cart, 1); err == nil {
				t.Fatal("the shared cart took a unit an unknown charge holds")
			} else if se, ok := shop.AsError(err); !ok || se.Code != "shop.out_of_stock" {
				t.Fatalf("shared cart before the read-back: %v; want shop.out_of_stock", err)
			}
			if outcome == "paid" {
				c.paidStatus(ref, "1")
			} else {
				c.stub.Enqueue("paymentstatus", allpaytest.Status(ref.ChargeID.String(), 0, major(c.orderOf(ref.ChargeID).Total),
					allpaytest.StatusOptions{DeclineCode: 20004, Reason: "ask for another card"}))
			}
			errs := together(t,
				func(ctx context.Context) error {
					jitter(3 * time.Millisecond)
					return c.sweep.reconcileCharge(ctx, ref)
				},
				func(ctx context.Context) error { jitter(3 * time.Millisecond); return c.take(ctx, cart, 1) })
			if errs[0] != nil {
				t.Fatalf("read-back: %v", errs[0])
			}
			cartGot := errs[1] == nil
			if !cartGot {
				if se, ok := shop.AsError(errs[1]); !ok || se.Code != "shop.out_of_stock" {
					t.Fatalf("shared cart: %v; want success or shop.out_of_stock", errs[1])
				}
			}
			stock, held := c.stock(c.a), c.held(c.a)
			if held > stock {
				t.Fatalf("held %d over the stock %d: a unit sold twice", held, stock)
			}
			switch outcome {
			case "paid":
				if cartGot {
					t.Fatal("the shared cart got a unit the paid charge took")
				}
				if c.charge(ref).State != ChargeSucceeded || c.orderOf(ref.ChargeID).Status != shop.StatusPaid || stock != 0 || held != 0 {
					t.Fatalf("paid: attempt %s order %s stock %d held %d", c.charge(ref).State, c.orderOf(ref.ChargeID).Status, stock, held)
				}
			default:
				if c.charge(ref).State != ChargeDeclined || c.orderOf(ref.ChargeID).Status != shop.StatusExpired || stock != 2 {
					t.Fatalf("declined: attempt %s order %s stock %d", c.charge(ref).State, c.orderOf(ref.ChargeID).Status, stock)
				}
				want := 0
				if cartGot {
					want = 1
				}
				if held != want {
					t.Fatalf("declined: held %d; want %d (cart got it: %v)", held, want, cartGot)
				}
			}
		})
	}
}
