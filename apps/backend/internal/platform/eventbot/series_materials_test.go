package eventbot

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
)

// tmStub is the arena API of a tour's photos and videos: one event in one
// tour, the two lists, and every call recorded. A call to an EVENT materials
// route fails the test: the tour scope must never touch the event's lists.
type tmStub struct {
	t        *testing.T
	mu       sync.Mutex
	org, ev  uuid.UUID
	series   uuid.UUID
	inTour   bool
	photos   []map[string]any
	videos   []map[string]any
	gone     bool // every tour route answers 404 series.not_found
	calls    []string
	lastBody map[string]any
}

func (s *tmStub) fail(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":{"code":"` + code + `","message":"m"}}`))
}

func (s *tmStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	s.calls = append(s.calls, r.Method+" "+r.URL.Path)
	org := "/v1/organizations/" + s.org.String()
	if r.Method == http.MethodGet && r.URL.Path == org+"/events" {
		ev := map[string]any{"id": s.ev.String(), "name": "Show <1>", "status": "published"}
		if s.inTour {
			ev["series_id"], ev["series_name"] = s.series.String(), "Summer <tour>"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{ev}})
		return
	}
	base := org + "/series/" + s.series.String() + "/"
	if !strings.HasPrefix(r.URL.Path, base) {
		s.t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
		s.fail(w, http.StatusNotFound, "not_found")
		return
	}
	if s.gone {
		s.fail(w, http.StatusNotFound, matCodeSeriesNotFound)
		return
	}
	rest := strings.Split(strings.TrimPrefix(r.URL.Path, base), "/")
	list, max, orderKey := &s.photos, 30, "item_ids"
	if rest[0] == "videos" {
		list, max, orderKey = &s.videos, 10, "video_ids"
	}
	var body map[string]any
	if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
		_ = json.Unmarshal(raw, &body)
	}
	if body != nil {
		s.lastBody = body
	}
	switch {
	case len(rest) == 1 && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"items": *list, "max_items": max})
	case len(rest) == 1 && r.Method == http.MethodPost:
		it := map[string]any{"id": uuid.NewString()}
		for k, v := range body {
			it[k] = v
		}
		if rest[0] == "videos" {
			it["provider"] = "youtube"
		}
		*list = append(*list, it)
		_ = json.NewEncoder(w).Encode(it)
	case len(rest) == 2 && rest[1] == "order" && r.Method == http.MethodPut:
		byID := map[string]map[string]any{}
		for _, it := range *list {
			byID[it["id"].(string)] = it
		}
		var next []map[string]any
		for _, id := range body[orderKey].([]any) {
			next = append(next, byID[id.(string)])
		}
		*list = next
		_ = json.NewEncoder(w).Encode(map[string]any{"items": *list, "max_items": max})
	case len(rest) == 2 && r.Method == http.MethodDelete:
		var next []map[string]any
		for _, it := range *list {
			if it["id"] != rest[1] {
				next = append(next, it)
			}
		}
		*list = next
		w.WriteHeader(http.StatusNoContent)
	default:
		s.t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
		s.fail(w, http.StatusNotFound, "not_found")
	}
}

func (s *tmStub) count(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

type tmFixture struct {
	t  *testing.T
	s  *tmStub
	b  *Bot
	tg *feedStub
}

func tmNew(t *testing.T) *tmFixture {
	t.Helper()
	s := &tmStub{t: t, org: uuid.New(), ev: uuid.New(), series: uuid.New(), inTour: true}
	s.photos = []map[string]any{
		{"id": uuid.NewString(), "media_id": uuid.NewString(), "caption": "First"},
		{"id": uuid.NewString(), "media_id": uuid.NewString(), "caption": nil},
	}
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
	b := &Bot{
		tg: tg, texts: NewTexts(bundle), arena: NewArenaClient(api.URL, "", nil), feed: feed,
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		dialogs: newMemDialogStore(&testClock{t: time.Now()}),
	}
	return &tmFixture{t: t, s: s, b: b, tg: stub}
}

func (f *tmFixture) who(role string) *Identity {
	return &Identity{
		Link:    gen.BotTelegramLinkRow{TelegramUserID: 77, Locale: "en"},
		Current: &Membership{OrgID: f.s.org, Role: role},
	}
}

func (f *tmFixture) open(id *Identity) (string, []string) {
	msg := 10
	f.b.showTourMaterials(context.Background(), 42, &msg, id, "jwt", f.s.ev)
	return lastCall(f.t, f.tg)
}

func (f *tmFixture) press(id *Identity, data string) (string, []string) {
	f.b.materialsPress(context.Background(), 42, 10, id, "jwt", data)
	return lastCall(f.t, f.tg)
}

// lastLabels is the button text of the last message with a text.
func lastLabels(t *testing.T, stub *feedStub) []string {
	t.Helper()
	calls := stub.all()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].text == "" {
			continue
		}
		var kb models.InlineKeyboardMarkup
		if calls[i].markup != "" {
			if err := json.Unmarshal([]byte(calls[i].markup), &kb); err != nil {
				t.Fatal(err)
			}
		}
		var out []string
		for _, row := range kb.InlineKeyboard {
			for _, b := range row {
				out = append(out, b.Text)
			}
		}
		return out
	}
	return nil
}

