//go:build integration

// allpay_attempts_integration_test.go — live-DB, real-router coverage of
// payment_attempt_outcomes (migration 0259): what AllPay reports about each
// attempt to pay is recorded, and a declined attempt still changes nothing
// else.
package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// attemptWebhook signs an AllPay webhook of one attempt, with the buyer data
// a real one carries. over replaces fields.
func (f *allpayFixture) attemptWebhook(t *testing.T, orderID string, status int, totalMinor int64, over map[string]any) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(f.webhook(t, orderID, status, totalMinor, f.apiKey), &m); err != nil {
		t.Fatal(err)
	}
	m["method"] = "card"
	m["card_exp"] = "0829"
	m["client_name"] = "Buyer Surname"
	m["client_phone"] = f.buyerPhone
	m["client_tehudat"] = "123456789"
	for k, v := range over {
		m[k] = v
	}
	delete(m, "sign")
	m["sign"] = allpay.Sign(f.apiKey, m)
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func startAllPayCheckout(t *testing.T, ctx context.Context, q *gen.Queries, srv *Server, f *allpayFixture) gen.PaymentIntentRow {
	t.Helper()
	code, body := f.startCheckout(t, srv, hostedTicketsBaseURL+"/attempts")
	if code != http.StatusCreated {
		t.Fatalf("checkout/start = %d; body: %s", code, body)
	}
	var start hostedStartResponse
	if err := json.Unmarshal(body, &start); err != nil {
		t.Fatal(err)
	}
	pi, err := q.GetPaymentIntentByProviderID(ctx, start.CheckoutSession.ID)
	if err != nil {
		t.Fatal(err)
	}
	return pi
}

