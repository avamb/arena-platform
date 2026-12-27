package eventbot

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/doorbutton"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
)

type ctlCall struct {
	method, path string
	body         map[string]any
}

// ctlAPI is a fake arena-api of the controllers' routes.
type ctlAPI struct {
	mu       sync.Mutex
	calls    []ctlCall
	org      uuid.UUID
	event    uuid.UUID
	sessions []uuid.UUID
	pass     ScannerPass
	standing []ScannerController
	mailCode int // status of send-email
}

func (a *ctlAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	call := ctlCall{method: r.Method, path: r.URL.Path}
	_ = json.Unmarshal(raw, &call.body)
	a.calls = append(a.calls, call)
	w.Header().Set("Content-Type", "application/json")
	org := "/v1/organizations/" + a.org.String()
	pass := org + "/scanner/passes/" + a.pass.Id.String()
	start := time.Date(2099, 5, 1, 17, 0, 0, 0, time.UTC)
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	link := openapi.ScannerPairingLink{Code: "ABCD2345", Link: "https://api.test/scan/pair#ABCD2345"}
	switch {
	case r.URL.Path == org+"/events":
		reply(openapi.EventListResponse{Events: []openapi.EventItem{{Id: a.event, Name: "Show <1>"}}})
	case r.URL.Path == org+"/events/"+a.event.String()+"/sessions":
		var out []openapi.SessionItem
		for i, id := range a.sessions {
			at := start.AddDate(0, 0, i)
			out = append(out, openapi.SessionItem{Id: id, EventId: a.event, StartAt: at, EndAt: at.Add(2 * time.Hour), Status: "scheduled"})
		}
		reply(openapi.SessionListResponse{Sessions: out})
	case r.URL.Path == org+"/scanner-overview":
		ov := ScannerOverview{Standing: a.standing}
		for i, id := range a.sessions {
			ov.Sessions = append(ov.Sessions, ScannerOverviewDate{
				SessionID: id, EventID: a.event, EventName: "Show <1>", StartAt: start.AddDate(0, 0, i),
				Timezone: "Europe/Madrid", VenueName: "Hall", PhonesConnected: 1,
				Controllers: []ScannerController{{PassID: a.pass.Id, Name: "Anna", Kind: "standard", PhonesConnected: 1, MaxDevices: 1}},
			})
		}
		reply(ov)
	case r.URL.Path == org+"/scanner/passes" && r.Method == http.MethodPost:
		w.WriteHeader(http.StatusCreated)
		reply(ScannerPassCreated{Pass: a.pass, Pairing: link})
	case r.URL.Path == org+"/scanner/passes":
		reply(map[string]any{"passes": []ScannerPass{a.pass}})
	case r.URL.Path == pass && r.Method == http.MethodDelete:
		now := time.Now()
		a.pass.RevokedAt = &now
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == pass:
		reply(a.pass)
	case r.URL.Path == pass+"/link":
		reply(link)
	case r.URL.Path == pass+"/send-email":
		if a.mailCode != 0 {
			w.WriteHeader(a.mailCode)
			reply(map[string]any{"error": map[string]any{"code": "scanner_pass.email_limit"}})
			return
		}
		w.WriteHeader(http.StatusAccepted)
	case strings.HasPrefix(r.URL.Path, org) && strings.Contains(r.URL.Path, "pairing"):
		w.WriteHeader(http.StatusCreated)
		reply(link)
	case r.URL.Path == org+"/scanner/events/"+a.event.String()+"/privacy":
		reply(map[string]bool{"enabled": false})
	default:
		w.WriteHeader(http.StatusNotFound)
		reply(map[string]any{"error": map[string]any{"code": "not_found"}})
	}
}

// writes are the calls that changed something.
func (a *ctlAPI) writes() []ctlCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []ctlCall
	for _, c := range a.calls {
		if c.method != http.MethodGet {
			out = append(out, c)
		}
	}
	return out
}

type ctlRun struct {
	t    *testing.T
	b    *Bot
	tg   *feedStub
	api  *ctlAPI
	id   *Identity
	from *models.User
}

