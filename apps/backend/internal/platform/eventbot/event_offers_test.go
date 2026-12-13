package eventbot

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tgbot "github.com/go-telegram/bot"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
)

// eoStub is the event shop offers API of arena: it holds one list with a
// version, answers the shop's products, and records every PUT with its
// If-Match. getStatus and putStatus make a call fail with the given code.
type eoStub struct {
	mu       sync.Mutex
	version  string
	offers   []map[string]any
	products []map[string]any

	getStatus, putStatus int
	getCode, putCode     string

	gets, puts  int
	lastMatch   string
	lastPut     map[string]any
	putBodies   []map[string]any
	titleByProd map[string]string
}

func eoOffer(id uuid.UUID, title string, max, cutoff int, reason string, prices ...int64) map[string]any {
	vars := []map[string]any{}
	for _, p := range prices {
		vars = append(vars, map[string]any{"id": uuid.NewString(), "title": "v", "price_minor": p, "available": 5})
	}
	o := map[string]any{
		"product_id": id.String(), "position": 0, "max_per_order": max, "cutoff_minutes": cutoff,
		"product":  map[string]any{"title": title, "slug": "s", "status": "active", "kind": "physical", "image": nil},
		"variants": vars, "sellable": reason == "", "unsellable_reason": nil,
	}
	if reason != "" {
		o["unsellable_reason"] = reason
	}
	return o
}

func eoProduct(id uuid.UUID, title, kind, status string) map[string]any {
	return map[string]any{"id": id.String(), "title": title, "kind": kind, "status": status}
}

func newEoStub(offers []map[string]any, products []map[string]any) *eoStub {
	s := &eoStub{version: "1.1", offers: offers, products: products, titleByProd: map[string]string{}}
	for _, p := range products {
		s.titleByProd[p["id"].(string)] = p["title"].(string)
	}
	for _, o := range offers {
		s.titleByProd[o["product_id"].(string)] = o["product"].(map[string]any)["title"].(string)
	}
	return s
}

func (s *eoStub) fail(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":{"code":"` + code + `","message":"m"}}`))
}

func (s *eoStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/shop/products"):
		if r.URL.Query().Get("status") != "active" {
			s.fail(w, http.StatusBadRequest, "bad_query")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"products": s.products})
	case r.Method == http.MethodGet:
		s.gets++
		if s.getStatus != 0 {
			s.fail(w, s.getStatus, s.getCode)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"version": s.version, "currency": "EUR", "offers": s.offers})
	case r.Method == http.MethodPut:
		s.puts++
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		s.lastMatch, s.lastPut = r.Header.Get("If-Match"), body
		s.putBodies = append(s.putBodies, body)
		if s.putStatus != 0 {
			s.fail(w, s.putStatus, s.putCode)
			return
		}
		var next []map[string]any
		for _, raw := range body["offers"].([]any) {
			in := raw.(map[string]any)
			max, cut := 6, 1440
			if v, ok := in["max_per_order"].(float64); ok {
				max = int(v)
			}
			if v, ok := in["cutoff_minutes"].(float64); ok {
				cut = int(v)
			}
			id, _ := uuid.Parse(in["product_id"].(string))
			next = append(next, eoOffer(id, s.titleByProd[id.String()], max, cut, "", 1000))
		}
		s.offers, s.version = next, "2.2"
		_ = json.NewEncoder(w).Encode(map[string]any{"version": s.version, "currency": "EUR", "offers": s.offers})
	}
}

func eoTestBot(t *testing.T, s *eoStub) (*Bot, *feedStub) {
	t.Helper()
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(s)
	t.Cleanup(api.Close)
	stub := &feedStub{}
	tgSrv := httptest.NewServer(http.HandlerFunc(stub.serve))
	t.Cleanup(tgSrv.Close)
	tg, err := tgbot.New("123:test", tgbot.WithServerURL(tgSrv.URL), tgbot.WithSkipGetMe())
	if err != nil {
		t.Fatal(err)
	}
	feed := newFeedMemory()
	feed.boot -= 10
	return &Bot{
		tg: tg, texts: NewTexts(bundle), arena: NewArenaClient(api.URL, "", nil), feed: feed,
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		dialogs: newMemDialogStore(&testClock{t: time.Now()}),
	}, stub
}

func eoOwner(org uuid.UUID) *Identity {
	return &Identity{Current: &Membership{OrgID: org, Role: membershipRoleOwner, Modules: []string{shopModuleName}}}
}

type eoFixture struct {
	t              *testing.T
	org, ev        uuid.UUID
	wine, oil, jam uuid.UUID
	s              *eoStub
	b              *Bot
	tg             *feedStub
}

