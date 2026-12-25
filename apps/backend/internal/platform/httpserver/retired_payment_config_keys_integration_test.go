//go:build integration

// retired_payment_config_keys_integration_test.go — events of a retired
// payment config whose API key is dead, payments started after a config was
// deleted, and the ways the "arena got no notification" alert ends.
package httpserver

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/disputes"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentunconfirmed"
)

// keyGate answers for the Stripe account behind a stub: only the keys in good
// belong to it. A key that starts with sk_other is another account's (404),
// any other one is refused (401).
func keyGate(t *testing.T, inner http.Handler, sessionPI string, good ...string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		for _, g := range good {
			if key != g {
				continue
			}
			if sessionPI != "" && strings.Contains(r.URL.Path, "/checkout/sessions/") {
				_, _ = fmt.Fprintf(w, `{"id":"cs_x","payment_intent":%q}`, sessionPI)
				return
			}
			inner.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(key, "sk_other") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such object"}}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"Invalid API Key provided"}}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}

// replaceConfig deletes the config and gives the organization a new one.
func replaceConfig(t *testing.T, pool *pgxpool.Pool, org, old uuid.UUID, key, secret string) uuid.UUID {
	t.Helper()
	retiredExec(t, pool, retirements["deleted"], old)
	id := uuid.New()
	retiredExec(t, pool, `INSERT INTO payment_provider_configs (id, org_id, provider, mode, secrets, status, is_active)
		VALUES ($1, $2, 'stripe', 'test', jsonb_build_object('api_key', $3::text, 'webhook_secret', $4::text), 'configured', true)`, id, org, key, secret)
	return id
}

func refundEventBody(re, ref string, amount int64) []byte {
	return []byte(fmt.Sprintf(`{"id":"evt_%s","type":"refund.updated","data":{"object":{"id":%q,"object":"refund","status":"succeeded","amount":%d,"currency":"eur","payment_intent":%q}}}`,
		re, re, amount, ref))
}

func TestRetiredConfigDeadKey_RefundIsReadWithTheKeyInUse(t *testing.T) {
	pool := integrationPool(t)
	for _, tc := range []struct {
		name, newKey string
		readable     bool
	}{{"same account", "sk_new", true}, {"another account", "sk_other", false}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newHostedOrgFixture(t, ctx, pool, "dead"+tc.newKey[3:])
			defer f.cleanup()
			defer moneyChecksCleanup(pool, f.orgID)()
			stub := newStubStripe(t)
			csID, total, pid := startHostedCheckout(t, ctx, buildHostedCheckoutServer(t, pool, stub.baseURL()), f)
			ref := "pi_dead_" + uuid.NewString()[:8]
			srv := buildHostedCheckoutServer(t, pool, keyGate(t, stub.server.Config.Handler, "", "sk_new"))
			if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(),
				stripeSessionCompletedWithAmount(pid, ref, total, "eur"), f.webhookSecret); code != http.StatusOK || !processed(t, body) {
				t.Fatalf("paid event = %d %s", code, body)
			}
			runIssueJobs(t, ctx, srv, csID)
			current := replaceConfig(t, pool, f.orgID, f.configID, tc.newKey, "whsec_new")

			re := "re_dead_" + uuid.NewString()[:8]
			defer func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM audit_events WHERE resource_type = 'provider_refund' AND resource_id = $1`, re)
			}()
			stub.setRefund(re, "succeeded", int(total), "eur", ref)
			event := refundEventBody(re, ref, total)
			send := func() (int, []byte) {
				t.Helper()
				return postSignedWebhookTo(t, srv, f.configWebhookPath(), event, f.webhookSecret)
			}
			unresolved := func() int {
				return retiredCount(t, pool, `SELECT count(*) FROM audit_events WHERE resource_type = 'provider_refund' AND resource_id = $1
					AND action = 'v1.refund.provider_event_unresolved'`, re)
			}
			recorded := func() int {
				return retiredCount(t, pool, `SELECT count(*) FROM refunds WHERE org_id = $1 AND provider_refund_id = $2 AND state = 'succeeded'`, f.orgID, re)
			}
			if !tc.readable {
				// Bounded: redelivered seven times, then recorded for an operator.
				for i := 1; i <= 8; i++ {
					want := http.StatusInternalServerError
					if i == 8 {
						want = http.StatusOK
					}
					if code, body := send(); code != want {
						t.Fatalf("delivery %d = %d %s, want %d", i, code, body, want)
					}
				}
				if recorded() != 0 || unresolved() != 1 {
					t.Fatalf("recorded %d, unresolved %d; want 0 and 1", recorded(), unresolved())
				}
				return
			}
			if code, body := send(); code != http.StatusOK || !processed(t, body) {
				t.Fatalf("refund event = %d %s", code, body)
			}
			// Now no key works at all: the refund is recorded, so repeated
			// deliveries are answered without asking the provider.
			retiredExec(t, pool, retirements["deleted"], current)
			retiredExec(t, pool, `UPDATE payment_provider_configs SET secrets = secrets || '{"api_key":"sk_dead"}' WHERE id = $1`, current)
			for i := range 9 {
				if code, body := send(); code != http.StatusOK {
					t.Fatalf("repeated delivery %d = %d %s", i, code, body)
				}
			}
			if recorded() != 1 || unresolved() != 0 {
				t.Fatalf("recorded %d, unresolved %d; want 1 and 0", recorded(), unresolved())
			}
		})
	}
}

func TestRetiredConfigDeadKey_DisputeIsRecordedOrReported(t *testing.T) {
	for _, tc := range []struct {
		name, newKey string
		chargeKnown  bool // provider_charge_ref is stored
		foreign      bool // the dispute is of another site's payment
		disputes     int
		reports      int
	}{
		{"payment found with the key in use", "sk_new", false, false, 1, 0},
		{"no key works, payment known", "sk_dead2", true, false, 1, 0},
		{"no key works, payment not readable", "sk_dead2", false, false, 0, 1},
		{"no key works, payment of another site", "sk_dead2", true, true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pi := "pi_ddp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			stub := newStubStripeDisputes(t, pi)
			base := keyGate(t, stub.server.Config.Handler, pi, "sk_new")
			srv, _ := productionIntegrationServerCfg(t, func(c *config.Config) { c.StripeAPIBaseURL = base })
			pool := srv.pgxPool
			suffix := uuid.NewString()[:8]
			org, err := gen.New(pool).InsertOrganization(ctx, "Dead key "+suffix, "dead-key-"+suffix, "ES", "ru", 1200)
			if err != nil {
				t.Fatal(err)
			}
			f := newPay03Order(t, pool, org.ID, "stripe")
			t.Cleanup(func() {
				cleanupDisputes(pool, org.ID)
				_, _ = pool.Exec(ctx, `DELETE FROM audit_events WHERE resource_type = 'provider_dispute' AND resource_id = $1`, stub.disputeID)
			})
			switch {
			case tc.foreign:
				retiredExec(t, pool, `UPDATE payment_intents SET provider_charge_ref = 'pi_ours_' || id WHERE id = $1`, f.pay)
			case tc.chargeKnown:
				retiredExec(t, pool, `UPDATE payment_intents SET provider_charge_ref = $2 WHERE id = $1`, f.pay, pi)
			}
			var configID uuid.UUID
			if err := pool.QueryRow(ctx, `SELECT id FROM payment_provider_configs WHERE org_id = $1`, org.ID).Scan(&configID); err != nil {
				t.Fatal(err)
			}
			replaceConfig(t, pool, org.ID, configID, tc.newKey, "whsec_new")

			event := stub.event("charge.dispute.created")
			for range 2 {
				if code, body := postSignedWebhookTo(t, srv, "/v1/payment-intents/webhook/"+configID.String(), event, "whsec_pay03"); code != http.StatusOK || processed(t, body) != (tc.disputes == 1) {
					t.Fatalf("dispute event = %d %s", code, body)
				}
			}
			if n := retiredCount(t, pool, `SELECT count(*) FROM payment_disputes WHERE org_id = $1`, org.ID); n != tc.disputes {
				t.Fatalf("recorded disputes = %d, want %d", n, tc.disputes)
			}
			ops := &embeddedRecordingNotifier{}
			for range 2 {
				if _, err := srv.disputeService().RunWatch(ctx, disputes.Notifier{Ops: ops}, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			got := 0
			for _, m := range ops.all() {
				if strings.Contains(m, stub.disputeID) && strings.Contains(m, "could not be matched") {
					got++
				}
			}
			if got != tc.reports {
				t.Fatalf("operator messages = %d, want %d:\n%s", got, tc.reports, strings.Join(ops.all(), "\n"))
			}
		})
	}
}

// TestDeletedConfig_SettlesOnlyPaymentsStartedBefore: the old secret of a
// deleted config moves nothing that was started after the deletion.
func TestDeletedConfig_SettlesOnlyPaymentsStartedBefore(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "delcfg")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()
	stub := newStubStripe(t)
	srv := buildHostedCheckoutServer(t, pool, stub.baseURL())
	if _, err := gen.New(pool).InsertGAUnits(ctx, f.sessionID, "ga|t1", 5, &f.tierID, 20); err != nil {
		t.Fatal(err)
	}
	oldCS, total, oldPID := startHostedCheckout(t, ctx, srv, f)
	current := replaceConfig(t, pool, f.orgID, f.configID, "sk_new", "whsec_new")
	retiredExec(t, pool, `UPDATE payment_provider_configs SET deleted_at = now() - interval '11 minutes' WHERE id = $1`, f.configID)
	retiredExec(t, pool, `UPDATE payment_intents SET created_at = now() - interval '1 hour' WHERE provider_payment_id = $1`, oldPID)
	newPath := "/v1/payment-intents/webhook/" + current.String()
	newCS, newTotal, newPID := startHostedCheckout(t, ctx, srv, f)
	ref := "pi_after_" + uuid.NewString()[:8]
	paid := stripeSessionCompletedWithAmount(newPID, ref, newTotal, "eur")

	notOurs := func(what string, event []byte) {
		t.Helper()
		code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), event, f.webhookSecret)
		if code != http.StatusOK || processed(t, body) || !strings.Contains(string(body), "not an arena payment") {
			t.Fatalf("%s through the deleted config = %d %s; want 200, not an arena payment", what, code, body)
		}
	}
	notOurs("a paid event", paid)
	if m := moneyFootprintOf(t, ctx, pool, newCS, newPID); m.IntentState != "created" || m.IssueJobs != 0 || countPaymentIntentEvents(t, ctx, pool, newPID) != 0 {
		t.Fatalf("the deleted config moved a later payment: %+v", m)
	}
	// The older payment settles, and the later one through its own config.
	if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(),
		stripeSessionCompletedWithAmount(oldPID, "pi_before_"+uuid.NewString()[:8], total, "eur"), f.webhookSecret); code != http.StatusOK || !processed(t, body) {
		t.Fatalf("older payment = %d %s", code, body)
	}
	if m := moneyFootprintOf(t, ctx, pool, oldCS, oldPID); m.Order != "paid" {
		t.Fatalf("older payment left %+v", m)
	}
	if code, body := postSignedWebhookTo(t, srv, newPath, paid, "whsec_new"); code != http.StatusOK || !processed(t, body) {
		t.Fatalf("later payment = %d %s", code, body)
	}
	// A checkout that was starting while the config was deleted still counts
	// as its own.
	_, lateTotal, latePID := startHostedCheckout(t, ctx, srv, f)
	retiredExec(t, pool, `UPDATE payment_intents SET created_at = now() - interval '2 minutes' WHERE provider_payment_id = $1`, latePID)
	if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(),
		stripeSessionCompletedWithAmount(latePID, "pi_grace_"+uuid.NewString()[:8], lateTotal, "eur"), f.webhookSecret); code != http.StatusOK || !processed(t, body) {
		t.Fatalf("payment nine minutes after the deletion = %d %s", code, body)
	}
	re := "re_after_" + uuid.NewString()[:8]
	stub.setRefund(re, "succeeded", int(newTotal), "eur", ref)
	notOurs("a refund event", refundEventBody(re, ref, newTotal))
	if n := retiredCount(t, pool, `SELECT count(*) FROM refunds WHERE provider_refund_id = $1`, re); n != 0 {
		t.Fatal("the deleted config recorded a refund of a later payment")
	}
	notOurs("a dispute event", []byte(fmt.Sprintf(`{"id":"evt_dp","type":"charge.dispute.created","data":{"object":{"id":"dp_%s","object":"dispute","amount":100,"currency":"eur","payment_intent":%q,"status":"needs_response"}}}`, re, ref)))
}

// TestUnconfirmedAlert_OperatorClosesThePayment: the alert ends with the
// decision made through POST /v1/payment-intents/{id}/transition, and says so.
// A page arena closed itself is no such decision.
func TestUnconfirmedAlert_OperatorClosesThePayment(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "opclose")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()
	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM ops_alerts WHERE fingerprint LIKE 'payment_unconfirmed:%'`)
	}()
	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	_, _, pid := startHostedCheckout(t, ctx, srv, f)
	var id uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM payment_intents WHERE provider_payment_id = $1`, pid).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := paymentunconfirmed.NewPGStore(pool).Save(ctx, id, paymentunconfirmed.Result{Outcome: "paid", At: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	watch := func() string {
		t.Helper()
		n := &embeddedRecordingNotifier{}
		if err := opswatchdog.NewHandler(opswatchdog.Options{Pool: pool, Notifier: n})(ctx, nil); err != nil {
			t.Fatal(err)
		}
		return strings.Join(n.all(), "\n")
	}
	if out := watch(); !strings.Contains(out, "arena got no notification") {
		t.Fatalf("no alert:\n%s", out)
	}
	retiredExec(t, pool, `UPDATE payment_intents SET state = 'failed', failed_at = now(), failure_code = 'session_expired' WHERE id = $1`, id)
	if out := watch(); strings.Contains(out, "resolved") {
		t.Fatalf("a page arena closed ended the alert:\n%s", out)
	}
	retiredExec(t, pool, `UPDATE payment_intents SET state = 'created', failed_at = NULL, failure_code = NULL WHERE id = $1`, id)

	q := gen.New(pool)
	h := hcheckout.New(q, q, q, q, q, q, q, q, q, q, pool, slog.Default(), hcheckout.PricingRules{}, "", "", nil, nil, nil)
	h.WithRowOrgAccess(func(http.ResponseWriter, *http.Request, uuid.UUID, bool, string, string) bool { return true })
	router := chi.NewRouter()
	router.Post("/{id}/transition", h.HandleTransitionPaymentIntent)
	for _, state := range []string{"processing", "failed"} {
		req := httptest.NewRequestWithContext(auth.WithActor(ctx, auth.Actor{ID: uuid.NewString()}), http.MethodPost,
			"/"+id.String()+"/transition", strings.NewReader(`{"state":"`+state+`"}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("transition to %s = %d %s", state, rec.Code, rec.Body.String())
		}
	}
	if out := watch(); !strings.Contains(out, "resolved") || !strings.Contains(out, "an operator closed the payment as failed") || strings.Contains(out, "settled in arena") {
		t.Fatalf("after the operator's decision:\n%s", out)
	}
}

