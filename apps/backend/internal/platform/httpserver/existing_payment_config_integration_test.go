//go:build integration

// existing_payment_config_integration_test.go — an existing payment is
// refunded, read back and closed through the payment configuration it was
// started with (hcheckout.ResolvePaymentConfig), whatever the organization
// did with its configurations since.
//
// Run with:
//
//	go test -tags integration ./apps/backend/internal/platform/httpserver/ -run 'TestExistingPaymentConfig'
package httpserver

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpayrefundsweep"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/disputes"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hfeed"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

// configChange is what happened to the configurations after a payment.
type configChange struct {
	name string
	// apply gets the payment, its configuration and what can happen to them.
	apply func(t *testing.T, pool *pgxpool.Pool, pay, own uuid.UUID, acc accounts)
	// refused: the money is not asked for anywhere, the refund waits for a
	// person with this failure code.
	refused string
	// again: the new configuration of the same account serves the payment.
	again bool
	// stripeOnly: only a Stripe reference names the mode of an old payment.
	stripeOnly bool
}

// accounts changes what the provider and the organization have.
type accounts struct {
	// other adds an active configuration of ANOTHER merchant account.
	other func(mode string)
	// revoke makes the provider refuse the payment's own key.
	revoke func()
	// again adds an active configuration of the SAME account with a new key.
	again func()
}

func configChanges() []configChange {
	return []configChange{
		{name: "unchanged", apply: func(*testing.T, *pgxpool.Pool, uuid.UUID, uuid.UUID, accounts) {}},
		{name: "another account instead", apply: func(t *testing.T, pool *pgxpool.Pool, _, own uuid.UUID, acc accounts) {
			retiredExec(t, pool, retirements["deleted"], own)
			acc.other("test")
		}},
		{name: "switched off", apply: func(t *testing.T, pool *pgxpool.Pool, _, own uuid.UUID, _ accounts) {
			retiredExec(t, pool, retirements["switched off"], own)
		}},
		{name: "deleted", apply: func(t *testing.T, pool *pgxpool.Pool, _, own uuid.UUID, _ accounts) {
			retiredExec(t, pool, retirements["deleted"], own)
		}},
		{name: "went live", apply: func(_ *testing.T, _ *pgxpool.Pool, _, _ uuid.UUID, acc accounts) { acc.other("live") }},
		// Payments made before migration 0265, all of production today: with one
		// configuration of the provider everything is as it always was.
		{name: "old payment", apply: func(t *testing.T, pool *pgxpool.Pool, pay, _ uuid.UUID, _ accounts) {
			retiredExec(t, pool, `UPDATE payment_intents SET provider_config_id = NULL, provider_mode = NULL WHERE id = $1`, pay)
		}},
		{name: "old test payment, went live", stripeOnly: true, apply: func(t *testing.T, pool *pgxpool.Pool, pay, _ uuid.UUID, acc accounts) {
			retiredExec(t, pool, `UPDATE payment_intents SET provider_config_id = NULL, provider_mode = NULL WHERE id = $1`, pay)
			acc.other("live")
		}},
		{name: "same account again, old key revoked", again: true, apply: func(t *testing.T, pool *pgxpool.Pool, _, own uuid.UUID, acc accounts) {
			retiredExec(t, pool, retirements["deleted"], own)
			acc.revoke()
			acc.again()
		}},
		{name: "same account again, old key removed", again: true, apply: func(t *testing.T, pool *pgxpool.Pool, _, own uuid.UUID, acc accounts) {
			retiredExec(t, pool, `UPDATE payment_provider_configs SET secrets = '{}', deleted_at = now() WHERE id = $1`, own)
			acc.again()
		}},
		{name: "another account, old key revoked", refused: hcheckout.ErrCodeProviderKeyRefused, apply: func(t *testing.T, pool *pgxpool.Pool, _, own uuid.UUID, acc accounts) {
			retiredExec(t, pool, retirements["deleted"], own)
			acc.revoke()
			acc.other("test")
		}},
		{name: "without keys", refused: hcheckout.ErrCodeProviderMissingFields, apply: func(t *testing.T, pool *pgxpool.Pool, _, own uuid.UUID, acc accounts) {
			retiredExec(t, pool, `UPDATE payment_provider_configs SET secrets = '{}', deleted_at = now() WHERE id = $1`, own)
			acc.other("test")
		}},
	}
}

