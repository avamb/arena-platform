//go:build integration

// payment_apply_integration_test.go — ApplyProviderEventTx (spec 73, S3.5)
// against a live database: the same event applied through the webhook's HTTP
// body and through the HTTP-free entry point must leave the same rows and
// answer the same outcome.
//
// Each scenario runs on two twin payment intents (same org, provider, amount,
// currency, state; different provider ids). The first twin gets the event
// through processPaymentWebhook with a recorder, the second through
// ApplyProviderEventTx on a transaction the test commits. The test then
// compares the intent row, its event rows and its queued jobs, and maps the
// HTTP answer onto the ApplyResult.
//
// Run with:
//
//	DATABASE_URL=... go test -tags integration -run TestApplyProviderEvent \
//	    ./apps/backend/internal/platform/httpserver/hcheckout/
package hcheckout

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// applyTwinState is what the comparison reads back for one intent.
type applyTwinState struct {
	State          string
	FailureCode    string
	FailureMessage string
	ChargeRef      string
	Events         int
	ResultingState string
	Jobs           int
}

func readApplyTwin(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) applyTwinState {
	t.Helper()
	ctx := t.Context()
	var s applyTwinState
	if err := pool.QueryRow(ctx, `SELECT state, COALESCE(failure_code,''), COALESCE(failure_message,''), COALESCE(provider_charge_ref,'')
		FROM payment_intents WHERE id = $1`, id).Scan(&s.State, &s.FailureCode, &s.FailureMessage, &s.ChargeRef); err != nil {
		t.Fatalf("read intent %s: %v", id, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*), COALESCE(string_agg(COALESCE(resulting_state,''), ',' ORDER BY event_type), '')
		FROM payment_intent_events WHERE payment_intent_id = $1`, id).Scan(&s.Events, &s.ResultingState); err != nil {
		t.Fatalf("read events of %s: %v", id, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE payload->>'payment_intent_id' = $1`, id.String()).Scan(&s.Jobs); err != nil {
		t.Fatalf("read jobs of %s: %v", id, err)
	}
	return s
}

// httpAnswer is the part of the webhook's answer the result must explain.
type httpAnswer struct {
	Status    int
	Processed bool
	Reason    string
}

func answerOf(t *testing.T, rec *httptest.ResponseRecorder) httpAnswer {
	t.Helper()
	a := httpAnswer{Status: rec.Code}
	if rec.Code == http.StatusNoContent || rec.Body.Len() == 0 {
		return a
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("webhook answer %d is not JSON: %s", rec.Code, rec.Body.String())
	}
	a.Processed, _ = body["processed"].(bool)
	a.Reason, _ = body["reason"].(string)
	if errObj, ok := body["error"].(map[string]any); ok {
		a.Reason, _ = errObj["code"].(string)
	}
	return a
}

// expectedAnswer is the HTTP answer an ApplyResult (or ApplyError) stands for.
func expectedAnswer(route WebhookRoute, res ApplyResult, err error) httpAnswer {
	if err != nil {
		if ae, ok := err.(*ApplyError); ok {
			return httpAnswer{Status: ae.Status, Reason: ae.Code}
		}
		return httpAnswer{Status: http.StatusInternalServerError}
	}
	switch res.Outcome {
	case ApplyProcessed:
		return httpAnswer{Status: http.StatusOK, Processed: true}
	case ApplyDuplicate:
		if route.ExpectedProvider == "" {
			return httpAnswer{Status: http.StatusNoContent}
		}
	}
	return httpAnswer{Status: http.StatusOK, Reason: res.Reason}
}

