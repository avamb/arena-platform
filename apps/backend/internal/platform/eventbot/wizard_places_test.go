package eventbot

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// Categories that are closed, replaced or sold in a period of their own.

func used(t openapi.TicketTierItem, sold, held int32) openapi.TicketTierItem {
	t.Sold, t.Held = i32p(sold), i32p(held)
	return t
}

func closed(t openapi.TicketTierItem) openapi.TicketTierItem {
	no := false
	t.IsOpen = &no
	return t
}

// loadTiers opens the edit of an event whose one date has these categories.
func loadTiers(t *testing.T, tiers ...openapi.TicketTierItem) (*wizardRun, *fakeEdit, *Draft) {
	t.Helper()
	r, f := loadRun(t)
	f.tiers[f.sessions[0].Id] = tiers
	d, _, err := r.w.LoadEventDraft(context.Background(), f, r.ws, f.event.Id)
	if err != nil {
		t.Fatal(err)
	}
	r.d = d
	return r, f, d
}

func catNames(cats []DraftCategory) string {
	var out []string
	for _, c := range cats {
		out = append(out, c.Name)
	}
	return strings.Join(out, ",")
}

// toCopyQuestion adds a date to the edited event up to "the same categories?".
func toCopyQuestion(r *wizardRun) {
	r.t.Helper()
	r.press("e:date", stSDate)
	r.text("20.12.2026", stSTime)
	r.press("default", stSSame)
	r.press("same", stSTickets)
}

func TestCopy_ClosedCategoriesStayBehind(t *testing.T) {
	r, _, d := loadTiers(t, tierItem("A", 1000, 30, 0), closed(tierItem("B", 2000, 10, 1)), tierItem("C", 3000, 5, 2))
	if cp := CopyDraft(d); catNames(cp.Tickets.Categories) != "A,C" || !cp.Scratch.ReturnToSummary {
		t.Errorf("a new event takes %q", catNames(cp.Tickets.Categories))
	}
	toCopyQuestion(r)
	note := r.press("st:same", stSConfirm)
	if got := d.Sessions[1].Tickets.Categories; catNames(got) != "A,C" {
		t.Errorf("a new date takes %q", catNames(got))
	}
	if !strings.Contains(note, "«B»") {
		t.Errorf("note = %q", note)
	}
}

func TestCopy_SetsThatAreEnteredAnew(t *testing.T) {
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, prague)
	timed := func(from, to *time.Time) openapi.TicketTierItem {
		tier := tierItem("B", 2000, 10, 1)
		tier.SaleWindowStart, tier.SaleWindowEnd = from, to
		return tier
	}
	for name, tiers := range map[string][]openapi.TicketTierItem{
		"a sale that starts later": {tierItem("A", 1000, 30, 0), timed(&at, nil)},
		"a sale that ends earlier": {tierItem("A", 1000, 30, 0), timed(nil, &at)},
		"everything is closed":     {closed(tierItem("A", 1000, 30, 0)), closed(tierItem("B", 1000, 30, 1))},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, d := loadTiers(t, tiers...)
			if cp := CopyDraft(d); hasCategories(cp.Tickets) || cp.Scratch.ReturnToSummary {
				t.Errorf("a new event takes %q", catNames(cp.Tickets.Categories))
			}
			toCopyQuestion(r)
			if s := render(t, r); hasButton(s, "st:same") || !strings.Contains(s.Text, "Введите категории") {
				t.Errorf("the question:\n%s", s.Text)
			}
			r.press("st:same", stSTickets)
		})
	}
	// The end every category gets on its own is not such a period.
	start := newFakeEvent(uuid.New()).sessions[0].StartAt
	_, _, d := loadTiers(t, tierItem("A", 1000, 30, 0), timed(nil, &start), closed(tierItem("C", 1, 1, 2)))
	if cp := CopyDraft(d); catNames(cp.Tickets.Categories) != "A,B" {
		t.Errorf("a new event takes %q", catNames(cp.Tickets.Categories))
	}
}

func TestRefresh_ClosingOpeningAndPeriodsAreChanges(t *testing.T) {
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, prague)
	for name, edit := range map[string]func(*openapi.TicketTierItem){
		"closed":  func(x *openapi.TicketTierItem) { *x = closed(*x) },
		"a start": func(x *openapi.TicketTierItem) { x.SaleWindowStart = &at },
		"an end":  func(x *openapi.TicketTierItem) { x.SaleWindowEnd = &at },
	} {
		x := loadTwoDates(t)
		x.r.press("e:tickets", stTDate)
		x.r.press("td:2", stTCatName)
		enterParallel(x.r, "Дополнительный детский", "60", "20")
		edit(&x.f.tiers[x.s2.Id][0])
		if found := refresh(t, x, freshPlan); !found.clash {
			t.Errorf("%s: not noticed", name)
		}
	}
	x := loadTwoDates(t)
	x.f.tiers[x.s2.Id][0] = closed(x.f.tiers[x.s2.Id][0])
	x.d = reload(t, x)
	x.r.press("e:tickets", stTDate)
	x.r.press("td:2", stTCatName)
	enterParallel(x.r, "Дополнительный детский", "60", "20")
	x.f.tiers[x.s2.Id][0].IsOpen = nil
	if found := refresh(t, x, freshPlan); !found.clash {
		t.Error("opened: not noticed")
	}
}

func places(req bil24compat.ImportSessionRequest) []int32 {
	var out []int32
	for _, c := range req.CategoryList {
		out = append(out, c.Availability)
	}
	return out
}

