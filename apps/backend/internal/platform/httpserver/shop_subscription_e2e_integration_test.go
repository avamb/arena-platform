//go:build integration

package httpserver

// shop_subscription_e2e_integration_test.go — the whole life of a shop
// subscription (spec 73, stage S9) through the real router and a live
// database; AllPay is the allpaytest stub behind the real adapter. The
// buyer's steps go through the public routes, the provider's callbacks
// through the per-configuration webhook route, and the worker's steps through
// the same pieces arena-worker wires (shopsub.NewSweeper over
// hcheckout.ApplyProviderEventTx, shopsub.NewCaptureCardHandler), driven for
// THIS subscription only (Sweeper.RunOnceFor): the database is shared with
// other packages' tests, so a whole sweep would act on their rows.
//
// The path: subscribe -> first payment by link -> card saved -> three cycles
// charged on the saved card -> a refusal -> a payment link -> paid with a new
// card -> the new card charged next -> the box changed after the cut-off (the
// cycle inside the notice keeps the old box) -> a month skipped -> cancelled
// -> resumed on the saved card. The letters each step queues are checked.
//
// Run against a FRESH migrated and seeded database (AGENTS.md CI-Integration
// recipe); it creates and removes only its own organization's rows:
//
//	go test -tags integration -run TestShopSubscriptionE2E ./apps/backend/internal/platform/httpserver/

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay/allpaytest"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/observability"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

const e2eShipping = 2000

// subE2E is organization A's shop paid through AllPay (the allpaytest stub)
// with one active monthly plan of two goods, plus the worker's pieces.
type subE2E struct {
	*shopAllPay
	allpay  *allpaytest.Server
	linkKey string
	plan    gen.ShopSubscriptionPlanRow
	v1, v2  uuid.UUID
	price   int64
	sweep   *shopsub.Sweeper
	capture worker.HandlerFunc
	subID   uuid.UUID
}

// e2eNoonZone is a fixed zone in which now is between 12:00 and 13:00, inside
// the plan's charging hours.
func e2eNoonZone(now time.Time) string {
	off := 12 - now.UTC().Hour()
	switch {
	case off == 0:
		return "Etc/GMT"
	case off > 0:
		return fmt.Sprintf("Etc/GMT-%d", off)
	}
	return fmt.Sprintf("Etc/GMT+%d", -off)
}

// e2eChargeEvents is arena-worker's chargeEvents: a charge outcome arena
// learned itself goes through the per-configuration route's state machine.
type e2eChargeEvents struct{ h *hcheckout.Handler }

func (c e2eChargeEvents) ApplyChargeEventTx(ctx context.Context, tx pgx.Tx, orgID, configID uuid.UUID, ev payments.NormalizedEvent) (bool, error) {
	res, err := c.h.ApplyProviderEventTx(ctx, tx, hcheckout.WebhookRoute{
		Kind: observability.RouteKindConfig, ExpectedOrgID: &orgID, ForeignEventIsOK: true,
		ExpectedProvider: shopsub.CardProvider, ConfigID: &configID, Provider: shopsub.CardProvider,
	}, ev)
	if err != nil {
		return false, err
	}
	return res.Outcome == hcheckout.ApplyProcessed, nil
}

