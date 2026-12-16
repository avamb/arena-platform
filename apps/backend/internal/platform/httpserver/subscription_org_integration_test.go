//go:build integration

package httpserver

// subscription_org_integration_test.go — the organizer's side of the shop
// subscription (spec 73 §9, stage S8a) through the real router and a live
// database; only AllPay is stubbed. It proves that every row is read inside
// the caller's organization, that an operator's cancellation names its
// channel, that a late payment is refunded once however often the button is
// pressed, the "due soon" counts and the audit trail.
//
// Run against a FRESH migrated and seeded database (AGENTS.md CI-Integration
// recipe):
//
//	go test -tags integration -run TestSubscriptionOrg ./apps/backend/internal/platform/httpserver/

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

// orgCall sends an organizer request with an optional If-Match.
func (f *subPublic) orgCall(method, path, token, body string, version int32) (int, map[string]any) {
	f.t.Helper()
	headers := map[string]string{"Authorization": "Bearer " + token}
	if version > 0 {
		headers["If-Match"] = strconv.Itoa(int(version))
	}
	return f.call(method, path, body, headers)
}

func (f *subPublic) reload(id uuid.UUID) gen.ShopSubscriptionRow {
	f.t.Helper()
	sub, err := f.q.GetShopSubscription(context.Background(), id, f.orgA)
	if err != nil {
		f.t.Fatalf("reload subscription: %v", err)
	}
	return sub
}

// running puts a subscription that start left pending_payment into active,
// as a paid first month would (spec 73 §3.8: only active, past_due and
// paused subscriptions can be cancelled; a pending one ends when its first
// order expires).
func (f *subPublic) running(sub gen.ShopSubscriptionRow) gen.ShopSubscriptionRow {
	f.t.Helper()
	f.exec(`UPDATE shop_subscriptions SET status = 'active', next_charge_at = now() + interval '20 days' WHERE id = $1`, sub.ID)
	return f.reload(sub.ID)
}

func (f *subPublic) firstCycle(sub gen.ShopSubscriptionRow) gen.ShopSubscriptionCycleRow {
	f.t.Helper()
	cycles, err := f.q.ListShopSubscriptionCycles(context.Background(), sub.ID)
	if err != nil || len(cycles) == 0 {
		f.t.Fatalf("cycles of %s: %v (%d)", sub.ID, err, len(cycles))
	}
	return cycles[0]
}

func TestSubscriptionOrg_ForeignOrg404(t *testing.T) {
	f := newSubPublicFixture(t)
	sub := f.start("foreign-" + uuid.NewString()[:8] + "@example.test")
	cycle := f.firstCycle(sub)
	cases := []struct{ method, rest, body string }{
		{http.MethodGet, "/subscriptions/" + sub.ID.String(), ""},
		{http.MethodGet, "/subscription-plans/" + f.plan.ID.String(), ""},
		{http.MethodPost, "/subscriptions/" + sub.ID.String() + "/cancel", `{"channel":"operator_phone","note":"asked"}`},
		{http.MethodPost, "/subscriptions/" + sub.ID.String() + "/pause", `{"reason":"asked"}`},
		{http.MethodPost, "/subscriptions/" + sub.ID.String() + "/cycles/" + cycle.ID.String() + "/skip", `{"counted":false,"reason":"asked"}`},
		{http.MethodPost, "/subscriptions/" + sub.ID.String() + "/cycles/" + cycle.ID.String() + "/pay-link", ""},
		{http.MethodPost, "/subscription-charges/" + uuid.NewString() + "/mark-not-sent", `{"reason":"asked"}`},
	}
	for _, c := range cases {
		// Organization B's owner, on organization B's path, names A's rows.
		code, body := f.orgCall(c.method, f.orgPath(f.orgB, c.rest), f.ownerB, c.body, sub.Version)
		if code != http.StatusNotFound || shopErrCode(body) != "shop_subscription.not_found" {
			t.Errorf("%s %s from org B: %d %v, want 404 shop_subscription.not_found", c.method, c.rest, code, body)
		}
		// And on A's path B's owner is not a member.
		if code, _ := f.orgCall(c.method, f.orgPath(f.orgA, c.rest), f.ownerB, c.body, sub.Version); code != http.StatusForbidden {
			t.Errorf("%s %s on org A's path by B: %d, want 403", c.method, c.rest, code)
		}
	}
	if got := f.reload(sub.ID); got.Status != sub.Status || got.Version != sub.Version {
		t.Fatalf("a foreign call changed the subscription: %s v%d", got.Status, got.Version)
	}
	// A's own owner reads it.
	if code, body := f.orgCall(http.MethodGet, f.orgPath(f.orgA, "/subscriptions/"+sub.ID.String()), f.ownerA, "", 0); code != http.StatusOK {
		t.Fatalf("own read: %d %v", code, body)
	}
}

