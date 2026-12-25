//go:build integration

package httpserver

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hfeed"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

// Every way to start a payment names on it the very configuration the sale
// selection returned, and starts nothing when that selection refuses. The
// other ways (shop order, top-up, restored page, subscription link) write the
// configuration the hosted start reports; requireConfigRecorded watches them.
func TestSaleConfig_EveryNewPaymentNamesTheSelectedConfig(t *testing.T) {
	stub := newStubStripe(t)
	srv, staff := staffSaleServerCfg(t, stub.baseURL(), func(c *config.Config) {
		c.StripeElementsEnabled = true
		c.APIPublicURL = embeddedAPIBase
	})
	pool, ctx := srv.pgxPool, t.Context()
	q := gen.New(pool)
	errStop := errors.New("stop before the provider")

	ways := map[string]func(t *testing.T, f *hostedOrgFixture) (status int, ref *gen.PaymentConfigRef){
		"hosted page": func(t *testing.T, f *hostedOrgFixture) (int, *gen.PaymentConfigRef) {
			code, _ := f.startCheckout(t, srv, hostedTicketsBaseURL+"/x")
			return code, nil
		},
		"embedded form": func(t *testing.T, f *hostedOrgFixture) (int, *gen.PaymentConfigRef) {
			code, _ := postPrepare(t, srv, f, map[string]any{"prepare": nil, "consent": map[string]any{"accepted": true},
				"buyer": map[string]any{"email": f.buyerMail, "name": "Ref Buyer", "phone": f.buyerPhone}}, "")
			return code, nil
		},
		"prepared order": func(t *testing.T, f *hostedOrgFixture) (int, *gen.PaymentConfigRef) {
			code, _ := postPrepare(t, srv, f, nil, "")
			return code, nil
		},
		"staff intent": func(_ *testing.T, f *hostedOrgFixture) (int, *gen.PaymentConfigRef) {
			code, _ := staff(http.MethodPost, "/v1/payment-intents", `{"org_id":"`+f.orgID.String()+`","provider":"stripe","amount":100,"currency":"EUR"}`)
			return code, nil
		},
		// The attempt recorded before the provider is asked (AllPay, shop,
		// top-up, restored page and subscription link go this way).
		"recorded attempt": func(t *testing.T, f *hostedOrgFixture) (int, *gen.PaymentConfigRef) {
			var got *gen.PaymentConfigRef
			_, err := hfeed.NewStripePaymentStarter(q, q, stub.baseURL()).WithFlitt("", embeddedAPIBase).StartHostedCheckout(ctx, hfeed.HostedCheckoutRequest{
				OrgID: f.orgID, ChannelID: f.channelID, CheckoutSessionID: uuid.New(), CheckoutToken: "t", Amount: 100, Currency: "ILS",
				ProductName: "x", ReturnURL: hostedTicketsBaseURL,
				RecordAttempt: func(_ context.Context, a hfeed.PaymentAttempt) error { got = &a.Config; return errStop },
			})
			if got == nil && err != nil {
				t.Logf("the hosted start refused: %v", err)
				return http.StatusUnprocessableEntity, nil
			}
			return http.StatusCreated, got
		},
		"subscription charge": func(t *testing.T, f *hostedOrgFixture) (int, *gen.PaymentConfigRef) {
			m, err := NewSubscriptionTokenModules(q, srv.cfg).CurrentTokenModule(ctx, f.orgID)
			if errors.Is(err, shopsub.ErrNoTokenModule) {
				return http.StatusUnprocessableEntity, nil
			}
			if err != nil {
				t.Fatal(err)
			}
			mode := "test"
			if m.Live {
				mode = "live"
			}
			return http.StatusCreated, &gen.PaymentConfigRef{ID: m.ConfigID, Mode: mode}
		},
	}
	for name, start := range ways {
		t.Run(name, func(t *testing.T) {
			f, _ := embeddedFixture(t, ctx, pool, "cfgref")
			t.Cleanup(f.cleanup)
			addPlaces(t, ctx, f, 20)
			provider := "stripe"
			secrets := `{"api_key":"sk_live_x","webhook_secret":"whsec_live","publishable_key":"pk_live_x"}`
			if name == "recorded attempt" || name == "subscription charge" {
				provider = "allpay"
				secrets = `{"merchant_id":"live-login","secret_key":"live-key"}`
				mustExec(t, ctx, pool, `UPDATE payment_provider_configs SET provider = 'allpay', secrets = '{"merchant_id":"test-login","secret_key":"test-key"}' WHERE id = $1`, f.configID)
				mustExec(t, ctx, pool, `UPDATE sales_channels SET provider = 'allpay' WHERE id = $1`, f.channelID)
			}
			check := func(what string) {
				t.Helper()
				want, cfgErr := hcheckout.ResolveSaleProviderConfig(ctx, q, f.orgID, provider)
				var before int
				_ = pool.QueryRow(ctx, `SELECT count(*) FROM payment_intents WHERE org_id = $1`, f.orgID).Scan(&before)
				code, ref := start(t, f)
				if cfgErr != nil {
					var after int
					_ = pool.QueryRow(ctx, `SELECT count(*) FROM payment_intents WHERE org_id = $1`, f.orgID).Scan(&after)
					if code < 400 || code >= 500 || ref != nil || after != before {
						t.Fatalf("%s: %d, payments %d -> %d; want a refusal and nothing started", what, code, before, after)
					}
					return
				}
				if code != http.StatusCreated {
					t.Fatalf("%s: start = %d", what, code)
				}
				if ref == nil {
					var id uuid.UUID
					var mode string
					if err := pool.QueryRow(ctx, `SELECT provider_config_id, provider_mode FROM payment_intents
						WHERE org_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`, f.orgID).Scan(&id, &mode); err != nil {
						t.Fatalf("%s: the payment names no configuration: %v", what, err)
					}
					ref = &gen.PaymentConfigRef{ID: id, Mode: mode}
				}
				if *ref != want.Ref() {
					t.Fatalf("%s: the payment names %+v, the sale selection returned %+v", what, *ref, want.Ref())
				}
			}
			check("only a test configuration")
			var live uuid.UUID
			if err := pool.QueryRow(ctx, `INSERT INTO payment_provider_configs (org_id, provider, mode, secrets, status, is_active)
				VALUES ($1, $2, 'live', $3::jsonb, 'configured', true) RETURNING id`, f.orgID, provider, secrets).Scan(&live); err != nil {
				t.Fatal(err)
			}
			if want, _ := hcheckout.ResolveSaleProviderConfig(ctx, q, f.orgID, provider); want.ID != live {
				t.Fatal("the live configuration is not the selected one")
			}
			check("test and live")
			mustExec(t, ctx, pool, `UPDATE payment_provider_configs SET is_active = false WHERE id = $1`, live)
			check("the live one switched off")
		})
	}
}

