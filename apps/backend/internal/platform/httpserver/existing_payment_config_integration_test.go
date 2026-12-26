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
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hfeed"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

// configChange is what happened to the configurations after a payment.
type configChange struct {
	name string
	// apply gets the payment's configuration and a function that adds an
	// active configuration of ANOTHER merchant account.
	apply func(t *testing.T, pool *pgxpool.Pool, pay, own uuid.UUID, other func(mode string))
	// refused: no account is asked, the refund waits for a person.
	refused bool
	// stripeOnly: only a Stripe reference names the mode of an old payment.
	stripeOnly bool
}

func configChanges() []configChange {
	return []configChange{
		{name: "unchanged", apply: func(*testing.T, *pgxpool.Pool, uuid.UUID, uuid.UUID, func(string)) {}},
		{name: "another account instead", apply: func(t *testing.T, pool *pgxpool.Pool, _, own uuid.UUID, other func(string)) {
			retiredExec(t, pool, retirements["deleted"], own)
			other("test")
		}},
		{name: "switched off", apply: func(t *testing.T, pool *pgxpool.Pool, _, own uuid.UUID, _ func(string)) {
			retiredExec(t, pool, retirements["switched off"], own)
		}},
		{name: "deleted", apply: func(t *testing.T, pool *pgxpool.Pool, _, own uuid.UUID, _ func(string)) {
			retiredExec(t, pool, retirements["deleted"], own)
		}},
		{name: "went live", apply: func(_ *testing.T, _ *pgxpool.Pool, _, _ uuid.UUID, other func(string)) { other("live") }},
		{name: "old payment", apply: func(t *testing.T, pool *pgxpool.Pool, pay, _ uuid.UUID, _ func(string)) {
			retiredExec(t, pool, `UPDATE payment_intents SET provider_config_id = NULL, provider_mode = NULL WHERE id = $1`, pay)
		}},
		{name: "old test payment, went live", stripeOnly: true, apply: func(t *testing.T, pool *pgxpool.Pool, pay, _ uuid.UUID, other func(string)) {
			retiredExec(t, pool, `UPDATE payment_intents SET provider_config_id = NULL, provider_mode = NULL WHERE id = $1`, pay)
			other("live")
		}},
		{name: "without keys", refused: true, apply: func(t *testing.T, pool *pgxpool.Pool, _, own uuid.UUID, other func(string)) {
			retiredExec(t, pool, `UPDATE payment_provider_configs SET secrets = '{}', deleted_at = now() WHERE id = $1`, own)
			other("test")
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
			tc.apply(t, e.pool, s.pay, e.f.configID, func(mode string) {
				e.exec(t, `INSERT INTO payment_provider_configs (org_id, provider, mode, secrets, status, is_active)
					SELECT org_id, provider, $2, (SELECT jsonb_object_agg(k, CASE k WHEN 'merchant_id' THEN $3 ELSE 'exc-key' END)
					       FROM unnest(ARRAY['merchant_id', 'secret_key']) k), 'configured', true
					  FROM payment_provider_configs WHERE id = $1`, e.f.configID, mode, otherLogin)
			})
			calls := func() int { e.stub.mu.Lock(); defer e.stub.mu.Unlock(); return e.stub.refundCalls }
			before := calls()

			lk, err := testPaymentRecoverer(e.pool, e.srv, e.stub).Provider.LookupHostedPayment(t.Context(), e.f.orgID, "allpay", s.cs.String())
			if tc.refused {
				if err == nil {
					t.Errorf("lookup = %+v; want a refusal", lk)
				}
			} else if err != nil || lk.Result.State != payments.HostedPaymentSettled || lk.ConfigID != e.f.configID {
				t.Errorf("lookup = %+v %v; want the paid answer of the payment's own account", lk, err)
			}

			link, err := NewSubscriptionTokenModules(gen.New(e.pool), e.srv.cfg).IssuedLinkModule(t.Context(), e.f.orgID, s.pay)
			if tc.refused != errors.Is(err, shopsub.ErrNoTokenModule) || (!tc.refused && (err != nil || link.ConfigID != e.f.configID)) {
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
			if tc.refused {
				if state != "manual_review" || code != hcheckout.ErrCodeProviderMissingFields || calls() != before {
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
			srv := buildHostedCheckoutServer(t, pool, keyGate(t, stub.server.Config.Handler, "", ownKey))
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
			for _, p := range []uuid.UUID{secondPay, pay} { // the last call adds nothing twice
				own := p == pay
				tc.apply(t, pool, p, f.configID, func(mode string) {
					if own {
						retiredExec(t, pool, `INSERT INTO payment_provider_configs (org_id, provider, mode, secrets, status, is_active)
							VALUES ($1, 'stripe', $2, '{"api_key":"sk_other","webhook_secret":"whsec_other"}', 'configured', true)`, f.orgID, mode)
					}
				})
			}

			// The buyer pays the first page: arena closes the second one.
			if tc.refused { // its notices cannot be verified any more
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
				if err := closePage(); (err != nil) != tc.refused || (!tc.refused && len(stub.expired()) != n+1) {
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
			if tc.refused {
				if state != "manual_review" || code != hcheckout.ErrCodeProviderMissingFields || len(asked) != 0 {
					t.Errorf("refund = %s %s, keys asked %v; want a refusal that asks nobody", state, code, asked)
				}
			} else if state != "succeeded" || !slices.Equal(asked, []string{"Bearer " + ownKey}) {
				t.Errorf("refund = %s %s, keys asked %v; want one refund in the payment's own account (checkout %s)", state, code, asked, csID)
			}
		})
	}
}
