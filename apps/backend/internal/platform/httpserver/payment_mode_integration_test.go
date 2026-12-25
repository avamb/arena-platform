//go:build integration

// payment_mode_integration_test.go — a payment is settled, failed, refunded
// and disputed only through a payment config of its own mode (test or live),
// and the files of a dispute answer go only to the account that has it.
package httpserver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/disputes"
)

func modeConfig(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, mode, key, secret string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	retiredExec(t, pool, `INSERT INTO payment_provider_configs (id, org_id, provider, mode, secrets, status, is_active)
		VALUES ($1, $2, 'stripe', $3, jsonb_build_object('api_key', $4::text, 'webhook_secret', $5::text), 'configured', true)`,
		id, org, mode, key, secret)
	return id
}

// requireConfigRecorded: every payment of the organization names the payment
// config it was started with. Deferred by the tests of the ways to start one.
func requireConfigRecorded(t *testing.T, pool *pgxpool.Pool, org uuid.UUID) {
	t.Helper()
	all := retiredCount(t, pool, `SELECT count(*) FROM payment_intents WHERE org_id = $1`, org)
	known := retiredCount(t, pool, `SELECT count(*) FROM payment_intents pi JOIN payment_provider_configs c ON c.id = pi.provider_config_id
		WHERE pi.org_id = $1 AND c.org_id = pi.org_id AND c.provider = pi.provider AND pi.provider_mode IN ('test', 'live')`, org)
	if all == 0 || known != all {
		t.Errorf("payments that name their config: %d of %d", known, all)
	}
}

func disputeEventBody(id, ref string) []byte {
	return []byte(fmt.Sprintf(`{"id":"evt_%s","type":"charge.dispute.created","data":{"object":{"id":%q,"object":"dispute","amount":100,"currency":"eur","payment_intent":%q,"status":"needs_response"}}}`, id, id, ref))
}

// TestPaymentMode_OtherModeMovesNothing: a payment started with a config of
// one mode is not moved by verified events of a config of the other mode,
// in use or retired.
func TestPaymentMode_OtherModeMovesNothing(t *testing.T) {
	pool := integrationPool(t)
	for _, own := range []string{"live", "test"} {
		for name, retire := range map[string]string{"in use": "", "switched off": retirements["switched off"], "deleted": retirements["deleted"]} {
			t.Run(own+" payment, other config "+name, func(t *testing.T) {
				ctx := t.Context()
				f := newHostedOrgFixture(t, ctx, pool, "mode"+own+name[:2])
				defer f.cleanup()
				defer moneyChecksCleanup(pool, f.orgID)()
				retiredExec(t, pool, `UPDATE payment_provider_configs SET mode = $2 WHERE id = $1`, f.configID, own)
				stub := newStubStripe(t)
				srv := buildHostedCheckoutServer(t, pool, stub.baseURL())
				csID, total, pid := startHostedCheckout(t, ctx, srv, f)
				otherMode := map[string]string{"live": "test", "test": "live"}[own]
				other := modeConfig(t, pool, f.orgID, otherMode, "sk_x", "whsec_other")
				if retire != "" {
					retiredExec(t, pool, retire, other)
				}
				refused := func(what string, event []byte) {
					t.Helper()
					code, body := postSignedWebhookTo(t, srv, "/v1/payment-intents/webhook/"+other.String(), event, "whsec_other")
					if code != http.StatusOK || processed(t, body) || !strings.Contains(string(body), "not an arena payment") {
						t.Fatalf("%s = %d %s; want 200, not an arena payment", what, code, body)
					}
				}
				ref := "pi_mode_" + uuid.NewString()[:8]
				paid := stripeSessionCompletedWithAmount(pid, ref, total, "eur")
				refused("a paid event", paid)
				refused("an expired event", []byte(fmt.Sprintf(`{"id":"evt_x","type":"checkout.session.expired","data":{"object":{"id":%q,"object":"checkout.session","status":"expired","payment_status":"unpaid"}}}`, pid)))
				if m := moneyFootprintOf(t, ctx, pool, csID, pid); m.IntentState != "created" || m.IssueJobs != 0 || countPaymentIntentEvents(t, ctx, pool, pid) != 0 {
					t.Fatalf("the payment moved: %+v", m)
				}
				// A refund that names the charge before the payment is known by
				// it must not park the payment later.
				re := "re_mode_" + uuid.NewString()[:8]
				stub.setRefund(re, "succeeded", int(total), "eur", ref)
				if code, body := postSignedWebhookTo(t, srv, "/v1/payment-intents/webhook/"+other.String(), refundEventBody(re, ref, total), "whsec_other"); code != http.StatusOK || processed(t, body) {
					t.Fatalf("early refund = %d %s", code, body)
				}
				if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), paid, f.webhookSecret); code != http.StatusOK || !processed(t, body) {
					t.Fatalf("own config = %d %s", code, body)
				}
				if m := moneyFootprintOf(t, ctx, pool, csID, pid); m.Order != "paid" || m.IntentState != "succeeded" {
					t.Fatalf("after the own config's event: %+v", m)
				}
				refused("a refund event", refundEventBody(re, ref, total))
				refused("a dispute event", disputeEventBody("dp_"+uuid.NewString()[:8], ref))
				if n := retiredCount(t, pool, `SELECT count(*) FROM refunds WHERE org_id = $1`, f.orgID) +
					retiredCount(t, pool, `SELECT count(*) FROM payment_disputes WHERE org_id = $1`, f.orgID); n != 0 {
					t.Fatalf("%d refunds or disputes were recorded", n)
				}
			})
		}
	}
}