func newCtlRun(t *testing.T, dates int) *ctlRun {
	t.Helper()
	b, stub := newFeedBot(t)
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatal(err)
	}
	b.texts = NewTexts(bundle)
	b.wizard = NewWizard(b.texts, nil)
	b.dialogs = newMemDialogStore(&testClock{t: time.Now()})
	api := &ctlAPI{org: uuid.New(), event: uuid.New()}
	for i := 0; i < dates; i++ {
		api.sessions = append(api.sessions, uuid.New())
	}
	api.pass = ScannerPass{ScannerPass: openapi.ScannerPass{Id: uuid.New(), Label: "Anna", Kind: "standard", MaxDevices: 1}}
	srv := httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(srv.Close)
	b.arena = NewArenaClient(srv.URL, "", nil)
	id := &Identity{Link: gen.BotTelegramLinkRow{TelegramUserID: 42, Locale: "ru"}, Current: &Membership{OrgID: api.org, Role: membershipRoleOwner}}
	id.Memberships = []Membership{*id.Current}
	return &ctlRun{t: t, b: b, tg: stub, api: api, id: id, from: &models.User{ID: 42}}
}

func (r *ctlRun) press(data string) {
	r.t.Helper()
	if len(data) > 64 {
		r.t.Fatalf("callback data over 64 bytes: %s", data)
	}
	r.b.spRoute(context.Background(), 42, 7, r.from, r.id, "jwt", strings.TrimPrefix(data, "sp:"))
}

func (r *ctlRun) typed(text string) bool {
	return r.b.spTyped(context.Background(), 42, r.from, r.id, "jwt", text)
}

// screen is the last message with a keyboard.
func (r *ctlRun) screen() (string, []models.InlineKeyboardButton) {
	r.t.Helper()
	calls := r.tg.all()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].method != "sendMessage" {
			continue
		}
		var kb models.InlineKeyboardMarkup
		_ = json.Unmarshal([]byte(calls[i].markup), &kb)
		var flatRows []models.InlineKeyboardButton
		for _, row := range kb.InlineKeyboard {
			for _, btn := range row {
				if len(btn.CallbackData) > 64 {
					r.t.Errorf("callback data over 64 bytes: %s", btn.CallbackData)
				}
				flatRows = append(flatRows, btn)
			}
		}
		return calls[i].text, flatRows
	}
	r.t.Fatal("no message")
	return "", nil
}

func (r *ctlRun) has(data string) bool {
	_, buttons := r.screen()
	for _, btn := range buttons {
		if btn.CallbackData == data {
			return true
		}
	}
	return false
}

func TestControllers_AddForEventTakesAllUpcomingDatesOnce(t *testing.T) {
	r := newCtlRun(t, 2)
	ev := r.api.event.String()
	r.press("sp:n:" + ev)
	if !r.has("sp:ne:"+ev) || !r.has("sp:ns") {
		t.Fatal("the choice offers this event or permanent")
	}
	r.press("sp:ne:" + ev)
	text, _ := r.screen()
	if !strings.Contains(text, "все будущие даты этого мероприятия (2)") || !strings.Contains(text, "Show &lt;1&gt;") {
		t.Fatalf("name question: %s", text)
	}
	if !r.typed("  Анна   Б ") {
		t.Fatal("name not taken")
	}
	if r.typed("Анна Б") {
		t.Fatal("a second message must not be taken as a name")
	}
	w := r.api.writes()
	if len(w) != 1 || w[0].method != http.MethodPost {
		t.Fatalf("one POST, got %+v", w)
	}
	body := w[0].body
	if body["controller_name"] != "Анна Б" || len(body["sessions"].([]any)) != 2 {
		t.Fatalf("body: %v", body)
	}
	for _, key := range []string{"max_devices", "label", "kind", "valid_from", "valid_until"} {
		if _, sent := body[key]; sent {
			t.Errorf("%s must be left to the server: %v", key, body)
		}
	}
	text, buttons := r.screen()
	if !strings.Contains(text, "ABCD2345") || !strings.Contains(text, "два телефона") {
		t.Fatalf("ready screen: %s", text)
	}
	var urls []string
	for _, btn := range buttons {
		if btn.URL != "" {
			urls = append(urls, btn.URL)
		}
	}
	if len(urls) != 2 || !strings.HasPrefix(urls[0], "https://t.me/share/url?url=https%3A%2F%2Fapi.test%2Fscan%2Fpair%23ABCD2345&text=") ||
		!strings.HasPrefix(urls[1], "https://wa.me/?text=") || !strings.Contains(urls[1], "%23ABCD2345") {
		t.Fatalf("share buttons: %v", urls)
	}
	if !r.has("sp:em:"+r.api.pass.Id.String()) || !r.has("sp:ne:"+ev) {
		t.Fatal("e-mail and add another")
	}
}

