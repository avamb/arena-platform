//go:build integration

package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hfeed"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// Some paths retry or log database errors without returning them to the caller.
// Count deadlocks at the connection, including those hidden by a savepoint.
type sharedCartLockTrace struct {
	deadlocks    atomic.Int64
	lockRefusals atomic.Int64
}

func (*sharedCartLockTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (trace *sharedCartLockTrace) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	var pgErr *pgconn.PgError
	if !errors.As(data.Err, &pgErr) {
		return
	}
	switch pgErr.Code {
	case "40P01":
		trace.deadlocks.Add(1)
	case "55P03":
		trace.lockRefusals.Add(1)
	}
}

// Use the worker's real candidate query and locks, scoped to this checkout's
// reservation so a round cannot expire another test's fixture.
type sharedCartExpiryPool struct {
	*pgxpool.Pool
	holdID uuid.UUID
}

func (p sharedCartExpiryPool) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := p.Pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return sharedCartExpiryTx{Tx: tx, holdID: p.holdID}, nil
}

type sharedCartExpiryTx struct {
	pgx.Tx
	holdID uuid.UUID
}

func (tx sharedCartExpiryTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.HasPrefix(sql, "-- name: GetExpiredReservationsHoldAware ") {
		const order = "ORDER BY r.expires_at ASC"
		if !strings.Contains(sql, order) {
			return nil, errors.New("reservation sweep candidate query changed")
		}
		sql = strings.Replace(sql, order, "AND r.id = $5\n"+order, 1)
		args = append(args, tx.holdID)
	}
	return tx.Tx.Query(ctx, sql, args...)
}

func TestSharedCartPaymentCloseAndRefundRace(t *testing.T) {
	trace := &sharedCartLockTrace{}
	cfg := integrationPool(t).Config()
	cfg.ConnConfig.Tracer = trace
	cfg.MaxConns = max(cfg.MaxConns, 8)
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	completed := 0
	for round := range 50 {
		t.Run(fmt.Sprintf("round_%02d", round+1), func(t *testing.T) {
			if runSharedCartPaymentCloseRace(t, pool, trace, round%2 == 0) {
				completed++
			}
		})
	}
	if completed == 0 {
		t.Error("no successful checkout exercised the stock assertion")
	}
}