func refundOutcome(t *testing.T, pool *pgxpool.Pool, id string) (state, code string) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), `SELECT state, COALESCE(failure_code, '') FROM refunds WHERE id = $1`, id).Scan(&state, &code); err != nil {
		t.Fatal(err)
	}
	return state, code
}

func TestExistingPaymentConfig_AllPay(t *testing.T) {
	srv := newRBIServer(t)
	for _, tc := range configChanges() {
		if tc.stripeOnly {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			e := srv.env(t)
			s := e.sale(t, false, false)
			e.mustIssue(t, s)
			otherLogin := "exc-" + uuid.NewString()[:8]
			e.stub.account(otherLogin, "exc-key")
			want := e.f.configID
			tc.apply(t, e.pool, s.pay, e.f.configID, accounts{other: func(mode string) {
				e.exec(t, `INSERT INTO payment_provider_configs (org_id, provider, mode, secrets, status, is_active)
					SELECT org_id, provider, $2, (SELECT jsonb_object_agg(k, CASE k WHEN 'merchant_id' THEN $3 ELSE 'exc-key' END)
					       FROM unnest(ARRAY['merchant_id', 'secret_key']) k), 'configured', true
					  FROM payment_provider_configs WHERE id = $1`, e.f.configID, mode, otherLogin)
			}, revoke: func() { e.stub.account(e.f.login, "exc-new-key") }, again: func() {
				e.stub.account(e.f.login, "exc-new-key")
				want = uuid.New()
				e.exec(t, `INSERT INTO payment_provider_configs (id, org_id, provider, mode, secrets, status, is_active)
					SELECT $2, org_id, provider, mode, jsonb_build_object('merchant_id', $3::text, 'secret_key', 'exc-new-key'), 'configured', true
					  FROM payment_provider_configs WHERE id = $1`, e.f.configID, want, e.f.login)
			}})
			calls := func() int { e.stub.mu.Lock(); defer e.stub.mu.Unlock(); return e.stub.refundCalls }
			before := calls()

			lk, err := testPaymentRecoverer(e.pool, e.srv, e.stub).Provider.LookupHostedPayment(t.Context(), e.f.orgID, "allpay", s.cs.String())
			if tc.refused != "" {
				if err == nil {
					t.Errorf("lookup = %+v; want a refusal", lk)
				}
			} else if err != nil || lk.Result.State != payments.HostedPaymentSettled || lk.ConfigID != want {
				t.Errorf("lookup = %+v %v; want the paid answer of the payment's own account", lk, err)
			}

			link, err := NewSubscriptionTokenModules(gen.New(e.pool), e.srv.cfg).IssuedLinkModule(t.Context(), e.f.orgID, s.pay)
			if (tc.refused != "") != errors.Is(err, shopsub.ErrNoTokenModule) || (tc.refused == "" && (err != nil || link.ConfigID != want)) {
				t.Errorf("account that closes the payment's link = %s %v", link.ConfigID, err)
			}

			id, err := e.requestRefund(s, s.paid)
			if err != nil {
				t.Fatal(err)
			}
			if code, out := e.call(http.MethodPost, "/v1/refunds/"+id+"/approve", map[string]any{}); code >= 500 {
				t.Fatalf("approve = %d %v", code, out)
			}
			state, code := refundOutcome(t, e.pool, id)
			back := e.stub.refundsOf(s.cs.String())
			if tc.refused != "" {
				if state != "manual_review" || code != tc.refused || calls() != before {
					t.Errorf("refund = %s %s after %d calls; want a refusal that asks nobody", state, code, calls()-before)
				}
				return
			}
			if state != "succeeded" || calls() != before+1 || len(back) != 1 || back[0] != s.paid {
				t.Errorf("refund = %s %s, AllPay returned %v in %d calls; want one refund of %d", state, code, back, calls()-before, s.paid)
			}
		})
	}
}