func TestControllers_AddForDate(t *testing.T) {
	r := newCtlRun(t, 2)
	sid := r.api.sessions[1].String()
	r.press("sp:a:" + sid)
	r.press("sp:nd:" + sid)
	r.typed("Petr")
	w := r.api.writes()
	if len(w) != 1 || len(w[0].body["sessions"].([]any)) != 1 ||
		w[0].body["sessions"].([]any)[0].(map[string]any)["session_id"] != sid {
		t.Fatalf("one date only: %+v", w)
	}
}

func TestControllers_AddPermanent(t *testing.T) {
	r := newCtlRun(t, 1)
	r.press("sp:ns")
	r.typed("Olga")
	if len(r.api.writes()) != 0 || !r.has("sp:u:0") || !r.has("sp:u:12") || !r.has("sp:u:d") {
		t.Fatal("the term is asked before anything is made")
	}
	r.press("sp:u:0")
	r.press("sp:u:0") // the second tap of a double tap
	w := r.api.writes()
	if len(w) != 1 || w[0].body["kind"] != "standing" || w[0].body["controller_name"] != "Olga" {
		t.Fatalf("one standing pass: %+v", w)
	}
	for _, key := range []string{"sessions", "valid_from", "valid_until"} {
		if _, sent := w[0].body[key]; sent {
			t.Errorf("no end date sends no %s", key)
		}
	}
}

func TestControllers_PermanentTermAndOwnDate(t *testing.T) {
	r := newCtlRun(t, 1)
	r.press("sp:ns")
	r.typed("Olga")
	r.press("sp:u:d")
	_, buttons := r.screen()
	calendar := false
	for _, btn := range buttons {
		calendar = calendar || strings.HasPrefix(btn.CallbackData, "sp:cd:cal:")
	}
	if !calendar {
		t.Fatal("no calendar")
	}
	r.typed("20.12.2099")
	if len(r.api.writes()) != 0 {
		t.Fatal("a typed date is confirmed first")
	}
	r.press("sp:cd:dc:2099-12-20")
	w := r.api.writes()
	if len(w) != 1 || w[0].body["valid_until"] != "2099-12-20T22:59:00Z" || w[0].body["valid_from"] == nil {
		t.Fatalf("end of the chosen day in the venue's zone: %+v", w)
	}

	r = newCtlRun(t, 1)
	r.press("sp:ns")
	r.typed("Olga")
	r.press("sp:u:3")
	until, err := time.Parse(time.RFC3339, r.api.writes()[0].body["valid_until"].(string))
	if err != nil || time.Until(until) < 85*24*time.Hour || time.Until(until) > 93*24*time.Hour {
		t.Fatalf("3 months: %v %v", until, err)
	}
}

func TestControllers_ParallelNamesMakeOnePass(t *testing.T) {
	r := newCtlRun(t, 1)
	r.press("sp:ne:" + r.api.event.String())
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.typed("Anna")
		}()
	}
	wg.Wait()
	if n := len(r.api.writes()); n != 1 {
		t.Fatalf("passes made: %d", n)
	}
}

func TestControllers_SendByEmail(t *testing.T) {
	r := newCtlRun(t, 1)
	pid := r.api.pass.Id.String()
	r.press("sp:ne:" + r.api.event.String())
	r.typed("Anna")
	r.press("sp:em:" + pid)
	r.typed("not an address")
	if len(r.api.writes()) != 1 {
		t.Fatal("a bad address reached the API")
	}
	r.typed("anna@example.test")
	w := r.api.writes()
	if len(w) != 2 || !strings.HasSuffix(w[1].path, pid+"/send-email") || w[1].body["code"] != "ABCD2345" ||
		w[1].body["email"] != "anna@example.test" || w[1].body["locale"] != "ru" {
		t.Fatalf("send-email: %+v", w)
	}
	if text, _ := r.screen(); !strings.Contains(text, "anna@example.test") {
		t.Fatalf("confirmation: %s", text)
	}
	r.api.mailCode = http.StatusTooManyRequests
	r.press("sp:em:" + pid)
	r.typed("anna@example.test")
	if text, _ := r.screen(); !strings.Contains(text, "Слишком много писем") {
		t.Fatalf("limit: %s", text)
	}
}

func TestControllers_SendWithoutAHeldLinkOffersANewOne(t *testing.T) {
	r := newCtlRun(t, 1)
	pid := r.api.pass.Id.String()
	r.press("sp:em:" + pid)
	if !r.has("sp:ln:"+pid) || r.typed("anna@example.test") {
		t.Fatal("an expired dialog offers a new link and waits for no address")
	}
}