func runSharedCartPaymentCloseRace(t *testing.T, pool *pgxpool.Pool, trace *sharedCartLockTrace, openPayment bool) bool {
	t.Helper()
	f := newAllPayFixture(t, t.Context(), pool, "cart-locks")
	t.Cleanup(f.cleanup)
	variant := installCheckoutShopFixture(t, pool, f.hostedOrgFixture)
	provider := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, provider)
	checkoutID, cart := startLinkedShopForCloseTest(t, f, srv, variant, 1)
	q := gen.New(pool)
	cs, err := q.GetCheckoutSessionByID(t.Context(), checkoutID)
	if err != nil {
		t.Fatal(err)
	}
	pi, err := q.GetPaymentIntentByProviderID(t.Context(), checkoutID.String())
	if err != nil || pi.ShopAmount != 700 {
		t.Fatalf("mixed payment shop amount=%d, err=%v", pi.ShopAmount, err)
	}
	shopID := linkedShopOrderWithRefundCleanup(t, pool, checkoutID, pi.ID)
	assertLinkedShopHold(t, pool, checkoutID, shop.StatusPendingPayment, 0)
	if !openPayment {
		// An attempt confirmed closed allows both superseding and TTL expiry.
		// The paid notification still arrives, as it can after closing a page.
		failIntentsOf(t, t.Context(), pool, checkoutID)
		shopCartExec(t, pool, `UPDATE reservations SET expires_at = now() - interval '1 minute' WHERE id = $1`, cs.ReservationID)
	}
	provider.markPaid(t, checkoutID.String())
	webhook := f.webhook(t, checkoutID.String(), 1, pi.Amount, f.apiKey)
	startBody, err := json.Marshal(cart)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var expiryLog bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&expiryLog, nil))
	processor := hcheckout.NewReservationProcessor(sharedCartExpiryPool{pool, cs.ReservationID}, q, logger).WithCheckoutQueries(q)
	refund := srv.shopService()
	post := func(path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)
		return rec
	}
	var webhookResponse *httptest.ResponseRecorder
	operations := []struct {
		name string
		run  func() error
	}{
		{"webhook", func() error {
			webhookResponse = post(f.configWebhookPath(), webhook)
			return nil
		}},
		{"expiry", func() error {
			_, err := processor.ProcessExpiredReservations(ctx, 1)
			return err
		}},
		{"cancel", func() error {
			return sharedCartHTTPStatus(post("/v1/public/checkout/"+cs.CheckoutToken+"/cancel", nil), http.StatusOK, hfeed.ErrCodePaymentInProgress)
		}},
		{"replacement", func() error {
			return sharedCartHTTPStatus(post("/v1/public/feeds/"+f.feedToken+"/checkout/start", startBody), http.StatusCreated, hfeed.ErrCodePaymentInProgress)
		}},
		{"refund", func() error {
			_, err := refund.Refund(ctx, shop.RefundInput{OrgID: f.orgID, OrderID: shopID, IdempotencyKey: "race-refund"})
			var state *shop.Error
			if errors.As(err, &state) && (state.Code == "shop.order_not_refundable" || state.Code == "shop.order_changed") {
				return nil
			}
			return err
		}},
	}
	before := trace.deadlocks.Load()
	beforeRefusals := trace.lockRefusals.Load()
	gate := make(chan struct{})
	ready := make(chan struct{}, len(operations))
	results := make(chan error, len(operations))
	for _, op := range operations {
		go func() {
			ready <- struct{}{}
			<-gate
			if err := op.run(); err != nil {
				results <- fmt.Errorf("%s: %w", op.name, err)
				return
			}
			results <- nil
		}()
	}
	for range operations {
		<-ready
	}
	close(gate)
	for range operations {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if strings.Contains(expiryLog.String(), "level=ERROR") || strings.Contains(expiryLog.String(), "level=WARN") {
		t.Errorf("expiry logged a failure: %s", &expiryLog)
	}
	// NOWAIT can refuse a legitimate concurrent hold operation. Redelivery
	// after the other operations finish must settle the same event.
	if webhookResponse.Code == http.StatusInternalServerError {
		var response quoteErrBody
		_ = json.Unmarshal(webhookResponse.Body.Bytes(), &response)
		switch response.Error.Code {
		case "webhook.checkout_completion_failed":
			if trace.lockRefusals.Load() > beforeRefusals {
				webhookResponse = post(f.configWebhookPath(), webhook)
			}
		case "webhook.state_update_failed":
			// The cancellation pre-check can apply the provider's paid result
			// while the webhook is between its initial read and the intent lock.
			webhookResponse = post(f.configWebhookPath(), webhook)
		}
	}
	if webhookResponse.Code != http.StatusOK {
		t.Errorf("webhook: status %d, body %s", webhookResponse.Code, webhookResponse.Body)
	}
	if deadlocks := trace.deadlocks.Load() - before; deadlocks != 0 {
		t.Errorf("PostgreSQL detected %d deadlocks", deadlocks)
	}
	committed, err := q.SumNonFailedRefundsByIntent(ctx, pi.ID)
	if err != nil || committed > pi.Amount {
		t.Fatalf("committed refunds=%d, payment=%d, err=%v", committed, pi.Amount, err)
	}
	var returned int64
	for _, amount := range provider.refundsOf(checkoutID.String()) {
		returned += amount
	}
	if returned > pi.Amount {
		t.Errorf("provider returned %d for a payment of %d", returned, pi.Amount)
	}
	cs, err = q.GetCheckoutSessionByID(ctx, checkoutID)
	if err != nil {
		t.Fatal(err)
	}
	if cs.State == "completed" {
		holds, err := q.ShopOrderHoldLive(ctx, shopID)
		if err != nil {
			t.Fatal(err)
		}
		var sold, released int
		err = pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE reason = 'sale' AND delta = -1),
			count(*) FILTER (WHERE reason = 'release') FROM shop_stock_moves
			WHERE order_id = $1 AND variant_id = $2`, shopID, variant).Scan(&sold, &released)
		// In stage 2 the goods are still held. When fulfillment is wired,
		// the same checkout must account for the unit with one sale.
		if err != nil || released != 0 || (holds && sold != 0) || (!holds && sold != 1) {
			t.Fatalf("completed checkout %s: goods held=%t, sales=%d, releases=%d, err=%v", checkoutID, holds, sold, released, err)
		}
		return true
	}
	if openPayment {
		t.Errorf("paid provider page left checkout in state %q", cs.State)
	}
	return false
}

func sharedCartHTTPStatus(rec *httptest.ResponseRecorder, success int, conflicts ...string) error {
	if rec.Code == success {
		return nil
	}
	if rec.Code == http.StatusConflict {
		var response quoteErrBody
		if json.Unmarshal(rec.Body.Bytes(), &response) == nil {
			for _, code := range conflicts {
				if response.Error.Code == code {
					return nil
				}
			}
		}
	}
	return fmt.Errorf("status %d, body %s", rec.Code, rec.Body)
}

func linkedShopOrderWithRefundCleanup(t *testing.T, pool *pgxpool.Pool, checkoutID, paymentID uuid.UUID) uuid.UUID {
	t.Helper()
	var shopID uuid.UUID
	if err := pool.QueryRow(t.Context(), `SELECT id FROM shop_orders WHERE checkout_session_id = $1`, checkoutID).Scan(&shopID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM worker_jobs WHERE job_type = 'checkout.late_payment_email'
			AND payload->>'payment_intent_id' = $1`, paymentID.String()); err != nil {
			t.Errorf("late payment email cleanup: %v", err)
		}
		if _, err := pool.Exec(context.Background(), `DELETE FROM late_payments WHERE payment_intent_id = $1`, paymentID); err != nil {
			t.Errorf("late payment cleanup: %v", err)
		}
		if _, err := pool.Exec(context.Background(), `DELETE FROM refunds WHERE payment_intent_id = $1`, paymentID); err != nil {
			t.Errorf("refund cleanup: %v", err)
		}
	})
	return shopID
}

