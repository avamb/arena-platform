//go:build integration

// subscription_capture_integration_test.go — the Capture Token branch of the
// payment event path (spec 73 §4.4, stage S2) against a live database.
//
// A Capture Token webhook names a card request, not a payment: it must be
// matched against shop_subscription_card_requests by order_id AND the
// organization of the configuration that verified it, BEFORE any payment
// intent is looked up. The test plants a decoy: a payment intent of the same
// organization whose provider_payment_id equals the card request id. Had the
// intent been looked up first, the event would have been taken for that
// intent's; instead the card is saved and the intent is left untouched.
package hcheckout

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

// captureOrg is one organization with a shop, a plan, one subscription and an
// AllPay test configuration.
type captureOrg struct {
	id     uuid.UUID
	config uuid.UUID
	sub    uuid.UUID
}

func newCaptureOrg(t *testing.T, pool *pgxpool.Pool) captureOrg {
	t.Helper()
	ctx := context.Background()
	q := gen.New(pool)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("fixture %.60q: %v", sql, err)
		}
	}
	org, err := q.InsertOrganization(ctx, "Capture "+suffix, "capture-"+suffix, "IL", "en", 1200)
	if err != nil {
		t.Fatalf("org: %v", err)
	}
	c := captureOrg{id: org.ID}
	t.Cleanup(func() { cleanupCaptureOrg(t, pool, c.id) })
	exec(`INSERT INTO org_module_periods (org_id, module, starts_on, reason) VALUES ($1, 'shop', (now() - interval '1 month')::date, 'capture test')`, c.id)
	exec(`INSERT INTO shop_settings (org_id, currency, country_iso2, enabled, shipping_fee_minor) VALUES ($1, 'ILS', 'IL', true, 1500)`, c.id)
	product := uuid.New()
	exec(`INSERT INTO shop_products (id, org_id, slug, title, status, kind) VALUES ($1, $2, $3, 'Goods', 'active', 'physical')`, product, c.id, "goods-"+suffix)
	var variant uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO shop_variants (product_id, title, price_minor, stock, track_stock) VALUES ($1, 'Default Title', 9000, 10, true) RETURNING id`,
		product).Scan(&variant); err != nil {
		t.Fatal(err)
	}
	plan, err := q.InsertShopSubscriptionPlan(ctx, gen.InsertShopSubscriptionPlanParams{
		OrgID: c.id, Slug: "monthly-" + suffix, Title: "Monthly", State: shopsub.PlanActive, Currency: "ILS",
		Timezone: "Asia/Jerusalem", ShippingFeeMinor: 2000, MaxCycleMinor: 500000, TermsText: "terms",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.InsertShopSubscriptionPlanItem(ctx, plan.ID, variant, 0); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO payment_provider_configs (org_id, provider, mode, secrets, status, is_active)
		VALUES ($1, 'allpay', 'test', '{"merchant_id":"cap","secret_key":"cap"}'::jsonb, 'configured', true) RETURNING id`, c.id).Scan(&c.config); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	res, err := shopsub.Start(ctx, tx, shopsub.StartInput{
		OrgID: c.id, PlanID: plan.ID, IdemKey: "capture-" + suffix, RequestSHA256: shopsub.RequestFingerprint(suffix),
		BuyerName: "Dana Levi", BuyerEmail: "dana-" + suffix + "@example.com", Locale: "en", BoxSize: 3,
		Items: []shopsub.ItemChoice{{VariantID: variant, Qty: 3}}, PaymentMode: shopsub.PaymentToken,
		Address: shopsub.AddressInput{Line1: "Herzl 1", City: "Haifa", Postal: "3100000", Country: "IL"},
		Consent: shopsub.Consent{At: time.Now(), TermsVersion: plan.TermsVersion, TextSHA256: shopsub.RequestFingerprint("consent")},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	c.sub = res.Subscription.ID
	return c
}

func cleanupCaptureOrg(t *testing.T, pool *pgxpool.Pool, org uuid.UUID) {
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	rows, err := tx.Query(ctx, `SELECT id FROM shop_subscriptions WHERE org_id = $1`, org)
	if err != nil {
		return
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if _, err := shopsub.PurgeJournalTx(ctx, tx, id); err != nil {
			t.Logf("purge journal: %v", err)
			return
		}
	}
	subs := `(SELECT id FROM shop_subscriptions WHERE org_id = $1)`
	for _, sql := range []string{
		`DELETE FROM shop_subscription_cards WHERE org_id = $1`,
		`DELETE FROM shop_subscription_card_requests WHERE org_id = $1`,
		`DELETE FROM payment_intent_events WHERE payment_intent_id IN (SELECT id FROM payment_intents WHERE org_id = $1)`,
		`DELETE FROM payment_intents WHERE org_id = $1`,
		`DELETE FROM payment_provider_configs WHERE org_id = $1`,
		`DELETE FROM shop_subscription_starts WHERE org_id = $1`,
		`DELETE FROM shop_subscription_cycles WHERE subscription_id IN ` + subs,
		`DELETE FROM shop_subscription_items WHERE item_set_id IN (SELECT id FROM shop_subscription_item_sets WHERE subscription_id IN ` + subs + `)`,
		`DELETE FROM shop_subscription_item_sets WHERE subscription_id IN ` + subs,
		`DELETE FROM shop_subscription_addresses WHERE subscription_id IN ` + subs,
		`DELETE FROM shop_subscriptions WHERE org_id = $1`,
		`DELETE FROM shop_subscription_plan_items WHERE plan_id IN (SELECT id FROM shop_subscription_plans WHERE org_id = $1)`,
		`DELETE FROM shop_subscription_plans WHERE org_id = $1`,
		`DELETE FROM shop_variants WHERE product_id IN (SELECT id FROM shop_products WHERE org_id = $1)`,
		`DELETE FROM shop_products WHERE org_id = $1`,
		`DELETE FROM shop_settings WHERE org_id = $1`,
		`DELETE FROM org_module_periods WHERE org_id = $1`,
		`DELETE FROM organizations WHERE id = $1`,
	} {
		if _, err := tx.Exec(ctx, sql, org); err != nil {
			t.Logf("capture cleanup %.60q: %v", sql, err)
			return
		}
	}
	_ = tx.Commit(ctx)
}

func TestShopSub_CaptureWebhookBeforeIntentLookup(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	q := gen.New(pool)
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(40 + i)
	}
	vault, err := shopsub.NewCardVault("v1:" + base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := New(q, q, q, q, q, q, q, q, q, q, pool, logger, PricingRules{}, "", "", nil, nil, nil).WithCardVault(vault)

	a := newCaptureOrg(t, pool)
	b := newCaptureOrg(t, pool)
	req, err := q.InsertShopSubscriptionCardRequest(ctx, a.id, a.sub, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// The decoy: an intent of the same organization filed under the request id.
	decoyRef := req.ID.String()
	decoy, err := q.InsertPaymentIntent(ctx, nil, a.id, "allpay", &decoyRef, 1000, "ILS", "created", nil, nil)
	if err != nil {
		t.Fatalf("decoy intent: %v", err)
	}

	const tok = "tok-capture-secret-42"
	event := func() payments.NormalizedEvent {
		raw, _ := json.Marshal(map[string]any{"order_id": req.ID.String(), "status": 1, "amount": 0})
		return payments.NormalizedEvent{Kind: payments.EventCardSaved, Type: "allpay.card.saved", ProviderPaymentID: req.ID.String(),
			Card: &payments.SavedCard{Token: payments.CardToken(tok), Mask: "465901******7049", Brand: "Visa", ExpMMYY: "0829",
				TestMode: true, TestModeKnown: true}, Raw: raw}
	}
	routeOf := func(c captureOrg) WebhookRoute {
		org, cfg := c.id, c.config
		return WebhookRoute{Kind: "config", ExpectedOrgID: &org, ConfigID: &cfg, ForeignEventIsOK: true, ExpectedProvider: "allpay", Provider: "allpay"}
	}
	apply := func(route WebhookRoute) (ApplyResult, error) {
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		res, applyErr := h.ApplyProviderEventTx(ctx, tx, route, event())
		if applyErr == nil && res.Outcome == ApplyProcessed {
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
		}
		return res, applyErr
	}
	cards := func(c captureOrg) int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM shop_subscription_cards WHERE org_id = $1`, c.id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Another organization's configuration cannot attach a card to A's request.
	if res, err := apply(routeOf(b)); err != nil || res.Outcome != ApplyNotOurs {
		t.Fatalf("foreign configuration: %+v %v", res, err)
	}
	if cards(a)+cards(b) != 0 {
		t.Fatal("a card was saved through another organization's configuration")
	}

	// A's own configuration: the card is saved as pending, the request closes.
	res, err := apply(routeOf(a))
	if err != nil || res.Outcome != ApplyProcessed {
		t.Fatalf("own configuration: %+v %v", res, err)
	}
	var state, source, sealed, reqState string
	if err := pool.QueryRow(ctx, `SELECT c.state, c.source, c.token_sealed, r.state FROM shop_subscription_cards c
		JOIN shop_subscription_card_requests r ON r.id::text = c.source_order_ref WHERE c.subscription_id = $1`, a.sub).
		Scan(&state, &source, &sealed, &reqState); err != nil {
		t.Fatalf("card: %v", err)
	}
	if state != shopsub.CardPending || source != shopsub.CardFromCapture || reqState != shopsub.CardRequestCaptured || strings.Contains(sealed, tok) {
		t.Fatalf("card %s/%s request %s sealed %q", state, source, reqState, sealed)
	}
	// The decoy intent was never looked at.
	after, err := q.GetPaymentIntentByID(ctx, decoy.ID)
	if err != nil || after.State != "created" {
		t.Fatalf("decoy intent %s %v", after.State, err)
	}
	var events int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM payment_intent_events WHERE payment_intent_id = $1`, decoy.ID).Scan(&events); err != nil || events != 0 {
		t.Fatalf("decoy events %d %v", events, err)
	}

	// A card saved on a capture page after its time is not attached.
	late, err := q.InsertShopSubscriptionCardRequest(ctx, a.id, a.sub, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	lateEv := event()
	lateEv.ProviderPaymentID = late.ID.String()
	lateTx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	lateRes, lateErr := h.ApplyProviderEventTx(ctx, lateTx, routeOf(a), lateEv)
	_ = lateTx.Rollback(ctx)
	if lateErr != nil || lateRes.Outcome != ApplyIgnored || cards(a) != 1 {
		t.Fatalf("expired request: %+v %v, cards %d", lateRes, lateErr, cards(a))
	}

	// The webhook path replays the same delivery: acknowledged, nothing new.
	ev := event()
	route := routeOf(a)
	route.Event = &ev
	rec := httptest.NewRecorder()
	h.processPaymentWebhook(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/payment-intents/webhook/x", strings.NewReader(string(ev.Raw))), ev.Raw, route)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"processed":false`) {
		t.Fatalf("replayed webhook %d %s", rec.Code, rec.Body.String())
	}
	if cards(a) != 1 {
		t.Fatalf("cards after replay %d", cards(a))
	}
	var leaks int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM shop_subscription_events WHERE subscription_id = $1 AND data::text LIKE '%' || $2 || '%'`,
		a.sub, tok).Scan(&leaks); err != nil || leaks != 0 {
		t.Fatalf("token in the journal: %d %v", leaks, err)
	}
}