// eoNew is a list with two offers (wine and olive oil) and a shop with a third
// product (jam), a digital one and an archived one.
func eoNew(t *testing.T) *eoFixture {
	f := &eoFixture{t: t, org: uuid.New(), ev: uuid.New(), wine: uuid.New(), oil: uuid.New(), jam: uuid.New()}
	f.s = newEoStub(
		[]map[string]any{
			eoOffer(f.wine, "Red <wine>", 6, 1440, "", 1500, 2500),
			eoOffer(f.oil, "Olive oil", 2, 360, "out_of_stock", 900),
		},
		[]map[string]any{
			eoProduct(f.wine, "Red <wine>", "physical", "active"),
			eoProduct(f.oil, "Olive oil", "physical", "active"),
			eoProduct(f.jam, "Fig jam", "physical", "active"),
			eoProduct(uuid.New(), "E-book", "digital", "active"),
			eoProduct(uuid.New(), "Old thing", "physical", "archived"),
		})
	f.b, f.tg = eoTestBot(t, f.s)
	return f
}

func (f *eoFixture) press(kind string, rest ...string) (string, []string) {
	f.b.eoPress(context.Background(), 42, 10, eoOwner(f.org), "jwt", append([]string{kind, f.ev.String()}, rest...))
	return lastCall(f.t, f.tg)
}

func putOffers(t *testing.T, s *eoStub) []map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]any
	for _, raw := range s.lastPut["offers"].([]any) {
		out = append(out, raw.(map[string]any))
	}
	return out
}

