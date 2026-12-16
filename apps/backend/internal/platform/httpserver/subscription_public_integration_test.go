//go:build integration

package httpserver

// subscription_public_integration_test.go — the buyer's side of the shop
// subscription (spec 73 §8, stage S6b) through the real router and a live
// database; only AllPay is stubbed. It proves the access levels of §8.2 (the
// letter link looks, skips and cancels; money and the address need the
// e-mailed code or a session), the link signature and its epoch, the code's
// limits, the sign-in that never tells whether an address subscribes, the
// version rule of a box change, the plan's countries and the language the
// letters will use.
//
// Run against a FRESH migrated and seeded database (AGENTS.md CI-Integration
// recipe):
//
//	go test -tags integration -run TestSubscriptionPublic ./apps/backend/internal/platform/httpserver/

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

// subPublic is a shop of organization A paid through AllPay (stubbed) with
// one active monthly plan of two goods.
type subPublic struct {
	*shopAllPay
	linkKey string
	plan    gen.ShopSubscriptionPlanRow
	v1, v2  uuid.UUID
	price   int64
}

const subPublicShipping = 2000

func newSubPublicFixture(t *testing.T) *subPublic {
	t.Helper()
	f := &subPublic{shopAllPay: &shopAllPay{shopFixture: newShopFixture(t)}, price: 3000}
	suffix := f.orgA.String()[:8]
	f.login, f.apiKey = "sp"+suffix, "allpay_key_subs_"+suffix
	f.stub = newStubAllPayServer(t)
	f.stub.account(f.login, f.apiKey)
	f.linkKey = "subscription-link-key-" + uuid.NewString()
	f.srv, _ = productionIntegrationServerCfg(t, func(c *config.Config) {
		c.PublicTicketsBaseURL = shopTestBase
		c.CORSAllowedOrigins = []string{shopTestBase}
		c.AllPayAPIBaseURL = f.stub.baseURL()
		c.APIPublicURL = shopAllPayAPIBase
		c.WidgetPaymentWindowSeconds = 1860
		c.WidgetPaymentGraceSeconds = 120
		c.ShopSubscriptionLinkKey = f.linkKey
	})
	secrets, _ := json.Marshal(map[string]string{"merchant_id": f.login, "secret_key": f.apiKey})
	f.exec(`UPDATE sales_channels SET provider = 'allpay' WHERE id = $1`, f.channelA)
	f.exec(`UPDATE payment_provider_configs SET provider = 'allpay', secrets = $2::jsonb WHERE id = $1`, f.configA, string(secrets))

	_, v1 := f.openShop(int(f.price), 50)
	_, v2 := f.openShop(int(f.price), 50)
	f.v1, f.v2 = uuid.MustParse(v1), uuid.MustParse(v2)
	t.Cleanup(func() { cleanupSubPublic(t, f.shopFixture, f.orgA) })
	plan, err := f.q.InsertShopSubscriptionPlan(context.Background(), gen.InsertShopSubscriptionPlanParams{
		OrgID: f.orgA, Slug: "monthly-" + suffix, Title: "Monthly box", State: shopsub.PlanActive, Currency: "ILS",
		Timezone: "Asia/Jerusalem", BoxSizes: []int16{3}, ShippingFeeMinor: subPublicShipping, MaxCycleMinor: 500000,
		TermsText: "Terms of the monthly box.",
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	f.plan = plan
	for i, v := range []uuid.UUID{f.v1, f.v2} {
		if err := f.q.InsertShopSubscriptionPlanItem(context.Background(), plan.ID, v, int32(i)); err != nil {
			t.Fatalf("plan item: %v", err)
		}
	}
	return f
}

// cleanupSubPublic removes the subscription rows of the organization before
// the shop fixture removes the shop (t.Cleanup runs it first).
func cleanupSubPublic(t *testing.T, f *shopFixture, org uuid.UUID) {
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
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
	cycles := `(SELECT id FROM shop_subscription_cycles WHERE subscription_id IN ` + subs + `)`
	subOrders := `(SELECT id FROM shop_orders WHERE org_id = $1 AND subscription_cycle_id IS NOT NULL)`
	for _, sql := range []string{
		`DELETE FROM worker_jobs WHERE job_type LIKE 'shop_subscription.%' AND payload->>'org_id' = $1::text`,
		`DELETE FROM shop_subscription_codes WHERE subscription_id IN ` + subs,
		`DELETE FROM shop_subscription_logins WHERE org_id = $1`,
		`DELETE FROM shop_subscription_sessions WHERE org_id = $1`,
		`UPDATE shop_subscription_cycles SET credited_charge_id = NULL WHERE subscription_id IN ` + subs,
		`DELETE FROM shop_stock_moves WHERE org_id = $1`,
		`DELETE FROM shop_order_items WHERE order_id IN ` + subOrders,
		`DELETE FROM shop_subscription_charges WHERE cycle_id IN ` + cycles,
		`UPDATE shop_orders SET payment_intent_id = NULL WHERE org_id = $1`,
		`DELETE FROM shop_orders WHERE org_id = $1 AND subscription_cycle_id IS NOT NULL`,
		`DELETE FROM shop_subscription_cards WHERE org_id = $1`,
		`DELETE FROM shop_subscription_card_requests WHERE org_id = $1`,
		`DELETE FROM shop_subscription_gift_claims WHERE org_id = $1`,
		`DELETE FROM shop_subscription_skips WHERE subscription_id IN ` + subs,
		`DELETE FROM shop_subscription_starts WHERE org_id = $1`,
		`DELETE FROM shop_subscription_cycles WHERE subscription_id IN ` + subs,
		`DELETE FROM shop_subscription_items WHERE item_set_id IN (SELECT id FROM shop_subscription_item_sets WHERE subscription_id IN ` + subs + `)`,
		`DELETE FROM shop_subscription_item_sets WHERE subscription_id IN ` + subs,
		`DELETE FROM shop_subscription_addresses WHERE subscription_id IN ` + subs,
		`DELETE FROM shop_subscriptions WHERE org_id = $1`,
		`DELETE FROM shop_subscription_plan_items WHERE plan_id IN (SELECT id FROM shop_subscription_plans WHERE org_id = $1)`,
		`DELETE FROM shop_subscription_plans WHERE org_id = $1`,
	} {
		if _, err := tx.Exec(ctx, sql, org); err != nil {
			t.Logf("subscription cleanup %.70q: %v", sql, err)
			return
		}
	}
	_ = tx.Commit(ctx)
}

// start creates a subscription directly through the core (no payment page):
// pending_payment, cycle 1 due now, three of v1.
func (f *subPublic) start(email string) gen.ShopSubscriptionRow {
	f.t.Helper()
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	res, err := shopsub.Start(ctx, tx, shopsub.StartInput{
		OrgID: f.orgA, PlanID: f.plan.ID, IdemKey: "public-" + uuid.NewString(), RequestSHA256: shopsub.RequestFingerprint(uuid.NewString()),
		BuyerName: "Dana Levi", BuyerEmail: email, Locale: "en", BoxSize: 3,
		Items: []shopsub.ItemChoice{{VariantID: f.v1, Qty: 3}}, PaymentMode: shopsub.PaymentLink,
		Address: shopsub.AddressInput{Line1: "Herzl 1", City: "Haifa", Postal: "3100000", Country: "IL"},
		Consent: shopsub.Consent{At: time.Now(), TermsVersion: f.plan.TermsVersion, TextSHA256: shopsub.RequestFingerprint("consent")},
	})
	if err != nil {
		f.t.Fatalf("Start: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	return res.Subscription
}

func (f *subPublic) link(sub gen.ShopSubscriptionRow) string {
	return shopsub.NewLinkSigner(f.linkKey).Value(sub.ID, sub.LinkEpoch)
}

// call sends one request with the given headers through the real router.
func (f *subPublic) call(method, path, body string, headers map[string]string) (int, map[string]any) {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.RemoteAddr = fmt.Sprintf("10.77.%d.%d:4000", time.Now().UnixNano()%250, 1+time.Now().UnixNano()%250)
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

const myPath = "/v1/public/shop/subscription"

func linkHeader(v string) map[string]string { return map[string]string{"X-Subscription-Link": v} }

// session signs in by e-mail and exchanges the letter's token.
func (f *subPublic) session(email string) string {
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
	return body["session_token"].(string)
}

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

func (f *subPublic) email() string { return "dana-" + uuid.NewString()[:8] + "@example.test" }

func TestSubscriptionPublic_ForgedOrOldLink(t *testing.T) {
	f := newSubPublicFixture(t)
	sub := f.start(f.email())

	code, body := f.call(http.MethodGet, myPath, "", linkHeader(f.link(sub)))
	if code != http.StatusOK || body["id"] != sub.ID.String() || body["full_access"] != false {
		t.Fatalf("GET with the letter link = %d %v; want 200, the subscription, full_access false", code, body)
	}
	forged := shopsub.NewLinkSigner("another-key-that-is-long-enough-0001").Value(sub.ID, sub.LinkEpoch)
	for name, h := range map[string]map[string]string{
		"forged":     linkHeader(forged),
		"other id":   linkHeader(strings.Replace(f.link(sub), sub.ID.String(), uuid.NewString(), 1)),
		"no header":  nil,
		"bad bearer": bearer(strings.Repeat("a", 64)),
	} {
		if code, body := f.call(http.MethodGet, myPath, "", h); code != http.StatusUnauthorized || shopErrCode(body) != "shop_subscription.unauthorized" {
			t.Errorf("%s: GET = %d %v; want 401 shop_subscription.unauthorized", name, code, body)
		}
	}

	old := f.link(sub)
	f.exec(`UPDATE shop_subscriptions SET link_epoch = link_epoch + 1 WHERE id = $1`, sub.ID)
	if code, body := f.call(http.MethodGet, myPath, "", linkHeader(old)); code != http.StatusGone || shopErrCode(body) != "shop_subscription.link_revoked" {
		t.Fatalf("old link = %d %v; want 410 shop_subscription.link_revoked", code, body)
	}
	sub.LinkEpoch++
	if code, body := f.call(http.MethodGet, myPath, "", linkHeader(f.link(sub))); code != http.StatusOK {
		t.Fatalf("new link = %d %v; want 200", code, body)
	}
}

func TestSubscriptionPublic_LinkCannotChangeMoneyOrAddress(t *testing.T) {
	f := newSubPublicFixture(t)
	sub := f.start(f.email())
	h := linkHeader(f.link(sub))
	total := 3*f.price + subPublicShipping
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPut, myPath + "/items", fmt.Sprintf(`{"box_size":3,"items":[{"variant_id":%q,"qty":3}],"expected_total":%d,"version":%d}`, f.v2, total, sub.Version)},
		{http.MethodPut, myPath + "/address", fmt.Sprintf(`{"address":{"line1":"Allenby 2","city":"Tel Aviv","postal":"6100000","country":"IL"},"version":%d}`, sub.Version)},
		{http.MethodPost, myPath + "/card", `{}`},
		{http.MethodDelete, myPath + "/card/old", ""},
		{http.MethodPost, myPath + "/resume", fmt.Sprintf(`{"consent":true,"terms_version":1,"expected_total":%d,"payment":"link","version":%d}`, total, sub.Version)},
		{http.MethodPost, myPath + "/pay-now", `{}`},
		{http.MethodPost, myPath + "/revoke-links", ""},
	} {
		code, body := f.call(c.method, c.path, c.body, h)
		if code != http.StatusForbidden || shopErrCode(body) != "shop_subscription.code_required" {
			t.Errorf("%s %s with the link only = %d %v; want 403 shop_subscription.code_required", c.method, c.path, code, body)
		}
	}
	var sets, addrs int
	var version, epoch int32
	if err := f.pool.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM shop_subscription_item_sets WHERE subscription_id = $1),
		(SELECT count(*) FROM shop_subscription_addresses WHERE subscription_id = $1),
		version, link_epoch FROM shop_subscriptions WHERE id = $1`, sub.ID).Scan(&sets, &addrs, &version, &epoch); err != nil {
		t.Fatal(err)
	}
	if sets != 1 || addrs != 1 || version != sub.Version || epoch != sub.LinkEpoch {
		t.Fatalf("the link changed the subscription: sets %d, addresses %d, version %d->%d, epoch %d->%d",
			sets, addrs, sub.Version, version, sub.LinkEpoch, epoch)
	}
	// What the link may do: look and cancel (pending_payment cannot be
	// cancelled by the buyer, so the refusal is the core's, not the access).
	if code, body := f.call(http.MethodPost, myPath+"/cancel", `{}`, h); code == http.StatusForbidden || code == http.StatusUnauthorized {
		t.Fatalf("cancel with the link = %d %v; the link may cancel", code, body)
	}
}

func TestSubscriptionPublic_CodeBurnsAfterFive(t *testing.T) {
	f := newSubPublicFixture(t)
	sub := f.start(f.email())
	h := linkHeader(f.link(sub))
	code, body := f.call(http.MethodPost, myPath+"/code", "", h)
	if code != http.StatusAccepted || body["expires_at"] == nil {
		t.Fatalf("POST code = %d %v; want 202 with expires_at", code, body)
	}
	var codeID uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM shop_subscription_codes WHERE subscription_id = $1`, sub.ID).Scan(&codeID); err != nil {
		t.Fatal(err)
	}
	var queued int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND payload->>'code_id' = $2`,
		shopsub.JobEmail, codeID.String()).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("code letter queued = %d (%v); want 1", queued, err)
	}
	// Before the letter is sent no code matches.
	withCode := func(c string) map[string]string {
		return map[string]string{"X-Subscription-Link": f.link(sub), "X-Subscription-Code": c}
	}
	if code, body := f.call(http.MethodGet, myPath, "", withCode("123456")); code != http.StatusForbidden {
		t.Fatalf("a code before its letter = %d %v; want 403", code, body)
	}
	minted, err := shopsub.MintCode(context.Background(), f.pool, codeID, time.Now())
	if err != nil {
		t.Fatalf("MintCode: %v", err)
	}
	if code, body := f.call(http.MethodGet, myPath, "", withCode(minted.Code)); code != http.StatusOK || body["full_access"] != true {
		t.Fatalf("the right code = %d %v; want 200 full_access", code, body)
	}
	wrong := "000000"
	if minted.Code == wrong {
		wrong = "111111"
	}
	// The try before the letter counted nothing (no code was live yet): five
	// wrong entries burn the code.
	for i := 0; i < shopsub.CodeMaxFailures; i++ {
		if code, body := f.call(http.MethodGet, myPath, "", withCode(wrong)); code != http.StatusForbidden || shopErrCode(body) != "shop_subscription.code_invalid" {
			t.Fatalf("wrong code %d = %d %v; want 403 code_invalid", i+1, code, body)
		}
	}
	if code, body := f.call(http.MethodGet, myPath, "", withCode(minted.Code)); code != http.StatusForbidden || shopErrCode(body) != "shop_subscription.code_invalid" {
		t.Fatalf("the right code after five failures = %d %v; want 403 code_invalid (burnt)", code, body)
	}
	for i := 2; i <= shopsub.CodesPerHour; i++ {
		if code, body := f.call(http.MethodPost, myPath+"/code", "", h); code != http.StatusAccepted {
			t.Fatalf("code request %d = %d %v; want 202", i, code, body)
		}
	}
	if code, body := f.call(http.MethodPost, myPath+"/code", "", h); code != http.StatusTooManyRequests {
		t.Fatalf("code request %d = %d %v; want 429", shopsub.CodesPerHour+1, code, body)
	}
}

func (f *subPublic) subscribeBody(country, locale string) string {
	total := 3*f.price + subPublicShipping
	return fmt.Sprintf(`{"plan_slug":%q,"box_size":3,"items":[{"variant_id":%q,"qty":3}],
		"buyer_name":"Dana Levi","buyer_email":%q,"buyer_phone":"+972501234567",
		"address":{"line1":"Herzl 1","city":"Haifa","postal":"3100000","country":%q},
		"locale":%q,"consent":true,"terms_version":%d,"expected_total":%d,"payment_mode":"link",
		"return_url":"%s/subscription"}`,
		f.plan.Slug, f.v1, f.email(), country, locale, f.plan.TermsVersion, total, shopTestBase)
}

func (f *subPublic) subscribe(body string) (int, map[string]any) {
	f.t.Helper()
	return f.call(http.MethodPost, "/v1/public/shop/"+f.orgASlug+"/subscriptions", body,
		map[string]string{"Idempotency-Key": "form-" + uuid.NewString()})
}

func TestSubscriptionPublic_EUAndPlanCountry(t *testing.T) {
	f := newSubPublicFixture(t)
	for _, country := range []string{"DE", "FR", "US"} {
		code, body := f.subscribe(f.subscribeBody(country, "en"))
		if code != http.StatusUnprocessableEntity || shopErrCode(body) != "shop_subscription.country_not_allowed" {
			t.Errorf("subscribe to %s = %d %v; want 422 shop_subscription.country_not_allowed", country, code, body)
		}
	}
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM shop_subscriptions WHERE org_id = $1`, f.orgA).Scan(&n); err != nil || n != 0 {
		t.Fatalf("subscriptions after refused countries = %d (%v); want 0", n, err)
	}
	// A plan can never ship into the EU (spec 73 §3.1, migration CHECK).
	if _, err := f.q.InsertShopSubscriptionPlan(context.Background(), gen.InsertShopSubscriptionPlanParams{
		OrgID: f.orgA, Slug: "eu-" + uuid.NewString()[:8], Title: "EU", Currency: "ILS", Timezone: "Asia/Jerusalem",
		ShipCountries: []string{"IL", "DE"}, MaxCycleMinor: 500000,
	}); err == nil {
		t.Fatal("a plan shipping to DE was stored; the CHECK must refuse it")
	}
	// Moving an existing subscription's address abroad is refused too.
	email := f.email()
	f.start(email)
	tok := f.session(email)
	code, body := f.call(http.MethodGet, myPath, "", bearer(tok))
	if code != http.StatusOK {
		t.Fatalf("GET with a session = %d %v", code, body)
	}
	version := int(body["version"].(float64))
	code, body = f.call(http.MethodPut, myPath+"/address",
		fmt.Sprintf(`{"address":{"line1":"Hauptstr. 1","city":"Berlin","postal":"10115","country":"DE"},"version":%d}`, version), bearer(tok))
	if code != http.StatusUnprocessableEntity || shopErrCode(body) != "shop_subscription.country_not_allowed" {
		t.Fatalf("address in DE = %d %v; want 422 country_not_allowed", code, body)
	}
}

