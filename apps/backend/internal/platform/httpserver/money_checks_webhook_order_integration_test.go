//go:build integration

// money_checks_webhook_order_integration_test.go — money-checks audit,
// 2026-12, question 1: what the ticket payment webhook does when Stripe
// delivers events for one payment in an unexpected order.
//
//   - a failing event (checkout.session.expired / async_payment_failed)
//     arrives BEFORE the success of the same Checkout Session;
//   - the success arrives after the reservation hold expired, with the
//     places still free and with the places resold;
//   - a refund event arrives before the payment success.
//
// Each test asserts the behaviour. The audit found two defects here (D2, D3),
// fixed since: a success after a failure and a success after a refund park
// the payment for an operator instead of being dropped or paid.
//
// Run against a FRESH migrated database:
//
//	DATABASE_URL=... go test -count=1 -p 1 -tags integration \
//	    ./apps/backend/internal/platform/httpserver/ -run TestMoneyChecks_
package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// moneyChecksCleanup removes what the late-payment and refund paths write for
// the fixture's organization, which hostedOrgFixture.cleanup does not know
// about. Defer it AFTER the fixture's cleanup so it runs first.
func moneyChecksCleanup(pool *pgxpool.Pool, orgID uuid.UUID) func() {
	return func() {
		ctx := context.Background()
		for _, sql := range []string{
			`DELETE FROM worker_jobs WHERE payload->>'payment_intent_id' IN
			   (SELECT id::text FROM payment_intents WHERE org_id = $1)`,
			`DELETE FROM worker_jobs WHERE payload->>'refund_id' IN
			   (SELECT id::text FROM refunds WHERE org_id = $1)`,
			`DELETE FROM late_payments WHERE org_id = $1`,
			`UPDATE tickets SET refund_id = NULL WHERE refund_id IN (SELECT id FROM refunds WHERE org_id = $1)`,
			`DELETE FROM refund_events WHERE refund_id IN (SELECT id FROM refunds WHERE org_id = $1)`,
			`DELETE FROM refunds WHERE org_id = $1`,
		} {
			_, _ = pool.Exec(ctx, sql, orgID)
		}
	}
}

// stripeSessionEvent is a checkout.session.* event of the given type with no
// money in it (expired, async failure).
func stripeSessionEvent(eventType, sessionID, status, paymentStatus string) []byte {
	raw, _ := json.Marshal(map[string]any{
		"id":   "evt_mc_" + uuid.NewString()[:12],
		"type": eventType,
		"data": map[string]any{"object": map[string]any{
			"id": sessionID, "object": "checkout.session", "status": status, "payment_status": paymentStatus,
		}},
	})
	return raw
}

type moneyFootprint struct {
	IntentState  string
	FailureCode  string
	Checkout     string
	Order        string
	IssueJobs    int
	LatePayments int
	Refunds      int
}

func moneyFootprintOf(t *testing.T, ctx context.Context, pool *pgxpool.Pool, csID uuid.UUID, providerID string) moneyFootprint {
	t.Helper()
	var m moneyFootprint
	var failure *string
	err := pool.QueryRow(ctx, `
		SELECT pi.state, pi.failure_code, cs.state, COALESCE(o.status, ''),
		       (SELECT count(*) FROM worker_jobs WHERE job_type = 'checkout.issue_tickets'
		            AND payload->>'checkout_session_id' = cs.id::text),
		       (SELECT count(*) FROM late_payments WHERE payment_intent_id = pi.id),
		       (SELECT count(*) FROM refunds WHERE payment_intent_id = pi.id)
		  FROM payment_intents pi
		  JOIN checkout_sessions cs ON cs.id = pi.checkout_session_id
		  LEFT JOIN orders o ON o.checkout_session_id = cs.id
		 WHERE pi.provider_payment_id = $1 AND cs.id = $2`, providerID, csID).
		Scan(&m.IntentState, &failure, &m.Checkout, &m.Order, &m.IssueJobs, &m.LatePayments, &m.Refunds)
	if err != nil {
		t.Fatalf("money footprint: %v", err)
	}
	if failure != nil {
		m.FailureCode = *failure
	}
	return m
}

