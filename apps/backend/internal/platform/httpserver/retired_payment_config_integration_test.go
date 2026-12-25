//go:build integration

// retired_payment_config_integration_test.go — a payment config that takes no
// new payments (switched off, incomplete, deleted) still receives the events
// its own secret verifies, and a paid page whose notification never arrived
// is noticed by payment.unconfirmed_check and ops.watchdog.
package httpserver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/observability"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentunconfirmed"
)

// retirements are the ways a config stops taking new payments.
var retirements = map[string]string{
	"switched off": `UPDATE payment_provider_configs SET is_active = false WHERE id = $1`,
	"incomplete":   `UPDATE payment_provider_configs SET status = 'missing_required_fields' WHERE id = $1`,
	"deleted":      `UPDATE payment_provider_configs SET deleted_at = now() WHERE id = $1`,
}

func retiredExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func retiredCount(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func TestRetiredConfig_PaidEventIsProcessedOnce(t *testing.T) {
	pool := integrationPool(t)
	for name, retire := range retirements {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newHostedOrgFixture(t, ctx, pool, "ret"+name[:3])
			defer f.cleanup()
			defer moneyChecksCleanup(pool, f.orgID)()
			srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
			csID, total, pid := startHostedCheckout(t, ctx, srv, f)
			retiredExec(t, pool, retire, f.configID)

			event := stripeSessionCompletedWithAmount(pid, "pi_ret_"+uuid.NewString()[:8], total, "eur")
			code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), event, f.webhookSecret)
			if code != http.StatusOK || !processed(t, body) {
				t.Fatalf("paid event = %d %s; want 200 processed", code, body)
			}
			want := moneyFootprint{IntentState: "succeeded", Checkout: "completed", Order: "paid", IssueJobs: 1}
			if got := moneyFootprintOf(t, ctx, pool, csID, pid); got != want {
				t.Fatalf("after the paid event: %+v; want %+v", got, want)
			}
			// The provider delivers it again: nothing changes.
			if code, body = postSignedWebhookTo(t, srv, f.configWebhookPath(), event, f.webhookSecret); code != http.StatusOK && code != http.StatusNoContent {
				t.Fatalf("replayed event = %d %s", code, body)
			}
			if got := moneyFootprintOf(t, ctx, pool, csID, pid); got != want {
				t.Fatalf("after the replay: %+v; want %+v", got, want)
			}
			if n := countPaymentIntentEvents(t, ctx, pool, pid); n != 1 {
				t.Fatalf("recorded events = %d, want 1", n)
			}
		})
	}
}

func TestRetiredConfig_RefundEventIsRecordedOnce(t *testing.T) {
	pool := integrationPool(t)
	for name, retire := range retirements {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newHostedOrgFixture(t, ctx, pool, "rrf"+name[:3])
			defer f.cleanup()
			defer moneyChecksCleanup(pool, f.orgID)()
			stub := newStubStripe(t)
			srv := buildHostedCheckoutServer(t, pool, stub.baseURL())
			csID, total, pid := startHostedCheckout(t, ctx, srv, f)
			ref := "pi_rrf_" + uuid.NewString()[:8]
			stub.sessionPI = ref
			if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(),
				stripeSessionCompletedWithAmount(pid, ref, total, "eur"), f.webhookSecret); code != http.StatusOK || !processed(t, body) {
				t.Fatalf("paid event = %d %s", code, body)
			}
			runIssueJobs(t, ctx, srv, csID)
			retiredExec(t, pool, retire, f.configID)

			re := "re_rrf_" + uuid.NewString()[:8]
			stub.setRefund(re, "succeeded", int(total), "eur", ref)
			event := []byte(fmt.Sprintf(`{"id":"evt_%s","type":"refund.updated","data":{"object":{"id":%q,"object":"refund","status":"succeeded","amount":%d,"currency":"eur","payment_intent":%q}}}`,
				re, re, total, ref))
			code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), event, f.webhookSecret)
			if code != http.StatusOK || !processed(t, body) {
				t.Fatalf("refund event = %d %s; want 200 processed", code, body)
			}
			if code, body = postSignedWebhookTo(t, srv, f.configWebhookPath(), event, f.webhookSecret); code != http.StatusOK {
				t.Fatalf("replayed refund event = %d %s", code, body)
			}
			if n := retiredCount(t, pool, `SELECT count(*) FROM refunds WHERE org_id = $1 AND provider_refund_id = $2 AND state = 'succeeded' AND amount = $3`, f.orgID, re, total); n != 1 {
				t.Fatalf("recorded refunds = %d, want 1", n)
			}
			if n := retiredCount(t, pool, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active'`, csID); n != 0 {
				t.Fatalf("tickets still active after a full refund: %d", n)
			}
		})
	}
}