func TestSubscriptionPublic_LoginAlways202(t *testing.T) {
	f := newSubPublicFixture(t)
	email := f.email()
	sub := f.start(email)
	queued := func(kind string) int {
		var n int
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM worker_jobs
			WHERE job_type = $1 AND payload->>'org_id' = $2 AND payload->>'kind' = $3`, shopsub.JobEmail, f.orgA.String(), kind).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	path := "/v1/public/shop/" + f.orgASlug + "/subscriptions/link"
	if code, body := f.call(http.MethodPost, path, `{"email":"nobody-`+uuid.NewString()[:8]+`@example.test"}`, nil); code != http.StatusAccepted || body["accepted"] != true {
		t.Fatalf("unknown address = %d %v; want 202 accepted", code, body)
	}
	if n := queued(shopsub.EmailKindLogin); n != 0 {
		t.Fatalf("a letter was queued for an address without a subscription (%d)", n)
	}
	if code, body := f.call(http.MethodPost, path, `{"email":"not-an-address"}`, nil); code != http.StatusBadRequest || shopErrCode(body) != "shop_subscription.invalid_email" {
		t.Fatalf("invalid address = %d %v; want 400 invalid_email", code, body)
	}
	tok := f.session(strings.ToUpper(email))
	if n := queued(shopsub.EmailKindLogin); n != 1 {
		t.Fatalf("sign-in letters queued = %d; want 1", n)
	}
	code, body := f.call(http.MethodGet, myPath, "", bearer(tok))
	if code != http.StatusOK || body["full_access"] != true || body["id"] != sub.ID.String() {
		t.Fatalf("GET with the session = %d %v; want 200 full_access", code, body)
	}
	// A spent token opens nothing a second time.
	var loginID uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM shop_subscription_logins WHERE org_id = $1 AND used_at IS NOT NULL`, f.orgA).Scan(&loginID); err != nil {
		t.Fatalf("spent login: %v", err)
	}
	if _, err := shopsub.MintLoginToken(context.Background(), f.pool, loginID, time.Now()); err == nil {
		t.Fatal("a spent sign-in request was minted again")
	}
	// Another organization's subscription is not in the session.
	if code, _ := f.call(http.MethodGet, myPath+"?subscription_id="+uuid.NewString(), "", bearer(tok)); code != http.StatusNotFound {
		t.Fatalf("a foreign subscription_id = %d; want 404", code)
	}
	// Revoking the links ends the letter links AND every session of the address.
	old := f.link(sub)
	other := f.session(email)
	if code, body := f.call(http.MethodPost, myPath+"/revoke-links", "", bearer(tok)); code != http.StatusOK || body["revoked"] != true {
		t.Fatalf("revoke-links = %d %v", code, body)
	}
	if code, _ := f.call(http.MethodGet, myPath, "", linkHeader(old)); code != http.StatusGone {
		t.Fatalf("a link after revoke-links = %d; want 410", code)
	}
	for name, s := range map[string]string{"own": tok, "other": other} {
		if code, _ := f.call(http.MethodGet, myPath, "", bearer(s)); code != http.StatusUnauthorized {
			t.Fatalf("%s session after revoke-links = %d; want 401", name, code)
		}
	}
}

