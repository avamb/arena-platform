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

// draftName is the name in the stored draft, "-" when there is no draft.
func (w *newEventWorld) draftName() string {
	w.t.Helper()
	var name string
	w.row(`SELECT coalesce((SELECT coalesce(state->'event'->>'name', '') FROM bot_drafts WHERE telegram_user_id = $1), '-')`, []any{w.user}, &name)
	return name
}

// draftIs waits for the draft to be the one called name and answers its name.
func (w *newEventWorld) draftIs(name string) (got string) {
	w.t.Helper()
	for i := 0; i < 50; i++ {
		if got = w.draftName(); got == name {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return got
}

// deleteEvent deletes an event the way the event center does.
func (w *newEventWorld) deleteEvent(ev uuid.UUID) {
	w.t.Helper()
	req, _ := http.NewRequest(http.MethodDelete, w.base+"/v1/organizations/"+w.org.String()+"/events/"+ev.String(), nil)
	req.Header.Set("Authorization", "Bearer "+w.jwt)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		body, _ := io.ReadAll(res.Body)
		w.t.Fatalf("delete: %d %s", res.StatusCode, body)
	}
}

// exits are the ways out of a draft, and the draft that is there afterwards.
var exits = []struct {
	name  string
	leave func(w *newEventWorld, other uuid.UUID)
	draft string
}{
	{"delete the draft", func(w *newEventWorld, _ uuid.UUID) { w.try("wz:cancel"); w.try("wz:cancel:drop") }, "-"},
	{"start over", func(w *newEventWorld, _ uuid.UUID) { w.open("wz:new", ""); w.try("wz:restart") }, ""},
	{"edit another event", func(w *newEventWorld, other uuid.UUID) {
		w.open("wz:edit:"+other.String(), "")
		w.try("wz:edit!:" + other.String())
	}, "Other"},
	{"repeat another event", func(w *newEventWorld, other uuid.UUID) {
		w.open("wz:copy:"+other.String(), "")
		w.try("wz:copy!:" + other.String())
	}, "Other"},
}

// lostDraft is another event, and a draft of a new one whose only save got no
// answer.
func (w *newEventWorld) lostDraft() (other uuid.UUID) {
	w.t.Helper()
	other, _ = w.event("Other", "15.12.2099", "18:00", "", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	w.open("wz:new", "")
	w.head("Autumn")
	w.date("16.12.2099", "2099-12-16", true)
	w.rest("50")
	w.lose.Store(true)
	w.press("wz:publish", "")
	w.settled()
	w.wantCounts("after the lost answer", 2, 2, 2)
	return other
}

func (w *newEventWorld) live(name string) (id uuid.UUID, n int) {
	w.t.Helper()
	w.row(`SELECT coalesce((array_agg(id))[1], '00000000-0000-0000-0000-000000000000'), count(*) FROM events WHERE org_id = $1 AND name = $2 AND deleted_at IS NULL`, []any{w.org, name}, &id, &n)
	return id, n
}

// The event of a save without an answer was deleted: every way out works, and
// the draft can be saved again as a new event.
func TestBotE2E_WizardUnknown_TheEventIsDeleted(t *testing.T) {
	for i, exit := range exits {
		t.Run(exit.name, func(t *testing.T) {
			w := newNewEventWorld(t, int64(93300+i))
			other := w.lostDraft()
			ev, _ := w.live("Autumn")
			w.deleteEvent(ev)
			w.lose.Store(false)
			exit.leave(w, other)
			if got := w.draftIs(exit.draft); got != exit.draft {
				t.Fatalf("the draft is %q, want %q", got, exit.draft)
			}
			if _, n := w.live("Autumn"); n != 0 {
				t.Errorf("leaving the draft made %d events", n)
			}
		})
	}
	t.Run("save again", func(t *testing.T) {
		w := newNewEventWorld(t, 93310)
		w.lostDraft()
		ev, _ := w.live("Autumn")
		w.deleteEvent(ev)
		w.lose.Store(false)
		w.try("wz:retry")
		w.settled()
		if _, n := w.live("Autumn"); n != 0 {
			t.Fatalf("%d events were made before the person was told", n)
		}
		w.try("wz:publish")
		w.settled()
		if again, n := w.live("Autumn"); n != 1 || again == ev {
			t.Fatalf("%d events after the second save", n)
		}
		if got := w.draftName(); got != "-" {
			t.Errorf("the draft %q is still there", got)
		}
	})
}

// The import answers nothing but 500: what is on the site cannot be found
// out, and still nobody is held in the draft.
func TestBotE2E_WizardUnknown_TheImportIsDown(t *testing.T) {
	for i, exit := range exits {
		t.Run(exit.name, func(t *testing.T) {
			w := newNewEventWorld(t, int64(93320+i))
			other := w.lostDraft()
			asked, sent := 0, 0
			f := answerFunc(func(_ http.Handler, rw http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/imports/event-bundle") {
					return false
				}
				asked++
				if isRealImport(r) {
					sent++
				}
				rw.WriteHeader(http.StatusInternalServerError)
				return true
			})
			w.answer.Store(&f)
			m := w.tg.mark()
			exit.leave(w, other)
			if got := w.draftIs(exit.draft); got != exit.draft {
				t.Fatalf("the draft is %q, want %q", got, exit.draft)
			}
			w.tg.mu.Lock()
			said := strings.Join(w.tg.sent[m:], "\n")
			w.tg.mu.Unlock()
			if asked == 0 || sent != 0 {
				t.Errorf("leaving asked %d times and sent %d dates", asked, sent)
			}
			if !strings.Contains(said, "мог остаться на сайте") || strings.Contains(said, "Ничего не сохранено") {
				t.Errorf("what the person reads:\n%s", said)
			}
			w.wantCounts("at the end", 2, 2, 2)
		})
	}
}
