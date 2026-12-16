//go:build integration

// payment_apply_checkout_integration_test.go — hcheckout.ApplyProviderEventTx
// (spec 73, S3.5) on a real ticket checkout with a linked shop order, against
// a live database and the real router (only AllPay stubbed).
//
// Every scenario runs twice on fresh fixtures: once through the signed
// AllPay webhook (the HTTP route), once through ApplyProviderEventTx with the
// event the AllPay module makes of the same body. Both must leave the same
// footprint (payment, checkout, order, reservation, shop order and stock,
// worker jobs, late payments, refunds), and the paid case must also leave a
// FIXED expected footprint — both paths run the same code since S3.5, so
// equality alone would not catch a regression in it.
//
// The service-only cases prove the savepoint contract: on a duplicate or an
// error nothing of the call is left on the caller's transaction, and the
// caller's own earlier write survives its commit.
//
// Run with (CI Integration job, or a scratch database):
//
//	go test -tags integration ./apps/backend/internal/platform/httpserver/ \
//	    -run TestApplyProviderEvent
package httpserver

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/observability"
)

// applyFootprint is everything one payment event may change on a checkout
// with a linked shop order.
type applyFootprint struct {
	moneyFootprint
	Reservation string
	Shop        string
	Stock       int
	Events      int
	Letters     int
}

func applyFootprintOf(t *testing.T, ctx context.Context, pool *pgxpool.Pool, csID uuid.UUID) applyFootprint {
	t.Helper()
	fp := applyFootprint{moneyFootprint: moneyFootprintOf(t, ctx, pool, csID, csID.String())}
	err := pool.QueryRow(ctx, `
		SELECT r.state, o.status, v.stock,
		       (SELECT count(*) FROM payment_intent_events e JOIN payment_intents p ON p.id = e.payment_intent_id
		         WHERE p.checkout_session_id = c.id),
		       (SELECT count(*) FROM worker_jobs w JOIN payment_intents p ON w.payload->>'payment_intent_id' = p.id::text
		         WHERE p.checkout_session_id = c.id AND w.job_type = $2)
		  FROM checkout_sessions c
		  JOIN reservations r ON r.id = c.reservation_id
		  JOIN shop_orders o ON o.checkout_session_id = c.id
		  JOIN shop_order_items i ON i.order_id = o.id
		  JOIN shop_variants v ON v.id = i.variant_id
		 WHERE c.id = $1`, csID, latepayment.JobTypeEmail).
		Scan(&fp.Reservation, &fp.Shop, &fp.Stock, &fp.Events, &fp.Letters)
	if err != nil {
		t.Fatalf("apply footprint: %v", err)
	}
	return fp
}

// applyCheckoutCase is one checkout with one shop item, started and ready
// for its payment event.
type applyCheckoutCase struct {
	f     *allpayFixture
	srv   *Server
	stub  *stubAllPayServer
	pool  *pgxpool.Pool
	csID  uuid.UUID
	token string
	pi    gen.PaymentIntentRow
}

func newApplyCheckoutCase(t *testing.T, ctx context.Context, pool *pgxpool.Pool, label string) *applyCheckoutCase {
	t.Helper()
	f, done := lateFixture(t, ctx, pool, label)
	t.Cleanup(done)
	variant := installCheckoutShopFixture(t, pool, f.hostedOrgFixture)
	stub := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, stub)
	start := lateStartCheckout(t, srv, f, map[string]any{
		"shop_items":    []any{checkoutShopItem(f.sessionID, variant, 1)},
		"age_confirmed": true,
	})
	csID := uuid.MustParse(start.CheckoutSession.ID)
	pi, err := gen.New(pool).GetPaymentIntentByProviderID(ctx, csID.String())
	if err != nil || pi.ShopAmount != 700 || pi.State != "created" {
		t.Fatalf("intent = %+v, err = %v; want a created intent with 700 of goods", pi, err)
	}
	return &applyCheckoutCase{f: f, srv: srv, stub: stub, pool: pool, csID: csID, token: start.CheckoutToken, pi: pi}
}

// hook is the signed AllPay paid webhook of the checkout.
func (c *applyCheckoutCase) hook(t *testing.T) []byte {
	return c.f.webhook(t, c.csID.String(), 1, c.pi.Amount, c.f.apiKey)
}

// viaHTTP delivers the hook to the per-config webhook route.
func (c *applyCheckoutCase) viaHTTP(t *testing.T) int {
	t.Helper()
	code, _ := postAllPayWebhook(t, c.srv, c.f.configWebhookPath(), c.hook(t))
	return code
}

