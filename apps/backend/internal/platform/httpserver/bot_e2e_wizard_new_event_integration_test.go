//go:build integration

package httpserver

// The draft of a new event in the bot: another draft makes another event, a
// repeated save makes no second one, a correction after a save that stopped
// half way reaches every date, and "back" corrects the category it returns to.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventbot"
)

type newEventWorld struct {
	*keepWorld
	failer *importFailer
	lose   atomic.Bool // the import finishes, its answer does not come
	// answer replaces an answer of the API: it reports whether it gave one.
	answer atomic.Pointer[answerFunc]
}

type answerFunc func(api http.Handler, rw http.ResponseWriter, r *http.Request) bool

func newNewEventWorld(t *testing.T, user int64) *newEventWorld {
	w := &newEventWorld{}
	w.keepWorld = newKeepWorldVia(t, user, func(h http.Handler) http.Handler {
		w.failer = &importFailer{next: h, refuse: true}
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if f := w.answer.Load(); f != nil && *f != nil && (*f)(h, rw, r) {
				return
			}
			if w.lose.Load() && strings.HasSuffix(r.URL.Path, "/imports/event-bundle") {
				h.ServeHTTP(httptest.NewRecorder(), r)
				rw.WriteHeader(http.StatusBadGateway)
				return
			}
			w.failer.ServeHTTP(rw, r)
		})
	})
	return w
}

func (w *newEventWorld) head(name string) {
	w.t.Helper()
	w.press("wz:seller:platform", "")
	w.say(name, "Возраст")
	w.press("wz:age:0+", "")
	w.press("wz:prom:org", "")
	w.press("wz:skip", "")
}

func (w *newEventWorld) date(day, iso string, first bool) {
	w.t.Helper()
	w.say(day, "Вы написали")
	w.press("wz:dc:"+iso, "Время начала")
	w.press("wz:default", "")
	w.press("wz:se:0", "")
	w.press("wz:none", "")
	if !first {
		w.press("wz:same", "ещё один сеанс")
		return
	}
	w.press("wz:region:europe", "")
	w.say("Estonia", "")
	w.press("wz:country:EE", "")
	w.press("wz:city:"+w.city, "")
	w.press("wz:venue:"+w.venue, "")
	w.press("wz:plan:skip", "")
	w.say("40", "ещё один сеанс")
}

// rest answers the questions after the dates: one category at price, EUR, on
// sale now.
func (w *newEventWorld) rest(price string) {
	w.t.Helper()
	w.prices(price)
	w.extra("now")
}

func (w *newEventWorld) prices(price string) {
	w.t.Helper()
	w.press("wz:next", "")
	w.press("wz:mode:single", "")
	w.press("wz:default", "")
	w.say(price, "")
	w.press("wz:no", "")
}

func (w *newEventWorld) extra(publish string) {
	w.t.Helper()
	w.press("wz:skip", "")
	w.press("wz:cur:EUR", "")
	// Every sale of the test adds a sales channel; with two of them the bot
	// asks where to sell, once.
	if !w.tg.waitButton(w.user, "wz:pub:"+publish, time.Second) {
		var channel uuid.UUID
		w.row(`SELECT id FROM sales_channels WHERE org_id = $1 ORDER BY created_at LIMIT 1`, []any{w.org}, &channel)
		w.press("wz:ch:"+channel.String(), "")
		w.press("wz:done", "")
	}
	w.press("wz:pub:"+publish, "")
}

// half creates an event with two dates whose second one is refused.
func (w *newEventWorld) half(name string) {
	w.t.Helper()
	w.head(name)
	w.date("15.12.2099", "2099-12-15", true)
	w.press("wz:more", "")
	w.date("16.12.2099", "2099-12-16", false)
	w.rest("50")
	w.failer.arm(2)
	w.press("wz:publish", "не сохранён")
	w.failer.arm(0)
}

