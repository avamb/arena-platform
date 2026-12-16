//go:build integration

package shopsub

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay/allpaytest"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

const (
	payLogin = "sub-login"
	payKey   = "sub-api-key"
)

// payEnv is a subEnv whose shop takes payments through AllPay (the stub):
// a sales channel on allpay, a test-mode AllPay configuration, a card vault.
type payEnv struct {
	*subEnv
	stub     *allpaytest.Server
	adapter  *allpay.Adapter
	channel  uuid.UUID
	configID uuid.UUID
	vault    *CardVault
	links    *stubLinks
	svc      *Service
}

// stubLinks is the storefront's link starter over the real AllPay adapter
// and the stub: the page is created exactly as hshop does (reference = the
// attempt, card form only).
type stubLinks struct {
	channel uuid.UUID
	adapter *allpay.Adapter
	refs    []string
}

func (l *stubLinks) PrepareLink(context.Context, uuid.UUID) (LinkChannel, error) {
	return LinkChannel{ChannelID: l.channel}, nil
}

func (l *stubLinks) StartLinkPage(ctx context.Context, req LinkPageRequest) (LinkPage, error) {
	l.refs = append(l.refs, req.Reference)
	resp, err := l.adapter.CreateCheckoutSession(ctx, payments.CreateHostedCheckoutRequest{
		Amount: req.Order.Total, Currency: req.Order.Currency, ProductName: "Monthly box",
		ClientReferenceID: req.Reference, CustomerEmail: req.Order.BuyerEmail, HideWallets: true,
		ExpiresAtUnix: req.ExpiresAt.Unix(),
	})
	if err != nil {
		return LinkPage{}, err
	}
	return LinkPage{URL: resp.URL, Provider: allpay.Name, Reference: resp.SessionID}, nil
}

type stubModules struct{ m TokenModule }

func (s stubModules) TokenModule(_ context.Context, _, configID uuid.UUID) (TokenModule, error) {
	if configID != s.m.ConfigID {
		return TokenModule{}, errors.New("the card was read with another configuration than the payment's")
	}
	return s.m, nil
}

func newPayEnv(t *testing.T, st stocks) *payEnv {
	t.Helper()
	e := &payEnv{subEnv: newSubEnv(t, st)}
	ctx := context.Background()
	e.stub = allpaytest.New(t, payLogin, payKey, allpay.Sign)
	e.adapter = allpay.New(allpay.Config{Login: payLogin, APIKey: payKey, BaseURL: e.stub.URL, TestMode: true})
	e.channel = uuid.New()
	e.exec(`INSERT INTO sales_channels (id, org_id, name, provider) VALUES ($1, $2, $3, 'allpay')`, e.channel, e.org, "Shop "+e.suffix)
	if err := e.pool.QueryRow(ctx, `INSERT INTO payment_provider_configs (org_id, provider, mode, secrets, status, is_active)
		VALUES ($1, 'allpay', 'test', $2::jsonb, 'configured', true) RETURNING id`,
		e.org, `{"`+allpay.SecretMerchantID+`":"`+payLogin+`","`+allpay.SecretKey+`":"`+payKey+`"}`).Scan(&e.configID); err != nil {
		t.Fatalf("payment config: %v", err)
	}
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 7)
	}
	var err error
	if e.vault, err = NewCardVault("v1:" + base64.StdEncoding.EncodeToString(key)); err != nil {
		t.Fatal(err)
	}
	e.links = &stubLinks{channel: e.channel, adapter: e.adapter}
	e.svc = NewService(Options{DB: e.pool, Shop: e.shop, Links: e.links, Vault: e.vault})
	// Runs before subEnv.cleanup (LIFO): the payment rows first.
	t.Cleanup(e.cleanupPayments)
	return e
}

