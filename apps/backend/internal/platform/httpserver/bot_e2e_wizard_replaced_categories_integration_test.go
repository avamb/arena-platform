//go:build integration

package httpserver

// Categories of an existing date that are replaced in the bot: the date never
// offers more places than it had, whatever is sold or held in the closed ones.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/gaquota"
)

// take marks places of a category as sold and held.
func (w *keepWorld) take(ses uuid.UUID, category string, sold, held int) {
	w.t.Helper()
	for _, x := range []struct {
		status string
		n      int
	}{{"sold", sold}, {"held", held}} {
		tag, err := w.pool.Exec(context.Background(), `UPDATE session_seats SET status = $3 WHERE id IN (
			SELECT x.id FROM session_seats x JOIN ticket_tiers t ON t.id = x.tier_id
			WHERE t.session_id = $1 AND t.name = $2 AND x.status = 'available' ORDER BY x.seat_key LIMIT $4)`, ses, category, x.status, x.n)
		if err != nil || int(tag.RowsAffected()) != x.n {
			w.t.Fatalf("take %d %s of %s: %v %v", x.n, x.status, category, tag, err)
		}
	}
}

// offered is every place of the date that is taken or can still be sold: the
// free places of an open category and of the ones that wait behind it.
func (w *keepWorld) offered(ses uuid.UUID) (all, free int) {
	w.t.Helper()
	w.row(`WITH RECURSIVE live AS (
		SELECT id FROM ticket_tiers WHERE session_id = $1 AND deleted_at IS NULL AND is_open
		UNION SELECT c.next_tier_id FROM ticket_tier_chain c JOIN live l ON l.id = c.tier_id)
		SELECT (count(*) FILTER (WHERE x.status <> 'available' OR x.tier_id IN (SELECT id FROM live)))::int,
		       (count(*) FILTER (WHERE x.status = 'available' AND x.tier_id IN (SELECT id FROM live)))::int
		FROM session_seats x WHERE x.session_id = $1`, []any{ses}, &all, &free)
	return all, free
}

func (w *keepWorld) edit(ev uuid.UUID) {
	w.t.Helper()
	w.open("wz:edit:"+ev.String(), "Правка мероприятия")
	w.press("wz:e:tickets", "")
}

func (w *keepWorld) line() (ev, ses uuid.UUID) {
	next, limit := 1, int32(10)
	early := keepCat("Early", 15, 40)
	early.NextCategoryIndex, early.SellLimit = &next, &limit
	return w.event("Line "+uuid.NewString()[:4], "17.12.2099", "12:00", "18:00", []bil24compat.ImportSessionCategory{early, keepCat("Regular", 20, 0)})
}

func (w *keepWorld) wantOffered(label string, ses uuid.UUID, all int) {
	w.t.Helper()
	if got, free := w.offered(ses); got != all || free == 0 {
		w.t.Errorf("%s: the date offers %d places (%d free), want %d in all\n%s", label, got, free, all, w.dates(ses, true))
	}
}