func TestRetiredConfig_DisputeEventIsRecordedOnce(t *testing.T) {
	for name, retire := range retirements {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			pi := "pi_rdp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			stub := newStubStripeDisputes(t, pi)
			srv, _ := productionIntegrationServerCfg(t, func(c *config.Config) { c.StripeAPIBaseURL = stub.server.URL + "/v1" })
			pool := srv.pgxPool
			suffix := uuid.NewString()[:8]
			org, err := gen.New(pool).InsertOrganization(ctx, "Retired "+suffix, "retired-"+suffix, "ES", "ru", 1200)
			if err != nil {
				t.Fatal(err)
			}
			f := newPay03Order(t, pool, org.ID, "stripe")
			t.Cleanup(func() { cleanupDisputes(pool, org.ID) })
			retiredExec(t, pool, `UPDATE payment_intents SET provider_charge_ref = $2 WHERE id = $1`, f.pay, pi)
			var configID uuid.UUID
			if err := pool.QueryRow(ctx, `SELECT id FROM payment_provider_configs WHERE org_id = $1`, org.ID).Scan(&configID); err != nil {
				t.Fatal(err)
			}
			retiredExec(t, pool, retire, configID)

			path := "/v1/payment-intents/webhook/" + configID.String()
			event := stub.event("charge.dispute.created")
			code, body := postSignedWebhookTo(t, srv, path, event, "whsec_pay03")
			if code != http.StatusOK || !processed(t, body) {
				t.Fatalf("dispute event = %d %s; want 200 processed", code, body)
			}
			if code, body = postSignedWebhookTo(t, srv, path, event, "whsec_pay03"); code != http.StatusOK {
				t.Fatalf("replayed dispute event = %d %s", code, body)
			}
			if n := retiredCount(t, pool, `SELECT count(*) FROM payment_disputes WHERE org_id = $1 AND config_id = $2`, org.ID, configID); n != 1 {
				t.Fatalf("recorded disputes = %d, want 1", n)
			}
		})
	}
}