func (e *payEnv) cleanupPayments() {
	ctx := context.Background()
	orders := `(SELECT id::text FROM shop_orders WHERE org_id = $1)`
	for _, sql := range []string{
		// $1 is a uuid everywhere (the orders subquery fixes its type), so
		// the text comparison casts it explicitly.
		`DELETE FROM worker_jobs WHERE payload->>'org_id' = CAST($1::uuid AS text) OR payload->>'order_id' IN ` + orders,
		`DELETE FROM outbox_events WHERE aggregate_id IN ` + orders,
		// A paid cycle names the attempt that paid it.
		`UPDATE shop_subscription_cycles SET credited_charge_id = NULL WHERE credited_charge_id IS NOT NULL
		   AND subscription_id IN (SELECT id FROM shop_subscriptions WHERE org_id = $1)`,
		`DELETE FROM shop_subscription_charges WHERE cycle_id IN (SELECT c.id FROM shop_subscription_cycles c
		   JOIN shop_subscriptions s ON s.id = c.subscription_id WHERE s.org_id = $1)`,
		`DELETE FROM shop_subscription_cards WHERE org_id = $1`,
		`DELETE FROM shop_subscription_card_requests WHERE org_id = $1`,
		`UPDATE shop_orders SET payment_intent_id = NULL WHERE org_id = $1`,
		`DELETE FROM payment_intent_events WHERE payment_intent_id IN (SELECT id FROM payment_intents WHERE org_id = $1)`,
		`DELETE FROM payment_intents WHERE org_id = $1`,
		`DELETE FROM payment_provider_configs WHERE org_id = $1`,
		`DELETE FROM sales_channels WHERE org_id = $1`,
	} {
		if _, err := e.pool.Exec(ctx, sql, e.org); err != nil {
			e.t.Logf("payment cleanup %.60q: %v", sql, err)
		}
	}
}

func (e *payEnv) subscribeInput(key string) SubscribeInput {
	return SubscribeInput{Start: e.startInput(key, e.email(), []ItemChoice{{e.a, 2}, {e.b, 1}})}
}

