//go:build integration

package httpserver

// What the bot does while it does not know what is on the site. Every check is
// made in the database: how many events and dates there are, and whether the
// event is on sale.

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
)

func (w *newEventWorld) answers404(match func(path string) bool, body string) {
	f := answerFunc(func(_ http.Handler, rw http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !match(r.URL.Path) {
			return false
		}
		rw.WriteHeader(http.StatusNotFound)
		_, _ = rw.Write([]byte(body))
		return true
	})
	w.answer.Store(&f)
}

func isRealImport(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/imports/event-bundle") && r.URL.Query().Get("dry_run") == ""
}

// try presses a button if the bot shows it, whatever it answers.
func (w *newEventWorld) try(data string) {
	w.t.Helper()
	if w.tg.waitButton(w.user, data, time.Second) {
		w.step(e2eCallbackAs(w.user, data), "")
	}
}

// counts is the events of the organization, its dates, and the events on sale.
func (w *newEventWorld) counts() (events, dates, onSale int) {
	w.t.Helper()
	w.row(`SELECT (SELECT count(*) FROM events WHERE org_id = $1),
	  (SELECT count(*) FROM sessions s JOIN events e ON e.id = s.event_id WHERE e.org_id = $1 AND s.deleted_at IS NULL),
	  (SELECT count(*) FROM events WHERE org_id = $1 AND status = 'published')`, []any{w.org}, &events, &dates, &onSale)
	return events, dates, onSale
}

func (w *newEventWorld) wantCounts(label string, events, dates, onSale int) {
	w.t.Helper()
	if e, d, s := w.counts(); e != events || d != dates || s != onSale {
		w.t.Fatalf("%s: %d events, %d dates, %d on sale; want %d, %d, %d", label, e, d, s, events, dates, onSale)
	}
}

func (w *newEventWorld) twoDates(name string) {
	w.t.Helper()
	w.open("wz:new", "")
	w.head(name)
	w.date("15.12.2099", "2099-12-15", true)
	w.press("wz:more", "")
	w.date("16.12.2099", "2099-12-16", false)
	w.rest("50")
}

// A 404 that is not the event's own does not make the draft a new event.
func TestBotE2E_WizardUnknown_AForeign404(t *testing.T) {
	for i, c := range []struct {
		name, body string
		match      func(string) bool
	}{
		{"of the event, without a code", "<html>not found</html>", func(p string) bool {
			return strings.HasPrefix(p, "/v1/events/") && strings.Count(p, "/") == 3
		}},
		{"of the dates, with the event's code", `{"error":{"code":"event.not_found","message":"event not found"}}`, func(p string) bool {
			return strings.HasPrefix(p, "/v1/organizations/") && strings.Contains(p, "/events/") && strings.HasSuffix(p, "/sessions")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newNewEventWorld(t, int64(9320+i))
			w.twoDates("Autumn")
			w.lose.Store(true)
			w.press("wz:publish", "")
			w.settled()
			w.wantCounts("after the lost answer", 1, 1, 1)
			w.answers404(c.match, c.body)
			w.lose.Store(false)
			w.try("wz:retry")
			w.answer.Store(nil)
			w.try("wz:retry")
			w.try("wz:publish")
			w.try("wz:publish:go")
			w.wantCounts("at the end", 1, 2, 1)
		})
	}
}

// A success that does not name what was saved is no answer.
func TestBotE2E_WizardUnknown_ASuccessWithoutIDs(t *testing.T) {
	w := newNewEventWorld(t, 9322)
	w.twoDates("Autumn")
	w.sentOnce(func(api http.Handler, rw http.ResponseWriter, r *http.Request) {
		api.ServeHTTP(httptest.NewRecorder(), r)
		_, _ = rw.Write([]byte("{}"))
	})
	w.press("wz:publish", "")
	w.settled()
	w.try("wz:retry")
	w.wantCounts("at the end", 1, 2, 1)
}

// sentOnce gives the next import that is not a dry run to f.
func (w *newEventWorld) sentOnce(f func(api http.Handler, rw http.ResponseWriter, r *http.Request)) {
	done := make(chan struct{}, 1)
	done <- struct{}{}
	a := answerFunc(func(api http.Handler, rw http.ResponseWriter, r *http.Request) bool {
		if !isRealImport(r) {
			return false
		}
		select {
		case <-done:
			f(api, rw, r)
			return true
		default:
			return false
		}
	})
	w.answer.Store(&a)
}

// settled waits until the bot has stopped saving.
func (w *newEventWorld) settled() {
	last := time.Now()
	for e, d, s := w.counts(); time.Since(last) < 2*time.Second; time.Sleep(200 * time.Millisecond) {
		if e2, d2, s2 := w.counts(); e2 != e || d2 != d || s2 != s {
			e, d, s, last = e2, d2, s2, time.Now()
		}
	}
}

