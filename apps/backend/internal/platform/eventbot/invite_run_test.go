package eventbot

// invite_run_test.go: a started invitation operation can always be continued.
// Presses go in through handleCallback on a message the bot sent, so the check
// for out-of-date screens (feed.go) is part of every case.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// irStore is a dialog store whose writes can fail from the n-th on.
type irStore struct {
	DialogStore
	failFrom int // 0 = never
	saves    int
}

func (s *irStore) Save(ctx context.Context, tg int64, org *uuid.UUID, kind, step string, state any, ttl time.Duration) error {
	s.saves++
	if s.failFrom > 0 && s.saves >= s.failFrom {
		return errors.New("no database")
	}
	return s.DialogStore.Save(ctx, tg, org, kind, step, state, ttl)
}

type irEnv struct {
	*shEnv
	t     *testing.T
	clock *testClock
	store *irStore
}

// newIrEnv is a person at the confirmation of an operation for three guests.
func newIrEnv(t *testing.T) *irEnv {
	t.Helper()
	e := &irEnv{shEnv: newShEnv(t), t: t, clock: &testClock{t: time.Now()}}
	e.store = &irStore{DialogStore: newMemDialogStore(e.clock)}
	e.b.dialogs = e.store
	tier := openapi.SummaryTierItem{Id: uuid.New(), Name: "GA", Kind: "ga", Places: openapi.SessionPlaceCounts{Available: 50}}
	e.api.tiers = []openapi.SummaryTierItem{tier}
	e.b.saveInvite(context.Background(), 42, inviteDialog{
		OrgID: e.api.org, EventID: e.event, EventName: "Swan Lake", When: "10.01.2099 20:00", SessionID: e.api.session.Id, TierID: tier.Id, TierName: "GA",
		Free: 50, Qty: 3, Rcpt: []InviteRecipient{{Email: "a@example.com"}, {Email: "b@example.com"}, {Email: "c@example.com"}}, Done: []int64{0, 0, 0}, Batch: "b1",
	}, invStepConfirm)
	return e
}

// startedIrEnv is an operation that issued a, got no answer for b and never asked for c.
func startedIrEnv(t *testing.T) *irEnv {
	t.Helper()
	e := newIrEnv(t)
	e.api.refuse = map[string]string{"b@example.com": "500 internal"}
	e.offer("iv:go")
	e.press("iv:go")
	if w := e.api.written(); len(w) != 2 {
		t.Fatalf("%d requests, want two: %v", len(w), w)
	}
	return e
}

// offer sends a message with the buttons, as some screen of the bot has them.
func (e *irEnv) offer(data ...string) {
	var row []models.InlineKeyboardButton
	for _, d := range data {
		row = append(row, models.InlineKeyboardButton{Text: "x", CallbackData: d})
	}
	e.b.send(context.Background(), 42, "a screen", &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{row}})
}

// lastWith is the newest message that has the button.
func (e *irEnv) lastWith(data string) int {
	e.t.Helper()
	calls := e.tg.all()
	for i := len(calls) - 1; i >= 0; i-- {
		if strings.Contains(calls[i].markup, `"`+data+`"`) {
			return calls[i].msgID
		}
	}
	e.t.Fatalf("no message has the button %q", data)
	return 0
}

func (e *irEnv) pressOn(msgID int, sent time.Time, data string) {
	e.b.handleCallback(context.Background(), &models.CallbackQuery{ID: "1", From: *e.from, Data: data, Message: models.MaybeInaccessibleMessage{
		Type: models.MaybeInaccessibleMessageTypeMessage, Message: &models.Message{ID: msgID, Date: int(sent.Unix()), Chat: models.Chat{ID: 42, Type: "private"}},
	}})
}

func (e *irEnv) press(data string) {
	e.t.Helper()
	e.pressOn(e.lastWith(data), time.Now(), data)
}

func (e *irEnv) say(text string) {
	e.b.handleMessage(context.Background(), &models.Message{ID: 1, From: e.from, Text: text, Chat: models.Chat{ID: 42, Type: "private"}})
}

// restart is a new process of the bot over the same database.
func (e *irEnv) restart() {
	e.b.feed = newFeedMemory()
	e.b.sessions = newSessionDialogs(e.store)
	e.b.pending = newPendingInvites(time.Minute)
	e.tg.reset()
}