func TestExistingPaymentConfig_Stripe(t *testing.T) {
	pool := integrationPool(t)
	for _, tc := range configChanges() {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newHostedOrgFixture(t, ctx, pool, "exc")
			defer f.cleanup()
			defer moneyChecksCleanup(pool, f.orgID)()
			stub := newStubStripe(t)
			ownKey := "sk_test_" + f.orgID.String()[:8]
			var mu sync.Mutex
			var asked []string // API keys a refund was sent with
			stub.refundHandler = func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				re := "re_exc_" + uuid.NewString()[:8]
				mu.Lock()
				defer mu.Unlock()
				asked = append(asked, r.Header.Get("Authorization"))
				if !strings.Contains(string(raw), "amount=") {
					t.Errorf("refund request %q", raw)
				}
				_, _ = fmt.Fprintf(w, `{"id":%q,"object":"refund","status":"succeeded","amount":1,"currency":"eur"}`, re)
			}
			// The stub is the account of ownKey, sk_other is another merchant's.
			good := []string{ownKey}
			srv := buildHostedCheckoutServer(t, pool, keyGate(t, stub.server.Config.Handler, "", good...))
			csID, total, pid := startHostedCheckout(t, ctx, srv, f)
			var pay uuid.UUID
			if err := pool.QueryRow(ctx, `SELECT id FROM payment_intents WHERE provider_payment_id = $1`, pid).Scan(&pay); err != nil {
				t.Fatal(err)
			}
			// A second page of the checkout, still open.
			second := "cs_test_exc" + uuid.NewString()[:8]
			var secondPay uuid.UUID
			if err := pool.QueryRow(ctx, `INSERT INTO payment_intents (checkout_session_id, org_id, provider, provider_payment_id, amount, currency, state,
					hosted_checkout_url, provider_config_id, provider_mode)
				SELECT checkout_session_id, org_id, provider, $2, amount, currency, 'created', 'https://stripe.test/second', provider_config_id, provider_mode
				  FROM payment_intents WHERE id = $1 RETURNING id`, pay, second).Scan(&secondPay); err != nil {
				t.Fatal(err)
			}
			stub.setPage(pid, "paid")
			stub.setPage(second, "open")
			add := func(key, mode string) {
				retiredExec(t, pool, `INSERT INTO payment_provider_configs (org_id, provider, mode, secrets, status, is_active)
					VALUES ($1, 'stripe', $2, jsonb_build_object('api_key', $3::text, 'webhook_secret', 'whsec_other'), 'configured', true)
					ON CONFLICT DO NOTHING`, f.orgID, mode, key)
			}
			for _, p := range []uuid.UUID{secondPay, pay} {
				tc.apply(t, pool, p, f.configID, accounts{
					other:  func(mode string) { add("sk_other", mode) },
					revoke: func() { good[0] = "sk_again" },
					again:  func() { good[0] = "sk_again"; add("sk_again", "test") },
				})
			}
			ownKey = good[0]

			// The buyer pays the first page: arena closes the second one.
			if tc.refused != "" || strings.Contains(tc.name, "removed") { // its notices cannot be verified any more
				retiredExec(t, pool, `UPDATE payment_intents SET state = 'succeeded', succeeded_at = now(), provider_charge_ref = 'pi_exc' WHERE id = $1`, pay)
			} else {
				if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(),
					stripeSessionCompletedWithAmount(pid, "pi_exc_"+pay.String()[:8], total, "eur"), f.webhookSecret); code != http.StatusOK || !processed(t, body) {
					t.Fatalf("paid event = %d %s", code, body)
				}
				if got := stub.expired(); !slices.Contains(got, second) {
					t.Errorf("closed pages %v; want the second page %s", got, second)
				}
			}

			// The other ways to close a page.
			q := gen.New(pool)
			starter := hfeed.NewStripePaymentStarter(q, q, srv.stripeAPIBaseURL)
			modules := hcheckout.NewRefundModuleSource(q, srv.paymentModuleOptions())
			for name, closePage := range map[string]func() error{
				"embedded form": func() error {
					return starter.ExpireEmbeddedCheckout(ctx, f.orgID, f.channelID, "stripe", second)
				},
				"shop order": func() error {
					return shopPageExpirer{modules: modules}.ExpireHostedPage(refunds.WithPayment(ctx, secondPay), f.orgID, "stripe", second)
				},
			} {
				n := len(stub.expired())
				if err := closePage(); (err != nil) != (tc.refused != "") || (tc.refused == "" && len(stub.expired()) != n+1) {
					t.Errorf("%s: %v, %d pages closed", name, err, len(stub.expired())-n)
				}
			}

			id := uuid.New()
			retiredExec(t, pool, `INSERT INTO refunds (id, payment_intent_id, org_id, order_id, amount, currency, reason, state, settlement, provider)
				SELECT $1, p.id, p.org_id, o.id, p.amount, p.currency, 'exc', 'provider_pending', 'provider', 'stripe'
				  FROM payment_intents p JOIN orders o ON o.checkout_session_id = p.checkout_session_id WHERE p.id = $2`, id, pay)
			if _, err := srv.refundEngine().Drive(ctx, id); err != nil {
				t.Fatal(err)
			}
			state, code := refundOutcome(t, pool, id.String())
			if tc.refused != "" {
				if state != "manual_review" || code != tc.refused || len(asked) != 0 {
					t.Errorf("refund = %s %s, keys asked %v; want a refusal that asks nobody", state, code, asked)
				}
				if reason := refundReason(t, pool, id); !strings.Contains(reason, f.configID.String()) || !strings.Contains(reason, "dashboard") {
					t.Errorf("reason %q; want the config and the way out", reason)
				}
			} else if state != "succeeded" || !slices.Equal(asked, []string{"Bearer " + ownKey}) {
				t.Errorf("refund = %s %s, keys asked %v; want one refund in the payment's own account (checkout %s)", state, code, asked, csID)
			}
		})
	}
}