func TestControllers_NewLinkKeepsOrReplacesThePhone(t *testing.T) {
	r := newCtlRun(t, 1)
	r.api.pass.Accepted = 1
	r.api.pass.Sessions = []openapi.ScannerAppPassSession{{SessionId: r.api.sessions[0], EventId: r.api.event, AllTiers: true}}
	pid := r.api.pass.Id.String()
	r.press("sp:v:" + pid)
	for _, data := range []string{"sp:snd:" + pid, "sp:ln:" + pid, "sp:cfg:" + pid, "sp:off:" + pid} {
		if !r.has(data) {
			t.Errorf("card has no %s", data)
		}
	}
	r.press("sp:ln:" + pid)
	if len(r.api.writes()) != 0 || !r.has("sp:lr:"+pid) || !r.has("sp:lk:"+pid) {
		t.Fatal("a connected phone is asked about first")
	}
	r.press("sp:lr:" + pid)
	w := r.api.writes()
	if len(w) != 1 || w[0].body["replace_device"] != true {
		t.Fatalf("replace: %+v", w)
	}
	r.press("sp:lk:" + pid)
	if w = r.api.writes(); len(w) != 2 || w[1].body != nil {
		t.Fatalf("keep sends no body: %+v", w)
	}
	// The link is held now: "Send" shows the ready screen without a new one.
	r.press("sp:snd:" + pid)
	if len(r.api.writes()) != 2 || !r.has("sp:em:"+pid) {
		t.Fatal("send uses the held link")
	}
}

// A new link turns a controller on, so nothing but the button that says so may
// make one for a controller that is off.
func TestControllers_SendOfATurnedOffControllerDoesNotTurnItOn(t *testing.T) {
	r := newCtlRun(t, 1)
	off := time.Now().Add(-time.Hour)
	r.api.pass.RevokedAt = &off
	pid := r.api.pass.Id.String()
	for _, data := range []string{"sp:snd:" + pid, "sp:ln:" + pid, "sp:lk:" + pid, "sp:lr:" + pid} {
		r.press(data)
		if text, _ := r.screen(); len(r.api.writes()) != 0 || !r.has("sp:on:"+pid) || !strings.Contains(text, "Контролёр выключен") {
			t.Fatalf("%s: %+v\n%s", data, r.api.writes(), text)
		}
	}
	r.press("sp:v:" + pid)
	if !r.has("sp:on:"+pid) || r.has("sp:ln:"+pid) || r.has("sp:snd:"+pid) {
		t.Fatal("the card of a turned off controller")
	}
	r.api.pass.Accepted = 1
	r.press("sp:on:" + pid)
	if text, _ := r.screen(); len(r.api.writes()) != 0 || !r.has("sp:onr:"+pid) || !r.has("sp:onk:"+pid) || !strings.Contains(text, "Новая ссылка включит") {
		t.Fatalf("the phone is asked about first:\n%s", text)
	}
	r.press("sp:onr:" + pid)
	if w := r.api.writes(); len(w) != 1 || w[0].body["replace_device"] != true {
		t.Fatalf("turn on with a new phone: %+v", w)
	}
}

// The link held in the dialog may be used up or dead by now.
func TestControllers_SendChecksTheHeldLink(t *testing.T) {
	r := newCtlRun(t, 1)
	r.api.pass.Kind = spKindStanding
	pid := r.api.pass.Id.String()
	r.press("sp:ln:" + pid)
	r.press("sp:snd:" + pid)
	text, _ := r.screen()
	if len(r.api.writes()) != 1 || !r.has("sp:em:"+pid) || !strings.Contains(text, "7 дней") || !strings.Contains(text, "одного телефона") {
		t.Fatalf("the held link and its term:\n%s", text)
	}
	r.api.pass.Accepted = 1 // the phone connected: the link is spent
	r.press("sp:snd:" + pid)
	if len(r.api.writes()) != 1 || r.has("sp:em:"+pid) || !r.has("sp:lr:"+pid) {
		t.Fatal("a spent link is not sent")
	}
	if text, _ := r.screen(); !strings.Contains(text, "24 часа") {
		t.Fatalf("what the old phone may do:\n%s", text)
	}
}