// onRun checks that the screen is the started operation with its ways on.
func (e *irEnv) onRun(when string) string {
	e.t.Helper()
	text, data := lastCall(e.t, e.tg)
	for _, want := range []string{"iv:go", "iv:l", "iv:fin"} {
		if !trContains(data, want) {
			e.t.Fatalf("%s: no button %q: %q %v", when, want, text, data)
		}
	}
	return text
}

func inOrder(text string, parts ...string) bool {
	for _, p := range parts {
		i := strings.Index(text, p)
		if i < 0 {
			return false
		}
		text = text[i+len(p):]
	}
	return true
}

func TestInviteRun_ContinuesAfterARestart(t *testing.T) {
	for _, entry := range []string{"iv:new", "iv:i", "iv:e:" + uuid.NewString()} {
		e := startedIrEnv(t)
		old := e.lastWith("iv:go")
		sent := time.Now().Add(-time.Minute)
		e.restart()
		// The screen of the earlier process stays out of date.
		e.pressOn(old, sent, "iv:go")
		if w := e.api.written(); len(w) != 0 {
			t.Fatalf("an out-of-date button sent %v", w)
		}
		e.offer(entry)
		e.press(entry)
		e.onRun(entry)
		e.api.set(func() { e.api.refuse = nil })
		e.press("iv:go")
		w := e.api.written()
		if len(w) != 2 || !strings.Contains(w[0], "b@example.com") || !strings.Contains(w[1], "c@example.com") {
			t.Fatalf("%s: the repeat sent %v, want b and c only", entry, w)
		}
		// All issued: the operation is over and the hub is back.
		e.offer("iv:new")
		e.press("iv:new")
		if _, data := lastCall(t, e.tg); !trContains(data, "iv:i") || trContains(data, "iv:go") {
			t.Errorf("%s: after the last guest: %v", entry, data)
		}
	}
}

// A repeat asks with the request ids of the first attempt.
func TestInviteRun_RepeatKeepsTheRequestIDs(t *testing.T) {
	e := newIrEnv(t)
	e.api.refuse = map[string]string{"a@example.com": "500 internal"}
	e.offer("iv:go")
	e.press("iv:go")
	first := e.api.written()
	e.press("iv:go")
	if again := e.api.written(); len(first) != 1 || len(again) != 1 || first[0] != again[0] {
		t.Errorf("another request:\n%v\n%v", first, again)
	}
}

// No press of an earlier screen and no typed text changes a started operation.
func TestInviteRun_NothingChangesIt(t *testing.T) {
	e := startedIrEnv(t)
	for _, data := range []string{"iv:bk", "iv:q:5", "iv:to:0", "iv:tp:1", "iv:so:0", "iv:sp:1", "iv:eo:0", "iv:ep:1", "iv:vip:1", "iv:ma", "iv:fy"} {
		e.offer(data)
		e.press(data)
		e.onRun(data)
	}
	for _, text := range []string{"hello", "3", "d@example.com"} {
		e.say(text)
		if got := e.onRun("typed " + text); strings.Contains(got, "d@example.com") {
			t.Errorf("a guest was added: %q", got)
		}
	}
	if w := e.api.written(); len(w) != 0 {
		t.Errorf("written %v", w)
	}
}

func TestInviteRun_AnyTextShowsItAgain(t *testing.T) {
	e := startedIrEnv(t)
	e.restart()
	e.say("hello")
	e.onRun("a text after a restart")
	// On another screen a text that nothing takes offers it too.
	e.press("home")
	e.say("hello")
	e.onRun("a stray text after Home")
	// A question asked since takes its own answer.
	e.press("home")
	e.putCategory(catStepPrice, nil)
	e.say("20")
	if text, data := lastCall(t, e.tg); !trContains(data, "ct:ps:"+e.api.category.Id.String()) {
		t.Errorf("the price went to the invitations: %q %v", text, data)
	}
}

