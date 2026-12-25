//go:build integration

package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

// staffSaleServer is a server that both sells through the stub Stripe and
// knows staff sign-ins; the returned function sends a request with the
// bearer token of a platform superadmin.
func staffSaleServer(t *testing.T, stripeBase string) (*Server, func(method, path, body string) (int, map[string]any)) {
	t.Helper()
	return staffSaleServerCfg(t, stripeBase, func(*config.Config) {})
}

func staffSaleServerCfg(t *testing.T, stripeBase string, more func(*config.Config)) (*Server, func(method, path, body string) (int, map[string]any)) {
	t.Helper()
	srv, secret := productionIntegrationServerCfg(t, func(c *config.Config) {
		c.StripeAPIBaseURL = stripeBase
		c.CORSAllowedOrigins = []string{hostedTicketsBaseURL}
		c.PublicTicketsBaseURL = hostedTicketsBaseURL
		c.WidgetPaymentWindowSeconds = 1860
		c.WidgetPaymentGraceSeconds = 120
		more(c)
	})
	ctx := context.Background()
	u, err := gen.New(srv.pgxPool).InsertUser(ctx, "sale-staff-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatalf("InsertUser: %v", err)
	}
	if _, err := srv.pgxPool.Exec(ctx, `INSERT INTO user_roles (user_id, role_id, org_id)
		SELECT $1, id, NULL FROM roles WHERE name = 'platform_superadmin' AND org_id IS NULL`, u.ID); err != nil {
		t.Fatalf("grant role: %v", err)
	}
	pool := srv.pgxPool
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM user_roles WHERE user_id = $1`, u.ID) })
	tok, _, err := auth.IssueJWT(secret, u.ID, nil, nil, "arena-api", "arena-api", time.Hour)
	if err != nil {
		t.Fatalf("IssueJWT: %v", err)
	}
	return srv, func(method, path, body string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Admin-Reason", "integration test")
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		out := map[string]any{}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
}

func addLiveStripeConfig(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org uuid.UUID, status string, active bool) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO payment_provider_configs (org_id, provider, mode, secrets, status, is_active)
		VALUES ($1, 'stripe', 'live', '{"api_key":"sk_live_x","webhook_secret":"whsec_live"}', $2, $3) RETURNING id`,
		org, status, active).Scan(&id); err != nil {
		t.Fatalf("insert live config: %v", err)
	}
	return id
}

// A live configuration in any state keeps the test configuration out of new
// sales; payments that already exist are still served through it.
func TestSaleConfig_TestConfigNeverReplacesALiveOne(t *testing.T) {
	stub := newStubStripe(t)
	srv, staff := staffSaleServer(t, stub.baseURL())
	pool, ctx := srv.pgxPool, t.Context()

	for _, tc := range []struct {
		name, status, kyb, code string
		active                  bool
	}{
		{"switched off", "configured", "verified", hcheckout.ErrCodeProviderInactive, false},
		{"incomplete", "missing_required_fields", "verified", hcheckout.ErrCodeProviderMissingFields, true},
		{"not verified", "configured", "pending", hcheckout.ErrCodeProviderKYBRequired, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHostedOrgFixture(t, ctx, pool, "salecfg")
			defer f.cleanup()
			if _, err := pool.Exec(ctx, `UPDATE organizations SET kyb_status = $2 WHERE id = $1`, f.orgID, tc.kyb); err != nil {
				t.Fatal(err)
			}
			// Only a test configuration: it sells.
			csID, _, _ := startHostedCheckout(t, ctx, srv, f)

			liveID := addLiveStripeConfig(t, ctx, pool, f.orgID, tc.status, tc.active)
			before, pages := f.footprint(t, ctx), len(stub.sessions)
			code, body := f.startCheckout(t, srv, hostedTicketsBaseURL+"/x")
			if code != http.StatusUnprocessableEntity || !strings.Contains(string(body), "checkout.payment_not_configured") {
				t.Fatalf("start = %d %s; want 422 checkout.payment_not_configured", code, body)
			}
			if len(stub.sessions) != pages {
				t.Fatal("a payment page was opened through the test configuration")
			}
			f.assertNoInventoryTaken(t, ctx, before)

			// Staff paths refuse with the reason of the live configuration.
			code, out := staff(http.MethodPost, "/v1/payment-intents",
				`{"org_id":"`+f.orgID.String()+`","provider":"stripe","amount":100,"currency":"EUR"}`)
			if code != http.StatusUnprocessableEntity || prom0113Code(out) != tc.code {
				t.Fatalf("staff intent = %d %v; want 422 %s", code, out, tc.code)
			}

			// The payment that is already open keeps its configuration.
			code, out = staff(http.MethodPost, "/v1/checkout/"+csID.String()+"/complete",
				`{"payment_intent_id":"x","payment_provider":"stripe"}`)
			if code != http.StatusConflict || prom0113Code(out) != "checkout.payment_not_settled" {
				t.Fatalf("completion without a payment = %d %v; want 409 checkout.payment_not_settled", code, out)
			}
			q := gen.New(pool)
			cfg, cfgErr := hcheckout.ResolveProviderConfig(ctx, q, f.orgID, "stripe")
			if cfgErr != nil || cfg.ID != f.configID {
				t.Fatalf("existing payments resolve to %v (%v); want the test configuration", cfg.ID, cfgErr)
			}

			// A deleted live configuration no longer counts.
			if _, err := pool.Exec(ctx, `UPDATE payment_provider_configs SET deleted_at = now() WHERE id = $1`, liveID); err != nil {
				t.Fatal(err)
			}
			if cfg, cfgErr = hcheckout.ResolveSaleProviderConfig(ctx, q, f.orgID, "stripe"); cfgErr != nil || cfg.ID != f.configID {
				t.Fatalf("after the live configuration is deleted: %v (%v)", cfg.ID, cfgErr)
			}
		})
	}
}
