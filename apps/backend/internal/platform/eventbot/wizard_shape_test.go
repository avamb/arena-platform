package eventbot

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// An existing date keeps the way it sells: a line keeps its categories by
// position, and "for all dates" leaves a date that sells in another way alone.

// lineOf links categories into a line; the first one stops at limit.
func lineOf(limit int32, tiers ...openapi.TicketTierItem) []openapi.TicketTierItem {
	for i := 0; i+1 < len(tiers); i++ {
		next := tiers[i+1].Id
		tiers[i].NextTierId, tiers[i].SellLimit = &next, &limit
	}
	return tiers
}

func threeInLine() []openapi.TicketTierItem {
	return lineOf(10, used(tierItem("A", 1000, 10, 0), 4, 0), closed(tierItem("B", 2000, 30, 1)), closed(tierItem("C", 3000, 0, 2)))
}

// enterLine answers the questions of a line; every category but the last
// stops at the given end.
func enterLine(r *wizardRun, ends string, names ...string) {
	r.t.Helper()
	for i, n := range names {
		r.text(n, stTCatPrice)
		switch {
		case i == 0:
			r.text("50", stTCatUntil)
		case i+1 < len(names):
			r.text("50", stTCatLast)
			r.press("next", stTCatUntil)
		default:
			r.text("50", stTCatLast)
			r.press("last", stEditMenu)
			return
		}
		r.text(ends, stTCatName)
	}
}

// addDate gives the event a second date with these categories and reads it anew.
func addDate(t *testing.T, r *wizardRun, f *fakeEdit, tiers ...openapi.TicketTierItem) *Draft {
	t.Helper()
	s := f.sessions[len(f.sessions)-1]
	s.Id, s.StartAt, s.EndAt = uuid.New(), s.StartAt.Add(24*time.Hour), s.EndAt.Add(24*time.Hour)
	f.sessions = append(f.sessions, s)
	f.tiers[s.Id] = tiers
	d, _, err := r.w.LoadEventDraft(context.Background(), f, r.ws, f.event.Id)
	if err != nil {
		t.Fatal(err)
	}
	r.d = d
	return d
}

func TestLine_KeepsItsCategoriesByPosition(t *testing.T) {
	tiers := threeInLine()
	r, _, d := loadTiers(t, tiers...)
	r.press("e:tickets", stTCatName)
	enterLine(r, "12", "First", "B", "Third")
	req := BuildBundle(d, 0, 0, "", "")
	for i, name := range []string{"First", "B", "Third"} {
		c := req.CategoryList[i]
		if c.ArenaTierID != tiers[i].Id.String() || c.CategoryPriceName != name || c.Availability != 0 || c.Price != 50 {
			t.Errorf("category %d = %+v", i, c)
		}
	}
	io := &fakeSave{}
	if out := r.w.Save(context.Background(), io, r.ws, d, "d"); !out.Done || len(io.posts) != 1 {
		t.Errorf("save = %+v, posts %d", out, len(io.posts))
	}
}

func TestLine_ItsCategoriesAreAddedAndMovedInTheWeb(t *testing.T) {
	open := func() *wizardRun {
		r, _, _ := loadTiers(t, threeInLine()...)
		r.w.eventCenter = "https://events.example"
		r.press("e:tickets", stTCatName)
		return r
	}
	refused := func(r *wizardRun, note string) {
		t.Helper()
		if !strings.Contains(note, "в веб-ивент-центре") || !strings.Contains(note, "категорий в очереди: 3") {
			t.Errorf("note = %q", note)
		}
		if s := render(t, r); !strings.Contains(buttonURLs(s), "/events/") {
			t.Error("no way to the web event center")
		}
		if r.d.Sessions[0].Dirty {
			t.Error("the date was changed")
		}
	}
	first := func(r *wizardRun, name string) {
		r.text(name, stTCatPrice)
		r.text("10", stTCatUntil)
		r.text("10", stTCatName)
	}

	r := open() // one less
	first(r, "A")
	r.text("B", stTCatPrice)
	r.text("20", stTCatLast)
	refused(r, r.press("last", stTCatLast))

	r = open() // one more
	first(r, "A")
	r.text("B", stTCatPrice)
	r.text("20", stTCatLast)
	r.press("next", stTCatUntil)
	r.text("10", stTCatName)
	r.text("C", stTCatPrice)
	r.text("30", stTCatLast)
	refused(r, r.press("next", stTCatLast))

	r = open() // without the first
	refused(r, r.text("b", stTCatName))

	r = open() // a new one in front
	first(r, "X")
	refused(r, r.text("A", stTCatName))
}