// TestRetiredConfig_UnverifiedDeliveryLooksUnknown: without a valid signature
// a retired config answers byte for byte like an unknown id (the request ids
// aside), moves nothing, and the refusal is counted.
func TestRetiredConfig_UnverifiedDeliveryLooksUnknown(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "retbad")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()
	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	metrics, err := observability.New(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	srv.typedMetrics = metrics
	csID, total, pid := startHostedCheckout(t, ctx, srv, f)
	event := stripeSessionCompletedWithAmount(pid, "pi_retbad_"+uuid.NewString()[:8], total, "eur")

	refused := func() float64 {
		t.Helper()
		c, err := metrics.PaymentWebhookSignatureFailuresTotal.GetMetricWithLabelValues("config")
		if err != nil {
			t.Fatal(err)
		}
		var m dto.Metric
		if err := c.Write(&m); err != nil {
			t.Fatal(err)
		}
		return m.GetCounter().GetValue()
	}
	perRequest := regexp.MustCompile(`"(request_id|trace_id)":"[^"]*"`)
	post := func(path, secret string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(event)))
		req.Header.Set("Content-Type", "application/json")
		if secret != "" {
			req.Header.Set("Stripe-Signature", signStripe(secret, event))
		}
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)
		return rec.Code, perRequest.ReplaceAllString(rec.Body.String(), `"$1":"-"`)
	}
	wantCode, wantBody := post("/v1/payment-intents/webhook/"+uuid.NewString(), f.webhookSecret)
	if wantCode != http.StatusNotFound || !strings.Contains(wantBody, "webhook.config_not_found") {
		t.Fatalf("unknown id = %d %s", wantCode, wantBody)
	}

	for name, retire := range retirements {
		retiredExec(t, pool, `UPDATE payment_provider_configs SET is_active = true, status = 'configured', deleted_at = NULL WHERE id = $1`, f.configID)
		if code, _ := post(f.configWebhookPath(), "whsec_wrong"); code != http.StatusUnauthorized {
			t.Fatalf("active config, wrong signature = %d, want 401", code)
		}
		retiredExec(t, pool, retire, f.configID)
		for how, secret := range map[string]string{"wrong signature": "whsec_wrong", "no signature": ""} {
			before := refused()
			code, body := post(f.configWebhookPath(), secret)
			if code != wantCode || body != wantBody {
				t.Errorf("%s, %s = %d %s; want the answer of an unknown id %s", name, how, code, body, wantBody)
			}
			if refused() != before+1 {
				t.Errorf("%s, %s: the refusal was not counted", name, how)
			}
		}
	}
	// No secret at all: nothing can be verified, not even with an empty key.
	retiredExec(t, pool, `UPDATE payment_provider_configs SET secrets = secrets - 'webhook_secret' WHERE id = $1`, f.configID)
	for _, secret := range []string{f.webhookSecret, ""} {
		if code, body := post(f.configWebhookPath(), secret); code != wantCode || body != wantBody {
			t.Errorf("retired config without a secret = %d %s", code, body)
		}
	}
	if got := moneyFootprintOf(t, ctx, pool, csID, pid); got.IntentState != "created" || got.IssueJobs != 0 {
		t.Fatalf("an unverified delivery moved the payment: %+v", got)
	}
}

// stubPaymentPages answers GET /v1/checkout/sessions/{id} for the check job.
type stubPaymentPages struct {
	server *httptest.Server
	mu     sync.Mutex
	// answer is the JSON of the session; empty answers 500.
	answer string
	keys   []string
}