// The tour's menu has two parts with their counters, names the tour, and
// Back returns to the tour screen of the event.
func TestTourMaterials_MenuHasTwoParts(t *testing.T) {
	f := tmNew(t)
	text, data := f.open(f.who(membershipRoleOwner))
	if !strings.Contains(text, "Photos and videos of the tour") || !strings.Contains(text, "Summer &lt;tour&gt;") {
		t.Errorf("menu text = %q", text)
	}
	want := []string{"mt:s:g", "mt:s:v", "sr:e:" + f.s.ev.String(), "home"}
	if strings.Join(data, "|") != strings.Join(want, "|") {
		t.Errorf("menu callbacks = %v, want %v", data, want)
	}
	labels := strings.Join(lastLabels(t, f.tg), "|")
	for _, l := range []string{"Photos 2/30", "Videos 0/10", "To the tour"} {
		if !strings.Contains(labels, l) {
			t.Errorf("menu labels %q lack %q", labels, l)
		}
	}
	if n := f.s.count("GET /v1/organizations/" + f.s.org.String() + "/series/" + f.s.series.String() + "/photos"); n != 1 {
		t.Errorf("photo list reads = %d", n)
	}
}

// An event that is not in a tour (left it meanwhile) opens nothing.
func TestTourMaterials_EventWithoutTour(t *testing.T) {
	f := tmNew(t)
	f.s.inTour = false
	text, data := f.open(f.who(membershipRoleOwner))
	if !strings.Contains(text, "not in a tour") || !trContains(data, "ec:o:"+f.s.ev.String()) {
		t.Errorf("text = %q, data = %v", text, data)
	}
}

// The photo list, the move, the delete with its question, all on the tour's
// routes.
func TestTourMaterials_PhotosListMoveDelete(t *testing.T) {
	f := tmNew(t)
	owner := f.who(membershipRoleOwner)
	f.open(owner)
	text, data := f.press(owner, "s:g")
	for _, want := range []string{"Summer &lt;tour&gt;", "2 of 30", "1. First", "tour page"} {
		if !strings.Contains(text, want) {
			t.Errorf("list lacks %q:\n%s", want, text)
		}
	}
	for _, want := range []string{"mt:o:0", "mt:o:1", "mt:a", "mt:m"} {
		if !trContains(data, want) {
			t.Errorf("list buttons %v lack %q", data, want)
		}
	}
	first, second := f.s.photos[0]["id"].(string), f.s.photos[1]["id"].(string)

	f.press(owner, "o:1")
	text, _ = f.press(owner, "u")
	if !strings.Contains(text, "Moved") {
		t.Errorf("move text = %q", text)
	}
	got := f.s.lastBody["item_ids"].([]any)
	if len(got) != 2 || got[0] != second || got[1] != first {
		t.Errorf("PUT photos/order item_ids = %v", got)
	}

	text, data = f.press(owner, "x")
	if !strings.Contains(text, "Delete this photo from the tour page?") || !trContains(data, "mt:y") {
		t.Errorf("delete question = %q %v", text, data)
	}
	text, _ = f.press(owner, "y")
	if !strings.Contains(text, "Deleted") || len(f.s.photos) != 1 || f.s.photos[0]["id"] != first {
		t.Errorf("after delete: text %q, photos %v", text, f.s.photos)
	}
	if n := f.s.count("DELETE /v1/organizations/" + f.s.org.String() + "/series/" + f.s.series.String() + "/photos/" + second); n != 1 {
		t.Errorf("DELETE calls = %d", n)
	}
}