func TestSubscriptionPublic_ItemsVersionAfterCutoff(t *testing.T) {
	f := newSubPublicFixture(t)
	email := f.email()
	sub := f.start(email)
	tok := f.session(email)
	// v2 costs more: the new box raises the monthly amount.
	f.exec(`UPDATE shop_variants SET price_minor = $2 WHERE id = $1`, f.v2, f.price+1000)
	total := 3*f.price + 1000 + subPublicShipping
	put := func(version int32, consent string) (int, map[string]any) {
		return f.call(http.MethodPut, myPath+"/items", fmt.Sprintf(
			`{"box_size":3,"items":[{"variant_id":%q,"qty":2},{"variant_id":%q,"qty":1}],"expected_total":%d,"version":%d%s}`,
			f.v1, f.v2, total, version, consent), bearer(tok))
	}
	if code, body := put(sub.Version, ""); code != http.StatusUnprocessableEntity || shopErrCode(body) != "shop_subscription.consent_required" {
		t.Fatalf("a higher total without consent = %d %v; want 422 consent_required", code, body)
	}
	agree := fmt.Sprintf(`,"consent":true,"terms_version":%d`, f.plan.TermsVersion)
	code, body := put(sub.Version, agree)
	if code != http.StatusOK {
		t.Fatalf("PUT items = %d %v", code, body)
	}
	// Cycle 1 is due now, inside the notice window: the new box starts with
	// cycle 2, and cycle 1 keeps the box it was made with.
	cur, _ := body["current_box"].(map[string]any)
	next, _ := body["next_box"].(map[string]any)
	if cur == nil || next == nil || cur["from_cycle_no"] != float64(1) || next["from_cycle_no"] != float64(2) {
		t.Fatalf("boxes after the change: current %v, next %v; want from cycle 1 and from cycle 2", cur, next)
	}
	// The agreement to the higher amount is in the journal with the change.
	var terms, textHash string
	if err := f.pool.QueryRow(context.Background(), `SELECT data->>'consent_terms_version', data->>'consent_text_sha256'
		FROM shop_subscription_events WHERE subscription_id = $1 AND kind = 'items_changed' ORDER BY seq DESC LIMIT 1`, sub.ID).Scan(&terms, &textHash); err != nil {
		t.Fatalf("items_changed entry: %v", err)
	}
	if terms != fmt.Sprint(f.plan.TermsVersion) || len(textHash) != 64 {
		t.Fatalf("consent in the journal: terms %q, text hash %q", terms, textHash)
	}
	if code, body := put(sub.Version, agree); code != http.StatusConflict || shopErrCode(body) != "shop_subscription.version_conflict" {
		t.Fatalf("PUT with the old version = %d %v; want 409 version_conflict", code, body)
	}
}