func TestSharedCartWebhookRetriesWithoutWaitingForReservation(t *testing.T) {
	pool := integrationPool(t)
	f := newAllPayFixture(t, t.Context(), pool, "cart-webhook-lock")
	t.Cleanup(f.cleanup)
	variant := installCheckoutShopFixture(t, pool, f.hostedOrgFixture)
	provider := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, provider)
	checkoutID, _ := startLinkedShopForCloseTest(t, f, srv, variant, 1)
	provider.markPaid(t, checkoutID.String())
	ctx := t.Context()
	q := gen.New(pool)
	cs, err := q.GetCheckoutSessionByID(ctx, checkoutID)
	if err != nil {
		t.Fatal(err)
	}
	pi, err := q.GetPaymentIntentByProviderID(ctx, checkoutID.String())
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	if _, err := q.WithTx(blocker).LockHoldCheckout(ctx, cs.ReservationID); err != nil {
		t.Fatal(err)
	}
	body := f.webhook(t, checkoutID.String(), 1, pi.Amount, f.apiKey)
	requestCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(requestCtx, http.MethodPost, f.configWebhookPath(), bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, req)
	if err := requestCtx.Err(); err != nil {
		t.Fatalf("webhook waited for the reservation: %v", err)
	}
	requireShopCartError(t, rec.Code, rec.Body.Bytes(), http.StatusInternalServerError, "webhook.checkout_completion_failed")
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if after, err := q.GetPaymentIntentByID(ctx, pi.ID); err != nil || after.State != pi.State {
		t.Fatalf("intent after lock refusal=%q, want %q, err=%v", after.State, pi.State, err)
	}
	if code, raw := postAllPayWebhook(t, srv, f.configWebhookPath(), body); code != http.StatusOK {
		t.Fatalf("webhook redelivery=%d %s", code, raw)
	}
	if after, err := q.GetCheckoutSessionByID(ctx, checkoutID); err != nil || after.State != "completed" {
		t.Fatalf("checkout after webhook redelivery=%q, err=%v", after.State, err)
	}
}