func listAttempts(t *testing.T, ctx context.Context, q *gen.Queries, piID uuid.UUID) []gen.PaymentAttemptOutcomeRow {
	t.Helper()
	rows, err := q.ListPaymentAttemptOutcomes(ctx, piID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// assertDeclineMovedNothing: the intent, its order and the event log are as
// they were before the declined attempt.
func assertDeclineMovedNothing(t *testing.T, ctx context.Context, pool *pgxpool.Pool, before gen.PaymentIntentRow) {
	t.Helper()
	q := gen.New(pool)
	after, err := q.GetPaymentIntentByID(ctx, before.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != "created" || after.FailureCode != nil || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("a declined attempt changed the intent: state %s, failure %s", after.State, deref(after.FailureCode))
	}
	if ord, err := q.GetOrderByCheckoutSession(ctx, *before.CheckoutSessionID); err != nil || ord.Status != "pending_payment" {
		t.Fatalf("order after a declined attempt = %q, %v; want pending_payment", ord.Status, err)
	}
	var events int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM payment_intent_events WHERE payment_intent_id = $1`, before.ID).Scan(&events); err != nil || events != 0 {
		t.Fatalf("payment_intent_events after a declined attempt = %d, %v; want none", events, err)
	}
}

func TestAllPayAttempts_DeclinesThenPaid(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newAllPayFixture(t, ctx, pool, "apat")
	defer f.cleanup()
	stub := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, stub)
	q := gen.New(pool)
	pi := startAllPayCheckout(t, ctx, q, srv, f)
	orderID := *pi.ProviderPaymentID
	post := func(body []byte) {
		t.Helper()
		if code, resp := postAllPayWebhook(t, srv, f.configWebhookPath(), body); code != http.StatusOK {
			t.Fatalf("webhook = %d; body: %s", code, resp)
		}
	}

	// The same body twice (a redelivery) is one attempt seen twice.
	first := f.attemptWebhook(t, orderID, 0, pi.Amount, nil)
	post(first)
	post(first)
	rows := listAttempts(t, ctx, q, pi.ID)
	if len(rows) != 1 || rows[0].SeenCount != 2 {
		t.Fatalf("after a redelivered decline: %+v; want one row seen twice", rows)
	}
	r := rows[0]
	if r.Outcome != "declined" || r.Source != "webhook" || r.OrgID != f.orgID || r.Provider != "allpay" ||
		deref(r.DeclineCode) != "20004" || deref(r.DeclineReason) != "Declined by the card issuer" ||
		deref(r.Method) != "card" || deref(r.CardBrand) != "Visa" || deref(r.CardLast4) != "3431" ||
		r.Installments == nil || *r.Installments != 1 || r.ForeignCard == nil || *r.ForeignCard {
		t.Fatalf("declined row = %+v", r)
	}
	assertDeclineMovedNothing(t, ctx, pool, pi)

	// Another reason is another attempt.
	post(f.attemptWebhook(t, orderID, 0, pi.Amount, map[string]any{
		"error": "Card is expired", "decline_code": json.Number("21004"), "decline_reason": "Card is expired"}))
	if rows = listAttempts(t, ctx, q, pi.ID); len(rows) != 2 ||
		!slices.ContainsFunc(rows, func(r gen.PaymentAttemptOutcomeRow) bool { return deref(r.DeclineCode) == "21004" }) {
		t.Fatalf("after another reason: %+v; want two rows", rows)
	}
	assertDeclineMovedNothing(t, ctx, pool, pi)

	// Then the buyer pays. The method is the status answer's, not the webhook's.
	stub.markPaid(t, orderID)
	stub.setLastAttempt(orderID, map[string]any{"method": "bit"})
	paid := f.attemptWebhook(t, orderID, 1, pi.Amount, nil)
	post(paid)
	if after, _ := q.GetPaymentIntentByID(ctx, pi.ID); after.State != "succeeded" {
		t.Fatalf("intent = %s after decline, decline, paid; want succeeded", after.State)
	}
	if ord, _ := q.GetOrderByCheckoutSession(ctx, *pi.CheckoutSessionID); ord.Status != "paid" {
		t.Fatalf("order = %s; want paid", ord.Status)
	}
	post(paid) // a redelivery adds no second paid row
	rows = listAttempts(t, ctx, q, pi.ID)
	if len(rows) != 3 {
		t.Fatalf("attempts = %+v; want two declined and one paid", rows)
	}
	// Found by its outcome: the list is in the database clock's order, which may
	// step back between two webhooks.
	paidAt := slices.IndexFunc(rows, func(r gen.PaymentAttemptOutcomeRow) bool { return r.Outcome == "paid" })
	if paidAt < 0 {
		t.Fatalf("attempts = %+v; want a paid one", rows)
	}
	if p := rows[paidAt]; p.Outcome != "paid" || p.Source != "webhook" || deref(p.Method) != "bit" || deref(p.CardLast4) != "3431" ||
		p.DeclineCode != nil || p.DeclineReason != nil || p.SeenCount != 2 {
		t.Fatalf("paid row = %+v", p)
	}

	// No buyer data and no full mask or expiry in any column. Generated ids,
	// hashes and timestamps are left out: they may contain any digits.
	var dump string
	if err := pool.QueryRow(ctx, `SELECT string_agg((to_jsonb(p) - '{id,payment_intent_id,org_id,dedup_key,first_seen_at,last_seen_at}'::text[])::text, ' ') FROM payment_attempt_outcomes p WHERE payment_intent_id = $1`, pi.ID).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{f.buyerMail, "Buyer Surname", f.buyerPhone, "123456789", "455743", "0829"} {
		if strings.Contains(dump, secret) {
			t.Errorf("payment_attempt_outcomes holds %q: %s", secret, dump)
		}
	}
}

// setLastAttempt sets what paymentstatus says about the order's last attempt.
func (s *stubAllPayServer) setLastAttempt(orderID string, fields map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ledger[orderID].last = fields
}

func TestAllPayAttempts_AnotherOrganizationRecordsNothing(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	a := newAllPayFixture(t, ctx, pool, "apta")
	defer a.cleanup()
	b := newAllPayFixture(t, ctx, pool, "aptb")
	defer b.cleanup()
	stub := newStubAllPayServer(t, a, b)
	srv := allpayServer(t, pool, stub)
	q := gen.New(pool)
	pi := startAllPayCheckout(t, ctx, q, srv, a)
	orderID := *pi.ProviderPaymentID

	for _, status := range []int{0, 1} {
		code, body := postAllPayWebhook(t, srv, b.configWebhookPath(), b.attemptWebhook(t, orderID, status, pi.Amount, nil))
		if code != http.StatusOK {
			t.Fatalf("org B's webhook (status %d) = %d; body: %s", status, code, body)
		}
	}
	// A genuine paid order of B's own integration under A's order id.
	stub.paidOrder(b.login, orderID, pi.Amount, "ILS")
	if code, body := postAllPayWebhook(t, srv, b.configWebhookPath(), b.attemptWebhook(t, orderID, 1, pi.Amount, nil)); code != http.StatusOK {
		t.Fatalf("org B's paid webhook = %d; body: %s", code, body)
	}
	// A forged signature under A's own URL.
	if code, _ := postAllPayWebhook(t, srv, a.configWebhookPath(), a.webhook(t, orderID, 0, pi.Amount, "not-the-key")); code != http.StatusUnauthorized {
		t.Fatalf("forged webhook = %d; want 401", code)
	}
	if rows := listAttempts(t, ctx, q, pi.ID); len(rows) != 0 {
		t.Fatalf("attempts = %+v; want none", rows)
	}
	assertDeclineMovedNothing(t, ctx, pool, pi)
}

// TestAllPayAttempts_Reconcile: a decline whose webhook was lost is read back
// once, however often the job asks; the late webhook of the same decline takes
// that row over; a decline a webhook already reported is not read back again;
// and a payment settled by the job gives one paid row, also after its webhook.
func TestAllPayAttempts_Reconcile(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newAllPayFixture(t, ctx, pool, "aptr")
	defer f.cleanup()
	stub := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, stub)
	q := gen.New(pool)
	pi := startAllPayCheckout(t, ctx, q, srv, f)
	orderID := *pi.ProviderPaymentID
	rec := testPaymentRecoverer(pool, srv, stub)
	ask := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE payment_intents SET created_at = now() - interval '10 minutes', provider_checked_at = NULL WHERE id = $1`, pi.ID); err != nil {
			t.Fatal(err)
		}
		if rs, err := rec.ReconcileUnsettledPayments(ctx, 100); err != nil || rs.Asked < 1 || rs.Failed != 0 {
			t.Fatalf("reconcile = %+v %v", rs, err)
		}
	}

	ask() // nobody has tried to pay yet
	if rows := listAttempts(t, ctx, q, pi.ID); len(rows) != 0 {
		t.Fatalf("attempts before any = %+v", rows)
	}

	decline := map[string]any{"method": "card", "error": "Declined by the card issuer", "decline_code": 20004,
		"decline_reason": "Declined by the card issuer", "card_mask": "455743******3431"}
	stub.setLastAttempt(orderID, decline)
	ask()
	ask()
	rows := listAttempts(t, ctx, q, pi.ID)
	if len(rows) != 1 || rows[0].Source != "status" || rows[0].Outcome != "declined" || rows[0].SeenCount != 1 ||
		deref(rows[0].DeclineCode) != "20004" || deref(rows[0].CardLast4) != "3431" {
		t.Fatalf("after two questions about one decline: %+v; want one status row seen once", rows)
	}

	late := f.attemptWebhook(t, orderID, 0, pi.Amount, nil)
	if code, body := postAllPayWebhook(t, srv, f.configWebhookPath(), late); code != http.StatusOK {
		t.Fatalf("late declined webhook = %d; body: %s", code, body)
	}
	ask()
	rows = listAttempts(t, ctx, q, pi.ID)
	if len(rows) != 1 || rows[0].Source != "webhook" || rows[0].SeenCount != 1 {
		t.Fatalf("after the late webhook of the same decline: %+v; want the one row, now from the webhook", rows)
	}

	stub.setLastAttempt(orderID, map[string]any{"method": "googlepay"})
	stub.markPaid(t, orderID)
	ask()
	if after, _ := q.GetPaymentIntentByID(ctx, pi.ID); after.State != "succeeded" {
		t.Fatalf("intent = %s; want succeeded", after.State)
	}
	if code, body := postAllPayWebhook(t, srv, f.configWebhookPath(), f.attemptWebhook(t, orderID, 1, pi.Amount, nil)); code != http.StatusOK {
		t.Fatalf("paid webhook after the job = %d; body: %s", code, body)
	}
	rows = listAttempts(t, ctx, q, pi.ID)
	if len(rows) != 2 || rows[1].Outcome != "paid" || rows[1].Source != "status" || deref(rows[1].Method) != "googlepay" {
		t.Fatalf("after the job settled the payment: %+v; want one paid row", rows)
	}
}