func TestControllers_DateListsOnlyControllersOfThatDay(t *testing.T) {
	r := newCtlRun(t, 1) // the date is 01.05.2099
	before, after := time.Date(2099, 4, 30, 0, 0, 0, 0, time.UTC), time.Date(2099, 5, 2, 0, 0, 0, 0, time.UTC)
	r.api.standing = []ScannerController{
		{PassID: uuid.New(), Name: "Ended", Kind: "standing", ValidUntil: &before},
		{PassID: uuid.New(), Name: "Works", Kind: "standing", ValidUntil: &after},
		{PassID: uuid.New(), Name: "Always", Kind: "standing"},
	}
	r.press("sp:s:" + r.api.sessions[0].String())
	text, _ := r.screen()
	if strings.Contains(text, "Ended") || !strings.Contains(text, "Works") || !strings.Contains(text, "Always") {
		t.Fatalf("date screen:\n%s", text)
	}
}

func TestControllers_NameWithAWebAddress(t *testing.T) {
	r := newCtlRun(t, 1)
	r.press("sp:ns")
	r.typed("Anna www.example.test")
	if text, _ := r.screen(); !strings.Contains(text, "адрес сайта") {
		t.Fatalf("name with an address:\n%s", text)
	}
}

func TestControllers_TurnOffAsksOnce(t *testing.T) {
	r := newCtlRun(t, 1)
	pid := r.api.pass.Id.String()
	r.press("sp:off:" + pid)
	if len(r.api.writes()) != 0 || !r.has("sp:offyes:"+pid) {
		t.Fatal("one confirmation first")
	}
	r.press("sp:offyes:" + pid)
	w := r.api.writes()
	if len(w) != 1 || w[0].method != http.MethodDelete {
		t.Fatalf("turn off: %+v", w)
	}
	if r.has("sp:off:" + pid) {
		t.Error("a turned-off controller cannot be turned off again")
	}
}

func TestControllers_SettingsExplainAndExtend(t *testing.T) {
	r := newCtlRun(t, 1)
	from, until := time.Date(2099, 5, 1, 12, 0, 0, 0, time.UTC), time.Date(2099, 5, 1, 22, 0, 0, 0, time.UTC)
	r.api.pass.ValidFrom, r.api.pass.ValidUntil = &from, &until
	pid := r.api.pass.Id.String()
	r.press("sp:cfg:" + pid)
	text, _ := r.screen()
	for _, want := range []string{"Даты", "VIP", "с продлением на 2 часа", "Имена гостей"} {
		if !strings.Contains(strings.ToLower(text), strings.ToLower(want)) {
			t.Errorf("settings lack %q: %s", want, text)
		}
	}
	for _, data := range []string{"sp:dt:" + pid, "sp:en:" + pid, "sp:ex:" + pid + ":2", "sp:ex:" + pid + ":6", "sp:gn:" + pid + ":1"} {
		if !r.has(data) {
			t.Errorf("settings have no %s", data)
		}
	}
	r.press("sp:ex:" + pid + ":6")
	if w := r.api.writes(); len(w) != 1 || w[0].body["valid_until"] != "2099-05-02T04:00:00Z" {
		t.Fatalf("extend: %+v", w)
	}

	// A permanent controller: the term, no dates and no categories.
	r = newCtlRun(t, 1)
	r.api.pass.Kind = spKindStanding
	pid = r.api.pass.Id.String()
	r.press("sp:cfg:" + pid)
	if !r.has("sp:tm:"+pid) || r.has("sp:dt:"+pid) || r.has("sp:en:"+pid) {
		t.Fatal("permanent settings")
	}
	r.press("sp:tm:" + pid)
	r.press("sp:u:0")
	w := r.api.writes()
	if len(w) != 1 || w[0].method != http.MethodPatch {
		t.Fatalf("term: %+v", w)
	}
	if v, sent := w[0].body["valid_until"]; !sent || v != nil {
		t.Fatalf("no end date is sent as null: %v", w[0].body)
	}
}

func TestControllers_ChangeDates(t *testing.T) {
	r := newCtlRun(t, 2)
	r.api.pass.Sessions = []openapi.ScannerAppPassSession{{SessionId: r.api.sessions[0], EventId: r.api.event, AllTiers: true}}
	pid := r.api.pass.Id.String()
	r.press("sp:dt:" + pid)
	r.press("sp:t:1")
	r.press("sp:ds")
	w := r.api.writes()
	if len(w) != 1 || len(w[0].body["sessions"].([]any)) != 2 {
		t.Fatalf("dates: %+v", w)
	}
}