// site is every date of the organization: event, day, price, status.
func (w *newEventWorld) site() string {
	w.t.Helper()
	var out string
	w.row(`SELECT coalesce(string_agg(line, E'\n' ORDER BY line), '') FROM (
	  SELECT e.name || ' ' || to_char(s.start_at AT TIME ZONE 'Europe/Tallinn', 'DD.MM HH24:MI') || ' ' ||
	    (SELECT string_agg(t.name || '=' || t.price_amount || CASE WHEN t.is_open THEN '' ELSE ' closed' END, ',' ORDER BY t.sort_order, t.created_at)
	       FROM ticket_tiers t WHERE t.session_id = s.id AND t.deleted_at IS NULL) || ' ' || e.status AS line
	  FROM events e JOIN sessions s ON s.event_id = e.id WHERE e.org_id = $1 AND s.deleted_at IS NULL) x`, []any{w.org}, &out)
	return out
}

func (w *newEventWorld) wantSite(label string, lines ...string) {
	w.t.Helper()
	if got, want := w.site(), strings.Join(lines, "\n"); got != want {
		w.t.Fatalf("%s: the site has\n%s\nwant\n%s", label, got, want)
	}
}

func TestBotE2E_WizardNewEvent_StartOverMakesAnotherEvent(t *testing.T) {
	w := newNewEventWorld(t, 9301)
	w.open("wz:new", "")
	w.half("Autumn")
	const autumn = "Autumn 15.12 20:00 Входной билет=5000 published"
	w.wantSite("after the part save", autumn)

	if text := w.open("wz:new", "Autumn"); !strings.Contains(text, "уже на сайте") {
		t.Errorf("the resume screen does not say that a part is on the site:\n%s", text)
	}
	w.press("wz:restart", "")
	w.head("Winter")
	w.date("25.12.2099", "2099-12-25", true)
	w.rest("90")
	w.press("wz:publish", "Готово")
	w.wantSite("after the second event", autumn, "Winter 25.12 20:00 Входной билет=9000 published")
}

const unknownOutcome = "Не знаю, сохранился ли сеанс"

// lost presses a save whose request is carried out and whose answer, like
// that of every other request to the import, does not come.
func (w *newEventWorld) lost(data string) {
	w.t.Helper()
	w.lose.Store(true)
	if text := w.press(data, unknownOutcome); strings.Contains(text, "не сохранён") {
		w.t.Errorf("the answer claims that nothing was saved:\n%s", text)
	}
}

// lostFirst leaves a draft of two dates whose first one is on the site and
// sold; the bot has just found it. The tests that go on from here are apart:
// one account may press 120 buttons a minute.
func (w *newEventWorld) lostFirst(name string) {
	w.t.Helper()
	w.open("wz:new", "")
	w.head(name)
	w.date("15.12.2099", "2099-12-15", true)
	w.press("wz:more", "")
	w.date("16.12.2099", "2099-12-16", false)
	w.rest("50")
	w.lost("wz:publish")
	w.sold(name)
	w.open("wz:new", unknownOutcome) // the site still does not answer
	w.lose.Store(false)
	if text := w.open("wz:new", name); !strings.Contains(text, "уже на сайте") {
		w.t.Errorf("the resume screen does not say that a part is on the site:\n%s", text)
	}
}

// sold sells a place of the only session of the event called name.
func (w *newEventWorld) sold(name string) (ev, ses uuid.UUID) {
	w.t.Helper()
	w.row(`SELECT e.id, s.id FROM events e JOIN sessions s ON s.event_id = e.id WHERE e.org_id = $1 AND e.name = $2`, []any{w.org, name}, &ev, &ses)
	w.paidOrder(ev, ses)
	return ev, ses
}