// The list shows each product with its price, limit and cutoff, a reason line
// for a product that cannot sell, and the buttons of each product.
func TestEventOffers_ListRender(t *testing.T) {
	f := eoNew(t)
	text, data := f.press("o")
	for _, want := range []string{"Shop at the event", "Red &lt;wine&gt;", "from", "Up to 6 in one order", "Sales stop 1 d before", "Olive oil", "Up to 2 in one order", "Sales stop 6 h before", "out of stock"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
	for _, p := range []uuid.UUID{f.wine, f.oil} {
		for _, kind := range []string{"l", "c", "r"} {
			if want := eoData(kind, f.ev, eoShort(p)); !trContains(data, want) {
				t.Errorf("no %s in %v", want, data)
			}
		}
	}
	if !trContains(data, eoData("a", f.ev, "1")) || !trContains(data, helpData(hpOffers, f.ev.String())) || !trContains(data, eoBack(f.ev)) {
		t.Errorf("add, help or back is missing: %v", data)
	}
	for _, d := range data {
		if len([]byte(d)) > 64 {
			t.Errorf("callback %q is %d bytes", d, len([]byte(d)))
		}
	}
}

func TestEventOffers_EmptyList(t *testing.T) {
	f := eoNew(t)
	f.s.offers = nil
	text, data := f.press("o")
	if !strings.Contains(text, "The list is empty") || !trContains(data, eoData("a", f.ev, "1")) {
		t.Errorf("text = %q, buttons = %v", text, data)
	}
}

// The picker offers the active physical products that are not offered yet.
func TestEventOffers_PickerAndAdd(t *testing.T) {
	f := eoNew(t)
	_, data := f.press("a", "1")
	if !trContains(data, eoData("p", f.ev, eoShort(f.jam))) {
		t.Fatalf("jam is not offered: %v", data)
	}
	for _, p := range []uuid.UUID{f.wine, f.oil} {
		if trContains(data, eoData("p", f.ev, eoShort(p))) {
			t.Errorf("an offered product is offered again: %v", data)
		}
	}
	if n := len(data); n != 2 { // jam and the way back: the digital and the archived product are not offered
		t.Errorf("%d buttons: %v", n, data)
	}

	text, _ := f.press("p", eoShort(f.jam))
	if f.s.lastMatch != `"1.1"` {
		t.Errorf("If-Match = %q", f.s.lastMatch)
	}
	got := putOffers(t, f.s)
	if len(got) != 3 || got[0]["product_id"] != f.wine.String() || got[1]["product_id"] != f.oil.String() || got[2]["product_id"] != f.jam.String() {
		t.Fatalf("PUT offers = %v", got)
	}
	if got[0]["max_per_order"] != float64(6) || got[1]["cutoff_minutes"] != float64(360) {
		t.Errorf("the settings of the offers that stay were not kept: %v", got)
	}
	if !strings.Contains(text, "Product added") || !strings.Contains(text, "Fig jam") {
		t.Errorf("text = %q", text)
	}
}

func TestEventOffers_PickerPagesAndNothingToAdd(t *testing.T) {
	f := eoNew(t)
	var products []map[string]any
	for i := 0; i < eoPageSize+3; i++ {
		products = append(products, eoProduct(uuid.New(), "P", "physical", "active"))
	}
	f.s.products, f.s.offers = products, nil
	_, data := f.press("a", "1")
	if !trContains(data, eoData("a", f.ev, "2")) || trContains(data, eoData("a", f.ev, "0")) {
		t.Errorf("page 1 buttons: %v", data)
	}
	_, data = f.press("a", "2")
	if !trContains(data, eoData("a", f.ev, "1")) || trContains(data, eoData("a", f.ev, "3")) {
		t.Errorf("page 2 buttons: %v", data)
	}

	f.s.products = nil
	text, data := f.press("a", "1")
	if !strings.Contains(text, "no active physical products") || len(data) != 1 {
		t.Errorf("text = %q, buttons = %v", text, data)
	}
}

func TestEventOffers_Remove(t *testing.T) {
	f := eoNew(t)
	text, _ := f.press("r", eoShort(f.wine))
	got := putOffers(t, f.s)
	if len(got) != 1 || got[0]["product_id"] != f.oil.String() || got[0]["max_per_order"] != float64(2) {
		t.Errorf("PUT offers = %v", got)
	}
	if !strings.Contains(text, "Product removed") {
		t.Errorf("text = %q", text)
	}
	// the last one goes: the list is sent as [], not omitted
	f.press("r", eoShort(f.oil))
	if raw, ok := f.s.lastPut["offers"].([]any); !ok || len(raw) != 0 {
		t.Errorf("PUT offers = %v", f.s.lastPut["offers"])
	}
}

func TestEventOffers_Limit(t *testing.T) {
	f := eoNew(t)
	text, data := f.press("l", eoShort(f.oil))
	if !strings.Contains(text, "Olive oil") {
		t.Errorf("the question does not name the product: %q", text)
	}
	for _, n := range eoLimits {
		if !trContains(data, eoData("L", f.ev, eoShort(f.oil), strconv.Itoa(n))) {
			t.Errorf("limit %d is not offered: %v", n, data)
		}
	}
	text, _ = f.press("L", eoShort(f.oil), "12")
	got := putOffers(t, f.s)
	if got[1]["max_per_order"] != float64(12) || got[1]["cutoff_minutes"] != float64(360) || got[0]["max_per_order"] != float64(6) {
		t.Errorf("PUT offers = %v", got)
	}
	if !strings.Contains(text, "Limit saved") {
		t.Errorf("text = %q", text)
	}
	// a number the screen never offered changes nothing
	puts := f.s.puts
	f.press("L", eoShort(f.oil), "50")
	if f.s.puts != puts {
		t.Error("a limit that was never offered was sent")
	}
}

func TestEventOffers_Cutoff(t *testing.T) {
	f := eoNew(t)
	_, data := f.press("c", eoShort(f.wine))
	for _, m := range eoCutoffs {
		if !trContains(data, eoData("C", f.ev, eoShort(f.wine), strconv.Itoa(m))) {
			t.Errorf("cutoff %d is not offered: %v", m, data)
		}
	}
	text, _ := f.press("C", eoShort(f.wine), "4320")
	got := putOffers(t, f.s)
	if got[0]["cutoff_minutes"] != float64(4320) || got[0]["max_per_order"] != float64(6) || got[1]["cutoff_minutes"] != float64(360) {
		t.Errorf("PUT offers = %v", got)
	}
	if !strings.Contains(text, "Sales stop time saved") || !strings.Contains(text, "3 d") {
		t.Errorf("text = %q", text)
	}
}

// A list that moved on answers 409: the bot reads it again and says so, and
// the change is not repeated by itself.
func TestEventOffers_ConflictReadsAgain(t *testing.T) {
	f := eoNew(t)
	f.s.putStatus, f.s.putCode = http.StatusConflict, "event_shop.changed"
	gets := f.s.gets
	text, data := f.press("r", eoShort(f.wine))
	if !strings.Contains(text, "Someone changed this list") || !strings.Contains(text, "Red &lt;wine&gt;") {
		t.Errorf("text = %q", text)
	}
	if f.s.gets != gets+2 || f.s.puts != 1 {
		t.Errorf("gets %d (was %d), puts %d", f.s.gets, gets, f.s.puts)
	}
	if !trContains(data, eoData("a", f.ev, "1")) {
		t.Errorf("the list is not drawn again: %v", data)
	}
}

func TestEventOffers_RefusalsAreSaidPlainly(t *testing.T) {
	for code, want := range map[string]string{
		"event_shop.product_not_allowed": "cannot be offered",
		"event_shop.currency_mismatch":   "currency",
		"event_shop.too_many_offers":     "list is full",
	} {
		f := eoNew(t)
		f.s.putStatus, f.s.putCode = http.StatusUnprocessableEntity, code
		text, _ := f.press("p", eoShort(f.jam))
		if !strings.Contains(text, want) || !strings.Contains(text, "Red &lt;wine&gt;") {
			t.Errorf("%s: text = %q", code, text)
		}
	}
}

// A product that is no longer in the list (removed elsewhere) changes nothing.
func TestEventOffers_GoneProductSendsNothing(t *testing.T) {
	f := eoNew(t)
	text, _ := f.press("r", eoShort(uuid.New()))
	if f.s.puts != 0 || !strings.Contains(text, "no longer in the list") {
		t.Errorf("puts = %d, text = %q", f.s.puts, text)
	}
}

// A closed shop module is said as it is, never as a generic error.
func TestEventOffers_ModuleNotEnabled(t *testing.T) {
	f := eoNew(t)
	f.s.getStatus, f.s.getCode = http.StatusNotFound, "shop.module_not_enabled"
	text, _ := f.press("o")
	if !strings.Contains(text, "Shop module is not connected") {
		t.Errorf("text = %q", text)
	}
	f.s.getStatus, f.s.getCode = http.StatusForbidden, "auth.forbidden"
	text, _ = f.press("o")
	if strings.Contains(text, "Red") || text == "" {
		t.Errorf("a refused read showed %q", text)
	}
}

// The button is on the sales group only for a person who may use it and only
// while the shop module is connected.
func TestEventOffers_ButtonVisibility(t *testing.T) {
	t.Parallel()
	b := ecTestBot(t)
	ev := uuid.New()
	want := eoData("o", ev)
	f := cardFacts{Status: "published", SalesState: "on_sale", Dates: 1, SingleLive: true}
	with := func(role, mode string, mods ...string) *Identity {
		return &Identity{Current: &Membership{Role: role, Modules: mods, ShopMode: mode}}
	}
	for name, c := range map[string]struct {
		id   *Identity
		show bool
	}{
		"owner with the module":      {with(membershipRoleOwner, "", shopModuleName), true},
		"manager with the module":    {with(membershipRoleManager, shopModeFull), true},
		"owner without the module":   {with(membershipRoleOwner, ""), false},
		"owner, orders only":         {with(membershipRoleOwner, shopModeOrdersOly), false},
		"agent with the module":      {with("agent", "", shopModuleName), false},
		"operator with the module":   {&Identity{Superadmin: true, Current: &Membership{Role: "agent", Modules: []string{shopModuleName}}}, true},
		"operator without a module":  {&Identity{Superadmin: true, Current: &Membership{Role: "agent"}}, false},
		"no organization chosen yet": {&Identity{}, false},
	} {
		if got := trContains(flat(b.cardGroupRows("en", c.id, ev, cardGroupSales, f)), want); got != c.show {
			t.Errorf("%s: button shown = %v, want %v", name, got, c.show)
		}
	}
}

// A person without the right gets the refusal, and no call leaves the bot.
func TestEventOffers_PressWithoutRights(t *testing.T) {
	f := eoNew(t)
	agent := &Identity{Current: &Membership{OrgID: f.org, Role: "agent", Modules: []string{shopModuleName}}}
	f.b.eoPress(context.Background(), 42, 10, agent, "jwt", []string{"r", f.ev.String(), eoShort(f.wine)})
	text, _ := lastCall(t, f.tg)
	if f.s.puts != 0 || f.s.gets != 0 || !strings.Contains(text, "does not include") {
		t.Errorf("gets %d puts %d text %q", f.s.gets, f.s.puts, text)
	}
	noShop := &Identity{Current: &Membership{OrgID: f.org, Role: membershipRoleOwner}}
	f.b.eoPress(context.Background(), 42, 11, noShop, "jwt", []string{"o", f.ev.String()})
	if f.s.gets != 0 {
		t.Error("a call was made for an organization without the module")
	}
}

// Every callback of every screen of this dialog fits Telegram's 64 bytes, and
// the help of the screen lists the buttons the screen has.
func TestEventOffers_CallbacksFitAndHelpFollowsTheKeyboard(t *testing.T) {
	f := eoNew(t)
	for _, kind := range [][]string{{"o"}, {"a", "1"}, {"l", eoShort(f.wine)}, {"c", eoShort(f.wine)}} {
		_, data := f.press(kind[0], kind[1:]...)
		for _, d := range data {
			if len([]byte(d)) > 64 {
				t.Errorf("%v: callback %q is %d bytes", kind, d, len([]byte(d)))
			}
		}
	}
	if got := f.b.eoItems("en", f.ev, nil).ids(); len(got) != 1 || got[0] != "eo.add" {
		t.Errorf("empty list ids = %v", got)
	}
	var offers []openapi.EventShopOffer
	for _, p := range []uuid.UUID{f.wine, f.oil} {
		offers = append(offers, openapi.EventShopOffer{ProductId: p})
	}
	items := f.b.eoItems("en", f.ev, offers)
	if got := items.ids(); len(got) != 2 || got[1] != "eo.offer" || len(items[1].Rows) != 2 || len(items[1].Rows[0]) != 3 {
		t.Errorf("ids = %v, rows of the offers = %v", got, items[1].Rows)
	}
}