// TestRetiredConfigDeadKey_AnswerGoesThroughOneAccount: the files of an answer
// go to the account that has the dispute, never to another account of the
// organization that merely takes the upload.
func TestRetiredConfigDeadKey_AnswerGoesThroughOneAccount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		liveKey string // a second configuration, of the other mode
		saved   bool
	}{{"one of the keys in use has the dispute", "sk_new", true}, {"none has it", "sk_dead2", false}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pi := "pi_one_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			stub := newStubStripeDisputes(t, pi)
			account := keyGate(t, stub.server.Config.Handler, pi, "sk_new")
			// Another account takes any upload, and knows no dispute.
			var strayUploads atomic.Int32
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/files") && r.Header.Get("Authorization") == "Bearer sk_other" {
					_, _ = fmt.Fprintf(w, `{"id":"file_stray_%d"}`, strayUploads.Add(1))
					return
				}
				target, _ := url.Parse(strings.TrimSuffix(account, "/v1"))
				httputil.NewSingleHostReverseProxy(target).ServeHTTP(w, r)
			}))
			t.Cleanup(front.Close)
			srv, _ := productionIntegrationServerCfg(t, func(c *config.Config) { c.StripeAPIBaseURL = front.URL + "/v1" })
			pool := srv.pgxPool
			suffix := uuid.NewString()[:8]
			org, err := gen.New(pool).InsertOrganization(ctx, "One account "+suffix, "one-account-"+suffix, "ES", "ru", 1200)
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
			replaceConfig(t, pool, org.ID, configID, "sk_other", "whsec_new") // asked first: the same mode
			retiredExec(t, pool, `INSERT INTO payment_provider_configs (org_id, provider, mode, secrets, status, is_active)
				VALUES ($1, 'stripe', 'live', jsonb_build_object('api_key', $2::text, 'webhook_secret', 'whsec_live'), 'configured', true)`, org.ID, tc.liveKey)
			if code, body := postSignedWebhookTo(t, srv, "/v1/payment-intents/webhook/"+configID.String(), stub.event("charge.dispute.created"), "whsec_pay03"); code != http.StatusOK || !processed(t, body) {
				t.Fatalf("dispute event = %d %s", code, body)
			}
			var disputeID uuid.UUID
			if err := pool.QueryRow(ctx, `SELECT id FROM payment_disputes WHERE org_id = $1`, org.ID).Scan(&disputeID); err != nil {
				t.Fatal(err)
			}
			if err := srv.disputeService().BuildJobHandler()(ctx, []byte(fmt.Sprintf(`{"dispute_id":%q}`, disputeID))); err != nil {
				t.Fatal(err)
			}
			var fileIDs string
			if err := pool.QueryRow(ctx, `SELECT provider_file_ids::text FROM payment_dispute_packages WHERE dispute_id = $1`, disputeID).Scan(&fileIDs); err != nil {
				t.Fatal(err)
			}
			stub.mu.Lock()
			defer stub.mu.Unlock()
			if strayUploads.Load() != 0 || strings.Contains(fileIDs, "stray") {
				t.Fatalf("%d files went to another account; stored %s", strayUploads.Load(), fileIDs)
			}
			if tc.saved != (stub.uploads > 0 && len(stub.evidence) == 1 && fileIDs != "{}") || (!tc.saved && (stub.uploads != 0 || fileIDs != "{}")) {
				t.Fatalf("uploads %d, evidence %d, stored %s; want saved %v", stub.uploads, len(stub.evidence), fileIDs, tc.saved)
			}
		})
	}
}