func TestSubscriptionOrg_CancelNeedsChannel(t *testing.T) {
	f := newSubPublicFixture(t)
	sub := f.running(f.start("cancel-" + uuid.NewString()[:8] + "@example.test"))
	path := f.orgPath(f.orgA, "/subscriptions/"+sub.ID.String()+"/cancel")
	if code, body := f.orgCall(http.MethodPost, path, f.ownerA, `{"channel":"operator_phone","note":"called"}`, 0); code != http.StatusBadRequest {
		t.Fatalf("without If-Match: %d %v", code, body)
	}
	for _, ch := range []string{"buyer_page", "system", ""} {
		code, body := f.orgCall(http.MethodPost, path, f.ownerA, `{"channel":"`+ch+`","note":"called"}`, sub.Version)
		if code != http.StatusUnprocessableEntity || shopErrCode(body) != "shop_subscription.invalid_cancel_channel" {
			t.Fatalf("channel %q: %d %v", ch, code, body)
		}
	}
	if code, body := f.orgCall(http.MethodPost, path, f.ownerA, `{"channel":"operator_phone","note":""}`, sub.Version); code != http.StatusUnprocessableEntity {
		t.Fatalf("without a note: %d %v", code, body)
	}
	code, body := f.orgCall(http.MethodPost, path, f.ownerA, `{"channel":"operator_phone","note":"called on Monday"}`, sub.Version)
	if code != http.StatusOK {
		t.Fatalf("cancel: %d %v", code, body)
	}
	got := f.reload(sub.ID)
	if got.Status != shopsub.StatusCancelled || got.CancelChannel == nil || *got.CancelChannel != shopsub.CancelOperatorPhone {
		t.Fatalf("after cancel: %s %v", got.Status, got.CancelChannel)
	}
	// The old version is refused.
	if code, body := f.orgCall(http.MethodPost, path, f.ownerA, `{"channel":"operator_phone","note":"again"}`, sub.Version); code != http.StatusConflict {
		t.Fatalf("stale version: %d %v", code, body)
	}
}

// lateCharge opens the first cycle's payment link through the organizer's
// route and then puts its attempt where a late success leaves it (spec 73
// §5.5): attempt late_success, intent manual_review, order parked as
// subscription_late_charge, cycle in review.
func (f *subPublic) lateCharge(sub gen.ShopSubscriptionRow) gen.ShopSubscriptionChargeRow {
	return f.lateChargeIn(sub, "state = 'review'")
}

