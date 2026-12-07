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
// Each test asserts the CURRENT behaviour. A behaviour that loses money or
// ships tickets for money that went back ends in t.Skip("DEFECT: ...").
//
// Run against a FRESH migrated database:
//
//	DATABASE_URL=... go test -count=1 -p 1 -tags integration \
//	    ./apps/backend/internal/platform/httpserver/ -run TestMoneyChecks_
package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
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

// TestMoneyChecks_FailureBeforeSuccess_SuccessIsDropped — 1(a). A failing
// checkout.session.* event is delivered before the paid
// checkout.session.completed of the same session. The failure makes the
// intent terminal (validWebhookTransitions "failed": {}), and the later
// success is answered 200 processed:false "already in a terminal state"
// (payment_intents.go:1348). Nothing else catches it: the reconcile job lists
// only non-terminal intents (late_payments.sql ListUnsettledHostedPayments,
// state IN created/requires_action/processing/authorized), no late_payments
// row, no refund, no manual_review, no alert.
func TestMoneyChecks_FailureBeforeSuccess_SuccessIsDropped(t *testing.T) {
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
			var ans map[string]any
			_ = json.Unmarshal(body, &ans)
			after := moneyFootprintOf(t, ctx, pool, csID, providerID)
			t.Logf("paid event after %s: answer %s; state %+v", first.eventType, body, after)

			// CURRENT behaviour, asserted so a change is noticed.
			if processed(t, body) || !strings.Contains(ans["reason"].(string), "terminal") {
				t.Fatalf("the success after a failure was processed (%s); the audit expected it dropped — re-check the finding", body)
			}
			if after.IntentState != "failed" || after.IssueJobs != 0 || after.Order == "paid" ||
				after.LatePayments != 0 || after.Refunds != 0 {
				t.Fatalf("unexpected state after the dropped success: %+v", after)
			}
		})
	}
	t.Skip("DEFECT: a paid checkout.session.completed (or async_payment_succeeded) delivered after a failing event " +
		"for the same Checkout Session is acknowledged 200 processed:false and dropped (payment_intents.go:1348, " +
		"failed is terminal in validWebhookTransitions): money captured, intent stays failed, no tickets, no " +
		"late_payments row, no refund, no manual_review, and the reconcile job skips terminal intents. Stripe does not " +
		"guarantee event order; a Checkout Session cannot really be both expired and paid, but async_payment_failed " +
		"followed by a later success and replays from another environment can still reach this branch. At minimum " +
		"the drop should park the payment in manual_review or raise an ops alert.")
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

// TestMoneyChecks_RefundEventBeforeSuccess — 1(c). The organizer refunds the
// payment in the Stripe dashboard before arena has processed the
// checkout.session.completed (a delayed or failed first delivery). The
// refund.updated event names the pi_…, which arena does not know yet
// (provider_charge_ref is written by the completed event), and the
// charge-reference resolver only looks at SUCCEEDED intents
// (refunds/dashboard.go:382), so the event is acknowledged 200 "not an arena
// refund" and nothing is stored. The later success then pays the order and
// queues the tickets for money that already went back.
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
		t.Fatalf("the early refund left %d refunds and %d unresolved rows; the audit expected none", stored, unresolved)
	}

	paid := stripeSessionCompletedWithAmount(providerID, chargeRef, total, "eur")
	code, body = postSignedWebhookTo(t, srv, f.configWebhookPath(), paid, f.webhookSecret)
	if code != http.StatusOK || !processed(t, body) {
		t.Fatalf("paid event after the refund = %d; body %s", code, body)
	}
	after := moneyFootprintOf(t, ctx, pool, csID, providerID)
	t.Logf("paid event after the refund: state %+v", after)
	if after.IntentState != "succeeded" || after.Order != "paid" || after.IssueJobs != 1 || after.Refunds != 0 {
		t.Fatalf("after the success: %+v; the audit expected a paid order with tickets queued and no refund", after)
	}
	t.Skip("DEFECT: a Stripe refund.updated (succeeded) delivered before the checkout.session.completed of the " +
		"same payment is acknowledged 200 \"not an arena refund\" and stored nowhere (refunds/dashboard.go:126-142: " +
		"the payment is matched by provider_charge_ref, which is still NULL, and resolveMissingChargeRefs only scans " +
		"state='succeeded' intents, dashboard.go:382). Stripe does not redeliver a 200. The later success pays the " +
		"order and queues checkout.issue_tickets: tickets go out for money that was returned, and no refunds row, " +
		"alert or review hold records it.")
}