func refundReason(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) (reason string) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), `SELECT COALESCE(failure_reason, '') FROM refunds WHERE id = $1`, id).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	return reason
}

// The first refund call has no answer and may have returned the money. It is
// repeated on the same key with the same idempotency key. Through a new key of
// the account only AllPay is asked again: its own books are read first, Stripe
// has only the idempotency key.
func TestExistingPaymentConfig_RetryAfterNoAnswer(t *testing.T) {
	pool := integrationPool(t)
	for _, tc := range []struct {
		name, page string
		fail       int  // refund calls that end without an answer
		rotate     bool // the account is set up again before the retry
		state      string
		calls      int
	}{
		{"the same key", "paid", 1, false, "succeeded", 2},
		{"a new key", "paid", 1, true, "manual_review", 1},
		{"no answer to the check only", "down", 0, true, "succeeded", 1},
		{"a proxy refuses the check", "proxy", 0, true, "succeeded", 1},
	} {
		t.Run("stripe, "+tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newHostedOrgFixture(t, ctx, pool, "excr")
			defer f.cleanup()
			defer moneyChecksCleanup(pool, f.orgID)()
			stub := newStubStripe(t)
			var keys []string // idempotency keys
			fail := tc.fail
			stub.refundHandler = func(w http.ResponseWriter, r *http.Request) {
				keys = append(keys, r.Header.Get("Idempotency-Key"))
				if fail > 0 {
					fail--
					w.WriteHeader(http.StatusGatewayTimeout)
					return
				}
				_, _ = fmt.Fprint(w, `{"id":"re_exc_`+uuid.NewString()[:8]+`","object":"refund","status":"succeeded","amount":1,"currency":"eur"}`)
			}
			good := []string{"sk_test_" + f.orgID.String()[:8]}
			gate, err := url.Parse(strings.TrimSuffix(keyGate(t, stub.server.Config.Handler, "", good...), "/v1"))
			if err != nil {
				t.Fatal(err)
			}
			var blocked atomic.Bool
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if blocked.Load() {
					w.WriteHeader(http.StatusForbidden)
					_, _ = fmt.Fprint(w, "<html><body>403 Forbidden</body></html>")
					return
				}
				httputil.NewSingleHostReverseProxy(gate).ServeHTTP(w, r)
			}))
			t.Cleanup(front.Close)
			srv := buildHostedCheckoutServer(t, pool, front.URL+"/v1")
			_, total, pid := startHostedCheckout(t, ctx, srv, f)
			if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(),
				stripeSessionCompletedWithAmount(pid, "pi_excr_"+uuid.NewString()[:8], total, "eur"), f.webhookSecret); code != http.StatusOK || !processed(t, body) {
				t.Fatalf("paid event = %d %s", code, body)
			}
			rotate := func() {
				replaceConfig(t, pool, f.orgID, f.configID, "sk_again", "whsec_again")
				good[0] = "sk_again"
			}
			if tc.page == "proxy" {
				blocked.Store(true)
			} else {
				stub.setPage(pid, tc.page)
			}
			if tc.page != "paid" {
				rotate()
			}
			id := uuid.New()
			retiredExec(t, pool, `INSERT INTO refunds (id, payment_intent_id, org_id, order_id, amount, currency, reason, state, settlement, provider)
				SELECT $1, p.id, p.org_id, o.id, p.amount, p.currency, 'exc', 'provider_pending', 'provider', 'stripe'
				  FROM payment_intents p JOIN orders o ON o.checkout_session_id = p.checkout_session_id WHERE p.provider_payment_id = $2`, id, pid)
			if _, err := srv.refundEngine().Drive(ctx, id); err != nil {
				t.Fatal(err)
			}
			retiredExec(t, pool, `UPDATE refunds SET provider_attempted_at = provider_attempted_at - interval '10 minutes' WHERE id = $1`, id)
			if st, _ := refundOutcome(t, pool, id.String()); st != "provider_pending" || len(keys) != tc.fail {
				t.Fatalf("first attempt = %s after %d calls; want it to wait", st, len(keys))
			}
			if n := retiredCount(t, pool, `SELECT provider_attempts FROM refunds WHERE id = $1`, id); n != tc.fail {
				t.Fatalf("%d attempts used up, want %d", n, tc.fail)
			}
			if tc.rotate && tc.page == "paid" {
				rotate()
			}
			blocked.Store(false)
			stub.setPage(pid, "paid")
			// The sweep goes on by itself.
			if _, err := srv.refundEngine().Sweep(ctx, time.Now().Add(15*time.Minute), &embeddedRecordingNotifier{}); err != nil {
				t.Fatal(err)
			}
			st, _ := refundOutcome(t, pool, id.String())
			if st != tc.state || len(keys) != tc.calls {
				t.Fatalf("retry = %s after %d calls; want %s after %d", st, len(keys), tc.state, tc.calls)
			}
			for _, k := range keys {
				if k != id.String() {
					t.Errorf("idempotency key %q, want the refund's id", k)
				}
			}
		})
	}
	t.Run("allpay, a new key", func(t *testing.T) {
		e := newRBIServer(t).env(t)
		s := e.sale(t, false, false)
		e.mustIssue(t, s)
		id, err := e.requestRefund(s, s.paid)
		if err != nil {
			t.Fatal(err)
		}
		e.stub.set(func(st *stubAllPayServer) { st.loseRefundAnswers = 1 })
		if err := e.approveRefund(id); err != nil {
			t.Fatal(err)
		}
		if st, _ := refundOutcome(t, e.pool, id); st != "provider_pending" {
			t.Fatalf("refund without an answer = %s", st)
		}
		e.exec(t, retirements["deleted"], e.f.configID)
		e.stub.account(e.f.login, "exc-new-key")
		e.exec(t, `INSERT INTO payment_provider_configs (org_id, provider, mode, secrets, status, is_active)
			SELECT org_id, provider, mode, jsonb_build_object('merchant_id', $2::text, 'secret_key', 'exc-new-key'), 'configured', true
			  FROM payment_provider_configs WHERE id = $1`, e.f.configID, e.f.login)
		// AllPay's books are compared once the first call had time to settle.
		e.exec(t, `UPDATE refunds SET provider_attempted_at = now() - interval '10 minutes', first_attempted_at = now() - interval '10 minutes' WHERE id = $1`, id)
		e.refundSweep(t)
		if st, code := refundOutcome(t, e.pool, id); st != "succeeded" || len(e.stub.refundsOf(s.cs.String())) != 1 {
			t.Fatalf("retry = %s %s, AllPay returned %v; want the one refund found", st, code, e.stub.refundsOf(s.cs.String()))
		}
	})
}