// viaService turns the same hook into the module's event (signature and
// paymentstatus read-back, exactly as the route does) and applies it with
// ApplyProviderEventTx on a transaction that first makes a write of its own.
// The transaction is always committed: the savepoint contract says it may be.
func (c *applyCheckoutCase) viaService(t *testing.T, ctx context.Context) (hcheckout.ApplyResult, error) {
	t.Helper()
	ad := allpay.New(allpay.Config{Login: c.f.login, APIKey: c.f.apiKey, BaseURL: c.stub.baseURL()})
	ev, err := ad.VerifyAndParse(ctx, payments.WebhookInput{Body: c.hook(t), Header: http.Header{}})
	if err != nil {
		t.Fatalf("allpay module: %v", err)
	}
	org, cfg := c.f.orgID, c.f.configID
	route := hcheckout.WebhookRoute{
		Kind: observability.RouteKindConfig, ExpectedOrgID: &org, ForeignEventIsOK: true,
		ExpectedProvider: allpay.Name, ConfigID: &cfg, Provider: allpay.Name,
	}
	h := c.srv.checkoutHandler()
	tx, err := c.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `UPDATE organizations SET name = name || ' [caller]' WHERE id = $1`, c.f.orgID); err != nil {
		t.Fatal(err)
	}
	res, applyErr := h.ApplyProviderEventTx(ctx, tx, route, ev)
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit the caller's transaction after outcome %q, err %v: %v", res.Outcome, applyErr, err)
	}
	if applyErr == nil && res.Outcome == hcheckout.ApplyProcessed {
		h.AfterProviderEventCommit(ctx, res)
	}
	var marked bool
	if err := c.pool.QueryRow(ctx, `SELECT name LIKE '% [caller]' FROM organizations WHERE id = $1`, c.f.orgID).Scan(&marked); err != nil || !marked {
		t.Fatalf("the caller's own write was lost (outcome %q, err %v): marked=%v %v", res.Outcome, applyErr, marked, err)
	}
	return res, applyErr
}