// A new date takes any set.
func TestLine_ANewDateIsNotBound(t *testing.T) {
	r, _, d := loadTiers(t, threeInLine()...)
	toCopyQuestion(r)
	r.press("st:own", stTCatName)
	r.text("C", stTCatPrice)
	r.text("10", stTCatUntil)
	r.text("10", stTCatName)
	r.text("A", stTCatPrice)
	r.text("20", stTCatLast)
	r.press("last", stSConfirm)
	if len(r.w.refusals("ru", d)) != 0 || len(BuildBundle(d, 1, 0, "", "x").CategoryList) != 2 {
		t.Errorf("refusals = %v", r.w.refusals("ru", d))
	}
}

// A set entered before the date changed elsewhere is judged by the site.
func TestSave_ASetOfAnotherShapeIsNotSent(t *testing.T) {
	site := threeInLine()
	named := func(names ...string) DraftTickets {
		tk := DraftTickets{Mode: ModeSequence}
		for _, n := range names {
			tk.Categories = append(tk.Categories, DraftCategory{Name: n, PriceMinor: 100, SellLimit: 5})
		}
		return tk
	}
	for name, tk := range map[string]DraftTickets{
		"fewer":         named("B", "C"),
		"more":          named("X", "A", "B", "C"),
		"another order": named("B", "A", "C"),
		"pushed along":  named("X", "A", "B"),
		"one category":  {Mode: ModeSingle, Categories: []DraftCategory{{Name: "A"}}},
		"at once":       {Mode: ModeParallel, Categories: []DraftCategory{{Name: "A", Places: 5}, {Name: "B", Places: 5}}},
	} {
		r, _, d := loadTiers(t, site...)
		mine := cloneTickets(tk)
		bindTierIDs(&mine, d.siteTickets(0))
		d.Sessions[0].Tickets, d.Sessions[0].Dirty = &mine, true
		io := &fakeSave{}
		out := r.w.Save(context.Background(), io, r.ws, d, "d")
		if out.Done || len(io.posts) != 0 || !strings.Contains(out.Reason, "другой способ продажи") {
			t.Errorf("%s: save = %+v, posts %d", name, out, len(io.posts))
		}
	}
}

func TestLine_ACategoryOnSaleIsNotPutOff(t *testing.T) {
	tiers := threeInLine()
	tiers[0], tiers[1].IsOpen = closed(tiers[0]), nil
	r, _, d := loadTiers(t, tiers...)
	r.press("e:tickets", stTCatName)
	enterLine(r, "10.12.2026", "A", "B", "C")
	req := BuildBundle(d, 0, 0, "", "")
	if req.CategoryList[1].SellStartTime != "" || req.CategoryList[2].SellStartTime == "" {
		t.Errorf("starts = %q, %q", req.CategoryList[1].SellStartTime, req.CategoryList[2].SellStartTime)
	}
}