// The sweep reads an accepted refund back through the account set up again.
func TestExistingPaymentConfig_StatusSweep(t *testing.T) {
	pool, ctx := integrationPool(t), t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "excs")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()
	stub := newStubStripe(t)
	good := []string{"sk_test_" + f.orgID.String()[:8]}
	srv := buildHostedCheckoutServer(t, pool, keyGate(t, stub.server.Config.Handler, "", good...))
	_, total, pid := startHostedCheckout(t, ctx, srv, f)
	if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(),
		stripeSessionCompletedWithAmount(pid, "pi_excs_"+uuid.NewString()[:8], total, "eur"), f.webhookSecret); code != http.StatusOK || !processed(t, body) {
		t.Fatalf("paid event = %d %s", code, body)
	}
	id, re := uuid.New(), "re_excs_"+uuid.NewString()[:8]
	retiredExec(t, pool, `INSERT INTO refunds (id, payment_intent_id, org_id, order_id, amount, currency, reason, state, settlement, provider,
			provider_refund_id, provider_attempts, provider_attempted_at, approved_at, updated_at)
		SELECT $1, p.id, p.org_id, o.id, p.amount, p.currency, 'exc', 'provider_pending', 'provider', 'stripe', $3, 1, now() - interval '1 hour', now() - interval '1 hour', now() - interval '1 hour'
		  FROM payment_intents p JOIN orders o ON o.checkout_session_id = p.checkout_session_id WHERE p.provider_payment_id = $2`, id, pid, re)
	stub.setPage(pid, "paid")
	stub.setRefund(re, "succeeded", int(total), "eur", "pi_excs")
	replaceConfig(t, pool, f.orgID, f.configID, "sk_again", "whsec_again")
	good[0] = "sk_again"
	if _, err := srv.refundEngine().Sweep(ctx, time.Now().Add(5*time.Minute), &embeddedRecordingNotifier{}); err != nil {
		t.Fatal(err)
	}
	if st, code := refundOutcome(t, pool, id.String()); st != "succeeded" || stub.refundReadKey(re) != "sk_again" {
		t.Fatalf("refund = %s %s, read with %q", st, code, stub.refundReadKey(re))
	}
}