// untouched checks that no sold date was moved, nobody got a letter about it
// and no date offers more places than the hall has.
func (w *newEventWorld) untouched(label string) {
	w.t.Helper()
	var changes, letters, most int
	w.row(`SELECT (SELECT count(*) FROM session_changes c JOIN events e ON e.id = c.event_id WHERE e.org_id = $1),
	  (SELECT count(*) FROM worker_jobs j JOIN orders o ON j.payload->>'order_id' = o.id::text WHERE j.job_type = 'session.change_email' AND o.org_id = $1),
	  (SELECT max(n) FROM (SELECT count(*) FILTER (WHERE t.is_open) AS n FROM session_seats x JOIN ticket_tiers t ON t.id = x.tier_id
	     JOIN sessions s ON s.id = x.session_id JOIN events e ON e.id = s.event_id WHERE e.org_id = $1 GROUP BY x.session_id) q)`,
		[]any{w.org}, &changes, &letters, &most)
	if changes != 0 || letters != 0 || most > 40 {
		w.t.Errorf("%s: %d changes of dates, %d letters, %d places in a hall of 40", label, changes, letters, most)
	}
}

func TestBotE2E_WizardNewEvent_LostAnswer(t *testing.T) {
	w := newNewEventWorld(t, 9302)
	w.open("wz:new", "")
	w.head("Spring")
	w.date("15.12.2099", "2099-12-15", true)
	w.rest("50")
	w.lost("wz:publish")
	const spring = "Spring 15.12 20:00 Входной билет=5000 published"
	w.wantSite("after the lost answer", spring)
	w.sold("Spring")
	// Nothing of the draft changes while the outcome is not known.
	w.press("wz:retry", unknownOutcome)
	w.press("wz:cancel", unknownOutcome) // leaving is possible, and says what is not known
	w.press("wz:cancel:no", "Spring")
	w.press("wz:publish", unknownOutcome)
	w.lose.Store(false)
	// All of it is there: that is a save like any other.
	if text := w.press("wz:retry", "Готово"); strings.Contains(text, "не сохранён") {
		t.Errorf("a saved event is reported as not saved:\n%s", text)
	}
	w.wantSite("after the retry", spring)

	// Published later: the same, and it stays a draft.
	w.open("wz:new", "")
	w.head("Summer")
	w.date("17.12.2099", "2099-12-17", true)
	w.prices("50")
	w.extra("later")
	w.lost("wz:publish")
	w.lose.Store(false)
	const summer = "Summer 17.12 20:00 Входной билет=5000 draft"
	// "+ New event" finds it saved and starts another one.
	w.open("wz:new", "Готово")
	w.head("Winter")
	w.date("25.12.2099", "2099-12-25", true)
	w.rest("90")
	w.press("wz:publish", "Готово")
	w.wantSite("after another event", spring, summer, "Winter 25.12 20:00 Входной билет=9000 published")
	w.untouched("at the end")
}

// The first of two dates is on the site and the bot does not know it. What the
// person changes then reaches it, and its time stays.
func TestBotE2E_WizardNewEvent_LostAnswerThenCorrections(t *testing.T) {
	w := newNewEventWorld(t, 9306)
	w.lostFirst("Autumn")
	w.press("wz:resume", "Правка мероприятия")
	w.press("wz:e:name", "")
	w.say("Autumn, corrected", "Правка мероприятия")
	w.press("wz:e:tickets", "")
	w.press("wz:td:all", "")
	w.press("wz:default", "")
	w.say("70", "")
	w.press("wz:no", "Правка мероприятия")
	// The second date is taken out and another one comes in its place.
	w.press("wz:e:drop:2", "Правка мероприятия")
	w.press("wz:e:date", "")
	w.say("19.12.2099", "Вы написали")
	w.press("wz:dc:2099-12-19", "Время начала")
	w.press("wz:default", "")
	w.press("wz:se:0", "")
	w.press("wz:none", "")
	w.press("wz:same", "")
	w.press("wz:st:same", "")
	w.press("wz:sc:next", "")
	w.press("wz:next", "Правка мероприятия")
	w.press("wz:publish", "Что уйдёт на сайт")
	w.press("wz:publish:go", "Готово")
	w.wantSite("after the corrections", "Autumn, corrected 15.12 20:00 Входной билет=7000 published", "Autumn, corrected 19.12 20:00 Входной билет=7000 published")
	w.untouched("after the corrections")
}