// TestPaymentMode_LegacyRoute: the un-suffixed route verifies with the secret
// of the config in use, which speaks for its own mode only.
func TestPaymentMode_LegacyRoute(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "modeleg")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()
	retiredExec(t, pool, `UPDATE payment_provider_configs SET mode = 'live' WHERE id = $1`, f.configID)
	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	csID, total, pid := startHostedCheckout(t, ctx, srv, f)
	retiredExec(t, pool, retirements["switched off"], f.configID)
	other := modeConfig(t, pool, f.orgID, "test", "sk_x", "whsec_other")
	paid := stripeSessionCompletedWithAmount(pid, "pi_leg_"+uuid.NewString()[:8], total, "eur")
	code, body := postSignedWebhookTo(t, srv, "/v1/payment-intents/webhook", paid, "whsec_other")
	if code != http.StatusOK || processed(t, body) || !strings.Contains(string(body), "not an arena payment") {
		t.Fatalf("test secret, live payment = %d %s", code, body)
	}
	if m := moneyFootprintOf(t, ctx, pool, csID, pid); m.IntentState != "created" {
		t.Fatalf("the payment moved: %+v", m)
	}
	retiredExec(t, pool, retirements["switched off"], other)
	retiredExec(t, pool, `UPDATE payment_provider_configs SET is_active = true WHERE id = $1`, f.configID)
	if code, body := postSignedWebhookTo(t, srv, "/v1/payment-intents/webhook", paid, f.webhookSecret); code != http.StatusOK || !processed(t, body) {
		t.Fatalf("own secret = %d %s", code, body)
	}
}