func TestControllers_Screens(t *testing.T) {
	r := newCtlRun(t, 2)
	r.api.standing = []ScannerController{{PassID: uuid.New(), Name: "Olga", Kind: "standing"}}
	r.press("sp:h")
	if !r.has("sp:s:"+r.api.sessions[0].String()) || !r.has("sp:st") || !r.has("sp:add") || !r.has("sp:pc") {
		t.Fatal("home screen")
	}
	r.press("sp:s:" + r.api.sessions[0].String())
	text, _ := r.screen()
	if !strings.Contains(text, "Olga") || !strings.Contains(text, "два телефона") || !r.has("sp:a:"+r.api.sessions[0].String()) {
		t.Fatalf("date screen: %s", text)
	}
	r.press("sp:st")
	if !r.has("sp:v:" + r.api.standing[0].PassID.String()) {
		t.Fatal("permanent controllers")
	}
	r.press("sp:l:" + r.api.event.String())
	if !r.has("sp:v:"+r.api.pass.Id.String()) || !r.has("sp:n:"+r.api.event.String()) {
		t.Fatal("event screen")
	}
	r.press("sp:add")
	r.press("sp:pick")
	if !r.has("sp:ne:" + r.api.event.String()) {
		t.Fatal("event choice")
	}
}

func TestControllers_SuperadminSeesButCannotPairOwnPhone(t *testing.T) {
	r := newCtlRun(t, 1)
	r.id.Superadmin = true // no real membership
	found := false
	for _, row := range r.b.doorSectionRows("ru", r.id) {
		found = found || row[0].CallbackData == "sp:h"
	}
	if !found {
		t.Fatal("a superadmin sees the section")
	}
	r.press("sp:h")
	if !r.has("sp:add") {
		t.Fatal("a superadmin opens the screen")
	}
	r.press("sp:pc")
	if text, _ := r.screen(); !strings.Contains(text, "администратор платформы") || len(r.api.writes()) != 0 {
		t.Fatalf("explain, make no code: %s", text)
	}
}

func TestControllers_ConnectPhoneTwiceMakesOneCode(t *testing.T) {
	r := newCtlRun(t, 1)
	r.id.Link.UserID = uuid.New()
	kind, arg, _ := strings.Cut(strings.TrimPrefix(doorbutton.ConnectPhone(r.api.org), "sp:"), ":")
	press := func() { r.b.spReminder(context.Background(), 42, 7, r.from, r.id, "jwt", kind, arg) }
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); press() }()
	}
	wg.Wait()
	if n := len(r.api.writes()); n != 1 {
		t.Fatalf("%d codes, want 1", n)
	}
	r.b.spPaired.Store(spPairKey{42, r.api.org}, time.Now().Add(-spPairAgain))
	press()
	if n := len(r.api.writes()); n != 2 {
		t.Fatalf("%d codes, want 2: later it is a new wish", n)
	}
}

func TestControllers_ReminderCallbacks(t *testing.T) {
	org, session := uuid.New(), uuid.New()
	for _, data := range []string{doorbutton.Controllers(org), doorbutton.AddController(org, session), doorbutton.ConnectPhone(org)} {
		if len(data) > 64 {
			t.Errorf("%d bytes: %s", len(data), data)
		}
	}
	r := newCtlRun(t, 1)
	// The person works in another organization now.
	other := Membership{OrgID: uuid.New(), Role: membershipRoleOwner}
	r.id.Memberships = append(r.id.Memberships, other)
	r.id.Current = &other
	data := doorbutton.AddController(r.api.org, r.api.sessions[0])
	kind, arg, _ := strings.Cut(strings.TrimPrefix(data, "sp:"), ":")
	r.b.spReminder(context.Background(), 42, 7, r.from, r.id, "jwt", kind, arg)
	if r.id.Current.OrgID != r.api.org || !r.has("sp:nd:"+r.api.sessions[0].String()) {
		t.Fatal("the reminder opens the add screen of its organization")
	}
	r.id.Current = &other
	r.id.Memberships = []Membership{other}
	kind, arg, _ = strings.Cut(strings.TrimPrefix(doorbutton.Controllers(r.api.org), "sp:"), ":")
	r.b.spReminder(context.Background(), 42, 7, r.from, r.id, "jwt", kind, arg)
	if r.id.Current.OrgID != other.OrgID || r.has("sp:add") {
		t.Fatal("a stranger to the organization gets a refusal")
	}
}