// charges reads the attempts of a cycle in order.
func (e *payEnv) charges(cycleID uuid.UUID) []gen.ShopSubscriptionChargeRow {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT `+shopSubscriptionChargeColumnsForTest+` FROM shop_subscription_charges WHERE cycle_id = $1 ORDER BY attempt_no`, cycleID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []gen.ShopSubscriptionChargeRow
	for rows.Next() {
		var c gen.ShopSubscriptionChargeRow
		if err := rows.Scan(&c.ID, &c.CycleID, &c.AttemptNo, &c.LifecycleNo, &c.Kind, &c.PaymentIntentID, &c.ShopOrderID, &c.State); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

const shopSubscriptionChargeColumnsForTest = `id, cycle_id, attempt_no, lifecycle_no, kind, payment_intent_id, shop_order_id, state`

// pay applies a "succeeded" payment of the attempt the way the payment
// webhook does: the intent moves on the transaction, then the subscription
// core decides.
func (e *payEnv) pay(chargeID uuid.UUID, state string) {
	e.t.Helper()
	ctx := context.Background()
	if err := e.inTx(func(tx pgx.Tx) error {
		q := gen.New(tx)
		pi, err := q.GetPaymentIntentByProviderID(ctx, chargeID.String())
		if err != nil {
			return err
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
	}); err != nil {
		e.t.Fatalf("pay: %v", err)
	}
}

// captureJob runs the queued capture_card job of a subscription.
func (e *payEnv) captureJob(subID uuid.UUID) error {
	return e.captureJobCtx(context.Background(), subID)
}

func (e *payEnv) captureJobCtx(ctx context.Context, subID uuid.UUID) error {
	e.t.Helper()
	var payload []byte
	if err := e.pool.QueryRow(context.Background(), `SELECT payload FROM worker_jobs WHERE job_type = $1 AND payload->>'subscription_id' = $2`,
		JobCaptureCard, subID.String()).Scan(&payload); err != nil {
		e.t.Fatalf("capture_card job: %v", err)
	}
	h := NewCaptureCardHandler(CardJobOptions{DB: e.pool, Vault: e.vault,
		Modules: stubModules{m: TokenModule{Charger: e.adapter, ConfigID: e.configID, Live: false}}})
	return h(ctx, payload)
}

func (e *payEnv) subscription(id uuid.UUID) gen.ShopSubscriptionRow {
	e.t.Helper()
	s, err := gen.New(e.pool).GetShopSubscription(context.Background(), id, e.org)
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

// TestShopSub_SubscribeActivatesAndSavesCard: subscribing creates the
// subscription, its first cycle and ONE link attempt whose page is AllPay's
// card form filed under the attempt id; the paid webhook activates the
// subscription and pays the cycle and its order; the capture job saves the
// card sealed and active; no token reaches the journal or a job.
func TestShopSub_SubscribeActivatesAndSavesCard(t *testing.T) {
	e := newPayEnv(t, stocks{a: 5, b: 5, gift: 2})
	ctx := context.Background()
	res, err := e.svc.Subscribe(ctx, e.subscribeInput("key-"+uuid.NewString()))
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if res.Link.URL == "" || res.Replayed || res.Subscription.Status != StatusPendingPayment || res.Subscription.PaymentMode != PaymentToken {
		t.Fatalf("subscribe result %+v", res)
	}
	charges := e.charges(res.Cycle.ID)
	if len(charges) != 1 || charges[0].State != ChargeLinkOpen || charges[0].Kind != ChargeLink || charges[0].ID != res.Link.ChargeID {
		t.Fatalf("attempts %+v", charges)
	}
	req, ok := e.stub.Last("getpayment")
	if !ok || req.Str("order_id") != res.Link.ChargeID.String() || req.Str("show_bit") != "0" || req.Str("show_applepay") != "0" || req.Str("allpay_token") != "" {
		t.Fatalf("getpayment %+v", req)
	}

	e.pay(res.Link.ChargeID, "succeeded")
	sub := e.subscription(res.Subscription.ID)
	if sub.Status != StatusActive || sub.NextChargeAt == nil || !sub.NextChargeAt.After(time.Now()) {
		t.Fatalf("subscription after payment %+v", sub)
	}
	cycles, err := gen.New(e.pool).ListShopSubscriptionCycles(ctx, sub.ID)
	if err != nil || cycles[0].State != CyclePaid || cycles[0].CreditedChargeID == nil || *cycles[0].CreditedChargeID != res.Link.ChargeID {
		t.Fatalf("cycle %+v %v", cycles, err)
	}
	order, err := gen.New(e.pool).GetShopOrder(ctx, charges[0].ShopOrderID, e.org)
	if err != nil || order.Status != shop.StatusPaid || order.Origin != shop.OriginSubscription {
		t.Fatalf("order %+v %v", order, err)
	}

	const tok = "tok-first-payment-0001"
	e.stub.Enqueue("gettoken", allpaytest.Token(res.Link.ChargeID.String(), tok, "465901******7049", "Visa", "0829", 1, 0))
	if err := e.captureJob(sub.ID); err != nil {
		t.Fatalf("capture_card: %v", err)
	}
	if r, ok := e.stub.Last("gettoken"); !ok || r.Str("order_id") != res.Link.ChargeID.String() {
		t.Fatalf("gettoken %+v", r)
	}
	var state, sealed, fp, cfg string
	if err := e.pool.QueryRow(ctx, `SELECT state, token_sealed, token_fingerprint, provider_config_id::text FROM shop_subscription_cards WHERE subscription_id = $1`,
		sub.ID).Scan(&state, &sealed, &fp, &cfg); err != nil {
		t.Fatalf("card: %v", err)
	}
	if state != CardActive || cfg != e.configID.String() || strings.Contains(sealed, tok) || strings.Contains(fp, tok) {
		t.Fatalf("card %s config %s sealed %q fp %q", state, cfg, sealed, fp)
	}
	var leaks int
	if err := e.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM shop_subscription_events WHERE subscription_id = $1 AND data::text LIKE '%' || $2 || '%') +
		(SELECT count(*) FROM worker_jobs WHERE payload::text LIKE '%' || $2 || '%')`, sub.ID, tok).Scan(&leaks); err != nil || leaks != 0 {
		t.Fatalf("token found in %d journal entries or jobs (%v)", leaks, err)
	}
	// A replayed job saves nothing twice.
	if err := e.captureJob(sub.ID); err != nil || e.stub.Count("gettoken") != 1 {
		t.Fatalf("replayed capture: %v, gettoken calls %d", err, e.stub.Count("gettoken"))
	}
}