// TestMoneyChecks_FailureBeforeSuccess_SuccessIsParked — 1(a), defect D3. A
// failing checkout.session.* event is delivered before the paid
// checkout.session.completed of the same session. The failure makes the
// intent failed; the later success used to be answered 200 processed:false
// "already in a terminal state" and the captured money was lost from sight
// (the reconcile job lists only non-terminal intents). Now the paid event
// parks the intent (failure_code paid_after_failure), the checkout and the
// order in manual_review — never tickets — and the ops watchdog alerts.
func TestMoneyChecks_FailureBeforeSuccess_SuccessIsParked(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "mcfail")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()
	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	if _, err := gen.New(pool).InsertGAUnits(ctx, f.sessionID, "ga|t1", 5, &f.tierID, 20); err != nil {
		t.Fatalf("more places: %v", err)
	}

	for _, first := range []struct{ eventType, status, paymentStatus, wantCode string }{
		{"checkout.session.expired", "expired", "unpaid", "session_expired"},
		{"checkout.session.async_payment_failed", "complete", "unpaid", ""},
	} {
		t.Run(first.eventType, func(t *testing.T) {
			csID, total, providerID := startHostedCheckout(t, ctx, srv, f)
			failBody := stripeSessionEvent(first.eventType, providerID, first.status, first.paymentStatus)
			code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), failBody, f.webhookSecret)
			if code != http.StatusOK || !processed(t, body) {
				t.Fatalf("%s = %d; body %s; want 200 processed", first.eventType, code, body)
			}
			afterFail := moneyFootprintOf(t, ctx, pool, csID, providerID)
			if afterFail.IntentState != "failed" || (first.wantCode != "" && afterFail.FailureCode != first.wantCode) {
				t.Fatalf("after %s: %+v; want intent failed (%s)", first.eventType, afterFail, first.wantCode)
			}

			// The money is taken after all and Stripe reports it.
			paid := stripeSessionCompletedWithAmount(providerID, "pi_mcfail_"+uuid.NewString()[:8], total, "eur")
			code, body = postSignedWebhookTo(t, srv, f.configWebhookPath(), paid, f.webhookSecret)
			if code != http.StatusOK {
				t.Fatalf("paid event after the failure = %d; body %s", code, body)
			}
			after := moneyFootprintOf(t, ctx, pool, csID, providerID)
			t.Logf("paid event after %s: answer %s; state %+v", first.eventType, body, after)

			// D3 fixed: the money is captured, so the success is not dropped.
			// The payment, the checkout and the order are parked in
			// manual_review for an operator; nothing is issued.
			if !processed(t, body) {
				t.Fatalf("the success after a failure was not processed (%s); want it parked for review", body)
			}
			if after.IntentState != "manual_review" || after.FailureCode != "paid_after_failure" ||
				after.Order != "manual_review" || after.Checkout != "manual_review" {
				t.Fatalf("after the paid event: %+v; want intent, checkout and order in manual_review (paid_after_failure)", after)
			}
			if after.IssueJobs != 0 || after.LatePayments != 0 || after.Refunds != 0 {
				t.Fatalf("tickets, a late payment or a refund after the parked success: %+v", after)
			}

			// A replay of the same event and a later paid event of another type
			// change nothing and issue nothing.
			code, body = postSignedWebhookTo(t, srv, f.configWebhookPath(), paid, f.webhookSecret)
			if code != http.StatusOK || processed(t, body) {
				t.Fatalf("replayed paid event = %d %s; want 200 processed:false", code, body)
			}
			async := stripeSessionCompletedWithAmount(providerID, "pi_mcfail2_"+uuid.NewString()[:8], total, "eur")
			async = []byte(strings.Replace(string(async), "checkout.session.completed", "checkout.session.async_payment_succeeded", 1))
			code, body = postSignedWebhookTo(t, srv, f.configWebhookPath(), async, f.webhookSecret)
			if code != http.StatusOK || processed(t, body) {
				t.Fatalf("async success after the parked payment = %d %s; want 200 processed:false", code, body)
			}
			// A failing event cannot end the review silently either.
			expired := stripeSessionEvent("checkout.session.expired", providerID, "expired", "unpaid")
			code, body = postSignedWebhookTo(t, srv, f.configWebhookPath(), expired, f.webhookSecret)
			if code != http.StatusOK || processed(t, body) {
				t.Fatalf("failing event after the parked payment = %d %s; want 200 processed:false", code, body)
			}
			if again := moneyFootprintOf(t, ctx, pool, csID, providerID); again != after {
				t.Fatalf("state moved after the replays: %+v -> %+v", after, again)
			}
			// The order went to manual_review through ordering, with its event.
			var reviewEvents int
			_ = pool.QueryRow(ctx, `SELECT count(*) FROM order_events e JOIN orders o ON o.id = e.order_id
				WHERE o.checkout_session_id = $1 AND e.type = 'manual_review' AND e.payload->>'reason' = 'paid_after_failure'`, csID).Scan(&reviewEvents)
			if reviewEvents != 1 {
				t.Fatalf("order manual_review events = %d; want 1", reviewEvents)
			}

			// The ops watchdog alerts on the parked payment.
			pi, _ := gen.New(pool).GetPaymentIntentByProviderID(ctx, providerID)
			requireManualReviewAlert(t, ctx, pool, pi.ID, csID, "paid_after_failure")
		})
	}
}