// Other screens, commands, the menu, the lists and time do not end it.
func TestInviteRun_IsNeverDroppedSilently(t *testing.T) {
	cases := map[string]func(e *irEnv){
		"home":         func(e *irEnv) { e.press("home") },
		"foreign":      func(e *irEnv) { e.offer("help"); e.press("help") },
		"menu command": func(e *irEnv) { e.say("/menu") },
		"events":       func(e *irEnv) { e.say("/events") },
		"list":         func(e *irEnv) { e.offer("iv:l"); e.press("iv:l") },
		"old list":     func(e *irEnv) { e.offer("iv:lg"); e.press("iv:lg") },
		"time":         func(e *irEnv) { e.clock.advance(29 * 24 * time.Hour) },
	}
	for name, leave := range cases {
		t.Run(name, func(t *testing.T) {
			e := startedIrEnv(t)
			leave(e)
			e.offer("iv:new")
			e.press("iv:new")
			if text := e.onRun(name); !strings.Contains(text, "Swan Lake") {
				t.Errorf("the screen does not name the event: %q", text)
			}
		})
	}
}

func TestInviteRun_TheListStaysOpen(t *testing.T) {
	e := startedIrEnv(t)
	e.press("iv:l")
	text, data := lastCall(t, e.tg)
	if want := e.b.texts.T("en", "bot.inv.list_empty", nil); !strings.Contains(text, want) || trContains(data, "iv:go") {
		t.Fatalf("not the list: %q %v", text, data)
	}
	e.press("iv:i") // "Issue invitations" of the list
	e.onRun("a new operation from the list")
}

func TestInviteRun_FinishAsksFirst(t *testing.T) {
	e := startedIrEnv(t)
	e.press("iv:fin")
	text, data := lastCall(t, e.tg)
	if !strings.Contains(text, e.b.texts.T("en", "bot.inv.finish_ask", nil)) || !strings.Contains(text, "b@example.com") || !trContains(data, "iv:l") || !trContains(data, "iv:fy") {
		t.Fatalf("no warning: %q %v", text, data)
	}
	// "Back" keeps it, and the confirmation has to be asked for again.
	e.press("iv:new")
	e.onRun("back from the warning")
	e.offer("iv:fy")
	e.press("iv:fy")
	e.onRun("a confirmation nobody asked for")
	e.press("iv:fin")
	e.press("iv:fy")
	e.offer("iv:new")
	e.press("iv:new")
	if _, data := lastCall(t, e.tg); !trContains(data, "iv:i") || trContains(data, "iv:go") {
		t.Errorf("after finishing: %v", data)
	}
	if w := e.api.written(); len(w) != 0 {
		t.Errorf("finishing sent %v", w)
	}
}

// A lost answer is not "not issued", and what is known is stored guest by guest.
func TestInviteRun_SaysWhatIsKnownOfEachGuest(t *testing.T) {
	e := startedIrEnv(t)
	T := func(key string) string { return strings.TrimSpace(e.b.texts.T("en", key, map[string]any{"List": ""})) }
	want := []string{T("bot.inv.partial_done"), "a@example.com", T("bot.inv.partial_unknown"), "b@example.com", T("bot.inv.partial_left"), "c@example.com"}
	if text := e.onRun("after the attempt"); !inOrder(text, want...) {
		t.Errorf("the outcome: %q", text)
	}
	e.restart()
	e.say("hello")
	if text := e.onRun("after a restart"); !inOrder(text, want...) {
		t.Errorf("the outcome after a restart: %q", text)
	}
	// The server says there is no place: b has no invitation, and that is known.
	e.api.set(func() { e.api.refuse = map[string]string{"b@example.com": "409 invitation.not_enough_places"} })
	e.press("iv:go")
	text, data := lastCall(t, e.tg)
	if strings.Contains(text, T("bot.inv.partial_unknown")) || !inOrder(text, T("bot.inv.partial_done"), "a@example.com", T("bot.inv.partial_left"), "b@example.com", "c@example.com") {
		t.Errorf("a definite refusal: %q", text)
	}
	// Nothing is unknown any more: the operation is over and a new one can start.
	if trContains(data, "iv:go") || !trContains(data, "iv:i") || e.row() {
		t.Errorf("a definite refusal: buttons %v, stored %v", data, e.row())
	}
}