// Two payments of one organization in two AllPay accounts: one pass of the
// dashboard sweep reads each in its own.
func TestExistingPaymentConfig_AllPaySweepOfTwoAccounts(t *testing.T) {
	srv := newRBIServer(t)
	e := srv.env(t)
	first := e.sale(t, false, false)
	e.mustIssue(t, first)
	e.exec(t, retirements["deleted"], e.f.configID)
	login := "exc-" + uuid.NewString()[:8]
	e.stub.account(login, "exc-key")
	second := "exc-" + uuid.NewString()
	e.exec(t, `WITH c AS (INSERT INTO payment_provider_configs (org_id, provider, mode, secrets, status, is_active)
			SELECT org_id, provider, mode, jsonb_build_object('merchant_id', $2::text, 'secret_key', 'exc-key'), 'configured', true
			  FROM payment_provider_configs WHERE id = $1 RETURNING id, org_id, mode)
		INSERT INTO payment_intents (org_id, provider, provider_payment_id, provider_charge_ref, amount, currency, state, provider_config_id, provider_mode)
		SELECT org_id, 'allpay', $3, $3, 5000, 'ILS', 'succeeded', id, mode FROM c`, e.f.configID, login, second)
	e.stub.paidOrder(login, second, 5000, "ILS")
	e.stub.set(func(st *stubAllPayServer) {
		st.ledger[first.cs.String()].refunded, st.ledger[second].refunded = first.paid, 5000
	})
	if _, _, err := allpayrefundsweep.New(allpayrefundsweep.Options{
		Store: allpayrefundsweep.NewPGStore(e.pool), Engine: e.srv.refundEngine(),
		Modules: hcheckout.NewRefundModuleSource(gen.New(e.pool), payments.Options{AllPayAPIBaseURL: e.stub.baseURL()}),
		Apply:   e.srv.checkoutHandler().DashboardApply(),
	}).Run(t.Context(), uuid.Nil); err != nil {
		t.Fatal(err)
	}
	if n := e.n(t, `SELECT count(DISTINCT payment_intent_id) FROM refunds WHERE org_id = $1 AND state = 'succeeded'`, e.f.orgID); n != 2 {
		t.Fatalf("refunds of %d payments were recorded, want both", n)
	}
}