// Started over: the date that is on the site stays, and only it.
func TestBotE2E_WizardNewEvent_LostAnswerThenStartedOver(t *testing.T) {
	w := newNewEventWorld(t, 93061)
	w.lostFirst("Spring")
	w.press("wz:restart", "")
	w.head("Winter")
	w.date("25.12.2099", "2099-12-25", true)
	w.rest("90")
	w.press("wz:publish", "Готово")
	w.wantSite("after starting over", "Spring 15.12 20:00 Входной билет=5000 published", "Winter 25.12 20:00 Входной билет=9000 published")
	w.untouched("after starting over")
}

// Dropped: the answer says what stays.
func TestBotE2E_WizardNewEvent_LostAnswerThenDropped(t *testing.T) {
	w := newNewEventWorld(t, 93062)
	w.lostFirst("Summer")
	w.press("wz:resume", "Правка мероприятия")
	if text := w.press("wz:cancel", ""); !strings.Contains(text, "Часть уже на сайте") {
		t.Errorf("the question before leaving:\n%s", text)
	}
	if text := w.press("wz:cancel:drop", "Черновик удалён"); strings.Contains(text, "Ничего не сохранено") {
		t.Errorf("the answer claims that nothing was saved:\n%s", text)
	}
	w.wantSite("after dropping the rest", "Summer 15.12 20:00 Входной билет=5000 published")
	w.untouched("at the end")
}

// Every date that was saved is cancelled on the site: the draft says so and
// takes a new date.
func TestBotE2E_WizardNewEvent_LostAnswerThenCancelled(t *testing.T) {
	w := newNewEventWorld(t, 9308)
	w.open("wz:new", "")
	w.head("Autumn")
	w.date("15.12.2099", "2099-12-15", true)
	w.press("wz:more", "")
	w.date("16.12.2099", "2099-12-16", false)
	w.rest("50")
	w.lost("wz:publish")
	_, ses := w.sold("Autumn")
	if _, err := w.pool.Exec(context.Background(), `UPDATE sessions SET status = 'cancelled' WHERE id = $1`, ses); err != nil {
		t.Fatal(err)
	}
	w.lose.Store(false)
	w.open("wz:new", "Autumn")
	w.press("wz:resume", "Правка мероприятия")
	w.press("wz:e:drop:2", "все его сеансы отменены")
	w.press("wz:e:date", "")
	w.say("19.12.2099", "Вы написали")
	w.press("wz:dc:2099-12-19", "Время начала")
	w.press("wz:default", "")
	w.press("wz:se:0", "")
	w.press("wz:none", "")
	w.press("wz:same", "")
	w.press("wz:st:same", "")
	w.press("wz:sc:next", "")
	w.press("wz:next", "Правка мероприятия")
	w.press("wz:publish", "Что уйдёт на сайт")
	w.press("wz:publish:go", "Готово")
	w.wantSite("after a new date", "Autumn 15.12 20:00 Входной билет=5000 published", "Autumn 19.12 20:00 Входной билет=5000 published")
	w.untouched("at the end")
}