// TestShopSub_SubscribeSameKeyReturnsSame: the same Idempotency-Key with the
// same request answers the same subscription and the same live page without
// a second provider call; the same key with another request is 409.
func TestShopSub_SubscribeSameKeyReturnsSame(t *testing.T) {
	e := newPayEnv(t, stocks{a: 5, b: 5, gift: 2})
	ctx := context.Background()
	key := "key-" + uuid.NewString()
	first, err := e.svc.Subscribe(ctx, e.subscribeInput(key))
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	again, err := e.svc.Subscribe(ctx, e.subscribeInput(key))
	if err != nil {
		t.Fatalf("again: %v", err)
	}
	if !again.Replayed || again.Subscription.ID != first.Subscription.ID || again.Link.ChargeID != first.Link.ChargeID || again.Link.URL != first.Link.URL {
		t.Fatalf("replay %+v vs %+v", again, first)
	}
	if n := e.stub.Count("getpayment"); n != 1 {
		t.Fatalf("getpayment called %d times", n)
	}
	if got := e.charges(first.Cycle.ID); len(got) != 1 {
		t.Fatalf("attempts after replay %+v", got)
	}
	other := e.subscribeInput(key)
	other.Start.RequestSHA256 = RequestFingerprint("another request")
	if _, err := e.svc.Subscribe(ctx, other); !errors.Is(err, ErrStartKeyReused) {
		t.Fatalf("same key, other request: %v", err)
	}
	var subs int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM shop_subscriptions WHERE org_id = $1`, e.org).Scan(&subs); err != nil || subs != 1 {
		t.Fatalf("subscriptions %d %v", subs, err)
	}
}

// TestShopSub_GetTokenFailsLinkMode: AllPay issues no token for the paid
// first payment (error 13): no card is saved and the subscription is paid by
// link from now on, with the reason in the journal.
func TestShopSub_GetTokenFailsLinkMode(t *testing.T) {
	e := newPayEnv(t, stocks{a: 5, b: 5, gift: 2})
	ctx := context.Background()
	res, err := e.svc.Subscribe(ctx, e.subscribeInput("key-"+uuid.NewString()))
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	e.pay(res.Link.ChargeID, "succeeded")
	// The stub answers gettoken with error 13 by default.
	if err := e.captureJob(res.Subscription.ID); err != nil {
		t.Fatalf("capture_card: %v", err)
	}
	sub := e.subscription(res.Subscription.ID)
	if sub.PaymentMode != PaymentLink || sub.Status != StatusActive {
		t.Fatalf("subscription %+v", sub)
	}
	var cards, notes int
	if err := e.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM shop_subscription_cards WHERE subscription_id = $1),
		(SELECT count(*) FROM shop_subscription_events WHERE subscription_id = $1 AND kind = $2 AND data->>'reason' = 'token_not_issued')`,
		sub.ID, EventCardNotSaved).Scan(&cards, &notes); err != nil || cards != 0 || notes != 1 {
		t.Fatalf("cards %d, journal %d, %v", cards, notes, err)
	}
}