func newSubE2E(t *testing.T) *subE2E {
	t.Helper()
	f := &subE2E{shopAllPay: &shopAllPay{shopFixture: newShopFixture(t)}, price: 3000}
	suffix := f.orgA.String()[:8]
	f.login, f.apiKey = "se"+suffix, "allpay_key_e2e_"+suffix
	f.allpay = allpaytest.New(t, f.login, f.apiKey, allpay.Sign)
	f.linkKey = "subscription-e2e-link-key-" + uuid.NewString()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(3*i + 11)
	}
	f.srv, _ = productionIntegrationServerCfg(t, func(c *config.Config) {
		c.PublicTicketsBaseURL = shopTestBase
		c.CORSAllowedOrigins = []string{shopTestBase}
		c.AllPayAPIBaseURL = f.allpay.URL
		c.APIPublicURL = shopAllPayAPIBase
		c.WidgetPaymentWindowSeconds = 1860
		c.WidgetPaymentGraceSeconds = 120
		c.ShopSubscriptionLinkKey = f.linkKey
		c.ShopCardTokenEncKey = "v1:" + base64.StdEncoding.EncodeToString(key)
	})
	secrets, _ := json.Marshal(map[string]string{allpay.SecretMerchantID: f.login, allpay.SecretKey: f.apiKey})
	f.exec(`UPDATE sales_channels SET provider = 'allpay' WHERE id = $1`, f.channelA)
	f.exec(`UPDATE payment_provider_configs SET provider = 'allpay', secrets = $2::jsonb WHERE id = $1`, f.configA, string(secrets))

	_, v1 := f.openShop(int(f.price), 50)
	_, v2 := f.openShop(int(f.price), 50)
	f.v1, f.v2 = uuid.MustParse(v1), uuid.MustParse(v2)
	// Cleanups run last-registered first: the jobs and outbox rows of the
	// subscription's orders, then the subscription rows, then the shop.
	t.Cleanup(func() { cleanupSubPublic(t, f.shopFixture, f.orgA) })
	t.Cleanup(f.cleanupQueues)

	ctx := context.Background()
	plan, err := f.q.InsertShopSubscriptionPlan(ctx, gen.InsertShopSubscriptionPlanParams{
		OrgID: f.orgA, Slug: "e2e-" + suffix, Title: "Monthly box", State: shopsub.PlanActive, Currency: "ILS",
		Timezone: e2eNoonZone(time.Now()), BoxSizes: []int16{3}, ShippingFeeMinor: e2eShipping, MaxCycleMinor: 500000,
		TermsText: "Terms of the monthly box.",
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	f.plan = plan
	for i, v := range []uuid.UUID{f.v1, f.v2} {
		if err := f.q.InsertShopSubscriptionPlanItem(ctx, plan.ID, v, int32(i)); err != nil {
			t.Fatalf("plan item: %v", err)
		}
	}

	// The worker's pieces, wired as cmd/arena-worker wires them.
	pool := f.srv.pgxPool
	q := gen.New(pool)
	shopService := shop.New(pool, slog.Default())
	vault := f.srv.shopCardVault()
	if !vault.Enabled() {
		t.Fatal("the card vault is not configured")
	}
	modules := NewSubscriptionTokenModules(q, f.srv.cfg)
	apply := hcheckout.New(q, q, q, q, nil, nil, nil, nil, nil, nil, pool, slog.Default(), hcheckout.PricingRules{},
		"", "", nil, nil, nil).WithShopPayments(shopService).WithCardVault(vault)
	webhookURL := SubscriptionWebhookURL(f.srv.cfg)
	f.sweep = shopsub.NewSweeper(shopsub.SweepOptions{
		Service: shopsub.NewService(shopsub.Options{DB: pool, Shop: shopService, Vault: vault, Modules: modules,
			Links: f.srv.shopHandler().SubscriptionLinks(), WebhookURL: webhookURL}),
		Modules: modules, Events: e2eChargeEvents{h: apply}, WebhookURL: webhookURL, DeclineAction: allpay.DeclineAction,
	})
	f.capture = shopsub.NewCaptureCardHandler(shopsub.CardJobOptions{DB: pool, Vault: vault, Modules: modules})
	return f
}

// cleanupQueues removes the worker jobs and outbox events the organization's
// orders, payments and subscriptions queued (none of them has a foreign key).
func (f *subE2E) cleanupQueues() {
	ctx := context.Background()
	orders := `(SELECT id::text FROM shop_orders WHERE org_id = $1)`
	for _, sql := range []string{
		`DELETE FROM worker_jobs WHERE payload->>'org_id' = $1::text
		   OR payload->>'order_id' IN ` + orders + `
		   OR payload->>'payment_intent_id' IN (SELECT id::text FROM payment_intents WHERE org_id = $1)
		   OR payload->>'subscription_id' IN (SELECT id::text FROM shop_subscriptions WHERE org_id = $1)`,
		`DELETE FROM outbox_events WHERE aggregate_id IN ` + orders + `
		   OR aggregate_id IN (SELECT id::text FROM shop_subscriptions WHERE org_id = $1)`,
		`DELETE FROM sales_notification_deliveries WHERE key IN (
		   SELECT 'shop_paid:' || id::text FROM shop_orders WHERE org_id = $1
		   UNION ALL SELECT 'shop_review:' || id::text FROM shop_orders WHERE org_id = $1)`,
	} {
		if _, err := f.pool.Exec(ctx, sql, f.orgA); err != nil {
			f.t.Logf("e2e cleanup %.60q: %v", sql, err)
		}
	}
}

// call sends one request through the real router from a fresh address.
func (f *subE2E) call(method, path, body string, headers map[string]string) (int, map[string]any) {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.RemoteAddr = fmt.Sprintf("10.88.%d.%d:4000", time.Now().UnixNano()%250, 1+time.Now().UnixNano()%250)
	rec := httptest.NewRecorder()
	f.srv.router.ServeHTTP(rec, req)
	raw, _ := io.ReadAll(rec.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	if len(out) == 0 && len(raw) > 0 {
		out["_raw"] = string(raw)
	}
	return rec.Code, out
}

func (f *subE2E) sub() gen.ShopSubscriptionRow {
	f.t.Helper()
	s, err := f.q.GetShopSubscription(context.Background(), f.subID, f.orgA)
	if err != nil {
		f.t.Fatalf("subscription: %v", err)
	}
	return s
}

func (f *subE2E) link() map[string]string {
	s := f.sub()
	return linkHeader(shopsub.NewLinkSigner(f.linkKey).Value(s.ID, s.LinkEpoch))
}

func (f *subE2E) cycle(id uuid.UUID) gen.ShopSubscriptionCycleRow {
	f.t.Helper()
	c, err := f.q.GetShopSubscriptionCycle(context.Background(), id, f.subID)
	if err != nil {
		f.t.Fatalf("cycle: %v", err)
	}
	return c
}

// e2eCharge is one attempt with its payment.
type e2eCharge struct {
	ID, Cycle, Intent, Order uuid.UUID
	Kind, State, ProviderRef string
	Amount                   int64
}

// latestCharge is the subscription's newest attempt.
func (f *subE2E) latestCharge() e2eCharge {
	f.t.Helper()
	var c e2eCharge
	var ref *string
	if err := f.pool.QueryRow(context.Background(), `SELECT c.id, c.cycle_id, c.payment_intent_id, c.shop_order_id, c.kind, c.state,
			pi.provider_payment_id, pi.amount
		FROM shop_subscription_charges c
		JOIN shop_subscription_cycles cy ON cy.id = c.cycle_id
		JOIN payment_intents pi ON pi.id = c.payment_intent_id
		WHERE cy.subscription_id = $1
		ORDER BY c.created_at DESC, c.attempt_no DESC LIMIT 1`, f.subID).
		Scan(&c.ID, &c.Cycle, &c.Intent, &c.Order, &c.Kind, &c.State, &ref, &c.Amount); err != nil {
		f.t.Fatalf("latest attempt: %v", err)
	}
	if ref != nil {
		c.ProviderRef = *ref
	}
	return c
}

func (f *subE2E) chargeState(id uuid.UUID) string {
	f.t.Helper()
	var s string
	if err := f.pool.QueryRow(context.Background(), `SELECT state FROM shop_subscription_charges WHERE id = $1`, id).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *subE2E) orderStatus(id uuid.UUID) string {
	f.t.Helper()
	o, err := f.q.GetShopOrder(context.Background(), id, f.orgA)
	if err != nil {
		f.t.Fatal(err)
	}
	return o.Status
}

// runSweep is one run of the cycle sweep for this subscription only; any
// failed row fails the test.
func (f *subE2E) runSweep() {
	f.t.Helper()
	st, err := f.sweep.RunOnceFor(context.Background(), f.subID)
	if err != nil || st.Failed != 0 {
		f.t.Fatalf("sweep: %+v %v", st, err)
	}
}

// paidStatus queues AllPay's "paid" answer to the next read-back of ref.
func (f *subE2E) paidStatus(ref string, amount int64) {
	f.allpay.Enqueue("paymentstatus", allpaytest.Status(ref, 1, allpay.MinorToMajor(amount), allpaytest.StatusOptions{TestMode: "1"}))
}

// payLink is the buyer paying a link attempt's page: AllPay's signed callback
// on the organization's per-configuration route, confirmed by the read-back.
func (f *subE2E) payLink(c e2eCharge) {
	f.t.Helper()
	if c.Kind != shopsub.ChargeLink || c.ProviderRef == "" {
		f.t.Fatalf("not a link attempt with a page: %+v", c)
	}
	f.paidStatus(c.ProviderRef, c.Amount)
	code, resp := postAllPayWebhook(f.t, f.srv, f.webhookPath(), f.callback(c.ProviderRef, 1, c.Amount, f.apiKey))
	if code != http.StatusOK {
		f.t.Fatalf("paid callback of attempt %s = %d %s; want 200", c.ID, code, resp)
	}
}

// captureCard runs the capture_card job a paid link queued, with AllPay
// issuing token for the payment.
func (f *subE2E) captureCard(chargeID uuid.UUID, token, mask string) {
	f.t.Helper()
	var payload []byte
	if err := f.pool.QueryRow(context.Background(), `SELECT payload FROM worker_jobs WHERE job_type = $1 AND payload->>'charge_id' = $2`,
		shopsub.JobCaptureCard, chargeID.String()).Scan(&payload); err != nil {
		f.t.Fatalf("capture_card job of %s: %v", chargeID, err)
	}
	f.allpay.Enqueue("gettoken", allpaytest.Token(chargeID.String(), token, mask, "Visa", "1239", 1, 0))
	if err := f.capture(context.Background(), payload); err != nil {
		f.t.Fatalf("capture_card: %v", err)
	}
}

// newCycle creates the cycle monthsAfter months after the first one, charged
// at chargeAt.
func (f *subE2E) newCycle(monthsAfter int, chargeAt time.Time) gen.ShopSubscriptionCycleRow {
	f.t.Helper()
	ctx := context.Background()
	cycles, err := f.q.ListShopSubscriptionCycles(ctx, f.subID)
	if err != nil || len(cycles) == 0 {
		f.t.Fatalf("cycles: %v", err)
	}
	first := cycles[0]
	for _, c := range cycles {
		if c.CycleNo < first.CycleNo {
			first = c
		}
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	locked, err := gen.New(tx).GetShopSubscriptionForUpdate(ctx, f.subID, f.orgA)
	if err != nil {
		f.t.Fatal(err)
	}
	cy, err := shopsub.CreateCycleTx(ctx, tx, locked, first.PeriodMonth.AddDate(0, monthsAfter, 0),
		first.ChargeAt.AddDate(0, monthsAfter, 0), shopsub.Actor{Type: shopsub.ActorSystem})
	if err != nil {
		f.t.Fatalf("CreateCycleTx: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE shop_subscription_cycles SET charge_at = $2 WHERE id = $1`, cy.ID, chargeAt)
	return f.cycle(cy.ID)
}

// tokenCalls lists the card tokens AllPay was charged with, in order.
func (f *subE2E) tokenCalls() []string {
	var out []string
	for _, r := range f.allpay.Requests("getpayment") {
		if tok := r.Str("allpay_token"); tok != "" {
			out = append(out, tok)
		}
	}
	return out
}

// chargeCycle is a due cycle charged on the saved card: the sweep sends the
// charge (AllPay answers "charged"; its status page does not know the order
// yet, so the outcome is unknown), then reads it back "paid" and settles it.
func (f *subE2E) chargeCycle(cy gen.ShopSubscriptionCycleRow, wantToken string) e2eCharge {
	f.t.Helper()
	before := len(f.tokenCalls())
	f.runSweep()
	calls := f.tokenCalls()
	if len(calls) != before+1 || calls[len(calls)-1] != wantToken {
		f.t.Fatalf("cycle %d: card charges %d -> %d (last %v); want one charge of %s", cy.CycleNo, before, len(calls), calls, wantToken)
	}
	c := f.latestCharge()
	if c.Cycle != cy.ID || c.Kind != shopsub.ChargeToken || c.State != shopsub.ChargeUnknown {
		f.t.Fatalf("cycle %d attempt %+v; want an unknown token attempt", cy.CycleNo, c)
	}
	f.paidStatus(c.ID.String(), c.Amount)
	f.exec(`UPDATE shop_subscription_charges SET next_check_at = now() - interval '1 second' WHERE id = $1`, c.ID)
	f.runSweep()
	if s := f.chargeState(c.ID); s != shopsub.ChargeSucceeded {
		f.t.Fatalf("cycle %d attempt %s after the read-back", cy.CycleNo, s)
	}
	got := f.cycle(cy.ID)
	if got.State != shopsub.CyclePaid || got.CreditedChargeID == nil || *got.CreditedChargeID != c.ID || f.orderStatus(c.Order) != shop.StatusPaid {
		f.t.Fatalf("cycle %d %s credited %v order %s", cy.CycleNo, got.State, got.CreditedChargeID, f.orderStatus(c.Order))
	}
	if len(f.tokenCalls()) != before+1 {
		f.t.Fatalf("cycle %d: the read-back charged the card again", cy.CycleNo)
	}
	return c
}

// session signs in by e-mail and exchanges the letter's token.
func (f *subE2E) session(email string) string {
	f.t.Helper()
	code, body := f.call(http.MethodPost, "/v1/public/shop/"+f.orgASlug+"/subscriptions/link",
		fmt.Sprintf(`{"email":%q,"locale":"en"}`, email), nil)
	if code != http.StatusAccepted {
		f.t.Fatalf("sign-in = %d %v", code, body)
	}
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM shop_subscription_logins
		WHERE org_id = $1 AND email_norm = $2 ORDER BY created_at DESC LIMIT 1`, f.orgA, strings.ToLower(email)).Scan(&id); err != nil {
		f.t.Fatalf("login row: %v", err)
	}
	minted, err := shopsub.MintLoginToken(context.Background(), f.pool, id, time.Now())
	if err != nil {
		f.t.Fatalf("MintLoginToken: %v", err)
	}
	code, body = f.call(http.MethodPost, "/v1/public/shop/subscriptions/session", fmt.Sprintf(`{"token":%q}`, minted.Token), nil)
	if code != http.StatusOK {
		f.t.Fatalf("session = %d %v", code, body)
	}
	tok, _ := body["session_token"].(string)
	if tok == "" {
		f.t.Fatalf("session answer without a token: %v", body)
	}
	return tok
}

// version is the subscription's version as the buyer's page shows it.
func (f *subE2E) version(h map[string]string) int {
	f.t.Helper()
	code, body := f.call(http.MethodGet, myPath, "", h)
	if code != http.StatusOK {
		f.t.Fatalf("GET my subscription = %d %v", code, body)
	}
	v, ok := body["version"].(float64)
	if !ok {
		f.t.Fatalf("no version in %v", body)
	}
	return int(v)
}

// letters counts the queued letters of the subscription by kind.
func (f *subE2E) letters() map[string]int {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT payload->>'kind', count(*) FROM worker_jobs
		WHERE job_type = $1 AND payload->>'subscription_id' = $2 GROUP BY 1`, shopsub.JobEmail, f.subID.String())
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			f.t.Fatal(err)
		}
		out[kind] = n
	}
	return out
}

func TestShopSubscriptionE2E_FullPath(t *testing.T) {
	f := newSubE2E(t)
	defer func() { requireConfigRecorded(t, f.pool, f.orgA) }()
	ctx := context.Background()
	email := "e2e-" + uuid.NewString()[:8] + "@example.test"
	boxTotal := 3*f.price + e2eShipping
	tok1, tok2 := "tok-e2e-first-"+uuid.NewString()[:8], "tok-e2e-second-"+uuid.NewString()[:8]

	// ── 1. Subscribe: the subscription, its first cycle and the card page.
	code, out := f.call(http.MethodPost, "/v1/public/shop/"+f.orgASlug+"/subscriptions", fmt.Sprintf(`{"plan_slug":%q,"box_size":3,
		"items":[{"variant_id":%q,"qty":3}],
		"buyer_name":"Dana Levi","buyer_email":%q,"buyer_phone":"+972501234567",
		"address":{"line1":"Herzl 1","city":"Haifa","postal":"3100000","country":"IL"},
		"locale":"en","consent":true,"terms_version":%d,"expected_total":%d,"payment_mode":"token",
		"return_url":"%s/subscription"}`, f.plan.Slug, f.v1, email, f.plan.TermsVersion, boxTotal, shopTestBase),
		map[string]string{"Idempotency-Key": "e2e-" + uuid.NewString()})
	if page, _ := out["payment_url"].(string); code != http.StatusCreated || page == "" || out["status"] != shopsub.StatusPendingPayment {
		t.Fatalf("subscribe = %d %v; want 201 pending_payment with a payment page", code, out)
	}
	id, _ := out["subscription_id"].(string)
	f.subID = uuid.MustParse(id)
	if s := f.sub(); s.PaymentMode != shopsub.PaymentToken {
		t.Fatalf("payment mode %s; want token", s.PaymentMode)
	}

	// ── 2. The first payment by link, then its card is saved.
	first := f.latestCharge()
	if first.Kind != shopsub.ChargeLink || first.State != shopsub.ChargeLinkOpen || first.Amount != boxTotal {
		t.Fatalf("first attempt %+v", first)
	}
	if r, ok := f.allpay.Last("getpayment"); !ok || r.Str("allpay_token") != "" || r.Str("order_id") != first.ProviderRef {
		t.Fatalf("first page: %+v", r)
	}
	f.payLink(first)
	s := f.sub()
	if s.Status != shopsub.StatusActive || s.NextChargeAt == nil {
		t.Fatalf("after the first payment: %s next %v", s.Status, s.NextChargeAt)
	}
	if c := f.cycle(first.Cycle); c.State != shopsub.CyclePaid || f.orderStatus(first.Order) != shop.StatusPaid {
		t.Fatalf("first cycle %s order %s", c.State, f.orderStatus(first.Order))
	}
	f.captureCard(first.ID, tok1, "465901******7049")
	var activeCards int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM shop_subscription_cards WHERE subscription_id = $1 AND state = $2`,
		f.subID, shopsub.CardActive).Scan(&activeCards); err != nil || activeCards != 1 {
		t.Fatalf("active cards %d %v", activeCards, err)
	}

	// ── 3. Three months charged on the saved card.
	now := time.Now()
	var stockBefore int32
	if err := f.pool.QueryRow(ctx, `SELECT stock FROM shop_variants WHERE id = $1`, f.v1).Scan(&stockBefore); err != nil {
		t.Fatal(err)
	}
	for m := 1; m <= 3; m++ {
		cy := f.newCycle(m, now.Add(-time.Hour))
		c := f.chargeCycle(cy, tok1)
		if m == 1 {
			// AllPay's own callback of the charge after arena settled it:
			// acknowledged, nothing moves twice.
			f.paidStatus(c.ID.String(), c.Amount)
			body := allpaytest.SignedWebhook(allpay.Sign, f.apiKey,
				allpaytest.ChargeWebhookFields(c.ID.String(), allpay.MinorToMajor(c.Amount), "ILS", 1, 1))
			if code, resp := postAllPayWebhook(t, f.srv, f.webhookPath(), body); code != http.StatusOK {
				t.Fatalf("charge callback after the settlement = %d %s; want 200", code, resp)
			}
		}
	}
	var stockAfter int32
	if err := f.pool.QueryRow(ctx, `SELECT stock FROM shop_variants WHERE id = $1`, f.v1).Scan(&stockAfter); err != nil {
		t.Fatal(err)
	}
	if stockAfter != stockBefore-9 {
		t.Fatalf("stock of the box goods %d -> %d; want 3 boxes of 3 taken once each", stockBefore, stockAfter)
	}

	// ── 4. A refusal ("use another card"), then the month's payment link.
	cy5 := f.newCycle(4, now.Add(-time.Hour))
	f.allpay.Enqueue("getpayment", allpaytest.Decline(20004, "ask for another card"))
	f.runSweep()
	declined := f.latestCharge()
	if declined.Cycle != cy5.ID || declined.State != shopsub.ChargeDeclined || f.cycle(cy5.ID).State != shopsub.CycleDunning ||
		f.sub().Status != shopsub.StatusPastDue {
		t.Fatalf("after the refusal: attempt %+v cycle %s subscription %s", declined, f.cycle(cy5.ID).State, f.sub().Status)
	}
	f.runSweep()
	linkAttempt := f.latestCharge()
	if linkAttempt.Cycle != cy5.ID || linkAttempt.Kind != shopsub.ChargeLink || linkAttempt.State != shopsub.ChargeLinkOpen ||
		f.cycle(cy5.ID).State != shopsub.CycleLinkOpen {
		t.Fatalf("the month's link: %+v cycle %s", linkAttempt, f.cycle(cy5.ID).State)
	}
	// A second run hands out the same link, never a second page.
	pages := f.allpay.Count("getpayment") - len(f.tokenCalls())
	f.runSweep()
	if f.latestCharge().ID != linkAttempt.ID || f.allpay.Count("getpayment")-len(f.tokenCalls()) != pages {
		t.Fatal("a second payment page was opened for the month")
	}

	// ── 5. The buyer pays the link with a new card; it becomes pending.
	f.payLink(linkAttempt)
	if c := f.cycle(cy5.ID); c.State != shopsub.CyclePaid || c.CreditedChargeID == nil || *c.CreditedChargeID != linkAttempt.ID {
		t.Fatalf("the month after its link was paid: %s credited %v", c.State, c.CreditedChargeID)
	}
	if s := f.sub(); s.Status != shopsub.StatusActive {
		t.Fatalf("subscription after the link payment: %s", s.Status)
	}
	f.captureCard(linkAttempt.ID, tok2, "411111******1111")
	var pending int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM shop_subscription_cards WHERE subscription_id = $1 AND state = $2`,
		f.subID, shopsub.CardPending).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending cards %d %v; want the new card waiting for its first charge", pending, err)
	}

	// ── 6. The next month is charged on the NEW card, which becomes the active one.
	cy6 := f.newCycle(5, now.Add(-time.Hour))
	f.chargeCycle(cy6, tok2)
	var activeSource string
	if err := f.pool.QueryRow(ctx, `SELECT source FROM shop_subscription_cards WHERE subscription_id = $1 AND state = $2`,
		f.subID, shopsub.CardActive).Scan(&activeSource); err != nil {
		t.Fatalf("active card: %v", err)
	}
	if activeSource != shopsub.CardFromLinkPayment {
		t.Fatalf("the active card came from %s; want the link payment's card", activeSource)
	}

	// ── 7. The box changes after the cut-off: the month inside the notice
	// keeps the old box, the change starts with the month after.
	cy7 := f.newCycle(6, now.Add(24*time.Hour))
	cy8 := f.newCycle(7, now.Add(35*24*time.Hour))
	tok := f.session(email)
	code, out = f.call(http.MethodPut, myPath+"/items", fmt.Sprintf(
		`{"box_size":3,"items":[{"variant_id":%q,"qty":2},{"variant_id":%q,"qty":1}],"expected_total":%d,"version":%d}`,
		f.v1, f.v2, boxTotal, f.version(bearer(tok))), bearer(tok))
	if code != http.StatusOK {
		t.Fatalf("PUT items = %d %v", code, out)
	}
	if next, _ := out["next_box"].(map[string]any); next == nil || next["from_cycle_no"] != float64(cy8.CycleNo) {
		t.Fatalf("the new box starts at %v; want cycle %d (cycle %d is inside the notice)", out["next_box"], cy8.CycleNo, cy7.CycleNo)
	}
	f.exec(`UPDATE shop_subscription_cycles SET charge_at = $2 WHERE id = $1`, cy7.ID, now.Add(-time.Hour))
	c7 := f.chargeCycle(f.cycle(cy7.ID), tok2)
	rows, err := f.pool.Query(ctx, `SELECT variant_id, qty FROM shop_order_items WHERE order_id = $1 AND NOT is_gift`, c7.Order)
	if err != nil {
		t.Fatal(err)
	}
	box := map[uuid.UUID]int32{}
	for rows.Next() {
		var v uuid.UUID
		var qty int32
		if err := rows.Scan(&v, &qty); err != nil {
			t.Fatal(err)
		}
		box[v] += qty
	}
	rows.Close()
	if len(box) != 1 || box[f.v1] != 3 {
		t.Fatalf("cycle %d shipped %v; want the old box (3 of the first goods)", cy7.CycleNo, box)
	}

	// ── 8. The buyer skips the next month with the letter's link.
	code, out = f.call(http.MethodPost, myPath+"/cycles/"+cy8.ID.String()+"/skip", "", f.link())
	if code != http.StatusOK || f.cycle(cy8.ID).State != shopsub.CycleSkipped {
		t.Fatalf("skip = %d %v, cycle %s", code, out, f.cycle(cy8.ID).State)
	}

	// ── 9. Cancelled with the letter's link: no next charge.
	code, out = f.call(http.MethodPost, myPath+"/cancel", `{}`, f.link())
	if s := f.sub(); code != http.StatusOK || s.Status != shopsub.StatusCancelled || s.NextChargeAt != nil {
		t.Fatalf("cancel = %d %v, subscription %s next %v", code, out, s.Status, s.NextChargeAt)
	}
	callsAtCancel := len(f.tokenCalls())
	f.runSweep()
	if len(f.tokenCalls()) != callsAtCancel {
		t.Fatal("a cancelled subscription was charged")
	}

	// ── 10. Resumed on the saved card: a new agreement, a new schedule.
	resume := fmt.Sprintf(`{"consent":true,"terms_version":%d,"expected_total":%d,"payment":%q,"version":%d,"age_confirmed_min":18}`,
		f.plan.TermsVersion, boxTotal, shopsub.PayWithSavedCard, f.version(bearer(tok)))
	code, out = f.call(http.MethodPost, myPath+"/resume", resume, bearer(tok))
	if s := f.sub(); code != http.StatusOK || s.Status != shopsub.StatusActive || s.PaymentMode != shopsub.PaymentToken || s.NextChargeAt == nil {
		t.Fatalf("resume = %d %v, subscription %s mode %s next %v", code, out, s.Status, s.PaymentMode, s.NextChargeAt)
	}

	// ── The letters of every step were queued; no card token went anywhere.
	letters := f.letters()
	for kind, atLeast := range map[string]int{
		shopsub.EmailKindCreated: 1, shopsub.EmailKindPaid: 6, shopsub.EmailKindPayLink: 1, shopsub.EmailKindCardChanged: 1,
		shopsub.EmailKindSkipped: 1, shopsub.EmailKindCancelled: 1, shopsub.EmailKindResumed: 1,
	} {
		if letters[kind] < atLeast {
			t.Errorf("%s letters queued: %d; want at least %d (all: %v)", kind, letters[kind], atLeast, letters)
		}
	}
	var leaks int
	if err := f.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM shop_subscription_events WHERE subscription_id = $1 AND (data::text LIKE '%' || $2 || '%' OR data::text LIKE '%' || $3 || '%')) +
		(SELECT count(*) FROM worker_jobs WHERE payload::text LIKE '%' || $2 || '%' OR payload::text LIKE '%' || $3 || '%')`,
		f.subID, tok1, tok2).Scan(&leaks); err != nil || leaks != 0 {
		t.Fatalf("a card token found in %d journal entries or jobs (%v)", leaks, err)
	}
	if n := len(f.tokenCalls()); n != 6 {
		t.Fatalf("card charges %d; want 6 (three months, the refusal, the new card twice)", n)
	}
}