// TestPaymentMode_UnknownModeOfAnOldPayment: a payment recorded before the
// mode was stored takes it from the reference, else a live config is believed
// and a test one only in an organization that never had a live one.
func TestPaymentMode_UnknownModeOfAnOldPayment(t *testing.T) {
	pool := integrationPool(t)
	for _, tc := range []struct {
		name, prefix, mode string
		otherLive          bool // the organization also had a live config, deleted
		accepted           bool
	}{
		{"cs_live and a test config", "cs_live_", "test", false, false},
		{"cs_test and a live config", "cs_test_", "live", false, false},
		{"cs_test and a test config", "cs_test_", "test", true, true},
		{"no mode, live config", "cs_old_", "live", false, true},
		{"no mode, test config only", "cs_old_", "test", false, true},
		{"no mode, test config beside a deleted live one", "cs_old_", "test", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newHostedOrgFixture(t, ctx, pool, "oldmode")
			defer f.cleanup()
			defer moneyChecksCleanup(pool, f.orgID)()
			srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
			_, total, pid := startHostedCheckout(t, ctx, srv, f)
			retiredExec(t, pool, `UPDATE payment_provider_configs SET mode = $2 WHERE id = $1`, f.configID, tc.mode)
			if tc.otherLive {
				retiredExec(t, pool, retirements["deleted"], modeConfig(t, pool, f.orgID, "live", "sk_x", "whsec_x"))
			}
			ref := tc.prefix + strings.ReplaceAll(uuid.NewString(), "-", "")
			// The columns do not exist on a database without this change.
			retiredExec(t, pool, `UPDATE payment_intents SET provider_payment_id = $2, provider_mode = NULL, provider_config_id = NULL
				WHERE provider_payment_id = $1`, pid, ref)
			code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), stripeSessionCompletedWithAmount(ref, "pi_"+ref, total, "eur"), f.webhookSecret)
			if code != http.StatusOK || processed(t, body) != tc.accepted {
				t.Fatalf("paid event = %d %s; want processed %v", code, body, tc.accepted)
			}
		})
	}
}

// disputeOrg is an organization with a paid order whose charge is pi, on the
// test config that newPay03Order writes.
func disputeOrg(t *testing.T, srv *Server, pi string) (org, configID uuid.UUID) {
	t.Helper()
	ctx, pool := context.Background(), srv.pgxPool
	suffix := uuid.NewString()[:8]
	o, err := gen.New(pool).InsertOrganization(ctx, "Mode "+suffix, "mode-"+suffix, "ES", "ru", 1200)
	if err != nil {
		t.Fatal(err)
	}
	f := newPay03Order(t, pool, o.ID, "stripe")
	t.Cleanup(func() { cleanupDisputes(pool, o.ID) })
	if pi != "" {
		retiredExec(t, pool, `UPDATE payment_intents SET provider_charge_ref = $2 WHERE id = $1`, f.pay, pi)
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM payment_provider_configs WHERE org_id = $1`, o.ID).Scan(&configID); err != nil {
		t.Fatal(err)
	}
	return o.ID, configID
}

// TestDispute_FilesGoOnlyToTheAccountThatHasIt: the config is in use, but its
// key was replaced by one of another account, or by another one of the same
// account after the files were uploaded.
func TestDispute_FilesGoOnlyToTheAccountThatHasIt(t *testing.T) {
	ctx := context.Background()
	pi := "pi_acc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	stub := newStubStripeDisputes(t, pi)
	account := keyGate(t, stub.server.Config.Handler, pi, "sk_test_pay03", "sk_rolled")
	var stray atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/files") && r.Header.Get("Authorization") == "Bearer sk_other" {
			_, _ = fmt.Fprintf(w, `{"id":"file_stray_%d"}`, stray.Add(1))
			return
		}
		target, _ := url.Parse(strings.TrimSuffix(account, "/v1"))
		httputil.NewSingleHostReverseProxy(target).ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	srv, _ := productionIntegrationServerCfg(t, func(c *config.Config) { c.StripeAPIBaseURL = front.URL + "/v1" })
	pool := srv.pgxPool
	org, configID := disputeOrg(t, srv, pi)
	if code, body := postSignedWebhookTo(t, srv, "/v1/payment-intents/webhook/"+configID.String(), stub.event("charge.dispute.created"), "whsec_pay03"); code != http.StatusOK || !processed(t, body) {
		t.Fatalf("dispute event = %d %s", code, body)
	}
	var disputeID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM payment_disputes WHERE org_id = $1`, org).Scan(&disputeID); err != nil {
		t.Fatal(err)
	}
	setKey := func(key string) {
		t.Helper()
		retiredExec(t, pool, `UPDATE payment_provider_configs SET secrets = secrets || jsonb_build_object('api_key', $2::text) WHERE id = $1`, configID, key)
	}
	stored := func() string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, `SELECT provider_file_ids::text FROM payment_dispute_packages WHERE dispute_id = $1 ORDER BY version DESC LIMIT 1`, disputeID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	svc := srv.disputeService()

	setKey("sk_other")
	res, err := svc.Build(ctx, org, disputeID, disputes.Actor{Label: "system"})
	if err != nil {
		t.Fatal(err)
	}
	if stray.Load() != 0 || stored() != "{}" {
		t.Fatalf("%d files went to another account; stored %s", stray.Load(), stored())
	}
	if res.DraftSaved || res.DraftError != "dispute_not_found" {
		t.Fatalf("draft saved %v, error %q; want dispute_not_found", res.DraftSaved, res.DraftError)
	}

	setKey("sk_test_pay03")
	if res, err = svc.Build(ctx, org, disputeID, disputes.Actor{Label: "system"}); err != nil || !res.DraftSaved {
		t.Fatalf("own account: %+v, %v", res, err)
	}
	first := stub.uploads

	// The same files again with another key: uploaded again, not reused.
	setKey("sk_other")
	if _, err = svc.Submit(ctx, org, disputeID, disputes.SubmitInput{}, disputes.Actor{Label: "owner"}); err == nil || !strings.Contains(err.Error(), "dispute.not_found_at_provider") {
		t.Fatalf("submit with another account's key: %v", err)
	}
	setKey("sk_rolled")
	if _, err = svc.Submit(ctx, org, disputeID, disputes.SubmitInput{}, disputes.Actor{Label: "owner"}); err != nil {
		t.Fatal(err)
	}
	if stray.Load() != 0 || stub.uploads != 2*first || stub.submissions != 1 {
		t.Fatalf("stray %d, uploads %d after %d, submissions %d", stray.Load(), stub.uploads, first, stub.submissions)
	}
}