// requireManualReviewAlert runs the ops watchdog once and asserts it raised
// the manual_review alert of the payment intent, naming reason.
func requireManualReviewAlert(t *testing.T, ctx context.Context, pool *pgxpool.Pool, piID uuid.UUID, csID uuid.UUID, reason string) {
	t.Helper()
	fp := "manual_review:payment_intent:" + piID.String()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM ops_alerts WHERE fingerprint IN
			($1, 'manual_review:checkout_session:' || $2::text,
			 (SELECT 'manual_review:order:' || id::text FROM orders WHERE checkout_session_id = $2 LIMIT 1))`, fp, csID)
	})
	notifier := &embeddedRecordingNotifier{}
	if err := opswatchdog.NewHandler(opswatchdog.Options{Pool: pool, Notifier: notifier})(ctx, nil); err != nil {
		t.Fatalf("watchdog run: %v", err)
	}
	alert, err := opswatchdog.NewPGAlertStore(pool).Get(ctx, fp)
	if err != nil || alert == nil || alert.ResolvedAt != nil {
		t.Fatalf("ops alert %s = %+v (err %v); want an open manual_review alert", fp, alert, err)
	}
	if fmt.Sprint(alert.Details["reason"]) != reason {
		t.Fatalf("ops alert %s reason %v; want %s", fp, alert.Details["reason"], reason)
	}
	if !notifier.contains(reason) {
		t.Fatalf("no ops message names %s; sent: %v", reason, notifier.all())
	}
}

// TestMoneyChecks_SuccessAfterHoldExpired_PlacesFree — 1(b), places still
// free: the late-payment path (late_payment.go) takes the SAME places again
// on a new reservation, pays the order and queues the tickets.
func TestMoneyChecks_SuccessAfterHoldExpired_PlacesFree(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "mclatefree")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()
	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	q := gen.New(pool)

	csID, total, providerID := startHostedCheckout(t, ctx, srv, f)
	before, _ := q.GetOrderByCheckoutSession(ctx, csID)
	expireHold(t, ctx, pool, csID)

	paid := stripeSessionCompletedWithAmount(providerID, "pi_mclate_"+uuid.NewString()[:8], total, "eur")
	code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), paid, f.webhookSecret)
	if code != http.StatusOK {
		t.Fatalf("late paid event = %d; body %s", code, body)
	}
	after := moneyFootprintOf(t, ctx, pool, csID, providerID)
	t.Logf("late paid event, places free: %s; state %+v", body, after)
	var lateCase, outcome string
	_ = pool.QueryRow(ctx, `SELECT late_case, outcome FROM late_payments WHERE payment_intent_id =
		(SELECT id FROM payment_intents WHERE provider_payment_id = $1)`, providerID).Scan(&lateCase, &outcome)
	if after.IntentState != "succeeded" || after.Checkout != "completed" || after.Order != "paid" || after.IssueJobs != 1 {
		t.Fatalf("after a late payment with free places: %+v; want succeeded/completed/paid with one issue job", after)
	}
	if outcome != latepayment.OutcomeReacquired {
		t.Fatalf("late payment %s/%s; want outcome reacquired", lateCase, outcome)
	}
	cs, _ := q.GetCheckoutSessionByID(ctx, csID)
	if cs.ReservationID == before.ReservationID {
		t.Fatalf("the places must be held again on a NEW reservation")
	}
	var held int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM session_seats WHERE reservation_id = $1 AND status IN ('held','sold')`, cs.ReservationID).Scan(&held)
	if held == 0 {
		t.Fatalf("the re-acquired reservation holds no places")
	}
}