// TestAllPayAttempts_FailedRecordNeverFailsTheWebhook: the record cannot be
// written, and the answers stay what they were.
func TestAllPayAttempts_FailedRecordNeverFailsTheWebhook(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newAllPayFixture(t, ctx, pool, "aptf")
	defer f.cleanup()
	stub := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, stub)
	q := gen.New(pool)
	pi := startAllPayCheckout(t, ctx, q, srv, f)
	orderID := *pi.ProviderPaymentID

	// A constraint only this organization's rows break.
	constraint := "attempt_block_" + strings.ReplaceAll(f.orgID.String(), "-", "")
	if _, err := pool.Exec(ctx, `ALTER TABLE payment_attempt_outcomes ADD CONSTRAINT `+constraint+` CHECK (org_id <> '`+f.orgID.String()+`')`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := pool.Exec(context.Background(), `ALTER TABLE payment_attempt_outcomes DROP CONSTRAINT `+constraint); err != nil {
			t.Error(err)
		}
	}()

	if code, body := postAllPayWebhook(t, srv, f.configWebhookPath(), f.attemptWebhook(t, orderID, 0, pi.Amount, nil)); code != http.StatusOK {
		t.Fatalf("declined webhook = %d; body: %s", code, body)
	}
	assertDeclineMovedNothing(t, ctx, pool, pi)
	stub.markPaid(t, orderID)
	if code, body := postAllPayWebhook(t, srv, f.configWebhookPath(), f.attemptWebhook(t, orderID, 1, pi.Amount, nil)); code != http.StatusOK {
		t.Fatalf("paid webhook = %d; body: %s", code, body)
	}
	if after, _ := q.GetPaymentIntentByID(ctx, pi.ID); after.State != "succeeded" {
		t.Fatalf("intent = %s; want succeeded", after.State)
	}
	if rows := listAttempts(t, ctx, q, pi.ID); len(rows) != 0 {
		t.Fatalf("attempts = %+v; the constraint should have refused them", rows)
	}
}
