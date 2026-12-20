//go:build integration

package httpserver

// shop_counter_promo_integration_test.go — the shop's counter promo (spec
// 08_architecture/74 part 2, shop/counter_promo.go, migration 0256) through
// the real router, a live database and the Stripe stub: the routes and their
// rights, the server's normalization of a messy upload, the CSV of issued
// codes, the storefront field, and the issue of a partner code at payment —
// twenty concurrent payments take twenty different codes, a replayed payment
// keeps its code, a buyer who came with a code of an excluded batch, an
// empty stock and a promo outside its window give nothing, and a failing
// issue never breaks the payment.
//
// Run against a FRESH migrated database (AGENTS.md CI-Integration recipe):
//
//	go test -tags integration -p 1 -run TestShopCounterPromo ./apps/backend/internal/platform/httpserver/

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/apikeys"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func counterPromoCleanup(f *shopFixture) {
	shopPromoCleanup(f)
	f.t.Cleanup(func() {
		c := context.Background()
		orgs := []uuid.UUID{f.orgA, f.orgB}
		for _, st := range []string{
			`DELETE FROM audit_events WHERE resource_type = 'shop_counter_promo'
			   AND metadata->>'org_id' IN (SELECT id::text FROM organizations WHERE id = ANY($1))`,
			`DELETE FROM shop_counter_promo_codes WHERE org_id = ANY($1)`,
			`DELETE FROM shop_counter_promo_batches WHERE counter_promo_id IN (SELECT id FROM shop_counter_promos WHERE org_id = ANY($1))`,
			`DELETE FROM shop_counter_promos WHERE org_id = ANY($1)`,
		} {
			if _, err := f.pool.Exec(c, st, orgs); err != nil {
				fmt.Printf("counter promo cleanup %q: %v\n", st, err)
			}
		}
	})
}

func (f *shopFixture) counterPath(rest string) string {
	return f.orgPath(f.orgA, "/counter-promos"+rest)
}

func (f *shopFixture) createCounterPromo(body string) string {
	f.t.Helper()
	code, out, _ := f.do(http.MethodPost, f.counterPath(""), f.ownerA, body)
	if code != http.StatusCreated {
		f.t.Fatalf("POST counter promo = %d %v", code, out)
	}
	return out["id"].(string)
}

func (f *shopFixture) patchCounterPromo(id, body string) map[string]any {
	f.t.Helper()
	code, out, _ := f.do(http.MethodPatch, f.counterPath("/"+id), f.ownerA, body)
	if code != http.StatusOK {
		f.t.Fatalf("PATCH counter promo %s = %d %v", body, code, out)
	}
	return out
}

func (f *shopFixture) uploadCounterCodes(id string, codes ...string) map[string]any {
	f.t.Helper()
	raw, _ := json.Marshal(map[string]any{"text": strings.Join(codes, "\n")})
	code, out, _ := f.do(http.MethodPost, f.counterPath("/"+id+"/codes"), f.ownerA, string(raw))
	if code != http.StatusOK {
		f.t.Fatalf("POST codes = %d %v", code, out)
	}
	return out
}

// doMultipart posts one file part named "file".
func (f *shopFixture) doMultipart(path, token string, file []byte) (int, map[string]any) {
	f.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "codes.csv")
	if err != nil {
		f.t.Fatal(err)
	}
	_, _ = part.Write(file)
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	f.srv.router.ServeHTTP(rec, req)
	out := map[string]any{}
	raw, _ := io.ReadAll(rec.Body)
	_ = json.Unmarshal(raw, &out)
	return rec.Code, out
}