// pendingDate is an event on sale and a draft whose new date was sent and
// never arrived.
func (w *newEventWorld) pendingDate() (ev uuid.UUID) {
	w.t.Helper()
	ev, _ = w.event("Autumn", "15.12.2099", "18:00", "", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	w.open("wz:edit:"+ev.String(), "Правка мероприятия")
	w.press("wz:e:date", "")
	w.say("17.12.2099", "Вы написали")
	w.press("wz:dc:2099-12-17", "Время начала")
	w.press("wz:default", "")
	w.press("wz:se:0", "")
	w.press("wz:none", "")
	w.press("wz:same", "")
	w.press("wz:st:same", "")
	w.press("wz:sc:next", "")
	w.press("wz:next", "Правка мероприятия")
	w.press("wz:publish", "Что уйдёт на сайт")
	w.sentOnce(func(_ http.Handler, rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusBadGateway) })
	w.press("wz:publish:go", "")
	w.settled()
	w.wantCounts("after a request that did not arrive", 1, 1, 1)
	return ev
}

// An event taken off sale is not put on sale by a repeated request.
func TestBotE2E_WizardUnknown_OffSaleStaysOffSale(t *testing.T) {
	w := newNewEventWorld(t, 9323)
	ev := w.pendingDate()
	if _, err := w.pool.Exec(context.Background(), `UPDATE events SET status = 'draft' WHERE id = $1`, ev); err != nil {
		t.Fatal(err)
	}
	w.try("wz:retry")
	w.settled()
	w.wantCounts("after the first retry", 1, 1, 0)
	w.press("wz:retry", "Сохранено")
	w.wantCounts("after the second retry", 1, 2, 0)
}

// Only the buttons that save send the date again.
func TestBotE2E_WizardUnknown_OtherButtonsOnlyLook(t *testing.T) {
	w := newNewEventWorld(t, 9324)
	w.pendingDate()
	pending := func() bool {
		var is bool
		w.row(`SELECT coalesce(state->'saved'->'pending', 'null'::jsonb) <> 'null'::jsonb FROM bot_drafts WHERE telegram_user_id = $1`, []any{w.user}, &is)
		return is
	}
	w.open("wz:new", "")
	w.try("wz:resume")
	w.settled()
	w.wantCounts("after another button", 1, 1, 1)
	if !pending() {
		t.Error("the draft forgot the date it does not know about")
	}
	w.press("wz:retry", "Сохранено")
	w.wantCounts("after the retry", 1, 2, 1)
}

// The answer about the second date of a new event is lost.
func TestBotE2E_WizardUnknown_TheSecondDate(t *testing.T) {
	w := newNewEventWorld(t, 9325)
	w.twoDates("Autumn")
	a := answerFunc(func(api http.Handler, rw http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/imports/event-bundle") {
			return false
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if isRealImport(r) && !bytes.Contains(body, []byte("16.12.2099")) {
			return false
		}
		api.ServeHTTP(httptest.NewRecorder(), r)
		rw.WriteHeader(http.StatusBadGateway)
		return true
	})
	w.answer.Store(&a)
	w.press("wz:publish", "Не знаю")
	w.wantCounts("after the lost answer", 1, 2, 1)
	w.sold16()
	w.answer.Store(nil)
	w.press("wz:retry", "Готово")
	w.wantSite("after the retry", "Autumn 15.12 20:00 Входной билет=5000 published", "Autumn 16.12 20:00 Входной билет=5000 published")
	w.untouched("at the end")
}

// sold16 sells a place of the date on the 16th.
func (w *newEventWorld) sold16() {
	w.t.Helper()
	var ev, ses uuid.UUID
	w.row(`SELECT e.id, s.id FROM events e JOIN sessions s ON s.event_id = e.id WHERE e.org_id = $1 ORDER BY s.start_at DESC LIMIT 1`, []any{w.org}, &ev, &ses)
	w.paidOrder(ev, ses)
}

// "Repeat as new" after a lost answer: what was sent stays one event, and the
// copy is another one.
func TestBotE2E_WizardUnknown_RepeatAsNew(t *testing.T) {
	w := newNewEventWorld(t, 9326)
	w.open("wz:new", "")
	w.head("Autumn")
	w.date("15.12.2099", "2099-12-15", true)
	w.rest("50")
	w.lost("wz:publish")
	ev, _ := w.sold("Autumn")
	w.open("wz:copy:"+ev.String(), unknownOutcome) // the site still does not answer
	w.lose.Store(false)
	if text := w.open("wz:copy:"+ev.String(), "Копия"); !strings.Contains(text, "Готово") {
		t.Errorf("the draft before it is not reported as saved:\n%s", text)
	}
	w.wantCounts("after opening the copy", 1, 1, 1)
	w.date("20.12.2099", "2099-12-20", true)
	w.press("wz:next", "")
	w.try("wz:cur:EUR")
	w.press("wz:publish", "Готово")
	w.wantCounts("after the copy", 2, 2, 2)
	w.untouched("at the end")
}
