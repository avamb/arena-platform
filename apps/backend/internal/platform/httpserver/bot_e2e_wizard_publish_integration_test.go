//go:build integration

package httpserver

// A new event saved in part and corrected afterwards follows the rules of an
// edit, and a date added to an event goes on sale as the event is now.

import (
	"context"
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
)

func TestBotE2E_WizardNewEvent_StagesAfterAPartialSave(t *testing.T) {
	w := newNewEventWorld(t, 9311)
	w.open("wz:new", "")
	w.head("Autumn")
	w.date("15.12.2099", "2099-12-15", true)
	w.press("wz:more", "")
	w.date("16.12.2099", "2099-12-16", false)
	w.press("wz:next", "")
	w.press("wz:mode:multi", "")
	w.press("wz:kind:sequence", "")
	w.say("Early", "")
	w.say("10", "")
	w.say("10", "") // ten tickets
	w.say("Late", "")
	w.say("20", "")
	w.press("wz:last", "")
	w.extra("now")
	w.failer.arm(2)
	w.press("wz:publish", "не сохранён")
	w.failer.arm(0)
	_, ses := w.sold("Autumn")
	const ids = `SELECT string_agg(id::text, ',' ORDER BY sort_order) FROM ticket_tiers WHERE session_id = $1`
	var before, after string
	w.row(ids, []any{ses}, &before)

	w.open("wz:new", "Autumn")
	w.press("wz:resume", "Правка мероприятия")
	w.press("wz:e:tickets", "")
	w.press("wz:td:1", "")
	w.say("Late", "категорий в очереди") // the order of a line stays
	w.say("Early bird", "")
	w.say("12", "")
	w.say("10", "")
	w.say("Late", "")
	w.say("25", "")
	w.press("wz:next", "категорий в очереди") // and so does its length
	w.press("wz:last", "Правка мероприятия")
	if text := w.press("wz:publish", "Что уйдёт на сайт"); !strings.Contains(text, "меняются названия") || !strings.Contains(text, "увидят новые сеансы сразу") {
		t.Errorf("the preview:\n%s", text)
	}
	w.press("wz:publish:go", "Готово")
	w.wantSite("after the corrections",
		"Autumn 15.12 20:00 Early bird=1200,Late=2500 closed published",
		"Autumn 16.12 20:00 Early=1000,Late=2000 closed published")
	if w.row(ids, []any{ses}, &after); after != before {
		t.Errorf("the categories were replaced: %s, then %s", before, after)
	}
	w.untouched("at the end")
}

func TestBotE2E_WizardEdit_AnAddedDateFollowsTheEvent(t *testing.T) {
	w := newNewEventWorld(t, 9312)
	const told = "увидят новые сеансы сразу"
	ev, _ := w.event("Autumn", "15.12.2099", "18:00", "", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	status := func(to string) {
		t.Helper()
		if _, err := w.pool.Exec(context.Background(), `UPDATE events SET status = $2 WHERE id = $1`, ev, to); err != nil {
			t.Fatal(err)
		}
	}
	add := func(day, iso string) string {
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
		return w.press("wz:publish", "Что уйдёт на сайт")
	}
	status("draft")
	if text := add("17.12.2099", "2099-12-17"); strings.Contains(text, told) {
		t.Errorf("a draft event: the preview speaks of a sale:\n%s", text)
	}
	// Published meanwhile: the person is told first.
	status("published")
	w.press("wz:publish:go", told)
	w.wantSite("before the answer", "Autumn 15.12 18:00 Entry=2000 published")
	if w.tg.waitButton(w.user, "wz:publish:force", 0) {
		w.press("wz:publish:force", "Сохранено")
	} else {
		w.press("wz:publish:go", "Сохранено")
	}
	w.wantSite("after the save", "Autumn 15.12 18:00 Entry=2000 published", "Autumn 17.12 18:00 Entry=2000 published")
	var sale string
	w.row(`SELECT string_agg(DISTINCT status, ',') FROM sessions WHERE event_id = $1`, []any{ev}, &sale)
	if sale != "scheduled" {
		t.Errorf("the dates of a published event are %s", sale)
	}

	// The preview of a published event tells at once.
	if text := add("18.12.2099", "2099-12-18"); !strings.Contains(text, told) || !strings.Contains(text, "18.12.2099") {
		t.Errorf("a published event: the preview:\n%s", text)
	}
	w.press("wz:publish:go", "Сохранено")
	var n int
	if w.row(`SELECT count(*) FROM sessions WHERE event_id = $1 AND status = 'scheduled'`, []any{ev}, &n); n != 3 {
		t.Errorf("%d dates on sale, want 3", n)
	}
	w.untouched("at the end")
}

// A date kept as a draft in a published event stays one when its categories
// change: the bundle of an existing date asks for no publication.
func TestBotE2E_WizardEdit_ADraftDateStaysADraft(t *testing.T) {
	w := newNewEventWorld(t, 9313)
	ev, ses := w.event("Autumn", "15.12.2099", "18:00", "", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	if _, err := w.pool.Exec(context.Background(), `UPDATE sessions SET status = 'draft' WHERE id = $1`, ses); err != nil {
		t.Fatal(err)
	}
	w.open("wz:edit:"+ev.String(), "Правка мероприятия")
	w.press("wz:e:tickets", "")
	w.say("Entry", "")
	w.say("30", "")
	w.press("wz:no", "Правка мероприятия")
	if text := w.press("wz:publish", "Что уйдёт на сайт"); strings.Contains(text, "сразу после сохранения") {
		t.Errorf("the preview speaks of a sale:\n%s", text)
	}
	w.press("wz:publish:go", "Сохранено")
	w.wantSite("after the save", "Autumn 15.12 18:00 Entry=3000 published")
	var status string
	if w.row(`SELECT status FROM sessions WHERE id = $1`, []any{ses}, &status); status != "draft" {
		t.Errorf("the date is %s now", status)
	}
}
