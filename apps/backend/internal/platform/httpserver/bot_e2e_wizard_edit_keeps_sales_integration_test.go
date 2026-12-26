//go:build integration

package httpserver

// Whatever the bot lets a person change in the prices and categories of an
// existing date, the date stays on sale if it was, and it offers no more places
// than before unless the person entered the number.

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/gaquota"
)

// onSale is the places a buyer can take right now.
func (w *keepWorld) onSale(ses uuid.UUID) (n int) {
	w.t.Helper()
	w.row(`SELECT count(*)::int FROM session_seats x JOIN ticket_tiers t ON t.id = x.tier_id
		WHERE t.session_id = $1 AND t.deleted_at IS NULL AND t.is_open AND x.status = 'available'
		  AND coalesce(t.sale_window_start, now()) <= now() AND coalesce(t.sale_window_end, 'infinity') > now()`, []any{ses}, &n)
	return n
}

// sweep hands the places of the finished categories of a line on, as the
// worker does.
func (w *keepWorld) sweep(ses uuid.UUID) {
	w.t.Helper()
	q := gen.New(w.pool)
	due, err := q.ListDueTierHandOvers(context.Background(), 1000)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, l := range due {
		if l.SessionID != ses {
			continue
		}
		if _, err := gaquota.HandOver(context.Background(), q, l); err != nil {
			w.t.Fatal(err)
		}
	}
}

// endPeriod makes the first period of a line end last midnight.
func (w *keepWorld) endPeriod(ses uuid.UUID) {
	w.t.Helper()
	if _, err := w.pool.Exec(context.Background(), `UPDATE ticket_tiers SET sale_window_end = date_trunc('day', now() AT TIME ZONE 'Europe/Tallinn') AT TIME ZONE 'Europe/Tallinn'
		WHERE session_id = $1 AND sale_window_end < '2099-12-10'`, ses); err != nil {
		w.t.Fatal(err)
	}
	w.sweep(ses)
}

// tierIDs is the ids of the date's categories in their order.
func (w *keepWorld) tierIDs(ses uuid.UUID) (ids string) {
	w.t.Helper()
	w.row(`SELECT string_agg(id::text, ',' ORDER BY sort_order, id) FROM ticket_tiers WHERE session_id = $1 AND deleted_at IS NULL`, []any{ses}, &ids)
	return ids
}

// answers types and presses its way through the questions: "!x" presses x.
func (w *keepWorld) answers(list ...string) string {
	w.t.Helper()
	last := ""
	for _, a := range list {
		if a[0] == '!' {
			last = w.press("wz:"+a[1:], "")
			continue
		}
		last = w.say(a, "")
	}
	return last
}

func keepLine(limit int32, until string) []bil24compat.ImportSessionCategory {
	next := 1
	early := keepCat("Early", 15, 40)
	early.NextCategoryIndex, early.SellEndTime = &next, until
	if limit > 0 {
		early.SellLimit = &limit
	}
	return []bil24compat.ImportSessionCategory{early, keepCat("Regular", 20, 0)}
}

// keepLine3 is a line of three whose first two categories end on these days.
func keepLine3(first, second string) []bil24compat.ImportSessionCategory {
	one, two := 1, 2
	early, middle := keepCat("Early", 15, 40), keepCat("Middle", 18, 0)
	early.NextCategoryIndex, early.SellEndTime = &one, first
	middle.NextCategoryIndex, middle.SellStartTime, middle.SellEndTime = &two, first, second
	return []bil24compat.ImportSessionCategory{early, middle, keepCat("Regular", 20, 0)}
}