// lateChargeIn is lateCharge leaving the cycle with the given SET clause
// (where a late success left it).
func (f *subPublic) lateChargeIn(sub gen.ShopSubscriptionRow, cycleSet string) gen.ShopSubscriptionChargeRow {
	f.t.Helper()
	cycle := f.firstCycle(sub)
	code, body := f.orgCall(http.MethodPost, f.orgPath(f.orgA, "/subscriptions/"+sub.ID.String()+"/cycles/"+cycle.ID.String()+"/pay-link"),
		f.ownerA, "", 0)
	if code != http.StatusOK {
		f.t.Fatalf("pay-link: %d %v", code, body)
	}
	chargeID := uuid.MustParse(body["charge_id"].(string))
	ctx := context.Background()
	charge, err := f.q.GetShopSubscriptionCharge(ctx, chargeID, cycle.ID)
	if err != nil {
		f.t.Fatalf("charge: %v", err)
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := shop.ParkSubscriptionLateChargeTx(ctx, tx, charge.ShopOrderID, f.orgA, map[string]any{"test": true}); err != nil {
		f.t.Fatalf("park: %v", err)
	}
	for _, sql := range []string{
		`UPDATE shop_subscription_charges SET state = 'late_success', finished_at = now() WHERE id = $1`,
		`UPDATE payment_intents SET state = 'manual_review' WHERE id = (SELECT payment_intent_id FROM shop_subscription_charges WHERE id = $1)`,
		`UPDATE shop_subscription_cycles SET ` + cycleSet + ` WHERE id = (SELECT cycle_id FROM shop_subscription_charges WHERE id = $1)`,
	} {
		if _, err := tx.Exec(ctx, sql, chargeID); err != nil {
			f.t.Fatalf("%s: %v", sql, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	return charge
}

func TestSubscriptionOrg_ResolveRefundOnce(t *testing.T) {
	f := newSubPublicFixture(t)
	sub := f.start("late-" + uuid.NewString()[:8] + "@example.test")
	charge := f.lateCharge(sub)
	path := f.orgPath(f.orgA, "/subscription-charges/"+charge.ID.String()+"/resolve")
	if code, body := f.orgCall(http.MethodPost, path, f.ownerA, `{"decision":"keep","reason":"x"}`, 0); code != http.StatusUnprocessableEntity {
		t.Fatalf("bad decision: %d %v", code, body)
	}
	if code, body := f.orgCall(http.MethodPost, path, f.ownerA, `{"decision":"refund","reason":""}`, 0); code != http.StatusUnprocessableEntity {
		t.Fatalf("no reason: %d %v", code, body)
	}
	for i := 0; i < 3; i++ {
		code, body := f.orgCall(http.MethodPost, path, f.ownerA, `{"decision":"refund","reason":"the buyer had cancelled"}`, 0)
		if code != http.StatusOK {
			t.Fatalf("press %d: %d %v", i+1, code, body)
		}
	}
	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM refunds WHERE org_id = $1 AND idempotency_key LIKE 'sub_late:%'`, f.orgA).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("refunds of the late payment: %d, want 1", n)
	}
	// Credit is refused once the money went back.
	code, body := f.orgCall(http.MethodPost, path, f.ownerA, `{"decision":"credit","reason":"changed my mind"}`, 0)
	if code != http.StatusConflict && code != http.StatusServiceUnavailable {
		t.Fatalf("credit after refund: %d %v", code, body)
	}
	// Another organization cannot press it.
	if code, _ := f.orgCall(http.MethodPost, f.orgPath(f.orgB, "/subscription-charges/"+charge.ID.String()+"/resolve"),
		f.ownerB, `{"decision":"refund","reason":"x"}`, 0); code != http.StatusNotFound {
		t.Fatalf("foreign resolve: %d", code)
	}
}

func TestSubscriptionOrg_UpcomingCounts(t *testing.T) {
	f := newSubPublicFixture(t)
	a := f.start("up-a-" + uuid.NewString()[:8] + "@example.test")
	b := f.start("up-b-" + uuid.NewString()[:8] + "@example.test")
	blocked := f.firstCycle(b)
	f.exec(`UPDATE shop_subscription_cycles SET state = 'blocked', block_reason = 'out_of_stock' WHERE id = $1`, blocked.ID)
	code, body := f.orgCall(http.MethodGet, f.orgPath(f.orgA, "/subscriptions/upcoming?days=7"), f.ownerA, "", 0)
	if code != http.StatusOK {
		t.Fatalf("upcoming: %d %v", code, body)
	}
	cycles, _ := body["cycles"].([]any)
	excluded, _ := body["excluded"].([]any)
	units, _ := body["units"].([]any)
	if len(cycles) != 1 || len(excluded) != 1 {
		t.Fatalf("cycles %d excluded %d, want 1 and 1: %v", len(cycles), len(excluded), body)
	}
	if got := cycles[0].(map[string]any)["subscription_id"]; got != a.ID.String() {
		t.Fatalf("charged month belongs to %v, want %s", got, a.ID)
	}
	if len(units) != 1 {
		t.Fatalf("units: %v", units)
	}
	u := units[0].(map[string]any)
	if u["variant_id"] != f.v1.String() || u["qty"] != float64(3) {
		t.Fatalf("units: %v, want 3 of %s", u, f.v1)
	}
	if code, _ := f.orgCall(http.MethodGet, f.orgPath(f.orgA, "/subscriptions/upcoming?days=99"), f.ownerA, "", 0); code != http.StatusBadRequest {
		t.Fatalf("days=99: %d", code)
	}
}

func TestSubscriptionOrg_Audit(t *testing.T) {
	f := newSubPublicFixture(t)
	sub := f.running(f.start("audit-" + uuid.NewString()[:8] + "@example.test"))
	code, body := f.orgCall(http.MethodPost, f.orgPath(f.orgA, "/subscriptions/"+sub.ID.String()+"/cancel"), f.ownerA,
		`{"channel":"operator_email","note":"asked by e-mail"}`, sub.Version)
	if code != http.StatusOK {
		t.Fatalf("cancel: %d %v", code, body)
	}
	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_events WHERE action = 'v1.shop.subscription.cancel' AND resource_id = $1
		   AND metadata->>'org_id' = $2 AND metadata->>'channel' = 'operator_email'`,
		sub.ID.String(), f.orgA.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("audit rows of the cancellation: %d, want 1", n)
	}
	// The journal names the operator, not the buyer.
	var actor string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT actor_type FROM shop_subscription_events WHERE subscription_id = $1 AND kind = 'status_changed'
		 ORDER BY seq DESC LIMIT 1`, sub.ID).Scan(&actor); err != nil {
		t.Fatal(err)
	}
	if actor != shopsub.ActorOperator {
		t.Fatalf("journal actor %q, want operator", actor)
	}
	// A refused change writes no audit row.
	_, _ = f.orgCall(http.MethodPost, f.orgPath(f.orgA, "/subscriptions/"+sub.ID.String()+"/pause"), f.ownerA, `{"reason":""}`, f.reload(sub.ID).Version)
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_events WHERE action = 'v1.shop.subscription.pause' AND resource_id = $1`, sub.ID.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("a refused pause was audited %d times", n)
	}
}

func TestSubscriptionOrg_LateRefundRetryAfterFailed(t *testing.T) {
	f := newSubPublicFixture(t)
	sub := f.start("retry-" + uuid.NewString()[:8] + "@example.test")
	charge := f.lateCharge(sub)
	path := f.orgPath(f.orgA, "/subscription-charges/"+charge.ID.String()+"/resolve")
	ctx := context.Background()
	refundsOf := func() []string {
		rows, err := f.pool.Query(ctx, `SELECT idempotency_key FROM refunds WHERE org_id = $1
		    AND (idempotency_key = $2 OR starts_with(idempotency_key, $2 || ':')) ORDER BY requested_at, id`,
			f.orgA, "sub_late:"+charge.ID.String())
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var keys []string
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, k)
		}
		return keys
	}
	if code, body := f.orgCall(http.MethodPost, path, f.ownerA, `{"decision":"refund","reason":"cancelled before"}`, 0); code != http.StatusOK {
		t.Fatalf("first refund: %d %v", code, body)
	}
	if keys := refundsOf(); len(keys) != 1 {
		t.Fatalf("after the first press: %v", keys)
	}
	// The provider refused it: nothing moved.
	f.exec(`UPDATE refunds SET state = 'failed', provider_refund_id = NULL WHERE idempotency_key = $1`, "sub_late:"+charge.ID.String())
	if code, body := f.orgCall(http.MethodPost, path, f.ownerA, `{"decision":"refund","reason":"try again"}`, 0); code != http.StatusOK {
		t.Fatalf("refund after a failed one: %d %v", code, body)
	}
	keys := refundsOf()
	if len(keys) != 2 || keys[1] != "sub_late:"+charge.ID.String()+":2" {
		t.Fatalf("after the retry: %v, want a second refund keyed :2", keys)
	}
	// A refund that did not fail is answered again, never doubled.
	f.exec(`UPDATE refunds SET state = 'succeeded', provider_refund_id = 'rf_test' WHERE idempotency_key = $1`, keys[1])
	if code, body := f.orgCall(http.MethodPost, path, f.ownerA, `{"decision":"refund","reason":"again"}`, 0); code != http.StatusOK {
		t.Fatalf("third press: %d %v", code, body)
	}
	if keys := refundsOf(); len(keys) != 2 {
		t.Fatalf("a refund that moved money was made again: %v", keys)
	}
}