// A lost answer stays unknown when the repeat is refused before the server
// looks for the earlier order.
func TestInviteRun_RefusedAccessProvesNothing(t *testing.T) {
	e := startedIrEnv(t)
	e.api.set(func() { e.api.refuse = map[string]string{"b@example.com": "403 permission.denied"} })
	e.press("iv:go")
	unknown := strings.TrimSpace(e.b.texts.T("en", "bot.inv.partial_unknown", map[string]any{"List": ""}))
	if text := e.onRun("403"); !inOrder(text, unknown, "b@example.com") {
		t.Errorf("text %q", text)
	}
}

// A bot that stops between two guests finds the first one's result.
func TestInviteRun_StoresEachGuestBeforeTheNext(t *testing.T) {
	e := newIrEnv(t)
	seen := false
	e.api.onIssue = func(email string) {
		if email != "b@example.com" {
			return
		}
		var st inviteDialog
		for _, kind := range []string{"invite_run", "invite"} {
			if _, found, _, _ := e.b.dialogs.Load(context.Background(), 42, kind, &st); found {
				break
			}
		}
		seen = st.Tried && len(st.Done) == 3 && st.Done[0] != 0
	}
	e.offer("iv:go")
	e.press("iv:go")
	if !seen {
		t.Error("the first guest's result was not stored before the second request")
	}
}

func TestInviteRun_NoRequestWithoutAStoredOperation(t *testing.T) {
	e := newIrEnv(t)
	e.offer("iv:go")
	e.store.failFrom = 1
	e.press("iv:go")
	if w := e.api.written(); len(w) != 0 {
		t.Fatalf("sent without a stored operation: %v", w)
	}
	if text, data := lastCall(t, e.tg); text != e.b.texts.T("en", "bot.inv.not_saved", nil) || !trContains(data, "iv:go") {
		t.Errorf("the person sees %q %v", text, data)
	}
	// Half way: the first guest is stored, the second is not.
	e.store.saves, e.store.failFrom = 0, 2
	e.press("iv:go")
	if w := e.api.written(); len(w) != 1 || !strings.Contains(w[0], "a@example.com") {
		t.Fatalf("sent %v, want the first guest only", w)
	}
	if text := e.onRun("half way"); !strings.Contains(text, e.b.texts.T("en", "bot.inv.why_not_saved", nil)) || strings.Contains(text, "Unknown") {
		t.Errorf("the person sees %q", text)
	}
	e.store.failFrom = 0
	e.press("iv:go")
	if w := e.api.written(); !strings.Contains(strings.Join(w, "\n"), "b@example.com") || !strings.Contains(strings.Join(w, "\n"), "c@example.com") {
		t.Errorf("the repeat sent %v", w)
	}
}

// A definite refusal ends the operation, whoever is issued already; a failure
// that says nothing about the invitation keeps it.
func TestInviteRun_WhatARefusalDoes(t *testing.T) {
	for _, c := range []struct {
		guest, answer string
		ends          bool
	}{
		{"a@example.com", "422 invitation.session_cancelled", true},
		{"b@example.com", "422 invitation.session_cancelled", true},
		{"b@example.com", "409 invitation.not_enough_places", true},
		{"b@example.com", "404 tier.not_found", true},
		{"b@example.com", "409 session.sold_externally", true},
		{"b@example.com", "429 rate_limited", false},
		{"b@example.com", "500 invitation.issue_failed", false},
		{"b@example.com", "503 unavailable", false},
	} {
		e := newIrEnv(t)
		e.api.refuse = map[string]string{c.guest: c.answer}
		e.offer("iv:go")
		e.press("iv:go")
		text, data := lastCall(t, e.tg)
		if e.row() == c.ends || trContains(data, "iv:go") == c.ends {
			t.Errorf("%s for %s: stored %v, buttons %v", c.answer, c.guest, e.row(), data)
		}
		if temporary := strings.Contains(text, e.b.texts.T("en", "bot.inv.why_error", nil)); temporary == c.ends {
			t.Errorf("%s for %s: %q", c.answer, c.guest, text)
		}
		e.offer("iv:new")
		e.press("iv:new")
		if _, data := lastCall(t, e.tg); trContains(data, "iv:i") != c.ends {
			t.Errorf("%s for %s: the next entry has %v", c.answer, c.guest, data)
		}
	}
}