// counterCodeOf is the partner code an order got ("" for none) and how many
// rows name the order.
func (f *shopFixture) counterCodeOf(orderID uuid.UUID) (string, int) {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM shop_counter_promo_codes WHERE order_id = $1`, orderID).Scan(&n); err != nil {
		f.t.Fatalf("count codes: %v", err)
	}
	cp, err := shop.CounterPromoForOrder(context.Background(), f.pool, f.orgA, orderID)
	if err != nil {
		f.t.Fatalf("CounterPromoForOrder: %v", err)
	}
	if cp == nil {
		return "", n
	}
	return cp.Code, n
}

func (f *shopFixture) storefrontCounterPromo() any {
	f.t.Helper()
	code, body, _ := f.do(http.MethodGet, "/v1/public/shop/"+f.orgASlug, "", "")
	if code != http.StatusOK {
		f.t.Fatalf("public catalog = %d %v", code, body)
	}
	return body["settings"].(map[string]any)["counter_promo"]
}

func rejectedReasons(body map[string]any) map[string]string {
	out := map[string]string{}
	for _, r := range body["rejected"].([]any) {
		m := r.(map[string]any)
		out[m["entry"].(string)] = m["reason"].(string)
	}
	return out
}

func TestShopCounterPromo_RoutesRightsNormalizationAndCSV(t *testing.T) {
	f := newShopFixture(t)
	counterPromoCleanup(f)
	ctx := context.Background()
	_, variant := f.openShop(4500, 20)

	// --- rights -------------------------------------------------------------
	keyOwner, err := f.q.InsertUser(ctx, "cp-keyowner-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatalf("InsertUser: %v", err)
	}
	f.users = append(f.users, keyOwner.ID)
	_, readOnlyKey, err := apikeys.Issue(ctx, apikeys.NewStoreFromQueries(f.q), apikeys.IssueInput{
		OrgID: f.orgA, Name: "cp-read-" + uuid.NewString()[:6], Scopes: []string{"shop.read"}, CreatedBy: keyOwner.ID,
	})
	if err != nil {
		t.Fatalf("apikeys.Issue: %v", err)
	}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, f.counterPath(""), ""},
		{http.MethodPost, f.counterPath(""), `{"name":"x","partner_name":"y"}`},
	} {
		if code, body, _ := f.do(c.method, c.path, readOnlyKey, c.body); code != http.StatusForbidden {
			t.Fatalf("%s %s with shop.read only = %d %v; want 403", c.method, c.path, code, body)
		}
		if code, body, _ := f.do(c.method, c.path, f.ownerB, c.body); code != http.StatusForbidden {
			t.Fatalf("%s %s by another organization = %d %v; want 403", c.method, c.path, code, body)
		}
	}

	// --- validation ---------------------------------------------------------
	for _, bad := range []string{
		`{"name":"","partner_name":"Partner"}`,
		`{"name":"x","partner_name":"  "}`,
		`{"name":"x","partner_name":"y","conditions_text":"` + strings.Repeat("a", 1001) + `"}`,
		`{"name":"x","partner_name":"y","valid_from":"2030-02-01T00:00:00Z","valid_until":"2030-01-01T00:00:00Z"}`,
		`{"name":"x","partner_name":"y","excluded_batch_ids":["` + uuid.NewString() + `"]}`,
	} {
		if code, body, _ := f.do(http.MethodPost, f.counterPath(""), f.ownerA, bad); code != http.StatusUnprocessableEntity || shopErrCode(body) != "shop.counter_promo_invalid" {
			t.Fatalf("POST %s = %d %v; want 422 shop.counter_promo_invalid", bad, code, body)
		}
	}

	for _, badURL := range []string{"jazz.example", "javascript:alert(1)", "https://u:p@jazz.example", "ftp://jazz.example", "https://"} {
		body := fmt.Sprintf(`{"name":"x","partner_name":"y","partner_url":%q}`, badURL)
		if code, resp, _ := f.do(http.MethodPost, f.counterPath(""), f.ownerA, body); code != http.StatusUnprocessableEntity || shopErrCode(resp) != "counter_promo.invalid_partner_url" {
			t.Fatalf("POST %s = %d %v; want 422 counter_promo.invalid_partner_url", body, code, resp)
		}
	}

	id := f.createCounterPromo(`{"name":"Concert friends","partner_name":"Jazz Club","partner_url":" https://jazz.example/tickets ","conditions_text":"15% off tickets","valid_until":"2099-01-31T22:00:00Z"}`)
	code, got, _ := f.do(http.MethodGet, f.counterPath("/"+id), f.ownerA, "")
	if code != http.StatusOK || got["status"] != "draft" || got["code_count"] != float64(0) || got["partner_url"] != "https://jazz.example/tickets" {
		t.Fatalf("GET promo = %d %v", code, got)
	}
	// PATCH: an absent key keeps the link, a bad one is refused, null clears.
	if p := f.patchCounterPromo(id, `{"name":"Concert friends 2"}`); p["partner_url"] != "https://jazz.example/tickets" {
		t.Fatalf("an absent partner_url changed the link: %v", p)
	}
	if code, resp, _ := f.do(http.MethodPatch, f.counterPath("/"+id), f.ownerA, `{"partner_url":"not a url"}`); code != http.StatusUnprocessableEntity || shopErrCode(resp) != "counter_promo.invalid_partner_url" {
		t.Fatalf("PATCH bad partner_url = %d %v; want 422", code, resp)
	}
	if p := f.patchCounterPromo(id, `{"partner_url":null}`); p["partner_url"] != nil {
		t.Fatalf("null did not clear the link: %v", p)
	}
	if p := f.patchCounterPromo(id, `{"partner_url":"http://jazz.example"}`); p["partner_url"] != "http://jazz.example" {
		t.Fatalf("PATCH did not set the link: %v", p)
	}
	if p := f.patchCounterPromo(id, `{"partner_url":""}`); p["partner_url"] != nil {
		t.Fatalf("an empty string did not clear the link: %v", p)
	}
	f.patchCounterPromo(id, `{"partner_url":"https://jazz.example/tickets"}`)
	// Another organization's id reads as missing.
	if code, body, _ := f.do(http.MethodGet, f.orgPath(f.orgB, "/counter-promos/"+id), f.ownerB, ""); code != http.StatusNotFound || shopErrCode(body) != "shop.counter_promo_not_found" {
		t.Fatalf("foreign GET = %d %v; want 404", code, body)
	}
	if code, body, _ := f.do(http.MethodPost, f.orgPath(f.orgB, "/counter-promos/"+id+"/codes"), f.ownerB, `{"text":"ABC"}`); code != http.StatusNotFound {
		t.Fatalf("foreign upload = %d %v; want 404", code, body)
	}

	// --- preview of a messy file: nothing written ---------------------------
	messy := "\xEF\xBB\xBFКод;Имя\n\"AB-12\";Anna\n1.23E+15;Boris\nab-12;Clara\nQQ$1;Dan\n   ;Eve\nЖЖ77;Fedor\n"
	code, prev := f.doMultipart(f.counterPath("/"+id+"/codes/preview"), f.ownerA, []byte(messy))
	if code != http.StatusOK {
		t.Fatalf("preview multipart = %d %v", code, prev)
	}
	if fmt.Sprint(prev["accepted"]) != "[AB-12 ЖЖ77]" {
		t.Fatalf("preview accepted = %v", prev["accepted"])
	}
	if r := rejectedReasons(prev); r["1.23E+15"] != "scientific" || r["ab-12"] != "duplicate" || r["QQ$1"] != "charset" || len(r) != 3 {
		t.Fatalf("preview rejected = %v", prev["rejected"])
	}
	// A garbage binary file is answered, not refused.
	if code, body := f.doMultipart(f.counterPath("/"+id+"/codes/preview"), f.ownerA, []byte{0x00, 0x01, 0xFF, 0xFE, 0x50, 0x4B, 0x03, 0x04}); code != http.StatusOK {
		t.Fatalf("preview garbage = %d %v", code, body)
	}
	if code, body, _ := f.do(http.MethodPost, f.counterPath("/"+id+"/codes/preview"), f.ownerA, `{"codes":["A"]}`); code != http.StatusBadRequest {
		t.Fatalf("preview with codes = %d %v; want 400", code, body)
	}
	if code, body, _ := f.do(http.MethodPost, f.counterPath("/"+id+"/codes/preview"), f.ownerA, `{"text":"A","file_base64":"QQ=="}`); code != http.StatusBadRequest {
		t.Fatalf("preview with two sources = %d %v; want 400", code, body)
	}
	if got := f.counterPromoGet(id); got["code_count"] != float64(0) {
		t.Fatalf("a preview wrote codes: %v", got)
	}

	// --- saves: text, file_base64 (UTF-16), list; repeats are duplicates ----
	saved := f.uploadCounterCodes(id, "JZ-001", "JZ-002", "jz-001")
	if saved["saved_count"] != float64(2) || rejectedReasons(saved)["jz-001"] != "duplicate" {
		t.Fatalf("save text = %v", saved)
	}
	utf16 := []byte{0xFF, 0xFE}
	for _, r := range "JZ-002\nJZ-003\n" {
		utf16 = append(utf16, byte(r), 0)
	}
	code, out, _ := f.do(http.MethodPost, f.counterPath("/"+id+"/codes"), f.ownerA,
		fmt.Sprintf(`{"file_base64":%q}`, base64.StdEncoding.EncodeToString(utf16)))
	if code != http.StatusOK || fmt.Sprint(out["saved"]) != "[JZ-003]" || rejectedReasons(out)["JZ-002"] != "duplicate" {
		t.Fatalf("save UTF-16 file = %d %v", code, out)
	}
	code, out, _ = f.do(http.MethodPost, f.counterPath("/"+id+"/codes"), f.ownerA, `{"codes":["JZ-004"," \"JZ-005\" ","9.9E+10"]}`)
	if code != http.StatusOK || out["saved_count"] != float64(2) || out["promo"].(map[string]any)["code_count"] != float64(5) {
		t.Fatalf("save list = %d %v", code, out)
	}
	tooMany := make([]string, shop.MaxCounterPromoUpload+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("M%06d", i)
	}
	raw, _ := json.Marshal(map[string]any{"codes": tooMany})
	if code, body, _ := f.do(http.MethodPost, f.counterPath("/"+id+"/codes"), f.ownerA, string(raw)); code != http.StatusUnprocessableEntity || shopErrCode(body) != "shop.counter_promo_too_many_codes" {
		t.Fatalf("20001 codes = %d %v; want 422", code, body)
	}

	// --- status: one active promo per shop; the storefront field ------------
	if f.storefrontCounterPromo() != nil {
		t.Fatal("storefront shows a counter promo while it is a draft")
	}
	f.patchCounterPromo(id, `{"status":"active"}`)
	sf, ok := f.storefrontCounterPromo().(map[string]any)
	if !ok || sf["partner_name"] != "Jazz Club" || sf["conditions"] != "15% off tickets" || sf["valid_until"] == nil || sf["partner_url"] != "https://jazz.example/tickets" {
		t.Fatalf("storefront counter_promo = %v", f.storefrontCounterPromo())
	}
	other := f.createCounterPromo(`{"name":"Other","partner_name":"Theatre"}`)
	if code, body, _ := f.do(http.MethodPatch, f.counterPath("/"+other), f.ownerA, `{"status":"active"}`); code != http.StatusConflict || shopErrCode(body) != "shop.counter_promo_active_exists" {
		t.Fatalf("second active = %d %v; want 409", code, body)
	}
	if code, body, _ := f.do(http.MethodPatch, f.counterPath("/"+other), f.ownerA, `{"status":"paused"}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("draft -> paused = %d %v; want 422", code, body)
	}

	// --- a paid order gets a code; the CSV lists it -------------------------
	o := f.paidOrder(variant, 1)
	issued, n := f.counterCodeOf(o.ID)
	if issued == "" || n != 1 {
		t.Fatalf("paid order got %q (%d rows)", issued, n)
	}
	code, csvBody, _ := f.do(http.MethodGet, f.counterPath("/"+id+"/codes/issued"), f.ownerA, "")
	csvText, _ := csvBody["_raw"].(string)
	if code != http.StatusOK || !strings.HasPrefix(csvText, "\uFEFF") || !strings.Contains(csvText, fmt.Sprintf("=\"%d\";\"%s\";", o.Number, issued)) {
		t.Fatalf("issued CSV = %d %q", code, csvText)
	}
	if code, body, _ := f.do(http.MethodGet, f.counterPath("/"+id+"/codes/issued"), readOnlyKey, ""); code != http.StatusForbidden {
		t.Fatalf("CSV with shop.read only = %d %v; want 403", code, body)
	}
	if code, list, _ := f.do(http.MethodGet, f.counterPath(""), f.ownerA, ""); code != http.StatusOK || len(list["items"].([]any)) != 2 {
		t.Fatalf("list = %d %v", code, list)
	}
	got = f.counterPromoGet(id)
	if got["issued_count"] != float64(1) || got["free_count"] != float64(4) {
		t.Fatalf("counts after one sale = %v", got)
	}

	// Paused: the storefront hides it and a new order gets nothing.
	f.patchCounterPromo(id, `{"status":"paused"}`)
	if f.storefrontCounterPromo() != nil {
		t.Fatal("storefront shows a paused counter promo")
	}
	o2 := f.paidOrder(variant, 1)
	if c, _ := f.counterCodeOf(o2.ID); c != "" {
		t.Fatalf("order paid while the promo is paused got %q", c)
	}
	// Ended is final.
	f.patchCounterPromo(id, `{"status":"ended"}`)
	if code, body, _ := f.do(http.MethodPatch, f.counterPath("/"+id), f.ownerA, `{"status":"active"}`); code != http.StatusConflict || shopErrCode(body) != "shop.counter_promo_ended" {
		t.Fatalf("ended -> active = %d %v; want 409", code, body)
	}
	if code, body, _ := f.do(http.MethodPost, f.counterPath("/"+id+"/codes"), f.ownerA, `{"text":"NEW1"}`); code != http.StatusConflict {
		t.Fatalf("upload into an ended promo = %d %v; want 409", code, body)
	}

	var audits int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE resource_type = 'shop_counter_promo' AND resource_id = $1`, id).Scan(&audits); err != nil || audits < 5 {
		t.Fatalf("audit rows of the promo = %d (%v); want create, uploads, updates and the export", audits, err)
	}
}

func (f *shopFixture) counterPromoGet(id string) map[string]any {
	f.t.Helper()
	code, body, _ := f.do(http.MethodGet, f.counterPath("/"+id), f.ownerA, "")
	if code != http.StatusOK {
		f.t.Fatalf("GET promo = %d %v", code, body)
	}
	return body
}

// Twenty orders paid at once take twenty different codes; a replayed payment
// event keeps the order's code, and the letter, sent twice, reads the same one.
func TestShopCounterPromo_ConcurrentPaymentsReplayAndLetter(t *testing.T) {
	f := newShopFixture(t)
	counterPromoCleanup(f)
	ctx := context.Background()
	_, variant := f.openShop(1000, 100)
	id := f.createCounterPromo(`{"name":"Race","partner_name":"Partner"}`)
	codes := make([]string, 25)
	for i := range codes {
		codes[i] = fmt.Sprintf("RACE-%02d-%s", i, uuid.NewString()[:4])
	}
	f.uploadCounterCodes(id, codes...)
	f.patchCounterPromo(id, `{"status":"active"}`)

	type paid struct {
		order gen.ShopOrderRow
		event []byte
	}
	var orders []paid
	for i := 0; i < 20; i++ {
		code, body := f.checkout(variant, 1)
		if code != http.StatusCreated {
			t.Fatalf("checkout %d = %d %v", i, code, body)
		}
		o, err := f.q.GetShopOrderByToken(ctx, body["order_token"].(string))
		if err != nil || o.PaymentIntentID == nil {
			t.Fatalf("order: %v", err)
		}
		pi, err := f.q.GetPaymentIntentByID(ctx, *o.PaymentIntentID)
		if err != nil || pi.ProviderPaymentID == nil {
			t.Fatalf("payment intent: %v", err)
		}
		orders = append(orders, paid{o, sessionCompletedEvent(*pi.ProviderPaymentID, "pi_cp_"+uuid.NewString()[:10], "paid")})
	}
	var wg sync.WaitGroup
	errs := make(chan string, len(orders))
	for _, p := range orders {
		wg.Add(1)
		go func(p paid) {
			defer wg.Done()
			code, body := postSignedWebhookTo(t, f.srv, "/v1/payment-intents/webhook/"+f.configA.String(), p.event, f.webhookSecretA)
			if code != http.StatusOK || !strings.Contains(string(body), `"shop_order_updated":true`) {
				errs <- fmt.Sprintf("order %s: %d %s", p.order.ID, code, body)
			}
		}(p)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	if t.Failed() {
		t.FailNow()
	}
	seen := map[string]uuid.UUID{}
	for _, p := range orders {
		o := f.shopOrder(p.order.ID)
		if o.Status != shop.StatusPaid {
			t.Fatalf("order %s is %s", o.ID, o.Status)
		}
		c, n := f.counterCodeOf(o.ID)
		if c == "" || n != 1 {
			t.Fatalf("order %s got %q (%d rows)", o.ID, c, n)
		}
		if prev, dup := seen[c]; dup {
			t.Fatalf("code %s went to %s and %s", c, prev, o.ID)
		}
		seen[c] = o.ID
	}
	if got := f.counterPromoGet(id); got["issued_count"] != float64(20) || got["free_count"] != float64(5) {
		t.Fatalf("counts after 20 sales = %v", got)
	}

	// A replay of the same event, and a provider retry with a new event id.
	first := orders[0]
	before, _ := f.counterCodeOf(first.order.ID)
	postSignedWebhookTo(t, f.srv, "/v1/payment-intents/webhook/"+f.configA.String(), first.event, f.webhookSecretA)
	pi, _ := f.q.GetPaymentIntentByID(ctx, *first.order.PaymentIntentID)
	postSignedWebhookTo(t, f.srv, "/v1/payment-intents/webhook/"+f.configA.String(),
		sessionCompletedEvent(*pi.ProviderPaymentID, "pi_cp_"+uuid.NewString()[:10], "paid"), f.webhookSecretA)
	if after, n := f.counterCodeOf(first.order.ID); after != before || n != 1 {
		t.Fatalf("after replays the order has %q (%d rows); want %q once", after, n, before)
	}

	// The letter, sent and resent, reads the same code.
	jobs := f.emailJobs(first.order.ID)
	if len(jobs) != 1 {
		t.Fatalf("e-mail jobs = %+v", jobs)
	}
	mailer := &recordingMailer{}
	handler := delivery.NewShopEmailHandler(delivery.ShopEmailOptions{
		HandlerOptions: delivery.HandlerOptions{Sender: mailer}, DB: f.pool, ShopBaseURL: "https://shop.platform.test",
	})
	rawJob, _ := json.Marshal(jobs[0])
	if err := handler(ctx, rawJob); err != nil {
		t.Fatalf("letter: %v", err)
	}
	resend := jobs[0]
	resend.Resend = true
	rawJob, _ = json.Marshal(resend)
	if err := handler(ctx, rawJob); err != nil {
		t.Fatalf("resent letter: %v", err)
	}
	if len(mailer.msgs) != 2 {
		t.Fatalf("mails = %d; want 2", len(mailer.msgs))
	}
	if again, n := f.counterCodeOf(first.order.ID); again != before || n != 1 {
		t.Fatalf("after the resend the order has %q (%d rows); want %q", again, n, before)
	}
}

// No code for: an order with a code of an excluded batch, an empty stock, a
// promo outside its window, a subscription order; and a failing issue leaves
// the payment intact.
func TestShopCounterPromo_WhoGetsNothing(t *testing.T) {
	f := newShopFixture(t)
	counterPromoCleanup(f)
	ctx := context.Background()
	_, variant := f.openShop(4500, 50)

	batch := f.createPromoBatch(`{"name":"Partner's buyers","discount_pct":10,"count":2}`)
	batchID := batch["id"].(string)
	partnerCodes := f.batchCodes(batchID)
	other := f.createPromoBatch(`{"name":"Our own","discount_pct":5,"count":1}`)
	ownCode := f.batchCodes(other["id"].(string))[0]

	id := f.createCounterPromo(fmt.Sprintf(`{"name":"Gift","partner_name":"Partner","excluded_batch_ids":[%q]}`, batchID))
	f.uploadCounterCodes(id, "GIFT-1", "GIFT-2", "GIFT-3")
	f.patchCounterPromo(id, `{"status":"active"}`)

	payWith := func(promo string) gen.ShopOrderRow {
		t.Helper()
		e, p := randomShopContact()
		code, body := f.buy(variant, 1, e, p, promo)
		if code != http.StatusCreated {
			t.Fatalf("checkout with %q = %d %v", promo, code, body)
		}
		token := body["order_token"].(string)
		f.pay(token)
		o, err := f.q.GetShopOrderByToken(ctx, token)
		if err != nil || o.Status != shop.StatusPaid {
			t.Fatalf("order after payment: %+v %v", o, err)
		}
		return o
	}

	// A code of the excluded batch: nothing. A code of another batch: a gift.
	if c, _ := f.counterCodeOf(payWith(partnerCodes[0]).ID); c != "" {
		t.Fatalf("a buyer of the partner's batch got %q", c)
	}
	if c, _ := f.counterCodeOf(payWith(ownCode).ID); c == "" {
		t.Fatal("a buyer with a code of a batch the promo does not name got nothing")
	}

	// A subscription order never gets one, even with free codes.
	o := payWith("")
	if c, _ := f.counterCodeOf(o.ID); c == "" {
		t.Fatal("a plain paid order got nothing")
	}
	sub := o
	sub.ID = uuid.New()
	sub.Origin = shop.OriginSubscription
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c, err := shop.IssueCounterPromoTx(ctx, tx, sub)
	_ = tx.Rollback(ctx)
	if err != nil || c != "" {
		t.Fatalf("subscription order: %q %v; want nothing", c, err)
	}

	// The last free code, then an empty stock: the order is paid, its letter
	// queued, no code.
	if c, _ := f.counterCodeOf(payWith("").ID); c == "" {
		t.Fatal("the last free code was not issued")
	}
	if got := f.counterPromoGet(id); got["free_count"] != float64(0) {
		t.Fatalf("free codes = %v; want 0", got["free_count"])
	}
	empty := payWith("")
	if c, _ := f.counterCodeOf(empty.ID); c != "" || len(f.emailJobs(empty.ID)) != 1 {
		t.Fatalf("empty stock: code %q, letters %d", c, len(f.emailJobs(empty.ID)))
	}

	// Outside the window: before valid_from and after valid_until.
	f.uploadCounterCodes(id, "GIFT-4", "GIFT-5")
	f.patchCounterPromo(id, `{"valid_from":"2099-01-01T00:00:00Z"}`)
	if c, _ := f.counterCodeOf(payWith("").ID); c != "" {
		t.Fatalf("before valid_from got %q", c)
	}
	f.patchCounterPromo(id, `{"valid_from":null,"valid_until":"2001-01-01T00:00:00Z"}`)
	if got := f.counterPromoGet(id); got["effective_status"] != "expired" {
		t.Fatalf("effective_status = %v; want expired", got["effective_status"])
	}
	if c, _ := f.counterCodeOf(payWith("").ID); c != "" {
		t.Fatalf("after valid_until got %q", c)
	}

	// A failing issue (a trigger refuses the write) rolls back alone: the
	// order is paid and its letter queued.
	f.patchCounterPromo(id, `{"valid_until":null}`)
	if c, _ := f.counterCodeOf(payWith("").ID); c == "" {
		t.Fatal("back inside the window, a paid order got nothing")
	}
	fn := "cp_fail_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	f.exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.counter_promo_id = '%s' THEN RAISE EXCEPTION 'counter promo issue refused by the test'; END IF;
    RETURN NEW;
END $$`, fn, id))
	f.exec(fmt.Sprintf(`CREATE TRIGGER %s BEFORE UPDATE ON shop_counter_promo_codes FOR EACH ROW EXECUTE FUNCTION %s()`, fn, fn))
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON shop_counter_promo_codes`, fn))
		_, _ = f.pool.Exec(context.Background(), fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, fn))
	})
	broken := payWith("")
	if c, _ := f.counterCodeOf(broken.ID); c != "" || len(f.emailJobs(broken.ID)) != 1 || f.outboxCount("v1.shop.order.paid", broken.ID) != 1 {
		t.Fatalf("failing issue: code %q, letters %d, paid events %d", c, len(f.emailJobs(broken.ID)), f.outboxCount("v1.shop.order.paid", broken.ID))
	}
	if got := f.counterPromoGet(id); got["free_count"] != float64(1) {
		t.Fatalf("free codes after the failed issue = %v; want 1", got["free_count"])
	}
}