func TestSubscriptionPublic_HebrewLocaleStored(t *testing.T) {
	f := newSubPublicFixture(t)
	body := f.subscribeBody("IL", "he-IL")
	code, out := f.subscribe(body)
	if code != http.StatusCreated {
		t.Fatalf("subscribe = %d %v; want 201", code, out)
	}
	id, _ := out["subscription_id"].(string)
	var locale, status string
	if err := f.pool.QueryRow(context.Background(), `SELECT locale, status FROM shop_subscriptions WHERE id = $1 AND org_id = $2`,
		id, f.orgA).Scan(&locale, &status); err != nil {
		t.Fatalf("subscription row: %v", err)
	}
	if locale != "he" || status != shopsub.StatusPendingPayment {
		t.Fatalf("locale %q, status %q; want he, pending_payment", locale, status)
	}
	// The same key with the same choices answers the same subscription.
	key := "form-" + uuid.NewString()
	h := map[string]string{"Idempotency-Key": key}
	path := "/v1/public/shop/" + f.orgASlug + "/subscriptions"
	c1, o1 := f.call(http.MethodPost, path, body, h)
	c2, o2 := f.call(http.MethodPost, path, body, h)
	if c1 != http.StatusCreated || c2 != http.StatusCreated && c2 != http.StatusConflict || (c2 == http.StatusCreated && o1["subscription_id"] != o2["subscription_id"]) {
		t.Fatalf("replay = %d %v / %d %v; want the same subscription (or cycle_busy while its page is made)", c1, o1, c2, o2)
	}
}