// TestShopSub_PayLinkLostAnswerReusesOrderID: the provider's answer to the
// first page is lost. The attempt stays in link_creating, and the retry of
// the same request asks AllPay again under the SAME order_id: still one
// attempt, one payment intent, one held order.
func TestShopSub_PayLinkLostAnswerReusesOrderID(t *testing.T) {
	e := newPayEnv(t, stocks{a: 5, b: 5, gift: 2})
	key := "key-" + uuid.NewString()
	e.stub.Enqueue("getpayment", allpaytest.Hang(30*time.Second, allpaytest.JSON(map[string]any{"payment_url": "https://lost.example/page"})))
	short, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	lost, err := e.svc.Subscribe(short, e.subscribeInput(key))
	cancel()
	if !errors.Is(err, ErrPaymentPageUnavailable) || lost.Link.URL != "" || lost.Link.ChargeID == uuid.Nil {
		t.Fatalf("lost answer: %+v %v", lost, err)
	}
	if got := e.charges(lost.Cycle.ID); len(got) != 1 || got[0].State != ChargeLinkCreating {
		t.Fatalf("attempt after the lost answer %+v", got)
	}

	retry, err := e.svc.Subscribe(context.Background(), e.subscribeInput(key))
	if err != nil || retry.Link.URL == "" || retry.Link.ChargeID != lost.Link.ChargeID {
		t.Fatalf("retry %+v %v", retry, err)
	}
	reqs := e.stub.Requests("getpayment")
	if len(reqs) != 2 || reqs[0].Str("order_id") != reqs[1].Str("order_id") || reqs[1].Str("order_id") != lost.Link.ChargeID.String() {
		t.Fatalf("getpayment order ids %v", reqs)
	}
	got := e.charges(lost.Cycle.ID)
	if len(got) != 1 || got[0].State != ChargeLinkOpen {
		t.Fatalf("attempts after the retry %+v", got)
	}
	var intents, orders int
	if err := e.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM payment_intents WHERE org_id = $1),
		(SELECT count(*) FROM shop_orders WHERE org_id = $1 AND status = 'pending_payment')`, e.org).Scan(&intents, &orders); err != nil ||
		intents != 1 || orders != 1 {
		t.Fatalf("intents %d, pending orders %d, %v", intents, orders, err)
	}
	if e.held(e.a) != 2 || e.held(e.b) != 1 {
		t.Fatalf("held a=%d b=%d", e.held(e.a), e.held(e.b))
	}
}

// TestShopSub_CaptureCardLastAttemptSwitchesToLink: AllPay does not answer
// gettoken. Earlier attempts fail for a retry and leave the subscription in
// token mode; the LAST attempt switches it to payment by link instead of
// dead-lettering a token-mode subscription without a card.
func TestShopSub_CaptureCardLastAttemptSwitchesToLink(t *testing.T) {
	e := newPayEnv(t, stocks{a: 5, b: 5, gift: 2})
	res, err := e.svc.Subscribe(context.Background(), e.subscribeInput("key-"+uuid.NewString()))
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	e.pay(res.Link.ChargeID, "succeeded")
	e.stub.Enqueue("gettoken", allpaytest.HTTPFailure(502, "bad gateway"), allpaytest.HTTPFailure(502, "bad gateway"))
	if err := e.captureJobCtx(worker.ContextWithAttempt(context.Background(), 1, captureCardMaxAttempts), res.Subscription.ID); err == nil {
		t.Fatal("a failed read on an early attempt must be retried")
	}
	if sub := e.subscription(res.Subscription.ID); sub.PaymentMode != PaymentToken {
		t.Fatalf("an early failure switched the mode to %s", sub.PaymentMode)
	}
	if err := e.captureJobCtx(worker.ContextWithAttempt(context.Background(), captureCardMaxAttempts, captureCardMaxAttempts), res.Subscription.ID); err != nil {
		t.Fatalf("last attempt: %v", err)
	}
	if sub := e.subscription(res.Subscription.ID); sub.PaymentMode != PaymentLink {
		t.Fatalf("after the last attempt the mode is %s", sub.PaymentMode)
	}
	var notes int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM shop_subscription_events WHERE subscription_id = $1 AND kind = $2 AND data->>'reason' = 'card_read_failed'`,
		res.Subscription.ID, EventCardNotSaved).Scan(&notes); err != nil || notes != 1 {
		t.Fatalf("journal %d %v", notes, err)
	}
}

// orderOf reads the attempt's order and the variant's stock.
func (e *payEnv) orderOf(chargeID uuid.UUID) gen.ShopOrderRow {
	e.t.Helper()
	var orderID uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `SELECT shop_order_id FROM shop_subscription_charges WHERE id = $1`, chargeID).Scan(&orderID); err != nil {
		e.t.Fatal(err)
	}
	o, err := gen.New(e.pool).GetShopOrder(context.Background(), orderID, e.org)
	if err != nil {
		e.t.Fatal(err)
	}
	return o
}