func TestReplacedCategories_Places(t *testing.T) {
	linked := func(limit int32, tiers ...openapi.TicketTierItem) []openapi.TicketTierItem {
		id := tiers[1].Id
		tiers[0].NextTierId, tiers[0].SellLimit = &id, &limit
		return tiers
	}
	line := func(r *wizardRun, first, second string) {
		r.t.Helper()
		r.press("e:tickets", stTCatName)
		r.text(first, stTCatPrice)
		r.text("10", stTCatUntil)
		r.text("10", stTCatName)
		r.text(second, stTCatPrice)
		r.text("20", stTCatLast)
		r.press("last", stEditMenu)
	}
	preview := func(r *wizardRun) string {
		r.t.Helper()
		r.press("publish", stPreview)
		return render(r.t, r).Text
	}
	t.Run("a line", func(t *testing.T) {
		r, _, d := loadTiers(t, linked(10, used(tierItem("A", 1000, 10, 0), 4, 2), closed(tierItem("B", 2000, 30, 1)))...)
		line(r, "X", "Y")
		if got := places(BuildBundle(d, 0, 0, "", "")); got[0] != 34 {
			t.Errorf("places = %v, want 34 for the line", got)
		}
		if text := preview(r); !strings.Contains(text, "заняты места: 6. Новые категории получат мест: 34.") {
			t.Errorf("preview:\n%s", text)
		}
	})
	t.Run("the end of a line", func(t *testing.T) {
		r, _, d := loadTiers(t, linked(10, used(tierItem("A", 1000, 10, 0), 4, 2), closed(tierItem("B", 2000, 30, 1)))...)
		line(r, "A", "Y")
		if got := places(BuildBundle(d, 0, 0, "", "")); got[0] != 40 {
			t.Errorf("places = %v, want the 40 of the line", got)
		}
	})
	t.Run("a line that has moved on", func(t *testing.T) {
		r, _, _ := loadTiers(t, linked(10, closed(used(tierItem("A", 1000, 10, 0), 10, 0)), tierItem("B", 2000, 30, 1))...)
		line(r, "A", "Y")
		out := r.w.Save(context.Background(), &fakeSave{}, r.ws, r.d, "d")
		if out.Done || !strings.Contains(out.Reason, "первая категория в очереди уже закончилась") {
			t.Errorf("save = %+v", out)
		}
	})
	atOnce := func(r *wizardRun, name, places string) {
		r.press("e:tickets", stTCatName)
		enterParallel(r, name, "60", places)
	}
	t.Run("at once", func(t *testing.T) {
		r, _, d := loadTiers(t, used(tierItem("A", 1000, 30, 0), 4, 2), tierItem("Детский", 3000, 5, 1))
		atOnce(r, "X", "30")
		if got := places(BuildBundle(d, 0, 0, "", "")); got[0] != 24 || got[1] != 5 {
			t.Errorf("places = %v, want 24 and 5", got)
		}
		if text := preview(r); !strings.Contains(text, "«X» — 24") || strings.Contains(text, "станет больше") {
			t.Errorf("preview:\n%s", text)
		}
	})
	t.Run("too few", func(t *testing.T) {
		r, _, _ := loadTiers(t, used(tierItem("A", 1000, 30, 0), 4, 2), tierItem("Детский", 3000, 5, 1))
		atOnce(r, "X", "6")
		io := &fakeSave{}
		if out := r.w.Save(context.Background(), io, r.ws, r.d, "d"); out.Done || len(io.posts) != 0 || !strings.Contains(out.Reason, "не хватает") {
			t.Errorf("save = %+v, posts %d", out, len(io.posts))
		}
	})
}

// A draft without the event it started from keeps what the person changed.
func TestRefresh_ADraftWithoutTheLoadedEvent(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	r.press("e:name", stEvName)
	r.text("Новое имя", stEditMenu)
	r.press("e:currency", stXCurrency)
	r.press("cur:EUR", stEditMenu)
	r.press("e:tickets", stTDate)
	r.press("td:2", stTCatName)
	enterParallel(r, "Взрослый", "60", "20")
	want := changeKeys(d)
	d.Loaded = nil
	refresh(t, x, freshAll)
	if got := changeKeys(d); got != want || d.Event.Name != "Новое имя" || d.Currency != "EUR" {
		t.Errorf("changes = %q, want %q (name %q, currency %s)", got, want, d.Event.Name, d.Currency)
	}
}

// "Save anyway" answers the version of the event the person was shown.
func TestConflict_SaveAnywayAnswersTheShownVersion(t *testing.T) {
	f := newConflictFixture(t)
	force := func() {
		f.b.wizardSave(context.Background(), 42, nil, &models.User{ID: 42}, f.r.ws, f.d, uuid.NewString(), true)
	}
	f.changedElsewhere(func(ev *openapi.EventItem) { ev.AgeRating = strp("12+") })
	f.b.wizardRender(context.Background(), 42, nil, f.r.ws, f.d, "")
	if got := f.last(t); !strings.Contains(got.markup, "publish:force") {
		t.Fatalf("no question: %s", got.text)
	}
	f.changedElsewhere(func(ev *openapi.EventItem) { ev.Name = "Третье имя" })
	force()
	if got := f.last(t); f.writes != 0 || !strings.Contains(got.text, "Третье имя") || !strings.Contains(got.markup, "publish:force") {
		t.Fatalf("a version nobody saw was answered: %d writes\n%s", f.writes, got.text)
	}
	force()
	if f.writes == 0 {
		t.Fatal("the shown version was asked about twice")
	}
}