// The lookup of a key finds what the organization saved under it, nothing of
// another organization, and writes nothing.
func TestBotE2E_WizardEdit_LostAnswerLookup(t *testing.T) {
	w := newNewEventWorld(t, 9309)
	other := newNewEventWorld(t, 9310)
	ev, ses := w.event("Autumn", "15.12.2099", "18:00", "", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	var ref string
	w.row(`SELECT external_ref FROM session_external_refs WHERE session_id = $1`, []any{ses}, &ref)
	look := func(at *newEventWorld, ref string) eventbot.ImportLookup {
		t.Helper()
		got, err := at.direct.LookUpImport(context.Background(), at.jwt, at.org, ref)
		if err != nil {
			t.Fatalf("lookup: %v", err)
		}
		return got
	}
	if got := look(w, ref); got.EventID != ev.String() || got.SessionID != ses.String() || got.Deleted {
		t.Errorf("own key = %+v", got)
	}
	if got := look(other, ref); got != (eventbot.ImportLookup{}) {
		t.Errorf("the key of another organization = %+v", got)
	}
	if got := look(w, "keep-unknown"); got != (eventbot.ImportLookup{}) {
		t.Errorf("an unknown key = %+v", got)
	}
	if _, err := other.direct.LookUpImport(context.Background(), other.jwt, w.org, ref); err == nil {
		t.Error("a member of another organization may look the key up")
	}
	w.wantSite("after the lookups", "Autumn 15.12 18:00 Entry=2000 published")
	other.wantSite("after the lookups")
	if _, err := w.pool.Exec(context.Background(), `UPDATE sessions SET deleted_at = now() WHERE id = $1`, ses); err != nil {
		t.Fatal(err)
	}
	if got := look(w, ref); !got.Deleted || got.SessionID != "" {
		t.Errorf("the key of a deleted date = %+v", got)
	}
}

// A date added to an event that sells already.
func TestBotE2E_WizardEdit_LostAnswerOfAnAddedDate(t *testing.T) {
	w := newNewEventWorld(t, 9307)
	ev, ses := w.event("On sale", "15.12.2099", "18:00", "", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	w.paidOrder(ev, ses)
	before := w.dates(ses, true)
	add := func(day, iso string) {
		w.open("wz:edit:"+ev.String(), "Правка мероприятия")
		w.press("wz:e:date", "")
		w.say(day, "Вы написали")
		w.press("wz:dc:"+iso, "Время начала")
		w.press("wz:default", "")
		w.press("wz:se:0", "")
		w.press("wz:none", "")
		w.press("wz:same", "")
		w.press("wz:st:same", "")
		w.press("wz:sc:next", "")
		w.press("wz:next", "Правка мероприятия")
		w.press("wz:publish", "Что уйдёт на сайт")
	}
	line := func(day string) string { return "On sale " + day + " 18:00 Entry=2000 published" }

	add("17.12.2099", "2099-12-17")
	w.lost("wz:publish:go")
	w.press("wz:retry", unknownOutcome)
	w.lose.Store(false)
	w.press("wz:retry", "Сохранено")
	w.wantSite("after the retry", line("15.12"), line("17.12"))

	// Nobody received this one: it is sent as it was, once.
	add("18.12.2099", "2099-12-18")
	w.failer.refuse = false
	w.failer.arm(1)
	w.press("wz:publish:go", unknownOutcome)
	w.failer.arm(0)
	w.press("wz:retry", "Сохранено")
	w.wantSite("after a request that did not arrive", line("15.12"), line("17.12"), line("18.12"))

	// Opened for an edit again: the date is there, so the draft is closed and
	// the event opens with it.
	add("19.12.2099", "2099-12-19")
	w.lost("wz:publish:go")
	w.lose.Store(false)
	if text := w.open("wz:edit:"+ev.String(), "Правка мероприятия"); !strings.Contains(text, "Сохранено") || !strings.Contains(text, "19.12.2099") {
		t.Errorf("opening the event again:\n%s", text)
	}
	w.wantSite("after opening it again", line("15.12"), line("17.12"), line("18.12"), line("19.12"))
	w.sameDates("the lost answers", ses, before, true)
	w.untouched("at the end")
}

func TestBotE2E_WizardNewEvent_CorrectionReachesBothDates(t *testing.T) {
	w := newNewEventWorld(t, 9303)
	w.open("wz:new", "")
	w.half("Autumn")
	var ev, ses uuid.UUID
	w.row(`SELECT e.id, s.id FROM events e JOIN sessions s ON s.event_id = e.id WHERE e.org_id = $1`, []any{w.org}, &ev, &ses)

	w.press("wz:resume", "Правка мероприятия")
	w.press("wz:e:name", "")
	w.say("Autumn, corrected", "Правка мероприятия")
	w.press("wz:e:tickets", "")
	w.press("wz:td:all", "")
	w.press("wz:default", "")
	w.say("70", "")
	w.press("wz:no", "Правка мероприятия")
	// The first date is moved elsewhere meanwhile: it keeps its new time.
	if _, err := w.direct.MoveSession(context.Background(), w.jwt, w.org, ev, ses, time.Date(2099, 12, 14, 17, 0, 0, 0, time.UTC), "move"); err != nil {
		t.Fatal(err)
	}
	preview := w.press("wz:publish", "")
	for _, want := range []string{"70", "16.12.2099"} {
		if !strings.Contains(preview, want) {
			t.Errorf("the preview lacks %q:\n%s", want, preview)
		}
	}
	if w.tg.waitButton(w.user, "wz:publish:force", 500*time.Millisecond) {
		w.press("wz:publish:force", "Готово")
	} else {
		w.press("wz:publish:go", "Готово")
	}
	w.wantSite("after the correction",
		"Autumn, corrected 14.12 19:00 Входной билет=7000 published", "Autumn, corrected 16.12 20:00 Входной билет=7000 published")
}

func TestBotE2E_WizardNewEvent_BackAfterThePlaces(t *testing.T) {
	w := newNewEventWorld(t, 9304)
	w.open("wz:new", "")
	w.head("Autumn")
	w.date("15.12.2099", "2099-12-15", true)
	w.press("wz:next", "")
	w.press("wz:mode:multi", "")
	w.press("wz:kind:parallel", "")
	w.say("Adult", "")
	w.say("50", "")
	w.say("10", "")
	w.press("wz:back", "Adult")
	w.say("20", "")
	w.press("wz:more", "")
	w.say("Child", "")
	w.say("0", "")
	w.say("5", "")
	w.press("wz:done", "")
	w.press("wz:skip", "")
	w.press("wz:cur:EUR", "")
	if text := w.press("wz:pub:now", ""); !strings.Contains(text, "бесплатно") {
		t.Errorf("the summary does not say that Child is free:\n%s", text)
	}
	w.press("wz:publish", "Готово")
	w.wantSite("after the save", "Autumn 15.12 20:00 Adult=5000,Child=0 published")
	var places string
	w.row(`SELECT string_agg(t.name || '=' || t.capacity, ',' ORDER BY t.sort_order) FROM ticket_tiers t JOIN sessions s ON s.id = t.session_id
	  JOIN events e ON e.id = s.event_id WHERE e.org_id = $1`, []any{w.org}, &places)
	if places != "Adult=20,Child=5" {
		t.Errorf("places = %s", places)
	}
}

func TestBotE2E_WizardNewEvent_EditAsksAboutAnUnfinishedOne(t *testing.T) {
	w := newNewEventWorld(t, 9305)
	ev, _ := w.event("On the site", "15.12.2099", "18:00", "", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	draft := func() string {
		var name string
		w.row(`SELECT state->'event'->>'name' FROM bot_drafts WHERE telegram_user_id = $1`, []any{w.user}, &name)
		return name
	}
	w.open("wz:new", "")
	w.head("Unfinished")
	for _, verb := range []string{"edit", "copy"} {
		w.open("wz:"+verb+":"+ev.String(), "Unfinished")
		if got := draft(); got != "Unfinished" {
			t.Fatalf("%s replaced the draft with %q before an answer", verb, got)
		}
	}
	w.press("wz:resume", "")
	w.open("wz:edit:"+ev.String(), "Unfinished")
	w.press("wz:edit!:"+ev.String(), "Правка мероприятия")
	if got := draft(); got != "On the site" {
		t.Fatalf("the draft is %q", got)
	}
	// Nothing was changed in this draft, so nothing is asked.
	w.open("wz:copy:"+ev.String(), "Копия")
	w.open("wz:edit:"+ev.String(), "Правка мероприятия")
}