func TestBotE2E_WizardEditKeepsADateOnSale(t *testing.T) {
	var w *keepWorld // one account a case: the bot limits the messages of a minute
	const byDay = "2099-12-02T00:00:00+02:00"
	one := []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)}
	two := []bil24compat.ImportSessionCategory{keepCat("Adult", 20, 40), keepCat("Child", 10, 20)}
	sell := func(category string, sold, held int) func(uuid.UUID) {
		return func(ses uuid.UUID) { w.take(ses, category, sold, held) }
	}
	for i, c := range []struct {
		name    string
		cats    []bil24compat.ImportSessionCategory
		before  func(ses uuid.UUID)
		answers []string
		grown   int  // places the person entered on top
		newIDs  bool // categories sold at once are told apart by name
	}{
		{name: "one category gets a new name", cats: one, before: sell("Entry", 4, 2),
			answers: []string{"Admission", "25", "!no"}},
		{name: "a line gets new names", cats: keepLine(10, ""), before: sell("Early", 4, 2),
			answers: []string{"First", "16", "10", "Second", "21", "!last"}},
		{name: "the first of a line gets a new name", cats: keepLine(0, byDay), before: sell("Early", 4, 2),
			answers: []string{"First", "16", "03.12.2099", "!dc:2099-12-03", "Regular", "20", "!last"}},
		{name: "a line stops at fewer tickets than it sold", cats: keepLine(10, ""), before: sell("Early", 4, 2),
			answers: []string{"Early", "16", "5", "Regular", "20", "!last"}},
		{name: "a line that has moved on", cats: keepLine(0, byDay), before: func(ses uuid.UUID) {
			w.take(ses, "Early", 4, 0)
			w.endPeriod(ses)
		}, answers: []string{"First", "16", "05.12.2099", "!dc:2099-12-05", "Regular", "22", "!last"}},
		{name: "a category sold at once is replaced", cats: two, before: sell("Adult", 4, 2), newIDs: true,
			answers: []string{"Grown-up", "20", "40", "!more", "Child", "10", "20", "!done"}},
		{name: "a category sold at once gets more places", cats: two, before: sell("Adult", 4, 2), grown: 5,
			answers: []string{"Adult", "20", "45", "!more", "Child", "10", "20", "!done"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w = newKeepWorld(t, int64(92130+i))
			ev, ses := w.event(c.name, "17.12.2099", "12:00", "18:00", c.cats)
			c.before(ses)
			all, _ := w.offered(ses)
			ids := w.tierIDs(ses)
			if w.onSale(ses) == 0 {
				t.Fatal("the date is not on sale before the edit")
			}
			w.edit(ev)
			w.answers(c.answers...)
			w.publish()
			check := func(when string) {
				t.Helper()
				if got, _ := w.offered(ses); got != all+c.grown || w.onSale(ses) == 0 {
					t.Errorf("%s: %d places, %d on sale now, want %d in all\n%s", when, got, w.onSale(ses), all+c.grown, w.dates(ses, true))
				}
			}
			w.sweep(ses)
			check("after the save")
			if got := w.tierIDs(ses); !c.newIDs && got != ids {
				t.Errorf("categories = %s, want %s", got, ids)
			}
			// The end of the first period hands the places on, once.
			w.endPeriod(ses)
			check("after the first period")
		})
	}

	for i, c := range []struct {
		name, says string
		cats       []bil24compat.ImportSessionCategory
		before     func(ses uuid.UUID)
		answers    []string
	}{
		{name: "a name of a line in another place", says: "в веб-ивент-центре", cats: keepLine(10, ""), answers: []string{"Regular"}},
		{name: "one more in a line", says: "в веб-ивент-центре", cats: keepLine(10, ""), answers: []string{"Early", "15", "10", "Second", "20", "!next"}},
		{name: "a number alone in place of a stored day", says: "Одно число билетов его не убирает", cats: keepLine(0, byDay), answers: []string{"Early", "15", "10"}},
		{name: "a sale that would end before it starts", says: "закончилась бы раньше", cats: keepLine3(byDay, "2099-12-11T00:00:00+02:00"),
			answers: []string{"Early", "15", "05.12.2099", "!dc:2099-12-05", "Middle", "18", "!next", "05.12.2099", "!dc:2099-12-05", "Regular", "20", "!last", "!publish"}},
		{name: "nothing left to sell", says: "не осталось бы свободных мест", cats: two, before: sell("Adult", 40, 0),
			answers: []string{"Adult", "20", "40", "!more", "Child", "10", "19", "!done", "!publish"}},
	} {
		t.Run("refused: "+c.name, func(t *testing.T) {
			w = newKeepWorld(t, int64(92150+i))
			ev, ses := w.event(c.name, "17.12.2099", "12:00", "18:00", c.cats)
			if c.before != nil {
				c.before(ses)
				w.take(ses, "Child", 19, 0)
			}
			before := w.dates(ses, true)
			w.edit(ev)
			if got := w.answers(c.answers...); !strings.Contains(got, c.says) {
				t.Errorf("no refusal:\n%s", got)
			}
			w.sameDates(c.name, ses, before, true)
			w.step(e2eMessageAs(w.user, "/menu"), "Что будем делать")
		})
	}
}