func TestBotE2E_WizardReplacedCategoriesKeepTheNumberOfPlaces(t *testing.T) {
	w := newKeepWorld(t, 9211)

	// One category: the new name stays with it.
	ev, ses := w.event("One", "14.12.2099", "12:00", "18:00", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	w.take(ses, "Entry", 4, 2)
	w.edit(ev)
	w.say("Admission", "")
	w.say("25", "")
	w.press("wz:no", "Правка мероприятия")
	w.publish()
	w.wantOffered("one category", ses, 40)

	// Every category of a line.
	ev, ses = w.line()
	w.take(ses, "Early", 4, 2)
	w.edit(ev)
	w.say("First", "")
	w.say("15", "")
	w.say("10", "")
	w.say("Second", "")
	w.say("20", "")
	w.press("wz:last", "Правка мероприятия")
	if preview := w.publish(); !strings.Contains(preview, "заняты места: 6. Новые категории получат мест: 34.") {
		t.Errorf("a line, the preview:\n%s", preview)
	}
	w.wantOffered("a line", ses, 40)

	// Only the first category of a line, which ends on a day.
	next := 1
	early := keepCat("Early", 15, 40)
	early.NextCategoryIndex, early.SellEndTime = &next, "2099-12-02T00:00:00+02:00"
	ev, ses = w.event("Line by date", "18.12.2099", "12:00", "18:00", []bil24compat.ImportSessionCategory{early, keepCat("Regular", 20, 0)})
	w.take(ses, "Early", 4, 2)
	w.edit(ev)
	w.say("First", "")
	w.say("15", "")
	w.say("01.12.2099", "Вы написали")
	w.press("wz:dc:2099-12-01", "")
	w.say("Regular", "")
	w.say("20", "")
	w.press("wz:last", "Правка мероприятия")
	w.publish()
	w.wantOffered("the head of a line", ses, 40)
	// The end of the first period hands the places on, once.
	if _, err := w.pool.Exec(context.Background(), `UPDATE ticket_tiers SET sale_window_end = now() - interval '1 minute' WHERE session_id = $1 AND sale_window_end < '2099-12-10'`, ses); err != nil {
		t.Fatal(err)
	}
	q := gen.New(w.pool)
	due, err := q.ListDueTierHandOvers(context.Background(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range due {
		if l.SessionID != ses {
			continue
		}
		if _, err := gaquota.HandOver(context.Background(), q, l); err != nil {
			t.Fatal(err)
		}
	}
	w.wantOffered("a line after its first period", ses, 40)

	// Only the second category of a line with a limit: it holds the places
	// that wait.
	ev, ses = w.line()
	w.take(ses, "Early", 4, 2)
	w.edit(ev)
	w.say("Early", "")
	w.say("15", "")
	w.say("10", "")
	w.say("Second", "")
	w.say("20", "")
	w.press("wz:last", "Правка мероприятия")
	w.publish()
	w.wantOffered("the tail of a line", ses, 40)

	// Categories sold at once.
	two := []bil24compat.ImportSessionCategory{keepCat("Adult", 20, 40), keepCat("Child", 10, 20)}
	ev, ses = w.event("At once", "19.12.2099", "12:00", "18:00", two)
	w.take(ses, "Adult", 4, 2)
	parallel := func(first, places string) {
		w.edit(ev)
		w.say(first, "")
		w.say("20", "")
		w.say(places, "")
		w.press("wz:more", "")
		w.say("Child", "")
		w.say("10", "")
		w.say("20", "")
		w.press("wz:done", "Правка мероприятия")
	}
	parallel("Grown-up", "40")
	if preview := w.publish(); !strings.Contains(preview, "заняты места: 6. Новые категории получат мест: «Grown-up» — 34.") {
		t.Errorf("at once, the preview:\n%s", preview)
	}
	w.wantOffered("categories sold at once", ses, 60)

	// Fewer places than the closed category has taken: nothing is sent.
	ev, ses = w.event("Too few", "20.12.2099", "12:00", "18:00", two)
	w.take(ses, "Adult", 4, 2)
	before := w.dates(ses, true)
	parallel("Grown-up", "6")
	if card := w.press("wz:publish", ""); !strings.Contains(card, "Для новых мест не хватает") {
		t.Errorf("no refusal:\n%s", card)
	}
	w.sameDates("a refused set", ses, before, true)
	w.press("wz:cancel", "")
	w.press("wz:cancel:drop", "")

	// "For all sessions" gives the second date the first date's shape.
	ev, ses = w.event("All dates", "21.12.2099", "12:00", "18:00", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	res, err := w.direct.ImportEventBundle(context.Background(), w.jwt, w.org, bil24compat.ImportSessionRequest{
		Source: bil24compat.SourceArena, ExternalRef: "keep-" + uuid.NewString()[:8],
		Action:       bil24compat.ImportSessionAction{ArenaEventID: ev.String(), ActionName: "All dates"},
		ActionEvent:  bil24compat.ImportSessionActionEvent{Day: "22.12.2099", Time: "12:00", Currency: "EUR"},
		Venue:        bil24compat.ImportSessionVenue{ArenaVenueID: w.venue},
		CategoryList: two, Publish: true})
	if err != nil {
		t.Fatal(err)
	}
	other := uuid.MustParse(res.SessionID)
	w.take(ses, "Entry", 3, 0)
	w.take(other, "Adult", 4, 2)
	w.take(other, "Child", 1, 0)
	w.edit(ev)
	w.press("wz:td:all", "")
	w.say("Admission", "")
	w.say("25", "")
	w.press("wz:no", "Правка мероприятия")
	w.publish()
	w.wantOffered("for all sessions, the first", ses, 40)
	w.wantOffered("for all sessions, the second", other, 60)
}

// An archived venue still has its time zone, and the date is shown in it.
func TestBotE2E_WizardEditAtAnArchivedVenue(t *testing.T) {
	w := newKeepWorld(t, 9212)
	ev, ses := w.event("Archived place", "15.12.2099", "12:00", "18:00", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	if _, err := w.pool.Exec(context.Background(), `UPDATE venues SET status = 'archived' WHERE id = $1`, w.venue); err != nil {
		t.Fatal(err)
	}
	w.edit(ev)
	w.say("Entry", "")
	w.say("30", "")
	w.press("wz:yes", "")
	w.say("01.12.2099", "Вы написали")
	w.press("wz:dc:2099-12-01", "")
	w.say("35", "")
	card := w.press("wz:done", "Правка мероприятия")
	if !strings.Contains(card, "15.12.2099 12:00") {
		t.Errorf("the card:\n%s", card)
	}
	w.publish()
	var from time.Time
	w.row(`SELECT p.valid_from FROM ticket_tier_prices p JOIN ticket_tiers t ON t.id = p.tier_id WHERE t.session_id = $1`, []any{ses}, &from)
	if want := time.Date(2099, 11, 30, 22, 0, 0, 0, time.UTC); !from.Equal(want) {
		t.Errorf("the price starts at %s, want %s", from.UTC(), want)
	}
}
