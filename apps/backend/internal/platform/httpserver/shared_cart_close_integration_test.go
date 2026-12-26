//go:build integration

package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/holdclose"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/horders"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func assertLinkedShopHold(t *testing.T, db gen.DBTX, checkout uuid.UUID, status string, releases int) {
	t.Helper()
	var got string
	var moves int
	err := db.QueryRow(t.Context(), `
		SELECT o.status, (SELECT count(*) FROM shop_stock_moves m WHERE m.order_id = o.id AND m.reason = 'release')
		FROM shop_orders o WHERE o.checkout_session_id = $1 AND o.origin = 'ticket_cart'`,
		checkout).Scan(&got, &moves)
	if err != nil || got != status || moves != releases {
		t.Fatalf("checkout %s shop status=%q release moves=%d err=%v, want %q and %d", checkout, got, moves, err, status, releases)
	}
}

func assertLinkedAvailable(t *testing.T, q *gen.Queries, f *allpayFixture, variant uuid.UUID, want int) {
	t.Helper()
	rows, err := q.ReadShopVariantsForCheckout(t.Context(), f.orgID, []uuid.UUID{variant})
	if err != nil || len(rows) != 1 || shop.Available(rows[0].ShopVariantRow) != want {
		t.Fatalf("available for %s: rows=%+v err=%v, want %d", variant, rows, err, want)
	}
}