// A started operation stored in the "invite" dialog is taken over whichever
// way the person goes first.
func TestInviteRun_TakesOverAnEarlierRow(t *testing.T) {
	for _, first := range []string{"iv:new", "help"} {
		e := newIrEnv(t)
		st, _ := e.inviteState(t)
		st.Tried, st.Done = true, []int64{7, 0, 0}
		e.b.saveInvite(context.Background(), 42, st, invStepConfirm)
		e.restart()
		e.offer(first)
		e.press(first)
		e.clock.advance(time.Hour)
		e.offer("iv:new")
		e.press("iv:new")
		if text := e.onRun(first); !strings.Contains(text, "№7") {
			t.Errorf("%s: the issued guest is lost: %q", first, text)
		}
	}
}

// row reports whether the stored operation is in the table, expired or not.
func (e *irEnv) row() bool {
	kinds, err := e.store.Recent(context.Background(), 42)
	if err != nil {
		e.t.Fatal(err)
	}
	return trContains(kinds, "invite_run")
}

// 30 days after the last action the guests' addresses are gone.
func TestInviteRun_RunsOutAfterThirtyDays(t *testing.T) {
	e := startedIrEnv(t)
	// An action starts the 30 days again.
	e.clock.advance(29 * 24 * time.Hour)
	e.offer("iv:new")
	e.press("iv:new")
	e.clock.advance(29 * 24 * time.Hour)
	e.offer("iv:new")
	e.press("iv:new")
	e.onRun("29 days after the last action")
	e.clock.advance(30*24*time.Hour + time.Minute)
	e.offer("iv:new")
	e.press("iv:new")
	if _, data := lastCall(t, e.tg); trContains(data, "iv:go") || !trContains(data, "iv:i") {
		t.Errorf("offered after it ran out: %v", data)
	}
	if e.row() {
		t.Error("the row that ran out is still stored")
	}
}

// Presses on other screens are not actions on the operation.
func TestInviteRun_OtherScreensDoNotExtendIt(t *testing.T) {
	e := startedIrEnv(t)
	e.press("home")
	e.clock.advance(20 * 24 * time.Hour)
	e.offer("help")
	e.press("help")
	e.clock.advance(11 * 24 * time.Hour)
	e.offer("help")
	e.press("help")
	if e.row() {
		t.Error("another screen extended the operation")
	}
}

// irSweepDB records the statements of the sweep.
type irSweepDB struct {
	shLinkDB
	sql  []string
	args [][]any
}

func (d *irSweepDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	d.sql, d.args = append(d.sql, sql), append(d.args, args)
	return pgconn.CommandTag{}, nil
}

// The sweep of bot_dialogs goes by the expiry alone, whatever the kind, so an
// operation nobody comes back to is deleted without being read.
func TestSweepDialogs_DeletesEveryKindThatRanOut(t *testing.T) {
	e := newIrEnv(t)
	db := &irSweepDB{}
	e.b.queries = gen.New(db)
	now := time.Date(2099, 1, 31, 0, 0, 0, 0, time.UTC)
	e.b.sweepDialogs(context.Background(), now)
	found := false
	for i, sql := range db.sql {
		if strings.Contains(sql, "kind") {
			t.Errorf("the sweep skips some kinds: %s", sql)
		}
		if strings.Contains(sql, "DELETE FROM bot_dialogs") && !strings.Contains(sql, "bot_telegram_links") {
			found = db.args[i][0].(time.Time).Equal(now.Add(-dialogKeepExpired))
		}
	}
	if !found {
		t.Errorf("no delete by the expiry: %v %v", db.sql, db.args)
	}
}

// An account that is no longer linked keeps no guests, whichever way it writes.
func TestInviteRun_IsDeletedWhenTheAccountIsUnlinked(t *testing.T) {
	for name, act := range map[string]func(e *irEnv){
		"text":  func(e *irEnv) { e.say("hello") },
		"menu":  func(e *irEnv) { e.say("/menu") },
		"press": func(e *irEnv) { e.offer("iv:new"); e.press("iv:new") },
	} {
		e := startedIrEnv(t)
		if !e.row() {
			t.Fatal("no started operation")
		}
		at := time.Now()
		e.b.queries = gen.New(shLinkDB{link: gen.BotTelegramLinkRow{TelegramUserID: 42, UserID: uuid.New(), Locale: "en", CurrentOrgID: &e.api.org, RevokedAt: &at}})
		act(e)
		if e.row() {
			t.Errorf("%s: the guests are still stored", name)
		}
	}
}