func TestForAllDates_ADateThatSellsInAnotherWayStays(t *testing.T) {
	r, f, _ := loadTiers(t, tierItem("Вход", 5000, 30, 0))
	addDate(t, r, f, used(tierItem("Взрослый", 5000, 30, 0), 1, 0), tierItem("Детский", 3000, 10, 1))
	d := addDate(t, r, f, used(tierItem("Вход", 5000, 30, 0), 5, 0), closed(used(tierItem("Старая", 4000, 10, 1), 3, 0)))
	r.press("e:tickets", stTDate)
	if text := render(t, r).Text; !strings.Contains(text, "не меняет эти сеансы: 16.12.2026 20:00.") {
		t.Errorf("before the questions:\n%s", text)
	}
	r.press("td:all", stTName)
	r.text("Вход", stTPrice)
	r.text("55", stTChanges)
	if note := r.press("no", stEditMenu); !strings.Contains(note, "не меняет эти сеансы: 16.12.2026 20:00.") {
		t.Errorf("note = %q", note)
	}
	if d.Sessions[1].Dirty || !d.Sessions[0].Dirty || !d.Sessions[2].Dirty {
		t.Errorf("dates = %+v", d.Sessions)
	}
	io := &fakeSave{}
	if out := r.w.Save(context.Background(), io, r.ws, d, "d"); !out.Done || len(io.posts) != 2 {
		t.Fatalf("save = %+v, posts %d", out, len(io.posts))
	}
	for i, s := range []int{0, 2} {
		c := io.posts[i].CategoryList
		if len(c) != 1 || c[0].Availability != 0 || c[0].Price != 55 || c[0].ArenaTierID != f.tiers[f.sessions[s].Id][0].Id.String() {
			t.Errorf("date %d = %+v", s, c)
		}
	}
}

func TestForAllDates_ALineOfAnotherLengthOrOrderStays(t *testing.T) {
	two := func(a, b string) []openapi.TicketTierItem {
		return lineOf(10, tierItem(a, 1000, 10, 0), closed(tierItem(b, 2000, 30, 1)))
	}
	r, f, _ := loadTiers(t, two("A", "B")...)
	addDate(t, r, f, threeInLine()...)
	addDate(t, r, f, two("B", "A")...)
	addDate(t, r, f, two("Early", "Late")...)
	d := addDate(t, r, f, two(" a", "b ")...)
	const left = "не меняет эти сеансы: 16.12.2026 20:00, 17.12.2026 20:00, 18.12.2026 20:00."
	r.press("e:tickets", stTDate)
	if text := render(t, r).Text; !strings.Contains(text, left) {
		t.Errorf("before the questions:\n%s", text)
	}
	r.press("td:all", stTCatName)
	r.text("First", stTCatPrice)
	r.text("10", stTCatUntil)
	r.text("10", stTCatName)
	r.text("B", stTCatPrice)
	r.text("20", stTCatLast)
	if note := r.press("last", stEditMenu); !strings.Contains(note, left) {
		t.Errorf("note = %q", note)
	}
	if d.Sessions[1].Dirty || d.Sessions[2].Dirty || d.Sessions[3].Dirty || !d.Sessions[4].Dirty {
		t.Error("a date of another shape was changed")
	}
	if got, want := bundleTierIDs(d, 4), f.tiers[f.sessions[4].Id]; got[0] != want[0].Id.String() || got[1] != want[1].Id.String() {
		t.Errorf("ids = %v", got)
	}
}

func TestAtOnce_MorePlacesAreShownAndNoneLeftIsRefused(t *testing.T) {
	enter := func(first, places string, tiers ...openapi.TicketTierItem) *wizardRun {
		r, _, _ := loadTiers(t, tiers...)
		r.press("e:tickets", stTCatName)
		enterParallel(r, first, "60", places)
		return r
	}
	grows := "у этих категорий станет больше мест: "
	r := enter("Взрослый", "45", used(tierItem("A", 1000, 30, 0), 6, 0), tierItem("Взрослый", 2000, 15, 1), tierItem("Детский", 3000, 5, 2))
	r.press("publish", stPreview)
	if text := render(t, r).Text; !strings.Contains(text, grows+"«Взрослый»: 15 → 45.") {
		t.Errorf("preview:\n%s", text)
	}
	r = enter("Взрослый", "15", tierItem("Взрослый", 2000, 15, 0), tierItem("Детский", 3000, 5, 1))
	r.press("publish", stPreview)
	if text := render(t, r).Text; strings.Contains(text, grows) {
		t.Errorf("preview:\n%s", text)
	}

	// The free places were all in the category that closes.
	full, last := used(tierItem("Взрослый", 2000, 15, 0), 15, 0), used(tierItem("Детский", 3000, 5, 1), 4, 1)
	save := func(r *wizardRun) (SaveOutcome, int) {
		io := &fakeSave{}
		return r.w.Save(context.Background(), io, r.ws, r.d, "d"), len(io.posts)
	}
	if out, n := save(enter("Взрослый", "15", full, last, tierItem("A", 1000, 30, 2))); out.Done || n != 0 || !strings.Contains(out.Reason, "не осталось бы свободных мест") {
		t.Errorf("save = %+v, posts %d", out, n)
	}
	// Nothing was free before: only the price changes.
	if out, _ := save(enter("Взрослый", "15", full, last)); !out.Done {
		t.Errorf("save = %+v", out)
	}
}