func TestSharedCartCancelLocksTicketRowsBeforeShopOrder(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	checkoutID, _ := startLinkedShopForCloseTest(t, f, srv, variant, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	q := gen.New(pool)
	order, err := q.GetOrderByCheckoutSession(ctx, checkoutID)
	if err != nil {
		t.Fatal(err)
	}
	failIntentsOf(t, ctx, pool, checkoutID)
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	if _, err := blocker.Exec(ctx, `SELECT id FROM shop_orders WHERE checkout_session_id = $1 FOR UPDATE`, checkoutID); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var result hcheckout.BuyerCancelResult
	var cancelErr error
	go func() {
		defer close(done)
		result, cancelErr = hcheckout.CancelUnpaidCheckout(ctx, pool, q, nil, hcheckout.BuyerCancelInput{
			CheckoutSessionID: checkoutID, Now: time.Now().UTC(),
		})
	}()
	defer func() {
		_ = blocker.Rollback(context.Background())
		<-done
	}()
	waitForDatabaseBlocker(t, ctx, pool, blocker.Conn().PgConn().PID(), done)
	for _, row := range []struct {
		table string
		id    uuid.UUID
	}{
		{"checkout_sessions", checkoutID}, {"orders", order.ID}, {"reservations", order.ReservationID},
	} {
		var available uuid.UUID
		err := blocker.QueryRow(ctx, `SELECT id FROM `+row.table+` WHERE id = $1 FOR UPDATE SKIP LOCKED`, row.id).Scan(&available)
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("cancellation waiting for the shop order did not lock %s: %v", row.table, err)
		}
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if cancelErr != nil || result.Outcome != hcheckout.BuyerCancelCancelled {
		t.Fatalf("cancellation=%+v err=%v", result, cancelErr)
	}
	assertLinkedShopHold(t, pool, checkoutID, shop.StatusCancelled, 1)
	assertLinkedAvailable(t, q, f, variant, 4)
}

func TestShopOrderShortageParallelAndSettled(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	checkout, _ := startLinkedShopForCloseTest(t, f, srv, variant, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pi, err := gen.New(pool).GetPaymentIntentByProviderID(ctx, checkout.String())
	if err != nil {
		t.Fatal(err)
	}
	id := linkedShopOrderWithRefundCleanup(t, pool, checkout, pi.ID)
	shopCartExec(t, pool, `UPDATE payment_intents SET state='succeeded', succeeded_at=now() WHERE id=$1`, pi.ID)
	shopCartExec(t, pool, `UPDATE shop_orders SET status='manual_review', review_reason='late_payment_no_stock',
		paid_at=now(), payment_intent_id=$2 WHERE id=$1`, id, pi.ID)
	t.Cleanup(func() {
		if _, err := pool.Exec(context.WithoutCancel(t.Context()), `DELETE FROM worker_jobs WHERE job_type=$1 AND payload->>'order_id'=$2`, shop.JobTypeOrderEmail, id.String()); err != nil {
			t.Error(err)
		}
	})
	svc := shop.New(pool, nil)
	resolve := func() (shop.ResolveResult, error) {
		return svc.Resolve(ctx, shop.ResolveInput{OrgID: f.orgID, OrderID: id, Action: shop.ResolveRefundAndCancel,
			IdempotencyKey: uuid.NewString(), RequestedBy: uuid.NewString()})
	}
	start := make(chan struct{})
	type answer struct {
		result shop.ResolveResult
		err    error
	}
	answers := make(chan answer, 2)
	for range 2 {
		go func() {
			<-start
			r, e := resolve()
			answers <- answer{r, e}
		}()
	}
	close(start)
	a, b := <-answers, <-answers
	if a.err != nil || b.err != nil || a.result.Refund == nil || b.result.Refund == nil ||
		a.result.Refund.ID != b.result.Refund.ID || a.result.Replayed == b.result.Replayed {
		t.Fatalf("parallel decisions: %+v %+v, errors %v %v", a.result, b.result, a.err, b.err)
	}
	rid := a.result.Refund.ID
	shopCartExec(t, pool, `UPDATE refunds SET state='succeeded', succeeded_at=now() WHERE id=$1`, rid)
	for range 2 {
		r, err := resolve()
		if err != nil || !r.Replayed || r.Order.Status != shop.StatusRefunded || r.Refund == nil || r.Refund.ID != rid || r.Refund.Amount != r.Order.Total {
			t.Fatalf("settled decision: %+v, %v", r, err)
		}
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM refunds WHERE shop_order_id=$1`, id).Scan(&count); err != nil || count != 1 {
		t.Fatalf("refunds: %d, %v", count, err)
	}
}

func TestSharedCartRefundLocksPaymentBeforeShopOrder(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	checkoutID, _ := startLinkedShopForCloseTest(t, f, srv, variant, 1)
	q := gen.New(pool)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pi, err := q.GetPaymentIntentByProviderID(ctx, checkoutID.String())
	if err != nil {
		t.Fatal(err)
	}
	shopID := linkedShopOrderWithRefundCleanup(t, pool, checkoutID, pi.ID)
	// Start at the paid state for the real refund path. Linked fulfillment is
	// added in stage 3; no provider call is needed to test refund creation.
	shopCartExec(t, pool, `UPDATE payment_intents SET state = 'succeeded' WHERE id = $1`, pi.ID)
	shopCartExec(t, pool, `UPDATE shop_orders SET status = 'paid', paid_at = now(), payment_intent_id = $2 WHERE id = $1`, shopID, pi.ID)
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.Background()) }()
	if _, err := q.WithTx(blocker).GetPaymentIntentByIDForUpdate(ctx, pi.ID); err != nil {
		t.Fatal(err)
	}
	refund := shop.New(pool, nil)
	done := make(chan struct{})
	var result shop.RefundResult
	var refundErr error
	go func() {
		defer close(done)
		result, refundErr = refund.Refund(ctx, shop.RefundInput{OrgID: f.orgID, OrderID: shopID, IdempotencyKey: "refund-lock-order"})
	}()
	defer func() {
		_ = blocker.Rollback(context.Background())
		<-done
	}()
	waitForDatabaseBlocker(t, ctx, pool, blocker.Conn().PgConn().PID(), done)
	// The refund must wait for the payment with the shop order still unlocked,
	// so a transaction that owns the payment can proceed to the same shop row.
	var locked uuid.UUID
	lockErr := blocker.QueryRow(ctx, `SELECT id FROM shop_orders WHERE id = $1 FOR UPDATE SKIP LOCKED`, shopID).Scan(&locked)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if lockErr != nil || locked != shopID {
		t.Errorf("shop order was locked while the refund waited for payment: %v", lockErr)
	}
	committed, err := q.SumNonFailedRefundsByIntent(ctx, pi.ID)
	if refundErr != nil || result.Refund.ID == uuid.Nil || err != nil || committed != pi.ShopAmount || committed > pi.Amount {
		t.Fatalf("refund=%+v err=%v, committed=%d, shop part=%d, payment=%d, query error=%v",
			result.Refund, refundErr, committed, pi.ShopAmount, pi.Amount, err)
	}
}