// The operation belongs to its organization: in another one it is named, not sent.
func TestInviteRun_InAnotherOrganization(t *testing.T) {
	e := startedIrEnv(t)
	st, _, found, _, err := e.b.loadInviteRun(context.Background(), 42)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	st.OrgID = uuid.New()
	if err := e.b.saveInviteRun(context.Background(), 42, st, invRunOpen); err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{"iv:new", "iv:go"} {
		e.offer(data)
		e.press(data)
		text, buttons := lastCall(t, e.tg)
		if trContains(buttons, "iv:go") || !trContains(buttons, "iv:fin") || strings.Contains(text, "@example.com") || !strings.Contains(text, "Swan Lake") {
			t.Errorf("%s: %q %v", data, text, buttons)
		}
	}
	// Finishing asks there too, and names no guest either.
	e.press("iv:fin")
	text, buttons := lastCall(t, e.tg)
	if !strings.Contains(text, e.b.texts.T("en", "bot.inv.finish_ask", nil)) || strings.Contains(text, "@example.com") || trContains(buttons, "iv:l") || !trContains(buttons, "iv:fy") {
		t.Errorf("iv:fin: %q %v", text, buttons)
	}
	e.press("iv:fy")
	if text, _ := lastCall(t, e.tg); text != e.b.texts.T("en", "bot.inv.finished", nil) || e.row() {
		t.Errorf("iv:fy: %q, stored %v", text, e.row())
	}
	if w := e.api.written(); len(w) != 0 {
		t.Errorf("sent for another organization: %v", w)
	}
}

// Invitations not yet sent run out as every dialog does, and the person is told.
func TestInvite_APressAfterThirtyMinutesSaysItRanOut(t *testing.T) {
	e := newIrEnv(t)
	e.offer("iv:go")
	e.clock.advance(31 * time.Minute)
	e.press("iv:go")
	if text, _ := lastCall(t, e.tg); text != e.b.texts.T("en", "bot.dialog_expired", nil) {
		t.Errorf("text %q", text)
	}
	if w := e.api.written(); len(w) != 0 {
		t.Errorf("sent after it ran out: %v", w)
	}
}

// The main menu leads back to an operation of the current organization only.
func TestInviteRun_TheMainMenuLeadsToIt(t *testing.T) {
	label := "bot.mn.invite_run_btn"
	e := startedIrEnv(t)
	e.say("/menu")
	calls := e.tg.all()
	menu := calls[len(calls)-1]
	for i := len(calls) - 1; i >= 0 && !strings.Contains(menu.markup, `"el:new"`); i-- {
		menu = calls[i]
	}
	if !strings.Contains(menu.markup, `"iv:new"`) || !strings.Contains(menu.markup, e.b.texts.T("en", label, nil)) {
		t.Fatalf("the menu does not offer it: %s", menu.markup)
	}
	e.press("iv:new")
	e.onRun("from the menu")

	st, _, _, _, err := e.b.loadInviteRun(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	own := st.OrgID
	st.OrgID = uuid.New()
	if err := e.b.saveInviteRun(context.Background(), 42, st, invRunOpen); err != nil {
		t.Fatal(err)
	}
	e.press("home")
	if _, data := lastCall(t, e.tg); trContains(data, "iv:new") || !trContains(data, "el:new") {
		t.Errorf("offered in another organization: %v", data)
	}
	st.OrgID = own
	if err := e.b.saveInviteRun(context.Background(), 42, st, invRunOpen); err != nil {
		t.Fatal(err)
	}
	e.offer("iv:fin")
	e.press("iv:fin")
	e.press("iv:fy")
	e.press("home")
	if _, data := lastCall(t, e.tg); trContains(data, "iv:new") || !trContains(data, "el:new") {
		t.Errorf("offered after it is finished: %v", data)
	}
}