// TestMoneyChecks_SuccessAfterHoldExpired_PlacesResold — 1(b), places gone:
// no tickets are issued for places another buyer took; a full refund is
// recorded (refunds row in provider_pending, refund.sweep sends it) and the
// buyer is written to.
func TestMoneyChecks_SuccessAfterHoldExpired_PlacesResold(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "mclatesold")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()
	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())

	csID, total, providerID := startHostedCheckout(t, ctx, srv, f)
	expireHold(t, ctx, pool, csID)
	// Somebody else bought every place meanwhile.
	if _, err := pool.Exec(ctx, `UPDATE session_seats SET status = 'sold' WHERE session_id = $1 AND kind = 'ga_unit'`, f.sessionID); err != nil {
		t.Fatal(err)
	}

	paid := stripeSessionCompletedWithAmount(providerID, "pi_mcsold_"+uuid.NewString()[:8], total, "eur")
	code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), paid, f.webhookSecret)
	if code != http.StatusOK {
		t.Fatalf("late paid event = %d; body %s", code, body)
	}
	after := moneyFootprintOf(t, ctx, pool, csID, providerID)
	t.Logf("late paid event, places resold: %s; state %+v", body, after)
	var lateCase, outcome, refundState string
	var refundAmount int64
	_ = pool.QueryRow(ctx, `SELECT lp.late_case, lp.outcome, COALESCE(r.state, ''), COALESCE(r.amount, 0)
		  FROM late_payments lp LEFT JOIN refunds r ON r.id = lp.refund_id
		 WHERE lp.payment_intent_id = (SELECT id FROM payment_intents WHERE provider_payment_id = $1)`, providerID).
		Scan(&lateCase, &outcome, &refundState, &refundAmount)
	if after.IntentState != "succeeded" || after.IssueJobs != 0 || after.Order == "paid" {
		t.Fatalf("tickets queued or order paid for resold places: %+v", after)
	}
	if outcome != latepayment.OutcomeRefundRequested || refundAmount != total || refundState != "provider_pending" {
		t.Fatalf("late payment %s/%s refund %s %d; want refund_requested with a provider_pending refund of %d",
			lateCase, outcome, refundState, refundAmount, total)
	}
	var mails int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND payload->>'payment_intent_id' =
		(SELECT id::text FROM payment_intents WHERE provider_payment_id = $2)`, latepayment.JobTypeEmail, providerID).Scan(&mails)
	if mails != 1 {
		t.Fatalf("late payment letters queued = %d; want 1", mails)
	}
}

// TestMoneyChecks_RefundEventBeforeSuccess — 1(c), defect D2. The organizer
// refunds the payment in the Stripe dashboard before arena has processed the
// checkout.session.completed (a delayed or failed first delivery). The
// refund.updated event names the pi_…, which arena does not know yet
// (provider_charge_ref is written by the completed event). It used to be
// acknowledged and forgotten, and the later success shipped tickets for money
// that already went back. Now the event is still acknowledged 200 (Stripe
// must not retry it) but remembered in early_provider_refunds, and the
// success that names the same pi_… parks the payment, the checkout and the
// order in manual_review (refunded_before_payment) instead of paying the
// order; the ops watchdog alerts.
func TestMoneyChecks_RefundEventBeforeSuccess(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "mcrefund")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()
	stub := newStubStripe(t)
	srv := buildHostedCheckoutServer(t, pool, stub.baseURL())

	csID, total, providerID := startHostedCheckout(t, ctx, srv, f)
	chargeRef := "pi_mcrefund_" + uuid.NewString()[:8]
	refundID := "re_mcrefund_" + uuid.NewString()[:8]
	// What Stripe would answer when arena reads things back.
	stub.sessionPI = chargeRef
	stub.setRefund(refundID, "succeeded", int(total), "eur", chargeRef)

	refundEvent, _ := json.Marshal(map[string]any{
		"id": "evt_mcrefund_" + uuid.NewString()[:8], "type": "refund.updated",
		"data": map[string]any{"object": map[string]any{
			"id": refundID, "object": "refund", "status": "succeeded", "amount": total,
			"currency": "eur", "payment_intent": chargeRef,
		}},
	})
	code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), refundEvent, f.webhookSecret)
	t.Logf("refund event before the payment: %d %s", code, body)
	if code != http.StatusOK {
		t.Fatalf("refund event before the payment = %d; body %s (a non-200 would make Stripe redeliver — re-check the finding)", code, body)
	}
	if processed(t, body) {
		t.Fatalf("the early refund event was processed (%s); the audit expected it dropped — re-check the finding", body)
	}
	var stored, unresolved int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM refunds WHERE provider_refund_id = $1`, refundID).Scan(&stored)
	// An unresolved provider refund is recorded as an audit event (the
	// operator alert source, refunds/provider_events.go).
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE resource_type = 'provider_refund' AND resource_id = $1`, refundID).Scan(&unresolved)
	if stored != 0 || unresolved != 0 {
		t.Fatalf("the early refund left %d refunds and %d unresolved rows; want none (it is only remembered)", stored, unresolved)
	}
	var remembered int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM early_provider_refunds WHERE org_id = $1 AND provider_refund_id = $2
		AND provider_charge_ref = $3 AND matched_payment_intent_id IS NULL`, f.orgID, refundID, chargeRef).Scan(&remembered)
	if remembered != 1 {
		t.Fatalf("early refunds remembered = %d; want 1", remembered)
	}
	// A replay of the refund event is remembered once.
	if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), refundEvent, f.webhookSecret); code != http.StatusOK {
		t.Fatalf("replayed refund event = %d %s", code, body)
	}

	paid := stripeSessionCompletedWithAmount(providerID, chargeRef, total, "eur")
	code, body = postSignedWebhookTo(t, srv, f.configWebhookPath(), paid, f.webhookSecret)
	if code != http.StatusOK || !processed(t, body) {
		t.Fatalf("paid event after the refund = %d; body %s", code, body)
	}
	after := moneyFootprintOf(t, ctx, pool, csID, providerID)
	t.Logf("paid event after the refund: state %+v", after)
	if after.IntentState != "manual_review" || after.FailureCode != "refunded_before_payment" ||
		after.Order != "manual_review" || after.Checkout != "manual_review" {
		t.Fatalf("after the success: %+v; want intent, checkout and order in manual_review (refunded_before_payment)", after)
	}
	if after.IssueJobs != 0 || after.LatePayments != 0 {
		t.Fatalf("tickets or a late payment for money already refunded: %+v", after)
	}
	pi, err := gen.New(pool).GetPaymentIntentByProviderID(ctx, providerID)
	if err != nil {
		t.Fatal(err)
	}
	var matched int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM early_provider_refunds WHERE org_id = $1 AND provider_refund_id = $2
		AND matched_payment_intent_id = $3`, f.orgID, refundID, pi.ID).Scan(&matched)
	if matched != 1 {
		t.Fatalf("the early refund was not matched to the payment (%d)", matched)
	}
	// A replay of the success changes nothing.
	if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), paid, f.webhookSecret); code != http.StatusOK || processed(t, body) {
		t.Fatalf("replayed paid event = %d %s; want 200 processed:false", code, body)
	}
	if again := moneyFootprintOf(t, ctx, pool, csID, providerID); again.IssueJobs != 0 || again.IntentState != "manual_review" {
		t.Fatalf("state after the replay: %+v", again)
	}
	requireManualReviewAlert(t, ctx, pool, pi.ID, csID, "refunded_before_payment")
}

func TestMoneyChecks_RefundEventWhileSuccessWaitsForChargeLock(t *testing.T) {
	pool := integrationPool(t)
	f := newHostedOrgFixture(t, t.Context(), pool, "mcrefundrace")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stub := newStubStripe(t)
	srv := buildHostedCheckoutServer(t, pool, stub.baseURL())
	csID, total, providerID := startHostedCheckout(t, ctx, srv, f)
	pi, err := gen.New(pool).GetPaymentIntentByProviderID(ctx, providerID)
	if err != nil {
		t.Fatal(err)
	}
	if pi.ProviderChargeRef != nil || pi.HostedCheckoutURL == nil || pi.State != "created" {
		t.Fatalf("Stripe checkout before success: charge=%v page=%v state=%q", pi.ProviderChargeRef, pi.HostedCheckoutURL, pi.State)
	}

	chargeRef := "pi_mcrefundrace_" + uuid.NewString()
	refundID := "re_mcrefundrace_" + uuid.NewString()
	stub.sessionPI = chargeRef
	stub.setRefund(refundID, "succeeded", int(total), "eur", chargeRef)
	paidEvent := stripeSessionCompletedWithAmount(providerID, chargeRef, total, "eur")
	refundEvent := rbiStripeRefundEvent(refundID, chargeRef, total)
	post := func(body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, f.configWebhookPath(), bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Stripe-Signature", signStripe(f.webhookSecret, body))
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)
		return rec
	}
	start := func(body []byte) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- post(body) }()
		return done
	}
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		rollbackCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		_ = blocker.Rollback(rollbackCtx)
	}()
	if err := refunds.LockEarlyRefundCharge(ctx, blocker, f.orgID, "stripe", chargeRef); err != nil {
		t.Fatal(err)
	}
	blockerPID := int32(blocker.Conn().PgConn().PID())
	waiting := func(n int, stage string, done <-chan *httptest.ResponseRecorder) {
		t.Helper()
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			var count int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'
				  AND $1 = ANY(pg_blocking_pids(pid))`, blockerPID).Scan(&count); err != nil {
				t.Fatalf("waiting for %s at the charge lock: %v", stage, err)
			}
			if count == n {
				return
			}
			select {
			case rec := <-done:
				t.Fatalf("%s finished before waiting at the charge lock: %d %s", stage, rec.Code, rec.Body)
			case <-ctx.Done():
				t.Fatalf("waiting for %s at the charge lock (saw %d of %d): %v", stage, count, n, ctx.Err())
			case <-tick.C:
			}
		}
	}
	paidDone := start(paidEvent)
	waiting(1, "payment webhook", paidDone)
	refundDone := start(refundEvent)
	waiting(2, "refund webhook", refundDone)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	await := func(stage string, done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		select {
		case rec := <-done:
			if rec.Code != http.StatusOK {
				t.Fatalf("%s = %d %s", stage, rec.Code, rec.Body)
			}
			return rec
		case <-ctx.Done():
			t.Fatalf("waiting for %s response: %v", stage, ctx.Err())
			return nil
		}
	}
	if rec := await("payment webhook", paidDone); !processed(t, rec.Body.Bytes()) {
		t.Fatalf("payment webhook did not process the payment: %s", rec.Body)
	}
	await("refund webhook", refundDone)

	assertRefund := func(stage string) {
		t.Helper()
		var all, confirmed, unmatched int
		if err := pool.QueryRow(ctx, `SELECT count(*),
			count(*) FILTER (WHERE payment_intent_id = $2 AND provider_refund_id = $3 AND state = 'succeeded' AND amount = $4),
			(SELECT count(*) FROM early_provider_refunds WHERE org_id = $1 AND matched_payment_intent_id IS NULL)
			FROM refunds WHERE org_id = $1`, f.orgID, pi.ID, refundID, total).Scan(&all, &confirmed, &unmatched); err != nil {
			t.Fatal(err)
		}
		if all != 1 || confirmed != 1 || unmatched != 0 {
			t.Fatalf("%s: refunds=%d confirmed full refunds linked to payment=%d unmatched early refunds=%d; want 1, 1, 0", stage, all, confirmed, unmatched)
		}
	}
	assertRefund("first delivery")
	if n := runIssueJobs(t, ctx, srv, csID); n != 1 {
		t.Fatalf("ticket issuance jobs = %d; want 1", n)
	}
	var active int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tickets
		WHERE checkout_session_id = $1 AND status = 'active'`, csID).Scan(&active); err != nil || active != 0 {
		t.Fatalf("active tickets after issuance = %d, err=%v; want 0", active, err)
	}
	if rec := post(refundEvent); rec.Code != http.StatusOK {
		t.Fatalf("refund replay = %d %s", rec.Code, rec.Body)
	}
	assertRefund("replay")
}