// A video link is added to the tour's videos, the bare address completed.
func TestTourMaterials_AddVideo(t *testing.T) {
	f := tmNew(t)
	owner := f.who(membershipRoleOwner)
	f.open(owner)
	f.press(owner, "s:v")
	text, _ := f.press(owner, "a")
	if !strings.Contains(text, "link to the video") {
		t.Errorf("ask = %q", text)
	}
	st, step, found, _ := f.b.loadMaterialsState(context.Background(), 77)
	if !found || step != mtStepAdd || !st.isTour() || st.SeriesID != f.s.series {
		t.Fatalf("dialog = %+v step %q found %v", st, step, found)
	}
	sec, _ := st.section("v")
	msg := 10
	f.b.materialsAddText(context.Background(), 42, &msg, owner, "jwt", st, sec, "youtu.be/abc")
	text, _ = lastCall(t, f.tg)
	if len(f.s.videos) != 1 || f.s.videos[0]["url"] != "https://youtu.be/abc" || !strings.Contains(text, "Added") {
		t.Errorf("videos = %v, text = %q", f.s.videos, text)
	}
	if !strings.Contains(text, "1 of 10") {
		t.Errorf("the list after the add = %q", text)
	}
}

// An agent sees the tour's lists without a button that changes anything, and
// a forged press writes nothing.
func TestTourMaterials_AgentReadsOnly(t *testing.T) {
	f := tmNew(t)
	agent := f.who("agent")
	text, _ := f.open(agent)
	if !strings.Contains(text, "Only the owner and the manager") {
		t.Errorf("agent menu = %q", text)
	}
	_, data := f.press(agent, "s:g")
	if trContains(data, "mt:a") {
		t.Errorf("an agent sees Add: %v", data)
	}
	f.press(agent, "o:0")
	for _, forged := range []string{"x", "y", "u", "a", "cx"} {
		f.press(agent, forged)
	}
	for _, m := range []string{"POST ", "PUT ", "PATCH ", "DELETE "} {
		if n := f.s.count(m); n != 0 {
			t.Errorf("an agent's press made %d %s calls", n, m)
		}
	}
}

// A tour deleted meanwhile is said plainly and the dialog ends.
func TestTourMaterials_TourGone(t *testing.T) {
	f := tmNew(t)
	owner := f.who(membershipRoleOwner)
	f.open(owner)
	f.s.gone = true
	text, data := f.press(owner, "s:g")
	if !strings.Contains(text, "This tour is not available") || !trContains(data, "sr:e:"+f.s.ev.String()) {
		t.Errorf("text = %q, data = %v", text, data)
	}
	if _, _, found, _ := f.b.loadMaterialsState(context.Background(), 77); found {
		t.Error("the dialog must end when the tour is gone")
	}
}

// The tour screen gets the button only for an event in a tour, above Back,
// and every callback fits Telegram's 64 bytes.
func TestTourMaterials_TourScreenButton(t *testing.T) {
	b := ecTestBot(t)
	ev := uuid.New()
	items := []SeriesItem{{ID: uuid.NewString(), Name: "Summer"}}
	_, rows := b.seriesScreen("en", items, ev, items[0].ID, "Summer")
	rows = b.withTourMaterialsRow("en", rows, ev, items[0].ID)
	data := flat(rows)
	if len(data) < 2 || data[len(data)-2] != "sr:m:"+ev.String() || data[len(data)-1] != "ec:o:"+ev.String() {
		t.Errorf("callbacks = %v", data)
	}
	assertCallbacksFit(t, "tour screen", rows)
	_, rows = b.seriesScreen("en", items, ev, "", "")
	if trContains(flat(b.withTourMaterialsRow("en", rows, ev, "")), "sr:m:"+ev.String()) {
		t.Error("an event without a tour must not offer the tour's photos")
	}
}