// TestDispute_TemporaryFailureIsDeliveredAgain: while the provider does not
// answer about the organization's payments, a dispute event is not
// acknowledged, and no operator is called.
func TestDispute_TemporaryFailureIsDeliveredAgain(t *testing.T) {
	ctx := context.Background()
	pi := "pi_tmp_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	stub := newStubStripeDisputes(t, pi)
	var status atomic.Int32
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/checkout/sessions/") {
			stub.server.Config.Handler.ServeHTTP(w, r)
			return
		}
		if code := int(status.Load()); code != http.StatusOK {
			w.WriteHeader(code)
			_, _ = fmt.Fprint(w, `{"error":{"type":"api_error","message":"try again"}}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":"cs_x","payment_intent":%q}`, pi)
	}))
	t.Cleanup(gate.Close)
	srv, _ := productionIntegrationServerCfg(t, func(c *config.Config) { c.StripeAPIBaseURL = gate.URL + "/v1" })
	pool := srv.pgxPool
	suffix := uuid.NewString()[:8]
	org, err := gen.New(pool).InsertOrganization(ctx, "Temporary "+suffix, "temporary-"+suffix, "ES", "ru", 1200)
	if err != nil {
		t.Fatal(err)
	}
	newPay03Order(t, pool, org.ID, "stripe")
	t.Cleanup(func() {
		cleanupDisputes(pool, org.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM audit_events WHERE resource_type = 'provider_dispute' AND resource_id = $1`, stub.disputeID)
	})
	var configID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM payment_provider_configs WHERE org_id = $1`, org.ID).Scan(&configID); err != nil {
		t.Fatal(err)
	}
	event := stub.event("charge.dispute.created")
	for _, tc := range []struct{ provider, want int }{{503, 500}, {429, 500}, {200, 200}} {
		status.Store(int32(tc.provider)) //nolint:gosec // an HTTP status
		if code, body := postSignedWebhookTo(t, srv, "/v1/payment-intents/webhook/"+configID.String(), event, "whsec_pay03"); code != tc.want {
			t.Fatalf("provider answers %d: dispute event = %d %s, want %d", tc.provider, code, body, tc.want)
		}
	}
	if n := retiredCount(t, pool, `SELECT count(*) FROM payment_disputes WHERE org_id = $1`, org.ID); n != 1 {
		t.Fatalf("recorded disputes = %d, want 1", n)
	}
	if n := retiredCount(t, pool, `SELECT count(*) FROM audit_events WHERE resource_type = 'provider_dispute' AND resource_id = $1`, stub.disputeID); n != 0 {
		t.Fatal("a temporary failure was reported to the operator")
	}
}