// The hosted page that replaces an embedded form names its own configuration.
func TestSaleConfig_HostedFallbackNamesTheSelectedConfig(t *testing.T) {
	pool, ctx := integrationPool(t), t.Context()
	f, _ := embeddedFixture(t, ctx, pool, "cfgfall")
	t.Cleanup(f.cleanup)
	mustExec(t, ctx, pool, `UPDATE payment_provider_configs SET mode = 'live' WHERE id = $1`, f.configID)
	testID := modeConfig(t, pool, f.orgID, "test", "sk_test_other", "whsec_other")
	srv := buildEmbeddedServer(t, pool, newStubStripe(t).baseURL(), true)
	start := startOne(t, srv, f, []string{"stripe_elements"})
	if code, out := postHostedFallback(t, srv, start.CheckoutToken); code != http.StatusOK {
		t.Fatalf("/hosted = %d %v", code, out)
	}
	var modes, configs string
	if err := pool.QueryRow(ctx, `SELECT string_agg(DISTINCT provider_mode, ','), string_agg(DISTINCT provider_config_id::text, ',')
		FROM payment_intents WHERE org_id = $1 HAVING count(*) = 2`, f.orgID).Scan(&modes, &configs); err != nil {
		t.Fatal(err)
	}
	if modes != "live" || !strings.EqualFold(configs, f.configID.String()) {
		t.Fatalf("payments name %s %s; want the live %s, never the test %s", modes, configs, f.configID, testID)
	}
}