func TestSubscriptionPublic_NoPlanNothingForBuyers(t *testing.T) {
	f := newSubPublicFixture(t)
	f.exec(`UPDATE shop_subscription_plans SET state = 'draft' WHERE id = $1`, f.plan.ID)
	plan := "/v1/public/shop/" + f.orgASlug + "/subscription-plans/" + f.plan.Slug
	if code, body := f.call(http.MethodGet, plan, "", nil); code != http.StatusNotFound || shopErrCode(body) != "shop_subscription.plan_not_found" {
		t.Fatalf("draft plan = %d %v; want 404 plan_not_found", code, body)
	}
	if code, body := f.subscribe(f.subscribeBody("IL", "en")); code != http.StatusNotFound || shopErrCode(body) != "shop_subscription.plan_not_found" {
		t.Fatalf("subscribe to a draft plan = %d %v; want 404 plan_not_found", code, body)
	}
	f.exec(`UPDATE shop_subscription_plans SET state = 'active' WHERE id = $1`, f.plan.ID)
	code, body := f.call(http.MethodGet, plan, "", nil)
	if code != http.StatusOK || body["slug"] != f.plan.Slug {
		t.Fatalf("active plan = %d %v; want 200", code, body)
	}
	if vs, _ := body["variants"].([]any); len(vs) != 2 {
		t.Fatalf("plan variants = %v; want 2", body["variants"])
	}
}