func (e *payEnv) stock(id uuid.UUID) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT stock FROM shop_variants WHERE id = $1`, id).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// TestShopSub_SubscribeManualReviewThenPaid: the first payment is parked in
// manual_review (the order with it, the cycle in review); its later
// confirmation pays the order like any shop order (paid_at, the goods off
// the shelf), pays the cycle and activates the subscription.
func TestShopSub_SubscribeManualReviewThenPaid(t *testing.T) {
	e := newPayEnv(t, stocks{a: 5, b: 5, gift: 2})
	res, err := e.svc.Subscribe(context.Background(), e.subscribeInput("key-"+uuid.NewString()))
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	e.pay(res.Link.ChargeID, "manual_review")
	if o := e.orderOf(res.Link.ChargeID); o.Status != shop.StatusManualReview || o.PaidAt != nil {
		t.Fatalf("parked order %+v", o)
	}
	if sub := e.subscription(res.Subscription.ID); sub.Status != StatusPendingPayment {
		t.Fatalf("parked: subscription %s", sub.Status)
	}
	e.pay(res.Link.ChargeID, "succeeded")
	o := e.orderOf(res.Link.ChargeID)
	if o.Status != shop.StatusPaid || o.PaidAt == nil {
		t.Fatalf("confirmed order %+v", o)
	}
	if e.stock(e.a) != 3 || e.stock(e.b) != 4 {
		t.Fatalf("stock a=%d b=%d; want the box taken off the shelf", e.stock(e.a), e.stock(e.b))
	}
	sub := e.subscription(res.Subscription.ID)
	cycles, err := gen.New(e.pool).ListShopSubscriptionCycles(context.Background(), sub.ID)
	if err != nil || sub.Status != StatusActive || cycles[0].State != CyclePaid || cycles[0].CreditedChargeID == nil {
		t.Fatalf("subscription %s cycle %+v %v", sub.Status, cycles, err)
	}
}

// TestShopSub_SubscribeManualReviewThenFailed: a parked first payment that
// then fails closes the attempt, the order and the cycle, and ends the
// subscription instead of leaving it in pending_payment.
func TestShopSub_SubscribeManualReviewThenFailed(t *testing.T) {
	e := newPayEnv(t, stocks{a: 5, b: 5, gift: 2})
	res, err := e.svc.Subscribe(context.Background(), e.subscribeInput("key-"+uuid.NewString()))
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	e.pay(res.Link.ChargeID, "manual_review")
	e.pay(res.Link.ChargeID, "failed")
	if o := e.orderOf(res.Link.ChargeID); o.Status != shop.StatusExpired {
		t.Fatalf("order %s", o.Status)
	}
	got := e.charges(res.Cycle.ID)
	sub := e.subscription(res.Subscription.ID)
	cycles, err := gen.New(e.pool).ListShopSubscriptionCycles(context.Background(), sub.ID)
	if err != nil || len(got) != 1 || got[0].State != ChargeLinkClosed || cycles[0].State != CycleUnpaid || sub.Status != StatusEnded {
		t.Fatalf("attempt %+v cycle %+v subscription %s %v", got, cycles, sub.Status, err)
	}
}

// TestShopSub_SubscribeReplayPaidInReview: the money arrived but the goods
// were gone (the cycle waits in review); the replayed request answers paid,
// not 409.
func TestShopSub_SubscribeReplayPaidInReview(t *testing.T) {
	e := newPayEnv(t, stocks{a: 5, b: 5, gift: 2})
	key := "key-" + uuid.NewString()
	res, err := e.svc.Subscribe(context.Background(), e.subscribeInput(key))
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	o := e.orderOf(res.Link.ChargeID)
	e.exec(`UPDATE shop_orders SET expires_at = now() - interval '1 minute' WHERE id = $1`, o.ID)
	e.exec(`UPDATE shop_variants SET stock = 0 WHERE id = $1`, e.a)
	e.pay(res.Link.ChargeID, "succeeded")
	cycles, err := gen.New(e.pool).ListShopSubscriptionCycles(context.Background(), res.Subscription.ID)
	if err != nil || cycles[0].State != CycleReview {
		t.Fatalf("cycle %+v %v", cycles, err)
	}
	again, err := e.svc.Subscribe(context.Background(), e.subscribeInput(key))
	if err != nil || !again.Paid || again.Link.URL != "" {
		t.Fatalf("replay %+v %v", again, err)
	}
}

// TestShopSub_SubscribeExpiredLinkNotReturned: a replay after the link's time
// is over never hands out the dead page: it answers payment_link_expired
// (closing the slot is stage S5's sweep).
func TestShopSub_SubscribeExpiredLinkNotReturned(t *testing.T) {
	e := newPayEnv(t, stocks{a: 5, b: 5, gift: 2})
	key := "key-" + uuid.NewString()
	res, err := e.svc.Subscribe(context.Background(), e.subscribeInput(key))
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	e.exec(`UPDATE shop_orders SET expires_at = now() + interval '5 minutes' WHERE id = $1`, e.orderOf(res.Link.ChargeID).ID)
	again, err := e.svc.Subscribe(context.Background(), e.subscribeInput(key))
	if pe, ok := AsError(err); !ok || pe.Code != ErrPaymentLinkExpired.Code {
		t.Fatalf("replay of an expired link: %v", err)
	}
	if again.Link.URL != "" {
		t.Fatalf("a dead page was returned: %s", again.Link.URL)
	}
	if n := e.stub.Count("getpayment"); n != 1 {
		t.Fatalf("getpayment called %d times", n)
	}
}

// TestShopSub_PayLinkLateReviewOfClosedAttemptLeavesLiveOne: cycle 2 has a
// closed attempt A and a newer live attempt B. A late payment of A parked in
// manual_review (paid after failure) marks A late_success for the operator
// and leaves the cycle and B alone; B's own payment then pays the cycle.
func TestShopSub_PayLinkLateReviewOfClosedAttemptLeavesLiveOne(t *testing.T) {
	e := newPayEnv(t, stocks{a: 10, b: 10, gift: 2})
	ctx := context.Background()
	res, err := e.svc.Subscribe(ctx, e.subscribeInput("key-"+uuid.NewString()))
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	e.pay(res.Link.ChargeID, "succeeded")
	sub := e.subscription(res.Subscription.ID)
	second := e.addCycle(sub, res.Cycle, 1)
	req := PayLinkRequest{OrgID: e.org, SubscriptionID: sub.ID, CycleID: second.ID, Actor: Actor{Type: ActorOperator, ID: "op"}}

	a, err := e.svc.StartCyclePayLink(ctx, req)
	if err != nil {
		t.Fatalf("link A: %v", err)
	}
	e.pay(a.ChargeID, "failed")
	b, err := e.svc.StartCyclePayLink(ctx, req)
	if err != nil || b.ChargeID == a.ChargeID {
		t.Fatalf("link B: %+v %v", b, err)
	}

	e.pay(a.ChargeID, "manual_review")
	cycleState := func() string {
		var st string
		if err := e.pool.QueryRow(ctx, `SELECT state FROM shop_subscription_cycles WHERE id = $1`, second.ID).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	states := map[uuid.UUID]string{}
	for _, c := range e.charges(second.ID) {
		states[c.ID] = c.State
	}
	if states[a.ChargeID] != ChargeLateSuccess || states[b.ChargeID] != ChargeLinkOpen || cycleState() != CycleLinkOpen {
		t.Fatalf("after A's late payment: attempts %v, cycle %s", states, cycleState())
	}

	e.pay(b.ChargeID, "succeeded")
	var credited uuid.UUID
	if err := e.pool.QueryRow(ctx, `SELECT credited_charge_id FROM shop_subscription_cycles WHERE id = $1`, second.ID).Scan(&credited); err != nil ||
		credited != b.ChargeID || cycleState() != CyclePaid {
		t.Fatalf("after B's payment: cycle %s credited %s %v", cycleState(), credited, err)
	}
}