func TestCloseLinkedShopBuyerCancelAndShrinkRollBack(t *testing.T) {
	for _, path := range []string{"buyer cancel", "empty hold"} {
		t.Run(path, func(t *testing.T) {
			pool := integrationPool(t)
			f, variant, srv := newCheckoutShopItemsFixture(t, pool)
			started, _ := prepareCheckoutWithShopItems(t, srv, f, variant)
			id := uuid.MustParse(started.CheckoutSession.ID)
			ctx := t.Context()
			q := gen.New(pool)
			checkout, err := q.GetCheckoutSessionByID(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			txq := q.WithTx(tx)
			switch path {
			case "buyer cancel":
				result, written, err := hcheckout.CancelUnpaidCheckoutTx(ctx, tx, txq, nil, hcheckout.BuyerCancelInput{
					CheckoutSessionID: id, Now: time.Now().UTC(),
				})
				if err != nil || !written || result.Outcome != hcheckout.BuyerCancelCancelled {
					t.Fatalf("cancel = %+v, written=%t, err=%v", result, written, err)
				}
			case "empty hold":
				result, err := hcheckout.ShrinkHoldTx(ctx, txq, hcheckout.HoldMutationInput{
					ReservationID: checkout.ReservationID,
					GATiers:       []hcheckout.HoldTierQuantity{{TierID: f.tierID, Quantity: 2}},
				})
				if err != nil || !result.Cancelled {
					t.Fatalf("shrink cancelled=%t, err=%v", result.Cancelled, err)
				}
			}
			assertLinkedShopHold(t, tx, id, shop.StatusCancelled, 1)
			assertLinkedAvailable(t, txq, f, variant, 4)
			assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
			assertLinkedAvailable(t, q, f, variant, 3)
		})
	}
}

func TestCloseLinkedShopOrderExpiryRollsBack(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	started, _ := prepareCheckoutWithShopItems(t, srv, f, variant)
	id := uuid.MustParse(started.CheckoutSession.ID)
	ctx := t.Context()
	q := gen.New(pool)
	shopCartExec(t, pool, `UPDATE orders SET expires_at = now() - interval '1 minute' WHERE checkout_session_id = $1`, id)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	txq := q.WithTx(tx)
	if _, err := ordering.RunExpireSweep(ctx, txq, time.Now(), 200, nil); err != nil {
		t.Fatal(err)
	}
	assertLinkedShopHold(t, tx, id, shop.StatusExpired, 1)
	assertLinkedAvailable(t, txq, f, variant, 4)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
	assertLinkedAvailable(t, q, f, variant, 3)
}

func TestCloseLinkedShopHoldExtensionKeepsStock(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	started, _ := prepareCheckoutWithShopItems(t, srv, f, variant)
	id := uuid.MustParse(started.CheckoutSession.ID)
	ctx := t.Context()
	q := gen.New(pool)
	checkout, err := q.GetCheckoutSessionByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	shopCartExec(t, pool, `UPDATE reservations SET expires_at = now() - interval '1 minute' WHERE id = $1`, checkout.ReservationID)
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, err := hcheckout.SetHoldExpiryTx(ctx, q.WithTx(tx), checkout.ReservationID, time.Now().Add(time.Hour))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := hcheckout.NewReservationProcessor(pool, q, logger).WithCheckoutQueries(q).ProcessExpiredReservations(ctx, 200); err != nil {
		t.Fatal(err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
	assertLinkedAvailable(t, q, f, variant, 3)
	var noDeadline bool
	if err := pool.QueryRow(ctx, `SELECT expires_at IS NULL FROM shop_orders WHERE checkout_session_id = $1`, id).Scan(&noDeadline); err != nil || !noDeadline {
		t.Fatalf("linked order must follow the hold deadline: expires_at is null=%t err=%v", noDeadline, err)
	}
}

type failLinkedShopReleaseTx struct{ pgx.Tx }

func (tx failLinkedShopReleaseTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if len(args) == 3 && args[2] == shop.MoveRelease {
		return pgconn.CommandTag{}, errors.New("injected stock release failure")
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

type failLinkedShopReleasePool struct{ *pgxpool.Pool }

func (p failLinkedShopReleasePool) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := p.Pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return failLinkedShopReleaseTx{tx}, nil
}

func TestCloseLinkedShopReservationExpiryIsAtomic(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	started, _ := prepareCheckoutWithShopItems(t, srv, f, variant)
	id := uuid.MustParse(started.CheckoutSession.ID)
	ctx := t.Context()
	q := gen.New(pool)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	shopCartExec(t, pool, `UPDATE reservations SET expires_at = now() - interval '1 minute'
		WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, id)

	for _, fail := range []bool{true, false} {
		var starter hcheckout.TxStarter = pool
		wantCheckout, wantShop, wantHeld, wantMoves := "expired", shop.StatusExpired, int64(0), 1
		if fail {
			starter = failLinkedShopReleasePool{pool}
			wantCheckout, wantShop, wantHeld, wantMoves = "pricing_confirmed", shop.StatusPendingPayment, 2, 0
		}
		processor := hcheckout.NewReservationProcessor(starter, q, logger).WithCheckoutQueries(q)
		if _, err := processor.ProcessExpiredReservations(ctx, 200); err != nil {
			t.Fatal(err)
		}
		cs, err := q.GetCheckoutSessionByID(ctx, id)
		if err != nil || cs.State != wantCheckout || heldOf(t, ctx, pool, f.sessionID) != wantHeld {
			t.Fatalf("expiry failure injected=%t checkout state=%q err=%v", fail, cs.State, err)
		}
		assertLinkedShopHold(t, pool, id, wantShop, wantMoves)
	}
}

func closeLinkedShopHoldForTest(t *testing.T, pool *pgxpool.Pool, reservationID uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	mark, claimed, err := claimForClose(ctx, pool, reservationID)
	if err != nil || !claimed {
		t.Fatalf("claim hold: claimed=%t err=%v", claimed, err)
	}
	intentIDs, err := gen.New(pool).LockPaymentAttemptsOfReservation(ctx, reservationID)
	if err != nil {
		t.Fatal(err)
	}
	released, err := holdclose.NewPGStore(pool).Release(ctx, reservationID, mark, intentIDs)
	if err != nil || !released {
		t.Fatalf("close hold: released=%t err=%v", released, err)
	}
}

func TestCloseLinkedShopHoldClose(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	started, _ := prepareCheckoutWithShopItems(t, srv, f, variant)
	id := uuid.MustParse(started.CheckoutSession.ID)
	q := gen.New(pool)
	before, err := q.GetCheckoutSessionByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
	closeLinkedShopHoldForTest(t, pool, before.ReservationID)
	after, err := q.GetCheckoutSessionByID(t.Context(), id)
	if err != nil || after.State != "expired" || heldOf(t, t.Context(), pool, f.sessionID) != 0 {
		t.Fatalf("closed checkout state=%q err=%v", after.State, err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusExpired, 1)
	assertLinkedAvailable(t, q, f, variant, 4)
}

func TestCloseLinkedShopHoldCloseRequiresProviderConfirmation(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	id, _ := startLinkedShopForCloseTest(t, f, srv, variant, 1)
	ctx := t.Context()
	q := gen.New(pool)
	cs, err := q.GetCheckoutSessionByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	mark, claimed, err := claimForClose(ctx, pool, cs.ReservationID)
	if err != nil || !claimed {
		t.Fatalf("claim hold: claimed=%t err=%v", claimed, err)
	}
	if released, err := holdclose.NewPGStore(pool).Release(ctx, cs.ReservationID, mark, nil); err != nil || released {
		t.Fatalf("unconfirmed close: released=%t err=%v", released, err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
	closeLinkedShopHoldForTest(t, pool, cs.ReservationID)
	assertLinkedShopHold(t, pool, id, shop.StatusExpired, 1)
}

func TestCloseLinkedShopAbandonIsAtomic(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	started, _ := prepareCheckoutWithShopItems(t, srv, f, variant)
	id := uuid.MustParse(started.CheckoutSession.ID)
	q := gen.New(pool)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	router := chi.NewRouter()
	var starter hcheckout.TxStarter = failLinkedShopReleasePool{pool}
	abandon := func(w http.ResponseWriter, r *http.Request) {
		h := hcheckout.New(q, nil, nil, nil, nil, nil, nil, nil, nil, nil, starter, logger,
			hcheckout.PricingRules{}, "", "", nil, nil, nil)
		h.WithRowOrgAccess(func(_ http.ResponseWriter, _ *http.Request, orgID uuid.UUID, write bool, _, _ string) bool {
			return orgID == f.orgID && write
		})
		h.HandleAbandonCheckout(w, r)
	}
	router.Post("/v1/checkout/{id}/abandon", abandon)
	path := "/v1/checkout/" + id.String() + "/abandon"
	failed := httptest.NewRecorder()
	router.ServeHTTP(failed, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil))
	requireShopCartError(t, failed.Code, failed.Body.Bytes(), http.StatusInternalServerError, "checkout.abandon_failed")
	checkout, err := q.GetCheckoutSessionByID(t.Context(), id)
	if err != nil || checkout.State != "pricing_confirmed" {
		t.Fatalf("checkout after rollback: state=%q err=%v", checkout.State, err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
	assertLinkedAvailable(t, q, f, variant, 3)

	starter = pool
	ok := httptest.NewRecorder()
	router.ServeHTTP(ok, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil))
	if ok.Code != http.StatusOK {
		t.Fatalf("abandon = %d %s", ok.Code, ok.Body)
	}
	checkout, err = q.GetCheckoutSessionByID(t.Context(), id)
	if err != nil || checkout.State != "abandoned" {
		t.Fatalf("checkout after abandon: state=%q err=%v", checkout.State, err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusCancelled, 1)
	assertLinkedAvailable(t, q, f, variant, 4)
}

func TestCloseLinkedShopRecoverAfterExpiry(t *testing.T) {
	testCloseLinkedShopRecoverAfterHoldEnds(t, shop.StatusExpired, closeLinkedShopHoldForTest)
}

func TestCloseLinkedShopRecoverAfterReleaseHold(t *testing.T) {
	testCloseLinkedShopRecoverAfterHoldEnds(t, shop.StatusCancelled, func(t *testing.T, pool *pgxpool.Pool, reservationID uuid.UUID) {
		t.Helper()
		if _, err := hcheckout.ReleaseHold(t.Context(), pool, gen.New(pool), reservationID); err != nil {
			t.Fatalf("release hold: %v", err)
		}
	})
}

func testCloseLinkedShopRecoverAfterHoldEnds(t *testing.T, status string, endHold func(*testing.T, *pgxpool.Pool, uuid.UUID)) {
	t.Helper()
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	started, _ := prepareCheckoutWithShopItems(t, srv, f, variant)
	id := uuid.MustParse(started.CheckoutSession.ID)
	q := gen.New(pool)
	ctx := t.Context()
	old, err := q.GetCheckoutSessionByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	endHold(t, pool, old.ReservationID)
	assertLinkedShopHold(t, pool, id, status, 1)

	rec := callCheckoutShopItems(t, srv, http.MethodPost,
		"/v1/public/checkout/"+started.CheckoutToken+"/recover", map[string]any{})
	var recovered struct {
		CheckoutSession struct {
			Total int64 `json:"total"`
		} `json:"checkout_session"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &recovered); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("recover = %d %s", rec.Code, rec.Body)
	}
	current, err := q.GetCheckoutSessionByID(ctx, id)
	if err != nil || current.State != "pricing_confirmed" || current.ReservationID == old.ReservationID {
		t.Fatalf("recovered checkout: state=%q reservation=%s err=%v", current.State, current.ReservationID, err)
	}
	tickets, products, err := hcheckout.PayableTotal(ctx, pool, current)
	if err != nil || tickets <= 0 || products != 0 || recovered.CheckoutSession.Total != tickets {
		t.Fatalf("recovered total=%d: tickets=%d products=%d err=%v", recovered.CheckoutSession.Total, tickets, products, err)
	}
	assertLinkedShopHold(t, pool, id, status, 1)
	assertLinkedAvailable(t, q, f, variant, 4)
}

func startLinkedShopForCloseTest(t *testing.T, f *allpayFixture, srv *Server, variant uuid.UUID, qty int) (uuid.UUID, map[string]any) {
	t.Helper()
	body := f.gaCart(1, "", "")
	body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, qty)}
	body["age_confirmed"] = true
	body["buyer"] = map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
	body["consent"] = map[string]any{"accepted": true}
	body["return_url"] = hostedTicketsBaseURL + "/embed"
	status, raw := f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
	var started hostedStartResponse
	if err := json.Unmarshal(raw, &started); err != nil || status != http.StatusCreated {
		t.Fatalf("checkout start = %d %s", status, raw)
	}
	return uuid.MustParse(started.CheckoutSession.ID), body
}

func TestCloseLinkedShopOpenPaymentOutlivesHold(t *testing.T) {
	// An attempt nobody paid keeps the cart until its page has certainly ended
	// (gen.LinkedPaymentHoldsStockSQL), a payment under way without a limit.
	for state, ended := range map[string]string{
		"created": "40 minutes", "requires_action": "40 minutes", "authorized": "3 days", "processing": "3 days", "manual_review": "3 days",
	} {
		t.Run(state, func(t *testing.T) { testCloseLinkedShopOpenPaymentOutlivesHold(t, state, ended) })
	}
}

func testCloseLinkedShopOpenPaymentOutlivesHold(t *testing.T, state, ended string) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	id, _ := startLinkedShopForCloseTest(t, f, srv, variant, 1)
	ctx := t.Context()
	q := gen.New(pool)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	shopCartExec(t, pool, `UPDATE payment_intents SET state = $2, page_expires_at = NULL WHERE checkout_session_id = $1`, id, state)
	shopCartExec(t, pool, `UPDATE orders SET expires_at = now() - $2::text::interval WHERE checkout_session_id = $1`, id, ended)
	shopCartExec(t, pool, `UPDATE reservations SET expires_at = now() - $2::text::interval
		WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, id, ended)
	if _, err := ordering.RunExpireSweep(ctx, q, time.Now(), 200, logger); err != nil {
		t.Fatal(err)
	}
	if _, err := hcheckout.NewReservationProcessor(pool, q, logger).WithCheckoutQueries(q).ProcessExpiredReservations(ctx, 200); err != nil {
		t.Fatal(err)
	}
	if _, err := shop.New(pool, logger).ExpireDue(ctx); err != nil {
		t.Fatal(err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
	ord, err := q.GetOrderByCheckoutSession(ctx, id)
	if err != nil || ord.Status != ordering.StatusPendingPayment || heldOf(t, ctx, pool, f.sessionID) != 1 {
		t.Fatalf("%s order status=%q err=%v", state, ord.Status, err)
	}
}

func TestCloseLinkedShopReleasedHoldKeepsOpenPaymentStock(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	id, _ := startLinkedShopForCloseTest(t, f, srv, variant, 1)
	ctx := t.Context()
	q := gen.New(pool)
	cs, err := q.GetCheckoutSessionByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hcheckout.ReleaseHold(ctx, pool, q, cs.ReservationID); err != nil {
		t.Fatal(err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
	run := shop.New(pool, slog.New(slog.NewTextHandler(io.Discard, nil))).LinkedShopSweepHandler(&scopedLinkedShopSweepDB{DBTX: pool, checkoutID: id})
	if err := run(ctx, nil); err != nil {
		t.Fatal(err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
	failIntentsOf(t, ctx, pool, id)
	if err := run(ctx, nil); err != nil {
		t.Fatal(err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusCancelled, 1)
}

func TestCloseLinkedShopExpiredAllPayPageReleasesStockAfterReadBack(t *testing.T) {
	pool := integrationPool(t)
	f, variant, _ := newCheckoutShopItemsFixture(t, pool)
	stub := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, stub)
	id, _ := startLinkedShopForCloseTest(t, f, srv, variant, 1)
	ctx := t.Context()
	q := gen.New(pool)
	cs, err := q.GetCheckoutSessionByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var pageExpiry *time.Time
	if err := pool.QueryRow(ctx, `SELECT page_expires_at FROM payment_intents WHERE checkout_session_id = $1`, id).Scan(&pageExpiry); err != nil || pageExpiry == nil {
		t.Fatalf("recorded AllPay page deadline = %v, err=%v", pageExpiry, err)
	}
	if _, err := hcheckout.ReleaseHold(ctx, pool, q, cs.ReservationID); err != nil {
		t.Fatal(err)
	}
	shopCartExec(t, pool, `UPDATE payment_intents SET created_at = now() - interval '1 hour' WHERE checkout_session_id = $1`, id)
	r := testPaymentRecoverer(pool, srv, stub)
	if stats, err := r.ReconcileUnsettledPayments(ctx, 10); err != nil || stats.Settled != 0 {
		t.Fatalf("payable page reconciled as closed: stats=%+v err=%v", stats, err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
	shopCartExec(t, pool, `UPDATE payment_intents SET page_expires_at = now() - interval '30 minutes', provider_checked_at = NULL WHERE checkout_session_id = $1`, id)
	shopCartExec(t, pool, `UPDATE reservations SET expires_at = now() - interval '30 minutes' WHERE id = $1`, cs.ReservationID)
	if stats, err := r.ReconcileUnsettledPayments(ctx, 10); err != nil || stats.Settled != 1 {
		t.Fatalf("expired page still open: stats=%+v err=%v", stats, err)
	}
	run := shop.New(pool, slog.New(slog.NewTextHandler(io.Discard, nil))).LinkedShopSweepHandler(&scopedLinkedShopSweepDB{DBTX: pool, checkoutID: id})
	if err := run(ctx, nil); err != nil {
		t.Fatal(err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusCancelled, 1)
}

// Restrict the real candidate query to this test's checkout. The worker's
// scheduling call is recorded without adding jobs to other tests' queue.
type scopedLinkedShopSweepDB struct {
	gen.DBTX
	checkoutID uuid.UUID
	next       time.Time
}

func (db *scopedLinkedShopSweepDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return db.DBTX.Query(ctx, `SELECT id FROM (`+sql+`) due WHERE id = $2`, append(args, db.checkoutID)...)
}

func (db *scopedLinkedShopSweepDB) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	if len(args) != 2 || args[0] != shop.LinkedShopSweepJobType {
		return pgconn.CommandTag{}, errors.New("unexpected linked shop scheduler call")
	}
	var ok bool
	db.next, ok = args[1].(time.Time)
	if !ok {
		return pgconn.CommandTag{}, errors.New("linked shop scheduler did not pass a deadline")
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func TestCloseLinkedShopSafetySweep(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	id, _ := startLinkedShopForCloseTest(t, f, srv, variant, 1)
	ctx := t.Context()
	q := gen.New(pool)
	shopCartExec(t, pool, `UPDATE checkout_sessions SET state = 'abandoned' WHERE id = $1`, id)
	shopCartExec(t, pool, `UPDATE payment_intents SET state = 'processing' WHERE checkout_session_id = $1`, id)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	db := &scopedLinkedShopSweepDB{DBTX: pool, checkoutID: id}
	run := shop.New(pool, logger).LinkedShopSweepHandler(db)
	before := time.Now()
	if err := run(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if db.next.Before(before.Add(10*time.Minute)) || db.next.After(time.Now().Add(10*time.Minute)) {
		t.Fatalf("next linked shop sweep scheduled for %v", db.next)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
	failIntentsOf(t, ctx, pool, id)
	for range 2 {
		if err := run(ctx, nil); err != nil {
			t.Fatal(err)
		}
		assertLinkedShopHold(t, pool, id, shop.StatusCancelled, 1)
		assertLinkedAvailable(t, q, f, variant, 4)
	}
	if count := strings.Count(logs.String(), "level=WARN"); count != 1 || !strings.Contains(logs.String(), id.String()) {
		t.Fatalf("expected one warning for the repaired checkout, log=%q", logs.String())
	}
}

func TestCloseLinkedShopCancelRetriesReleaseHoldFailure(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	id, _ := startLinkedShopForCloseTest(t, f, srv, variant, 1)
	ctx := t.Context()
	q := gen.New(pool)
	order, err := q.GetOrderByCheckoutSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	beforeHold, err := q.GetReservationByID(ctx, order.ReservationID)
	if err != nil || beforeHold.State != "draft" {
		t.Fatalf("hold before cancel: state=%q err=%v", beforeHold.State, err)
	}

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	failIntentsOf(t, ctx, pool, id)
	var starter hcheckout.TxStarter = failLinkedShopReleasePool{pool}
	router := chi.NewRouter()
	router.Post("/v1/organizations/{org_id}/orders/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		horders.New(q, starter, logger).HandleCancel(w, r)
	})
	path := "/v1/organizations/" + f.orgID.String() + "/orders/" + order.ID.String() + "/cancel"
	res := httptest.NewRecorder()
	router.ServeHTTP(res, httptest.NewRequestWithContext(ctx, http.MethodPost, path, nil))
	if res.Code != http.StatusInternalServerError || !strings.Contains(logs.String(), "injected stock release failure") {
		t.Fatalf("cancel = %d %s, log=%q", res.Code, res.Body, logs.String())
	}
	order, err = q.GetOrderByCheckoutSession(ctx, id)
	if err != nil || order.Status != ordering.StatusCancelled {
		t.Fatalf("order after failed hold release: status=%q err=%v", order.Status, err)
	}
	hold, err := q.GetReservationByID(ctx, order.ReservationID)
	if err != nil || hold.State != beforeHold.State || heldOf(t, ctx, pool, f.sessionID) != 1 {
		t.Fatalf("hold release did not roll back: state=%q want %q err=%v", hold.State, beforeHold.State, err)
	}
	checkout, err := q.GetCheckoutSessionByID(ctx, id)
	if err != nil || checkout.State == "expired" || checkout.State == "abandoned" {
		t.Fatalf("checkout after cancel: state=%q err=%v", checkout.State, err)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
	assertLinkedAvailable(t, q, f, variant, 3)

	starter = pool
	for range 2 {
		res = httptest.NewRecorder()
		router.ServeHTTP(res, httptest.NewRequestWithContext(ctx, http.MethodPost, path, nil))
		if res.Code != http.StatusOK {
			t.Fatalf("retry cancel = %d %s", res.Code, res.Body)
		}
		assertLinkedShopHold(t, pool, id, shop.StatusCancelled, 1)
		assertLinkedAvailable(t, q, f, variant, 4)
	}
}

func TestCloseLinkedShopSupersedeRollsBackOnPriceChange(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	id, body := startLinkedShopForCloseTest(t, f, srv, variant, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	failIntentsOf(t, ctx, pool, id)
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(t.Context()) }()
	if _, err := blocker.Exec(ctx, `UPDATE shop_variants SET price_minor = 800 WHERE id = $1`, variant); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var status int
	var raw []byte
	go func() {
		defer close(done)
		status, raw = f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
	}()
	waitForDatabaseBlocker(t, ctx, pool, blocker.Conn().PgConn().PID(), done)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	requireShopCartError(t, status, raw, http.StatusConflict, "checkout.price_changed")
	assertLinkedShopHold(t, pool, id, shop.StatusPendingPayment, 0)
	q := gen.New(pool)
	if order, err := q.GetOrderByCheckoutSession(ctx, id); err != nil || order.Status != ordering.StatusPendingPayment {
		t.Fatalf("ticket order after price conflict: status=%q err=%v", order.Status, err)
	}
	status, raw = f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
	if status != http.StatusCreated {
		t.Fatalf("replacement = %d %s", status, raw)
	}
	assertLinkedShopHold(t, pool, id, shop.StatusCancelled, 1)
	if order, err := q.GetOrderByCheckoutSession(ctx, id); err != nil || order.Status != ordering.StatusCancelled {
		t.Fatalf("ticket order after replacement: status=%q err=%v", order.Status, err)
	}
}
