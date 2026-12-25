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
)

type newEventWorld struct {
	*keepWorld
	failer *importFailer
	lose   atomic.Bool // the import finishes, its answer does not come
}

func newNewEventWorld(t *testing.T, user int64) *newEventWorld {
	w := &newEventWorld{}
	w.keepWorld = newKeepWorldVia(t, user, func(h http.Handler) http.Handler {
		w.failer = &importFailer{next: h}
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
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
	w.press("wz:next", "")
	w.press("wz:mode:single", "")
	w.press("wz:default", "")
	w.say(price, "")
	w.press("wz:no", "")
	w.extra()
}

func (w *newEventWorld) extra() {
	w.t.Helper()
	w.press("wz:skip", "")
	w.press("wz:cur:EUR", "")
	w.press("wz:pub:now", "")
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

func TestBotE2E_WizardNewEvent_LostAnswer(t *testing.T) {
	w := newNewEventWorld(t, 9302)
	one := func(name, day, iso string) {
		w.head(name)
		w.date(day, iso, true)
		w.rest("50")
		w.lose.Store(true)
		w.press("wz:publish", "не сохранён")
		w.lose.Store(false)
	}
	// The same draft saved again writes the same event.
	w.open("wz:new", "")
	one("Spring", "15.12.2099", "2099-12-15")
	const spring = "Spring 15.12 20:00 Входной билет=5000 published"
	w.wantSite("after the lost answer", spring)
	w.press("wz:retry", "Готово")
	w.wantSite("after the retry", spring)

	// Another draft writes another one.
	w.open("wz:new", "")
	one("Summer", "17.12.2099", "2099-12-17")
	w.open("wz:new", "")
	w.press("wz:restart", "")
	w.head("Winter")
	w.date("25.12.2099", "2099-12-25", true)
	w.rest("90")
	w.press("wz:publish", "Готово")
	w.wantSite("after starting over", spring, "Summer 17.12 20:00 Входной билет=5000 published", "Winter 25.12 20:00 Входной билет=9000 published")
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