func TestApplyProviderEvent_CheckoutWithShopOrder(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()

	type scenario struct {
		name string
		// prepare runs before the event, while the stub still reports the
		// order unpaid; the order is marked paid right after it.
		prepare func(t *testing.T, c *applyCheckoutCase)
		// deliveries: how many times the same event arrives.
		deliveries int
		// wantHTTP is the route's status for the LAST delivery.
		wantHTTP int
		// wantOutcomes are the service outcomes per delivery; an empty
		// string means an *ApplyError with wantErrStatus.
		wantOutcomes  []hcheckout.ApplyOutcome
		wantErrStatus int
		// fixed, when set, is the footprint both paths must leave. An empty
		// Reservation there means "the hold's state before the event".
		fixed *applyFootprint
		// check runs extra assertions on the footprint.
		check func(t *testing.T, fp applyFootprint)
	}
	scenarios := []scenario{
		{
			name:         "paid_then_replayed",
			deliveries:   2,
			wantHTTP:     http.StatusOK,
			wantOutcomes: []hcheckout.ApplyOutcome{hcheckout.ApplyProcessed, hcheckout.ApplyIgnored},
			// Paid once: one issue job, the inline post-commit conversion
			// converted the reservation, the goods are paid and one unit
			// left the stock of 4.
			fixed: &applyFootprint{
				moneyFootprint: moneyFootprint{IntentState: "succeeded", Checkout: "completed", Order: "paid", IssueJobs: 1},
				Reservation:    "converted", Shop: "paid", Stock: 3, Events: 1,
			},
		},
		{
			// A delivery that raced a first one: the (provider id, event
			// type) pair is recorded while the intent is still open. Nothing
			// moves; on the service path the early-refund lookup and the
			// intent lock taken before the duplicate is found are rolled
			// back with the savepoint.
			name: "duplicate_delivery",
			prepare: func(t *testing.T, c *applyCheckoutCase) {
				target := "succeeded"
				if _, err := gen.New(c.pool).InsertPaymentIntentEvent(ctx, c.pi.ID, c.csID.String(), allpay.EventTypePaid, nil, &target); err != nil {
					t.Fatalf("pre-record the event: %v", err)
				}
			},
			deliveries:   1,
			wantHTTP:     http.StatusOK,
			wantOutcomes: []hcheckout.ApplyOutcome{hcheckout.ApplyDuplicate},
			fixed: &applyFootprint{
				moneyFootprint: moneyFootprint{IntentState: "created", Checkout: "pricing_confirmed", Order: "pending_payment"},
				Shop:           "pending_payment", Stock: 4, Events: 1,
			},
		},
		{
			// The goods snapshot disagrees with the order: the shop step
			// fails AFTER the ticket writes. Everything of the event is
			// rolled back; the caller's own write survives.
			name: "error_after_ticket_writes",
			prepare: func(t *testing.T, c *applyCheckoutCase) {
				shopCartExec(t, c.pool, `UPDATE shop_orders SET subtotal = 800, total = 800 WHERE checkout_session_id = $1`, c.csID)
			},
			deliveries:    1,
			wantHTTP:      http.StatusInternalServerError,
			wantOutcomes:  []hcheckout.ApplyOutcome{""},
			wantErrStatus: http.StatusInternalServerError,
			fixed: &applyFootprint{
				moneyFootprint: moneyFootprint{IntentState: "created", Checkout: "pricing_confirmed", Order: "pending_payment"},
				Shop:           "pending_payment", Stock: 4,
			},
		},
		{
			// The buyer cancelled, then the money arrived: a late payment,
			// refunded in full, no tickets.
			name: "late_payment_after_cancel",
			prepare: func(t *testing.T, c *applyCheckoutCase) {
				if code, body := postCancel(t, c.srv, c.token); code != http.StatusOK || body["cancelled"] != true {
					t.Fatalf("cancel = %d %v", code, body)
				}
			},
			deliveries:   1,
			wantHTTP:     http.StatusOK,
			wantOutcomes: []hcheckout.ApplyOutcome{hcheckout.ApplyProcessed},
			check: func(t *testing.T, fp applyFootprint) {
				// A buyer_cancelled late payment is refunded, never completed
				// (TestLatePayment_AfterTheBuyerCancelledIsRefunded): one
				// late_payments row, no issue job, neither the ticket order
				// nor the goods paid, the checkout not completed.
				if fp.LatePayments != 1 || fp.IssueJobs != 0 || fp.Order == "paid" || fp.Shop == "paid" || fp.Checkout == "completed" {
					t.Fatalf("late payment footprint %+v; want one late payment, no tickets, nothing paid or completed", fp)
				}
			},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			var byMode [2]applyFootprint
			var startHold [2]string
			for mode, name := range []string{"http", "service"} {
				c := newApplyCheckoutCase(t, ctx, pool, "s35"+name[:1])
				if err := pool.QueryRow(ctx, `SELECT r.state FROM reservations r JOIN checkout_sessions c ON c.reservation_id = r.id
					WHERE c.id = $1`, c.csID).Scan(&startHold[mode]); err != nil {
					t.Fatal(err)
				}
				// prepare runs while AllPay still reports the order unpaid: the
				// buyer's cancel asks AllPay first and would settle a paid
				// order instead of cancelling it. The money arrives after.
				if sc.prepare != nil {
					sc.prepare(t, c)
				}
				c.stub.markPaid(t, c.csID.String())
				for i := 0; i < sc.deliveries; i++ {
					if name == "http" {
						code := c.viaHTTP(t)
						if i == sc.deliveries-1 && code != sc.wantHTTP {
							t.Fatalf("webhook delivery %d = %d; want %d", i+1, code, sc.wantHTTP)
						}
						continue
					}
					res, applyErr := c.viaService(t, ctx)
					want := sc.wantOutcomes[i]
					if want == "" {
						var ae *hcheckout.ApplyError
						if !errors.As(applyErr, &ae) || ae.Status != sc.wantErrStatus || !ae.Retryable() {
							t.Fatalf("delivery %d: err = %v; want a retryable ApplyError %d", i+1, applyErr, sc.wantErrStatus)
						}
						continue
					}
					if applyErr != nil || res.Outcome != want {
						t.Fatalf("delivery %d: outcome %q err %v; want %q", i+1, res.Outcome, applyErr, want)
					}
				}
				byMode[mode] = applyFootprintOf(t, ctx, pool, c.csID)
			}
			if byMode[0] != byMode[1] {
				t.Fatalf("footprints differ:\n  via HTTP:    %+v\n  via service: %+v", byMode[0], byMode[1])
			}
			if sc.fixed != nil {
				want := *sc.fixed
				if want.Reservation == "" {
					want.Reservation = startHold[1]
				}
				if byMode[1] != want {
					t.Fatalf("footprint %+v; want %+v", byMode[1], want)
				}
			}
			if sc.check != nil {
				sc.check(t, byMode[1])
			}
			t.Logf("%s: %+v", sc.name, byMode[1])
		})
	}
}