func TestTourMaterials_Sections(t *testing.T) {
	t.Parallel()
	if len(tourMaterialSections) != 2 {
		t.Fatalf("a tour has two parts, got %d", len(tourMaterialSections))
	}
	org, sid := uuid.New(), uuid.New()
	g, okG := sectionByCode(tourMaterialSections, "g")
	v, okV := sectionByCode(tourMaterialSections, "v")
	if !okG || !okV || g.OwnerType != "event_series" || g.Max != 30 || v.Max != 10 || v.isPhoto() {
		t.Fatalf("sections = %+v %+v", g, v)
	}
	if got := materialsBase(org, sid, g); got != "/v1/organizations/"+org.String()+"/series/"+sid.String()+"/photos" {
		t.Errorf("photos route = %s", got)
	}
	if got := materialsBase(org, sid, v); got != "/v1/organizations/"+org.String()+"/series/"+sid.String()+"/videos" {
		t.Errorf("videos route = %s", got)
	}
	if g.OrderKey != "item_ids" || v.OrderKey != "video_ids" {
		t.Errorf("order keys = %q %q", g.OrderKey, v.OrderKey)
	}
	st := materialsDialog{Scope: mtScopeTour}
	if _, ok := st.section("p"); ok {
		t.Error("a tour has no partner links")
	}
	if got := materialsBase(org, sid, materialSections[0]); !strings.Contains(got, "/events/") {
		t.Errorf("an event section moved off the event route: %s", got)
	}
}

func TestTourMaterials_ErrKeys(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]string{
		"series.gallery_full":           "bot.mt.err_full",
		"series.videos_full":            "bot.mt.err_full",
		"series.invalid_media":          "bot.mt.err_photo_failed",
		"series.invalid_video_url":      "bot.mt.err_video_url",
		"series.photos_order_mismatch":  "bot.mt.err_changed",
		"series.videos_order_mismatch":  "bot.mt.err_changed",
		"series.not_found":              "bot.mt.tr_err_gone",
		"series.archived":               "bot.mt.tr_err_gone",
		"series.gallery_duplicate":      "bot.mt.err_duplicate",
		"series.photo_not_found":        "bot.mt.err_gone",
		"series.video_not_found":        "bot.mt.err_gone",
		"series.invalid_caption":        "bot.mt.err_caption",
		"series.something_else_unknown": "",
	} {
		if got := materialsErrKey(&APIError{Status: 422, Code: code}); got != want {
			t.Errorf("%s -> %q, want %q", code, got, want)
		}
	}
}

// Every text a tour screen builds from a part's code exists in every language.
func TestTourMaterials_DynamicKeysExist(t *testing.T) {
	t.Parallel()
	b := ecTestBot(t)
	st := materialsDialog{Scope: mtScopeTour}
	for _, loc := range SupportedLocales {
		keys := []string{st.key("bot.mt.menu"), st.key("bot.mt.menu_btn"), st.key("bot.mt.gone_dialog"), "bot.mt.tr_back_btn", "bot.mt.tr_btn"}
		for _, s := range tourMaterialSections {
			keys = append(keys, st.key("bot.mt.hint_"+s.Code), st.key("bot.mt.del_ask_"+s.Code), "bot.mt.ask_"+s.Code,
				"bot.mt.sec_"+s.Code, "bot.mt.list_"+s.Code, "bot.mt.empty_"+s.Code)
			if s.isPhoto() {
				keys = append(keys, "bot.mt.ask_more_"+s.Code, "bot.mt.card_photo_"+s.Code)
			}
		}
		for _, k := range keys {
			if !strings.HasPrefix(k, "bot.mt.") {
				t.Fatalf("bad key %q", k)
			}
			got := b.texts.T(loc, k, map[string]any{"N": 1, "Max": 30, "Event": "e", "Total": 2, "Caption": "c"})
			if got == "" || got == k {
				t.Errorf("[%s] %s renders %q", loc, k, got)
			}
		}
		if menu := b.texts.T(loc, st.key("bot.mt.menu"), map[string]any{"Event": "TOURNAME"}); !strings.Contains(menu, "TOURNAME") {
			t.Errorf("[%s] the tour menu does not name the tour: %q", loc, menu)
		}
	}
}