// "For all sessions" changes the dates that sell the way the first one does,
// a closed category beside the one on sale aside.
func TestBotE2E_WizardForAllSessionsKeepsOtherWaysOfSelling(t *testing.T) {
	w := newKeepWorld(t, 9214)
	ev, first := w.event("All dates", "21.12.2099", "12:00", "18:00", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 30)})
	date := func(ses uuid.UUID, day string, cats ...bil24compat.ImportSessionCategory) uuid.UUID {
		req := bil24compat.ImportSessionRequest{Source: bil24compat.SourceArena,
			Action:      bil24compat.ImportSessionAction{ArenaEventID: ev.String(), ActionName: "All dates"},
			ActionEvent: bil24compat.ImportSessionActionEvent{Currency: "EUR"}, CategoryList: cats, Publish: true}
		if ses == uuid.Nil {
			req.ExternalRef = "keep-" + uuid.NewString()[:8]
			req.ActionEvent.Day, req.ActionEvent.Time = day, "12:00"
			req.Venue = bil24compat.ImportSessionVenue{ArenaVenueID: w.venue}
		} else {
			req.ActionEvent.ArenaSessionID = ses.String()
		}
		res, err := w.direct.ImportEventBundle(context.Background(), w.jwt, w.org, req)
		if err != nil {
			t.Fatal(err)
		}
		return uuid.MustParse(res.SessionID)
	}
	beside := date(uuid.Nil, "22.12.2099", keepCat("Entry", 20, 30), keepCat("Old", 10, 10))
	w.take(beside, "Old", 3, 0)
	w.take(beside, "Entry", 5, 0)
	date(beside, "", keepCat("Entry", 20, 0)) // closes the other one
	other := date(uuid.Nil, "23.12.2099", keepCat("Adult", 20, 40), keepCat("Child", 10, 20))
	named := date(uuid.Nil, "24.12.2099", keepCat("Balcony", 20, 40))
	w.take(named, "Balcony", 4, 0)
	was, wasNamed := w.dates(other, true), w.dates(named, true)

	w.edit(ev)
	w.press("wz:td:all", "")
	if got := w.answers("Admission", "25", "!no"); !strings.Contains(got, "не меняет эти сеансы: 23.12.2099 12:00, 24.12.2099 12:00.") {
		t.Errorf("the date left alone is not named:\n%s", got)
	}
	if preview := w.publish(); !strings.Contains(preview, "«Entry» → «Admission», продано билетов: 5. Проданные в них билеты тоже получат новое название.") {
		t.Errorf("the preview does not tell of the sold tickets:\n%s", preview)
	}
	w.sameDates("for all sessions", other, was, true)
	w.sameDates("for all sessions, another name", named, wasNamed, true)
	for label, ses := range map[string]uuid.UUID{"the first": first, "a closed category beside": beside} {
		var name string
		var places int
		w.row(`SELECT t.name, count(x.id)::int FROM ticket_tiers t JOIN session_seats x ON x.tier_id = t.id
			WHERE t.session_id = $1 AND t.is_open GROUP BY t.id, t.name`, []any{ses}, &name, &places)
		if name != "Admission" || places != 30 || w.onSale(ses) == 0 {
			t.Errorf("%s: %q has %d places, %d on sale", label, name, places, w.onSale(ses))
		}
	}
}