func TestApplyProviderEvent_EqualsHTTP(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	q := gen.New(pool)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := New(q, q, q, q, q, q, q, q, q, q, pool, logger, PricingRules{}, "", "", nil, nil, nil)

	orgID := uuid.New()
	slug := "s35-apply-" + orgID.String()[:8]
	if _, err := pool.Exec(ctx, `INSERT INTO organizations (id, name, slug) VALUES ($1, $2, $3)`, orgID, "S3.5 apply "+slug, slug); err != nil {
		t.Fatalf("insert organization: %v", err)
	}
	var intents []uuid.UUID
	defer func() {
		ids := make([]string, 0, len(intents))
		for _, id := range intents {
			ids = append(ids, id.String())
		}
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM worker_jobs WHERE payload->>'payment_intent_id' = ANY($1::text[])`, ids)
		_, _ = pool.Exec(bg, `DELETE FROM payment_intent_events WHERE payment_intent_id = ANY($1::uuid[])`, intents)
		_, _ = pool.Exec(bg, `DELETE FROM payment_intents WHERE id = ANY($1::uuid[])`, intents)
		_, _ = pool.Exec(bg, `DELETE FROM organizations WHERE id = $1`, orgID)
	}()

	newIntent := func(t *testing.T, provider, state string) (uuid.UUID, string) {
		t.Helper()
		ppid := "s35-" + uuid.NewString()
		row, err := q.InsertPaymentIntent(ctx, nil, orgID, provider, &ppid, 1000, "EUR", state, nil, nil)
		if err != nil {
			t.Fatalf("insert intent: %v", err)
		}
		intents = append(intents, row.ID)
		return row.ID, ppid
	}

	allpayRoute := func() WebhookRoute {
		org := orgID
		return WebhookRoute{Kind: "config", ExpectedOrgID: &org, ForeignEventIsOK: true, ExpectedProvider: "allpay", Provider: "allpay"}
	}
	stripeRoute := func() WebhookRoute {
		org := orgID
		return WebhookRoute{Kind: "config", ExpectedOrgID: &org, ForeignEventIsOK: true, Provider: "stripe"}
	}
	allpayEvent := func(kind payments.EventKind, ppid string, amount int64) payments.NormalizedEvent {
		raw, _ := json.Marshal(map[string]any{"source": "s35", "order_id": ppid, "kind": string(kind)})
		ev := payments.NormalizedEvent{Kind: kind, Type: "allpay." + string(kind), ProviderPaymentID: ppid,
			AmountMinor: amount, Currency: "EUR", Raw: raw}
		if kind == payments.EventPaymentFailed {
			ev.FailureCode, ev.FailureMessage = "card_declined", "the card was declined"
		}
		return ev
	}
	stripeEvent := func(ppid string, amount *int64) payments.NormalizedEvent {
		obj := map[string]any{"id": ppid, "payment_status": "paid", "currency": "eur", "payment_intent": "pi_" + ppid}
		if amount != nil {
			obj["amount_total"] = *amount
		}
		raw, _ := json.Marshal(map[string]any{"id": "evt_" + ppid, "type": "checkout.session.completed", "data": map[string]any{"object": obj}})
		return payments.NormalizedEvent{Kind: payments.EventPaymentSucceeded, Type: "checkout.session.completed",
			ProviderPaymentID: ppid, ProviderChargeRef: "pi_" + ppid, Raw: raw}
	}
	amount := int64(1000)
	wrongAmount := int64(999)

	type scenario struct {
		name     string
		provider string // provider of the twin intents; "" = no intent
		state    string
		route    func() WebhookRoute
		event    func(ppid string) payments.NormalizedEvent
		recorded bool // the (provider id, event type) pair is already recorded: a delivery that raced a first one
		want     ApplyOutcome
	}
	scenarios := []scenario{
		{"allpay_paid", "allpay", "created", allpayRoute,
			func(p string) payments.NormalizedEvent { return allpayEvent(payments.EventPaymentSucceeded, p, 1000) }, false, ApplyProcessed},
		{"allpay_paid_wrong_amount", "allpay", "created", allpayRoute,
			func(p string) payments.NormalizedEvent { return allpayEvent(payments.EventPaymentSucceeded, p, 900) }, false, ApplyProcessed},
		{"allpay_failed", "allpay", "created", allpayRoute,
			func(p string) payments.NormalizedEvent { return allpayEvent(payments.EventPaymentFailed, p, 0) }, false, ApplyProcessed},
		{"allpay_declined_is_ignored", "allpay", "created", allpayRoute,
			func(p string) payments.NormalizedEvent { return allpayEvent(payments.EventPaymentDeclined, p, 0) }, false, ApplyIgnored},
		{"allpay_terminal", "allpay", "succeeded", allpayRoute,
			func(p string) payments.NormalizedEvent { return allpayEvent(payments.EventPaymentSucceeded, p, 1000) }, false, ApplyIgnored},
		{"allpay_paid_after_failure", "allpay", "failed", allpayRoute,
			func(p string) payments.NormalizedEvent { return allpayEvent(payments.EventPaymentSucceeded, p, 1000) }, false, ApplyProcessed},
		{"allpay_unknown_payment", "", "", allpayRoute,
			func(p string) payments.NormalizedEvent { return allpayEvent(payments.EventPaymentSucceeded, p, 1000) }, false, ApplyNotOurs},
		{"allpay_route_stripe_intent", "stripe", "created", allpayRoute,
			func(p string) payments.NormalizedEvent { return allpayEvent(payments.EventPaymentSucceeded, p, 1000) }, false, ApplyNotOurs},
		{"allpay_duplicate", "allpay", "created", allpayRoute,
			func(p string) payments.NormalizedEvent { return allpayEvent(payments.EventPaymentProcessing, p, 0) }, true, ApplyDuplicate},
		{"stripe_paid", "stripe", "created", stripeRoute,
			func(p string) payments.NormalizedEvent { return stripeEvent(p, &amount) }, false, ApplyProcessed},
		{"stripe_paid_wrong_amount", "stripe", "created", stripeRoute,
			func(p string) payments.NormalizedEvent { return stripeEvent(p, &wrongAmount) }, false, ApplyProcessed},
		{"stripe_paid_without_amount", "stripe", "created", stripeRoute,
			func(p string) payments.NormalizedEvent { return stripeEvent(p, nil) }, false, ApplyProcessed},
		{"stripe_duplicate", "stripe", "created", stripeRoute,
			func(p string) payments.NormalizedEvent { return stripeEvent(p, &amount) }, true, ApplyDuplicate},
	}

	viaHTTP := func(t *testing.T, route WebhookRoute, ev payments.NormalizedEvent) httpAnswer {
		t.Helper()
		route.Event = &ev
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/payment-intents/webhook/test", strings.NewReader(string(ev.Raw)))
		rec := httptest.NewRecorder()
		h.processPaymentWebhook(rec, req, ev.Raw, route)
		return answerOf(t, rec)
	}
	viaTx := func(t *testing.T, route WebhookRoute, ev payments.NormalizedEvent) (ApplyResult, error) {
		t.Helper()
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		res, applyErr := h.ApplyProviderEventTx(ctx, tx, route, ev)
		if applyErr == nil && res.Outcome == ApplyProcessed {
			if err := tx.Commit(ctx); err != nil {
				t.Fatalf("commit: %v", err)
			}
			h.AfterProviderEventCommit(ctx, res)
		}
		return res, applyErr
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			var httpID, txID uuid.UUID
			httpPPID, txPPID := "s35-none-"+uuid.NewString(), "s35-none-"+uuid.NewString()
			if sc.provider != "" {
				httpID, httpPPID = newIntent(t, sc.provider, sc.state)
				txID, txPPID = newIntent(t, sc.provider, sc.state)
			}
			route := sc.route()

			if sc.recorded {
				// The pair was recorded by a delivery that passed the same
				// checks a moment earlier and has not moved the intent yet.
				for id, ppid := range map[uuid.UUID]string{httpID: httpPPID, txID: txPPID} {
					target := "processing"
					if _, err := q.InsertPaymentIntentEvent(ctx, id, ppid, sc.event(ppid).Type, nil, &target); err != nil {
						t.Fatalf("pre-record event: %v", err)
					}
				}
			}
			gotHTTP := viaHTTP(t, route, sc.event(httpPPID))
			res, applyErr := viaTx(t, route, sc.event(txPPID))
			if applyErr != nil {
				t.Fatalf("ApplyProviderEventTx: %v", applyErr)
			}
			if res.Outcome != sc.want {
				t.Fatalf("outcome = %q (%s); want %q", res.Outcome, res.Reason, sc.want)
			}
			if want := expectedAnswer(route, res, applyErr); gotHTTP != want {
				t.Fatalf("HTTP answered %+v; the result %+v stands for %+v", gotHTTP, res, want)
			}
			if sc.provider == "" {
				return
			}
			a, b := readApplyTwin(t, pool, httpID), readApplyTwin(t, pool, txID)
			// The charge reference carries the twin's own provider id.
			a.ChargeRef = strings.ReplaceAll(a.ChargeRef, httpPPID, "<id>")
			b.ChargeRef = strings.ReplaceAll(b.ChargeRef, txPPID, "<id>")
			if a != b {
				t.Fatalf("rows differ:\n  via HTTP: %+v\n  via tx:   %+v", a, b)
			}
			if res.Outcome == ApplyProcessed && res.PaymentIntent.State != b.State {
				t.Fatalf("result intent state %q, row %q", res.PaymentIntent.State, b.State)
			}
			t.Logf("%s: %+v", sc.name, b)
		})
	}

	t.Run("refund_event_not_applicable", func(t *testing.T) {
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		_, err = h.ApplyProviderEventTx(ctx, tx, allpayRoute(), payments.NormalizedEvent{Kind: payments.EventRefundUpdated, Type: "refund", Raw: json.RawMessage(`{}`)})
		if err != ErrEventNotApplicable {
			t.Fatalf("refund event: err = %v; want ErrEventNotApplicable", err)
		}
	})

	// A body that is not one JSON value is refused exactly as the webhook
	// refuses it (400 webhook.invalid_json), before anything is read.
	t.Run("invalid_raw_refused_like_http", func(t *testing.T) {
		_, ppid := newIntent(t, "allpay", "created")
		ev := allpayEvent(payments.EventPaymentSucceeded, ppid, 1000)
		ev.Raw = json.RawMessage(`{"a":1} trailing`)
		gotHTTP := viaHTTP(t, allpayRoute(), ev)
		_, applyErr := viaTx(t, allpayRoute(), ev)
		var ae *ApplyError
		if !errors.As(applyErr, &ae) || ae.Status != http.StatusBadRequest || ae.Code != "webhook.invalid_json" {
			t.Fatalf("service path: err = %v; want 400 webhook.invalid_json", applyErr)
		}
		if gotHTTP != (httpAnswer{Status: http.StatusBadRequest, Reason: "webhook.invalid_json"}) {
			t.Fatalf("HTTP answered %+v; want 400 webhook.invalid_json", gotHTTP)
		}
	})
}