func TestSubscriptionOrg_CreditScheduledOrBlockedMonth(t *testing.T) {
	for name, set := range map[string]string{
		"scheduled": "state = 'scheduled', block_reason = NULL",
		"blocked":   "state = 'blocked', block_reason = 'out_of_stock'",
	} {
		t.Run(name, func(t *testing.T) {
			f := newSubPublicFixture(t)
			sub := f.start("credit-" + name + "-" + uuid.NewString()[:8] + "@example.test")
			charge := f.lateChargeIn(sub, set)
			code, body := f.orgCall(http.MethodPost, f.orgPath(f.orgA, "/subscription-charges/"+charge.ID.String()+"/resolve"),
				f.ownerA, `{"decision":"credit","reason":"the money is ours"}`, 0)
			if code != http.StatusOK {
				t.Fatalf("credit: %d %v", code, body)
			}
			ctx := context.Background()
			cycle, err := f.q.GetShopSubscriptionCycle(ctx, charge.CycleID, sub.ID)
			if err != nil {
				t.Fatal(err)
			}
			if cycle.State != shopsub.CyclePaid || cycle.CreditedChargeID == nil || *cycle.CreditedChargeID != charge.ID {
				t.Fatalf("cycle after credit: %s %v", cycle.State, cycle.CreditedChargeID)
			}
			got := f.reload(sub.ID)
			if got.Status != shopsub.StatusActive || got.NextChargeAt == nil {
				t.Fatalf("subscription after credit: %s next %v, want active with a next charge", got.Status, got.NextChargeAt)
			}
			if got.NextChargeAt.Before(time.Now().Add(shopsub.CreditNextChargeLead - time.Minute)) {
				t.Fatalf("next charge %v is closer than the lead %v", got.NextChargeAt, shopsub.CreditNextChargeLead)
			}
			var letters int
			if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1
			    AND payload->>'subscription_id' = $2 AND payload->>'event_id' = $3
			    AND payload->>'kind' IN ('sub_created','sub_paid')`,
				shopsub.JobEmail, sub.ID.String(), charge.ID.String()).Scan(&letters); err != nil {
				t.Fatal(err)
			}
			if letters != 1 {
				t.Fatalf("paid letters queued: %d, want 1", letters)
			}
		})
	}
}

func TestSubscriptionOrg_ResumeKeepsTheSubscribersConsent(t *testing.T) {
	f := newSubPublicFixture(t)
	sub := f.running(f.start("resume-" + uuid.NewString()[:8] + "@example.test"))
	ctx := context.Background()
	cancel := func(s gen.ShopSubscriptionRow) gen.ShopSubscriptionRow {
		code, body := f.orgCall(http.MethodPost, f.orgPath(f.orgA, "/subscriptions/"+s.ID.String()+"/cancel"), f.ownerA,
			`{"channel":"operator_phone","note":"asked"}`, s.Version)
		if code != http.StatusOK {
			t.Fatalf("cancel: %d %v", code, body)
		}
		return f.reload(s.ID)
	}
	resume := func(s gen.ShopSubscriptionRow) (int, map[string]any) {
		return f.orgCall(http.MethodPost, f.orgPath(f.orgA, "/subscriptions/"+s.ID.String()+"/resume"), f.ownerA,
			`{"reason":"called and asked to continue"}`, s.Version)
	}
	sub = cancel(sub)
	// The stored agreement does not name the current amount and terms: the
	// subscriber resumes themselves.
	if code, body := resume(sub); code != http.StatusConflict || shopErrCode(body) != "shop_subscription.buyer_must_resume" {
		t.Fatalf("resume without a matching agreement: %d %v", code, body)
	}
	// An agreement that names the current terms, amount and day.
	total := int64(3)*f.price + subPublicShipping
	hash := shopsub.RequestFingerprint("consent", f.plan.ID.String(), strconv.Itoa(int(f.plan.TermsVersion)), f.plan.TermsText,
		strconv.FormatInt(total, 10), f.plan.Currency, strconv.Itoa(int(sub.AnchorDay)))
	f.exec(`UPDATE shop_subscriptions SET consent_text_sha256 = $2, consent_ip_hash = 'buyer-ip' WHERE id = $1`, sub.ID, hash)
	before := f.reload(sub.ID)
	code, body := resume(before)
	if code != http.StatusOK {
		t.Fatalf("resume: %d %v", code, body)
	}
	after := f.reload(sub.ID)
	if after.Status != shopsub.StatusActive {
		t.Fatalf("status after resume: %s", after.Status)
	}
	if after.ConsentTextSHA256 != before.ConsentTextSHA256 || after.ConsentIPHash != "buyer-ip" ||
		!after.ConsentAt.Equal(before.ConsentAt) || after.ConsentTermsVersion != before.ConsentTermsVersion ||
		!after.AgeConfirmedAt.Equal(before.AgeConfirmedAt) || after.AgeConfirmedMin != before.AgeConfirmedMin ||
		after.AnchorDay != before.AnchorDay {
		t.Fatalf("the subscriber's agreement was rewritten: before %+v after %+v", before, after)
	}
	var reason string
	if err := f.pool.QueryRow(ctx, `SELECT data->>'reason' FROM shop_subscription_events
	    WHERE subscription_id = $1 AND kind = 'resumed' ORDER BY seq DESC LIMIT 1`, sub.ID).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != "called and asked to continue" {
		t.Fatalf("resumed entry reason %q", reason)
	}
}

func TestSubscriptionOrg_CreditKeepsStatusWhileAnotherMonthIsBeingPaid(t *testing.T) {
	f := newSubPublicFixture(t)
	sub := f.start("credit-busy-" + uuid.NewString()[:8] + "@example.test")
	charge := f.lateCharge(sub)
	// Another month waits for its retry.
	f.exec(`INSERT INTO shop_subscription_cycles (subscription_id, cycle_no, period_month, charge_at, state)
	        VALUES ($1, 2, (date_trunc('month', now()) + interval '1 month')::date, now() - interval '1 day', 'dunning')`, sub.ID)
	before := f.reload(sub.ID)
	code, body := f.orgCall(http.MethodPost, f.orgPath(f.orgA, "/subscription-charges/"+charge.ID.String()+"/resolve"),
		f.ownerA, `{"decision":"credit","reason":"the money is ours"}`, 0)
	if code != http.StatusOK {
		t.Fatalf("credit: %d %v", code, body)
	}
	got := f.reload(sub.ID)
	if got.Status != before.Status || got.LifecycleNo != before.LifecycleNo {
		t.Fatalf("status moved to %s with another month in dunning (was %s)", got.Status, before.Status)
	}
	cycle, err := f.q.GetShopSubscriptionCycle(context.Background(), charge.CycleID, sub.ID)
	if err != nil || cycle.State != shopsub.CyclePaid {
		t.Fatalf("the credited month: %v %v", cycle.State, err)
	}
}

func TestSubscriptionOrg_PendingPaymentCannotBeCancelled(t *testing.T) {
	f := newSubPublicFixture(t)
	sub := f.start("pending-" + uuid.NewString()[:8] + "@example.test")
	code, body := f.orgCall(http.MethodPost, f.orgPath(f.orgA, "/subscriptions/"+sub.ID.String()+"/cancel"), f.ownerA,
		`{"channel":"operator_phone","note":"asked"}`, sub.Version)
	if code != http.StatusConflict || shopErrCode(body) != "shop_subscription.transition_refused" {
		t.Fatalf("cancel of a pending subscription: %d %v, want 409 transition_refused (spec 73 §3.8)", code, body)
	}
}