func newStubPaymentPages(t *testing.T) *stubPaymentPages {
	t.Helper()
	s := &stubPaymentPages{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.keys = append(s.keys, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		w.Header().Set("Content-Type", "application/json")
		if s.answer == "" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprint(w, `{"error":{"type":"api_error","message":"stub outage"}}`)
			return
		}
		_, _ = fmt.Fprint(w, s.answer)
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *stubPaymentPages) set(answer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer = answer
}

// TestPaidPageWithoutNotification_AlertsAndResolves walks the whole story:
// the config is switched off, the provider's notification does not arrive,
// the check job sees the page paid, the watchdog alerts, the notification is
// delivered again, the payment is settled and the alert closes.
func TestPaidPageWithoutNotification_AlertsAndResolves(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "unconf")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()
	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	csID, total, pid := startHostedCheckout(t, ctx, srv, f)
	retiredExec(t, pool, retirements["switched off"], f.configID)

	var payID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM payment_intents WHERE provider_payment_id = $1`, pid).Scan(&payID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM ops_alerts WHERE fingerprint LIKE 'payment_unconfirmed:%'`)
	}()

	pages := newStubPaymentPages(t)
	check := paymentunconfirmed.NewHandler(paymentunconfirmed.Options{
		Store:   paymentunconfirmed.NewPGStore(pool),
		Modules: payments.Options{StripeAPIBaseURL: pages.server.URL + "/v1"},
	})
	// ask lets the payment come due and runs the job.
	ask := func(answer string) (outcome string) {
		t.Helper()
		pages.set(answer)
		retiredExec(t, pool, `UPDATE payment_provider_checks SET next_check_at = now() - interval '1 second' WHERE payment_intent_id = $1 AND next_check_at IS NOT NULL`, payID)
		if err := check(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT last_outcome FROM payment_provider_checks WHERE payment_intent_id = $1`, payID).Scan(&outcome); err != nil {
			t.Fatalf("the check wrote nothing: %v", err)
		}
		return outcome
	}
	watch := func() string {
		t.Helper()
		n := &embeddedRecordingNotifier{}
		if err := opswatchdog.NewHandler(opswatchdog.Options{Pool: pool, Notifier: n})(ctx, nil); err != nil {
			t.Fatal(err)
		}
		return strings.Join(n.all(), "\n---\n")
	}
	const title = "paid at the provider, but arena got no notification"

	// A fresh page is left to its own notification.
	if err := check(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if n := retiredCount(t, pool, `SELECT count(*) FROM payment_provider_checks WHERE payment_intent_id = $1`, payID); n != 0 {
		t.Fatal("a page younger than three minutes was asked about")
	}
	retiredExec(t, pool, `UPDATE payment_intents SET created_at = created_at - interval '10 minutes' WHERE id = $1`, payID)
	var before string
	if err := pool.QueryRow(ctx, `SELECT row_to_json(pi)::text FROM payment_intents pi WHERE id = $1`, payID).Scan(&before); err != nil {
		t.Fatal(err)
	}

	session := func(status, settled, pi string) string {
		return fmt.Sprintf(`{"id":%q,"status":%q,"payment_status":%q,"payment_intent":{"id":"pi_x","status":%q}}`, pid, status, settled, pi)
	}
	for _, c := range []struct{ answer, want string }{
		{"", "error"},
		{session("open", "unpaid", "requires_action"), "open"},
		{session("complete", "unpaid", "processing"), "open"}, // a delayed method: finished, not paid
	} {
		if got := ask(c.answer); got != c.want {
			t.Fatalf("outcome = %q, want %q", got, c.want)
		}
		if out := watch(); strings.Contains(out, title) || strings.Contains(out, "cannot be read") {
			t.Fatalf("%s raised an alert:\n%s", c.want, out)
		}
	}

	if got := ask(session("complete", "paid", "succeeded")); got != "paid" {
		t.Fatalf("outcome = %q, want paid", got)
	}
	if out := watch(); strings.Contains(out, title) {
		t.Fatalf("the notification had no two minutes to arrive:\n%s", out)
	}
	retiredExec(t, pool, `UPDATE payment_provider_checks SET paid_seen_at = paid_seen_at - interval '3 minutes' WHERE payment_intent_id = $1`, payID)
	var orderNo int64
	if err := pool.QueryRow(ctx, `SELECT system_id FROM orders WHERE checkout_session_id = $1`, csID).Scan(&orderNo); err != nil {
		t.Fatal(err)
	}
	out := watch()
	for _, want := range []string{"CRITICAL", title, "provider: stripe", fmt.Sprintf("order: %d", orderNo), "redeliver the event", "HOCO Org"} {
		if !strings.Contains(out, want) {
			t.Errorf("the alert has no %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, f.buyerMail) || strings.Contains(out, f.buyerPhone) {
		t.Errorf("the alert names the buyer:\n%s", out)
	}
	if again := watch(); strings.Contains(again, title) {
		t.Errorf("the alert was repeated at once:\n%s", again)
	}
	var after string
	if err := pool.QueryRow(ctx, `SELECT row_to_json(pi)::text FROM payment_intents pi WHERE id = $1`, payID).Scan(&after); err != nil || after != before {
		t.Fatalf("the check changed the payment (%v):\n%s\n%s", err, before, after)
	}

	code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(),
		stripeSessionCompletedWithAmount(pid, "pi_unconf_"+uuid.NewString()[:8], total, "eur"), f.webhookSecret)
	if code != http.StatusOK || !processed(t, body) {
		t.Fatalf("late paid event = %d %s", code, body)
	}
	if out := watch(); !strings.Contains(out, "resolved") || !strings.Contains(out, "settled in arena") {
		t.Fatalf("the alert was not resolved:\n%s", out)
	}
}