// A dispute recorded without its configuration is answered through the account
// of its payment, set up again or not at all.
func TestExistingPaymentConfig_Dispute(t *testing.T) {
	for key, saved := range map[string]bool{"sk_rolled": true, "sk_other": false} {
		t.Run(key, func(t *testing.T) {
			ref := "pi_excd_" + uuid.NewString()[:8]
			stub := newStubStripeDisputes(t, ref)
			srv, _ := productionIntegrationServerCfg(t, func(c *config.Config) {
				c.StripeAPIBaseURL = keyGate(t, stub.server.Config.Handler, ref, "sk_rolled")
			})
			pool := srv.pgxPool
			org, own := disputeOrg(t, srv, ref)
			retiredExec(t, pool, `UPDATE payment_intents SET provider_config_id = $2, provider_mode = 'test', provider_payment_id = 'cs_test_' || id WHERE org_id = $1`, org, own)
			retiredExec(t, pool, `UPDATE payment_provider_configs SET mode = 'test' WHERE id = $1`, own)
			replaceConfig(t, pool, org, own, key, "whsec_new")
			var id uuid.UUID
			if err := pool.QueryRow(t.Context(), `INSERT INTO payment_disputes (org_id, provider, provider_dispute_id, channel, payment_intent_id, amount_minor, currency, state)
				SELECT org_id, 'stripe', $2, 'api', id, amount, currency, 'needs_response' FROM payment_intents WHERE org_id = $1 RETURNING id`, org, stub.disputeID).Scan(&id); err != nil {
				t.Fatal(err)
			}
			res, err := srv.disputeService().Build(t.Context(), org, id, disputes.Actor{Label: "system"})
			if saved && (err != nil || !res.DraftSaved) || !saved && (res.DraftSaved || stub.uploads != 0) {
				t.Fatalf("draft = %+v %v, %d uploads; want saved %v", res, err, stub.uploads, saved)
			}
		})
	}
}