// Categories of other names stay, whatever they are now called on the first
// date; the ones of the same name are renamed together.
func TestForAllDates_OnlyTheSameNamesAreRenamed(t *testing.T) {
	r, f, _ := loadTiers(t, tierItem("Вход", 5000, 30, 0))
	addDate(t, r, f, used(tierItem("Балкон", 5000, 30, 0), 4, 0))
	addDate(t, r, f, used(tierItem(" вход", 5000, 30, 0), 2, 1))
	d := addDate(t, r, f, tierItem("Партер", 5000, 30, 0))
	r.press("e:tickets", stTDate)
	r.press("td:all", stTName)
	r.text("Партер", stTPrice) // the name the last date has already
	r.text("55", stTChanges)
	if note := r.press("no", stEditMenu); !strings.Contains(note, "не меняет эти сеансы: 16.12.2026 20:00, 18.12.2026 20:00.") {
		t.Errorf("note = %q", note)
	}
	if got := changeKeys(d); got != "tickets:1 tickets:3" {
		t.Errorf("changes = %q", got)
	}
	r.press("publish", stPreview)
	text := render(t, r).Text
	for _, want := range []string{
		"Сеанс 15.12.2026 20:00: меняются названия категорий: «Вход» → «Партер», продано билетов: 0.",
		"«Партер», продано билетов: 2. Проданные в них билеты тоже получат новое название.",
		"Цена проданных билетов не меняется",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("preview lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Проданные билеты не меняются") {
		t.Errorf("preview:\n%s", text)
	}
}

func TestLine_ARenameOfOneDateIsShownWithItsTickets(t *testing.T) {
	r, _, _ := loadTiers(t, threeInLine()...)
	r.press("e:tickets", stTCatName)
	enterLine(r, "12", "First", "B", "C")
	r.press("publish", stPreview)
	if text := render(t, r).Text; !strings.Contains(text, "меняются названия категорий: «A» → «First», продано билетов: 4. ") {
		t.Errorf("preview:\n%s", text)
	}
}

// datedLine is a line whose categories end on days of December 2026.
func datedLine(days ...int) []openapi.TicketTierItem {
	tiers := lineOf(10, used(tierItem("A", 1000, 10, 0), 4, 0), closed(tierItem("B", 2000, 30, 1)), closed(tierItem("C", 3000, 0, 2)))
	for i, day := range days {
		end := time.Date(2026, 12, day+1, 0, 0, 0, 0, prague)
		tiers[i].SaleWindowEnd, tiers[i].SellLimit = &end, i32p(0)
		tiers[i+1].SaleWindowStart = &end
	}
	return tiers
}

func TestLine_ANumberAloneDoesNotReplaceAStoredDay(t *testing.T) {
	r, _, d := loadTiers(t, datedLine(5, 10)...)
	r.press("e:tickets", stTCatName)
	r.text("A", stTCatPrice)
	r.text("10", stTCatUntil)
	if note := r.text("12", stTCatUntil); !strings.Contains(note, "«05.12.2026 12»") || !strings.Contains(note, "в веб-ивент-центре") {
		t.Errorf("note = %q", note)
	}
	r.text("05.12.2026 12", stTCatName)
	if c := d.Scratch.Work.Categories[0]; c.SellUntil != "2026-12-05" || c.SellLimit != 12 {
		t.Errorf("category = %+v", c)
	}

	// The example is a day the step can end on: the question and the last check
	// before the save both take it. A step that starts when the one ahead of it
	// ends sells for a day at least; no day left before the date, no example.
	for ahead, want := range map[string]string{
		"08.12.2026":    "10.12.2026", // its own stored day still fits
		"10.12.2026":    "11.12.2026",
		"12.12.2026":    "13.12.2026",
		"12.12.2026 30": "12.12.2026", // it may start earlier, by the number
		"14.12.2026":    "15.12.2026", // the day of the date itself
		"15.12.2026":    "",
	} {
		r, _, d := loadTiers(t, datedLine(5, 10)...)
		r.press("e:tickets", stTCatName)
		r.text("A", stTCatPrice)
		r.text("10", stTCatUntil)
		r.text(ahead, stTCatName)
		r.text("B", stTCatPrice)
		r.text("20", stTCatLast)
		r.press("next", stTCatUntil)
		note := r.text("12", stTCatUntil)
		if !strings.Contains(note, "10.12.2026.") || !strings.Contains(note, "в веб-ивент-центре") {
			t.Errorf("%s: note = %q", ahead, note)
		}
		if want == "" {
			if strings.Contains(note, "например") {
				t.Errorf("%s: an example that cannot be saved: %q", ahead, note)
			}
			continue
		}
		if !strings.Contains(note, "«"+want+" 12»") {
			t.Errorf("%s: want the example %s: %q", ahead, want, note)
			continue
		}
		r.text(want+" 12", stTCatName)
		r.text("C", stTCatPrice)
		r.text("30", stTCatLast)
		r.press("last", stEditMenu)
		if why := r.w.refusals("ru", d); len(why) > 0 {
			t.Errorf("%s: the example %s is refused before the save: %q", ahead, want, why)
		}
	}

	// One entered before the day was set elsewhere.
	mine := DraftTickets{Mode: ModeSequence, Categories: []DraftCategory{{Name: "A", SellLimit: 5}, {Name: "B", SellLimit: 5}, {Name: "C"}}}
	r, _, d = loadTiers(t, datedLine(5, 10)...)
	bindTierIDs(&mine, d.siteTickets(0))
	d.Sessions[0].Tickets, d.Sessions[0].Dirty = &mine, true
	io := &fakeSave{}
	if out := r.w.Save(context.Background(), io, r.ws, d, "d"); out.Done || len(io.posts) != 0 || !strings.Contains(out.Reason, "«A» задан последний день") {
		t.Errorf("save = %+v, posts %d", out, len(io.posts))
	}

	// A category that has had its turn takes a number: its day is over.
	tiers := datedLine(5)
	tiers[0], tiers[1].IsOpen = closed(tiers[0]), nil
	r, _, _ = loadTiers(t, tiers...)
	r.press("e:tickets", stTCatName)
	enterLine(r, "10", "A", "B", "C")
	if why := r.w.refusals("ru", r.d); len(why) != 0 {
		t.Errorf("refusals = %v", why)
	}
}

func TestLine_ASaleThatWouldEndBeforeItStartsIsNotSent(t *testing.T) {
	line := func(names string, ends ...DraftCategory) DraftTickets {
		tk := DraftTickets{Mode: ModeSequence, Categories: append(ends, DraftCategory{})}
		for i, n := range strings.Split(names, ",") {
			tk.Categories[i].Name = n
		}
		return tk
	}
	until := func(day string, limit int) DraftCategory {
		return DraftCategory{SellUntil: "2026-12-" + day, SellLimit: limit}
	}
	last := time.Date(2026, 12, 9, 0, 0, 0, 0, prague)
	lastEnds := datedLine(5, 7)
	lastEnds[2].SaleWindowEnd = &last
	onSale := datedLine(5, 10)
	started := time.Date(2026, 12, 8, 15, 0, 0, 0, prague)
	onSale[0], onSale[1].IsOpen, onSale[1].SaleWindowStart = closed(onSale[0]), nil, &started
	for _, c := range []struct {
		name  string
		tiers []openapi.TicketTierItem
		mine  DraftTickets
		bad   string
	}{
		{"the same day twice", datedLine(5, 10), line("A,B,C", until("08", 0), until("08", 0)), "B"},
		{"an earlier day than the stored start", datedLine(5, 10), line("A,B,C", until("02", 9), until("03", 0)), "B"},
		{"past the stored end of the last one", lastEnds, line("A,B,C", until("05", 0), until("12", 0)), "C"},
		{"before the category on sale has started", onSale, line("A,B,C", until("05", 0), until("07", 0)), "B"},
		{"days in order", datedLine(5, 10), line("A,B,C", until("06", 0), until("12", 0)), ""},
	} {
		r, _, d := loadTiers(t, c.tiers...)
		mine := c.mine
		bindTierIDs(&mine, d.siteTickets(0))
		d.Sessions[0].Tickets, d.Sessions[0].Dirty = &mine, true
		io := &fakeSave{}
		out := r.w.Save(context.Background(), io, r.ws, d, "d")
		if c.bad == "" && out.Done && len(io.posts) == 1 {
			continue
		}
		if out.Done || len(io.posts) != 0 || c.bad == "" || !strings.Contains(out.Reason, "категории «"+c.bad+"» закончилась бы раньше") {
			t.Errorf("%s: save = %+v, posts %d", c.name, out, len(io.posts))
		}
	}
}

func TestOneCategory_DoesNotTakeTheNameOfAClosedOne(t *testing.T) {
	r, f, _ := loadTiers(t, tierItem("Вход", 5000, 30, 0))
	d := addDate(t, r, f, tierItem("Вход", 5000, 30, 0), closed(used(tierItem("Старая", 4000, 10, 1), 3, 0)))
	r.press("e:tickets", stTDate)
	r.press("td:all", stTName)
	r.text("старая ", stTPrice)
	r.text("55", stTChanges)
	if note := r.press("no", stEditMenu); !strings.Contains(note, "не меняет эти сеансы: 16.12.2026 20:00.") || d.Sessions[1].Dirty {
		t.Errorf("note = %q", note)
	}
	// Entered on the date itself, and closed there after it was entered.
	mine := DraftTickets{Mode: ModeSingle, Categories: []DraftCategory{{Name: "Старая"}}}
	bindTierIDs(&mine, d.siteTickets(1))
	d.Sessions[1].Tickets, d.Sessions[1].Dirty = &mine, true
	if why := r.w.refusal("ru", d, 1); !strings.Contains(why, "названий закрыта") {
		t.Errorf("refusal = %q", why)
	}

	r, f, _ = loadTiers(t, tierItem("Вход", 5000, 30, 0), closed(tierItem("Старая", 4000, 10, 1)))
	addDate(t, r, f, tierItem("Вход", 5000, 30, 0))
	r.press("e:tickets", stTDate)
	r.press("td:1", stTName)
	if note := r.text("Старая", stTName); !strings.Contains(note, "названий закрыта") {
		t.Errorf("note = %q", note)
	}
	r.text("Вход", stTPrice)

	// The same among categories sold at once.
	r, _, _ = loadTiers(t, tierItem("Взрослый", 5000, 30, 0), tierItem("Детский", 3000, 5, 1), closed(tierItem("Старая", 4000, 10, 2)))
	r.press("e:tickets", stTCatName)
	if note := r.text("Старая", stTCatName); !strings.Contains(note, "названий закрыта") {
		t.Errorf("note = %q", note)
	}
	enterParallel(r, "Взрослый", "60", "30")
}

func buttonURLs(s Screen) string {
	var out []string
	for _, row := range s.Buttons {
		for _, b := range row {
			out = append(out, b.URL)
		}
	}
	return strings.Join(out, " ")
}