// TestRetiredConfigDeadKey_TemporaryFailureOfTheKeyInUse: the old key is
// refused and the key in use has an outage: the provider delivers again, and
// the event is recorded once the outage is over.
func TestRetiredConfigDeadKey_TemporaryFailureOfTheKeyInUse(t *testing.T) {
	pi := "pi_out_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	stub := newStubStripeDisputes(t, pi)
	account := keyGate(t, stub.server.Config.Handler, pi, "sk_new")
	var status atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code := int(status.Load()); code != http.StatusOK && r.Header.Get("Authorization") == "Bearer sk_new" {
			w.WriteHeader(code)
			_, _ = fmt.Fprint(w, `{"error":{"type":"api_error","message":"try again"}}`)
			return
		}
		target, _ := url.Parse(strings.TrimSuffix(account, "/v1"))
		httputil.NewSingleHostReverseProxy(target).ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	srv, _ := productionIntegrationServerCfg(t, func(c *config.Config) { c.StripeAPIBaseURL = front.URL + "/v1" })
	org, configID := disputeOrg(t, srv, "")
	replaceConfig(t, srv.pgxPool, org, configID, "sk_new", "whsec_new")
	event := stub.event("charge.dispute.created")
	for _, tc := range []struct{ provider, want int }{{503, 500}, {429, 500}, {200, 200}} {
		status.Store(int32(tc.provider)) //nolint:gosec // an HTTP status
		if code, body := postSignedWebhookTo(t, srv, "/v1/payment-intents/webhook/"+configID.String(), event, "whsec_pay03"); code != tc.want {
			t.Fatalf("the key in use answers %d: dispute event = %d %s, want %d", tc.provider, code, body, tc.want)
		}
	}
	if n := retiredCount(t, srv.pgxPool, `SELECT count(*) FROM payment_disputes WHERE org_id = $1`, org); n != 1 {
		t.Fatalf("recorded disputes = %d, want 1", n)
	}
}
