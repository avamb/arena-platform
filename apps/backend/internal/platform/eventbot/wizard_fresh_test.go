package eventbot

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// The rules of an edited event: its own parts are written to the event, a date
// that exists is sent only for its categories or currency and never with its
// time or place, and every date is read again before the save.

func reload(t *testing.T, x *twoDates) *Draft {
	t.Helper()
	d, _, err := x.r.w.LoadEventDraft(context.Background(), x.f, x.r.ws, x.f.event.Id)
	if err != nil {
		t.Fatal(err)
	}
	x.d, x.r.d = d, d
	return d
}

func refresh(t *testing.T, x *twoDates, scope freshScope) freshFound {
	t.Helper()
	found, err := x.r.w.refreshDates(context.Background(), x.f, x.r.ws, x.d, scope)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestEventSave_OnlyTheChangedPartsAndNoDate(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	at := time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)
	io := &fakeSave{patchedAt: at}
	r.press("e:name", stEvName)
	r.text("Новое имя", stEditMenu)
	if out := r.w.Save(context.Background(), io, r.ws, d, "d"); !out.Done {
		t.Fatalf("save = %+v", out)
	}
	if len(io.posts) != 0 || len(io.patches) != 1 || len(io.promoters) != 0 {
		t.Fatalf("posts %d, patches %+v, promoters %v: a new name is one write to the event", len(io.posts), io.patches, io.promoters)
	}
	p := io.patches[0]
	if p.Name == nil || *p.Name != "Новое имя" || p.Description != nil || p.PosterMediaID != nil || p.AgeRating != nil {
		t.Fatalf("patch = %+v, want the name alone", p)
	}
	if len(d.changes()) != 0 || d.Event.UpdatedAt != "2026-10-02T09:00:00Z" {
		t.Fatalf("the write was not folded in: changes %v, mark %s", changeKeys(d), d.Event.UpdatedAt)
	}
}

func TestEventSave_DescriptionRemovedAgeAndBrand(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	r.press("e:desc", stXDescription)
	r.press("clear", stEditMenu)
	r.press("e:age", stEvAge)
	r.press("age:6+", stEditMenu)
	r.press("e:promoter", stEvPromoter)
	r.press("prom:org", stEditMenu)
	io := &fakeSave{}
	if out := r.w.Save(context.Background(), io, r.ws, d, "d"); !out.Done || len(io.posts) != 0 || len(io.patches) != 1 {
		t.Fatalf("save = %+v, posts %d, patches %d", out, len(io.posts), len(io.patches))
	}
	p := io.patches[0]
	if p.Description == nil || *p.Description != "" || p.AgeRating == nil || *p.AgeRating != "6+" || p.Name != nil {
		t.Fatalf("patch = %+v, want an empty description and the age", p)
	}
	if len(io.promoters) != 1 || io.promoters[0] != "" {
		t.Fatalf("promoters = %q, want the organization itself", io.promoters)
	}
}

// A save that stops half way sends only what is missing on the retry.
func TestEventSave_RetrySendsOnlyWhatIsMissing(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	r.press("e:name", stEvName)
	r.text("Новое имя", stEditMenu)
	r.press("e:promoter", stEvPromoter)
	r.press("prom:org", stEditMenu)
	r.press("e:tickets", stTDate)
	r.press("td:2", stTCatName)
	enterParallel(r, "Взрослый", "60", "20")

	io := &fakeSave{failPromoter: errors.New("boom")}
	if out := r.w.Save(context.Background(), io, r.ws, d, "d"); out.Done || out.FailedIdx != eventFailed || len(io.posts) != 0 {
		t.Fatalf("a refused brand must stop the save before the dates: %+v, posts %d", out, len(io.posts))
	}
	if got := changeKeys(d); got != "promoter tickets:2" {
		t.Fatalf("still to send = %q", got)
	}
	io.failPromoter = nil
	io.failSession = map[string]error{x.s2.Id.String(): errors.New("boom")}
	if out := r.w.Save(context.Background(), io, r.ws, d, "d"); out.Done || out.FailedIdx != 1 {
		t.Fatalf("second save = %+v", out)
	}
	io.failSession = nil
	if out := r.w.Save(context.Background(), io, r.ws, d, "d"); !out.Done {
		t.Fatalf("third save = %+v", out)
	}
	if len(io.patches) != 1 || len(io.promoters) != 1 || len(io.posts) != 1 {
		t.Fatalf("patches %d, promoters %d, posts %d: each write goes out once", len(io.patches), len(io.promoters), len(io.posts))
	}
}

// assertDateLeftAlone checks that a bundle of an existing date names nothing
// the bot has no screen for.
func assertDateLeftAlone(t *testing.T, req bil24compat.ImportSessionRequest, sessionID string) {
	t.Helper()
	a, e, v := req.Action, req.ActionEvent, req.Venue
	if e.ArenaSessionID != sessionID || !e.KeepsTimes() || e.EndTime != "" || e.SellEndTime != "" || e.SellStartTime != "" || e.DoorsOpenTime != nil || e.ArenaSeatingPlanVersionID != "" {
		t.Errorf("the date's own times travel: %+v", e)
	}
	if v.ArenaVenueID != "" || v.VenueName != "" || v.Timezone != "" {
		t.Errorf("the venue travels: %+v", v)
	}
	if a.Description != "" || a.DescriptionFormat != "" || a.BigPosterURL != "" || a.Age != "" || a.PromoterID != nil || req.Publish || req.ExternalRef != "" {
		t.Errorf("the event's parts travel with a date: %+v publish=%v", a, req.Publish)
	}
	if e.Currency == "" || a.ActionName == "" {
		t.Errorf("the import needs a currency and a name: %+v %+v", a, e)
	}
}

func TestDateBundle_ExistingDateSendsCategoriesOnly(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	d.Event.PosterMediaID = uuid.NewString()
	r.press("e:tickets", stTDate)
	r.press("td:1", stTCatName)
	enterParallel(r, "Взрослый", "60", "20")
	req := BuildBundle(d, 0, 0, "https://signed/poster", "ref")
	assertDateLeftAlone(t, req, x.s1.Id.String())
	if len(req.CategoryList) != 2 || req.CategoryList[0].Price != 60 || req.CategoryList[0].Availability != 20 {
		t.Fatalf("categories = %+v", req.CategoryList)
	}

	// A date added to the event joins it without the event's parts.
	addDateAt(r, "18.12.2026", "18:00")
	req = BuildBundle(d, 2, 0, "https://signed/poster", "ref")
	a := req.Action
	if a.ArenaEventID != d.Event.EventID || a.BigPosterURL != "" || a.Description != "" || a.Age != "" || a.PromoterID != nil {
		t.Fatalf("new date action = %+v", a)
	}
	if req.ActionEvent.Day != "18.12.2026" || req.ActionEvent.Time != "18:00" || req.Venue.ArenaVenueID == "" || req.ExternalRef != "ref" {
		t.Fatalf("new date = %+v %+v", req.ActionEvent, req.Venue)
	}
}

func TestDateBundle_CurrencyRepeatsTheCategoriesUntouched(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	r.press("e:currency", stXCurrency)
	r.press("cur:EUR", stEditMenu)
	req := BuildBundle(d, 1, 0, "", "ref")
	assertDateLeftAlone(t, req, x.s2.Id.String())
	if req.ActionEvent.Currency != "EUR" || len(req.CategoryList) != 2 {
		t.Fatalf("bundle = %+v", req)
	}
	for i, c := range req.CategoryList {
		if c.ArenaTierID == "" || c.NextCategoryIndex != nil || c.PriceSchedule != nil || c.SellLimit != nil || c.Availability != 0 ||
			c.SellStartTime != "" || c.SellEndTime != "" || c.IsAddon != nil || c.Admits != nil {
			t.Errorf("category %d says more than its id, name and price: %+v", i, c)
		}
	}
	r.press("publish", stPreview)
	if text := render(t, r).Text; !strings.Contains(text, "меняется только валюта, теперь EUR") {
		t.Fatalf("preview:\n%s", text)
	}
}

// Dates of one event may sell in different currencies: a change of one date's
// categories keeps the currency of that date.
func TestDateBundle_KeepsTheDatesOwnCurrency(t *testing.T) {
	x := loadTwoDates(t)
	x.f.sessions[1].Currency = "ILS"
	d := reload(t, x)
	r := x.r
	r.press("e:tickets", stTDate)
	r.press("td:2", stTCatName)
	enterParallel(r, "Взрослый", "60", "20")
	if got := BuildBundle(d, 1, 0, "", "").ActionEvent.Currency; got != "ILS" {
		t.Fatalf("currency = %s, want the date's own", got)
	}
}

func tierItem(name string, price int64, places int32, order int32) openapi.TicketTierItem {
	return openapi.TicketTierItem{Id: uuid.New(), Name: name, PriceAmount: price, Capacity: i32p(places), Quantity: i32p(places), SortOrder: order}
}

// Which category sets the bot changes, and which it leaves to the web event
// center.
func TestTicketShapes(t *testing.T) {
	midnight := time.Date(2026, 11, 1, 0, 0, 0, 0, prague)
	noon := midnight.Add(12 * time.Hour)
	link := func(a, b *openapi.TicketTierItem) { id := b.Id; a.NextTierId = &id }
	window := func(from time.Time, to *time.Time) openapi.TierPriceWindow {
		return openapi.TierPriceWindow{ValidFrom: from, ValidTo: to, PriceAmount: 7000}
	}
	type set struct {
		tiers   []openapi.TicketTierItem
		windows map[int][]openapi.TierPriceWindow
		rules   []openapi.SmartPriceRule
		seated  bool
	}
	three := func() []openapi.TicketTierItem {
		return []openapi.TicketTierItem{tierItem("A", 1000, 30, 0), tierItem("B", 2000, 10, 1), tierItem("C", 3000, 5, 2)}
	}
	next := midnight.AddDate(0, 0, 10)
	cases := []struct {
		name string
		make func() set
		web  bool
		mode string
	}{
		{"one category", func() set { return set{tiers: three()[:1]} }, false, ModeSingle},
		{"one category, prices by day", func() set {
			return set{tiers: three()[:1], windows: map[int][]openapi.TierPriceWindow{0: {window(midnight, &next), window(next, nil)}}}
		}, false, ModeSingle},
		{"one category, a price from noon", func() set {
			return set{tiers: three()[:1], windows: map[int][]openapi.TierPriceWindow{0: {window(noon, nil)}}}
		}, true, ModeSingle},
		{"one category, a price that ends", func() set {
			return set{tiers: three()[:1], windows: map[int][]openapi.TierPriceWindow{0: {window(midnight, &next)}}}
		}, true, ModeSingle},
		{"one category, a gap between prices", func() set {
			gap := midnight.AddDate(0, 0, 5)
			return set{tiers: three()[:1], windows: map[int][]openapi.TierPriceWindow{0: {window(midnight, &gap), window(next, nil)}}}
		}, true, ModeSingle},
		{"several categories", func() set { return set{tiers: three()} }, false, ModeParallel},
		{"several categories, one with a price window", func() set {
			return set{tiers: three(), windows: map[int][]openapi.TierPriceWindow{1: {window(midnight, nil)}}}
		}, true, ModeParallel},
		{"one line of categories", func() set {
			s := three()
			link(&s[0], &s[1])
			link(&s[1], &s[2])
			s[0].SaleWindowEnd = &midnight
			return set{tiers: s}
		}, false, ModeSequence},
		{"a turn that ends at noon", func() set {
			s := three()
			link(&s[0], &s[1])
			link(&s[1], &s[2])
			s[0].SaleWindowEnd = &noon
			return set{tiers: s}
		}, true, ModeParallel},
		{"a line and a category outside it", func() set {
			s := three()
			link(&s[0], &s[1])
			return set{tiers: s}
		}, true, ModeParallel},
		{"two lines", func() set {
			s := append(three(), tierItem("D", 4000, 5, 3))
			link(&s[0], &s[1])
			link(&s[2], &s[3])
			return set{tiers: s}
		}, true, ModeParallel},
		{"a circle", func() set {
			s := three()
			link(&s[0], &s[1])
			link(&s[1], &s[2])
			link(&s[2], &s[0])
			return set{tiers: s}
		}, true, ModeParallel},
		{"a line with a price window", func() set {
			s := three()
			link(&s[0], &s[1])
			link(&s[1], &s[2])
			return set{tiers: s, windows: map[int][]openapi.TierPriceWindow{2: {window(midnight, nil)}}}
		}, true, ModeParallel},
		{"an active smart price", func() set {
			return set{tiers: three(), rules: []openapi.SmartPriceRule{{Status: "stopped"}, {Status: "active"}}}
		}, true, ModeParallel},
		{"a stopped smart price", func() set {
			return set{tiers: three(), rules: []openapi.SmartPriceRule{{Status: "stopped"}}}
		}, false, ModeParallel},
		{"a seated date", func() set { return set{tiers: three(), seated: true} }, false, ModeParallel},
		{"a seated date with an active smart price", func() set {
			return set{tiers: three(), seated: true, rules: []openapi.SmartPriceRule{{Status: "active"}}}
		}, true, ModeParallel},
		{"the buyer names the price", func() set {
			s := three()
			s[1].PricingMode = "pwyw"
			return set{tiers: s}
		}, true, ModeParallel},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, f := loadRun(t)
			s := c.make()
			id := f.sessions[0].Id
			f.tiers[id] = s.tiers
			f.rules = map[uuid.UUID][]openapi.SmartPriceRule{id: s.rules}
			for i, w := range s.windows {
				f.windows[s.tiers[i].Id] = w
			}
			if s.seated {
				plan := uuid.New()
				f.sessions[0].SeatingPlanVersionId = &plan
			}
			d, notes, err := r.w.LoadEventDraft(context.Background(), f, r.ws, f.event.Id)
			if err != nil {
				t.Fatal(err)
			}
			r.d = d
			tk := d.Sessions[0].Tickets
			if tk.WebOnly != c.web || tk.Mode != c.mode || len(tk.Categories) != len(s.tiers) {
				t.Fatalf("tickets = web %v, mode %s, %d categories; want web %v, mode %s, %d", tk.WebOnly, tk.Mode, len(tk.Categories), c.web, c.mode, len(s.tiers))
			}
			if !c.web {
				if len(notes) != 0 {
					t.Fatalf("notes = %v", notes)
				}
				return
			}
			// The card says where the prices live and lists none of them.
			text := render(t, r).Text
			if !strings.Contains(text, "настроены в веб-ивент-центре") || strings.Contains(text, "× 30") || len(notes) != 1 {
				t.Fatalf("card:\n%s\nnotes: %v", text, notes)
			}
			if note := r.press("e:tickets", stEditMenu); !strings.Contains(note, "в веб-ивент-центре") || d.Sessions[0].Dirty {
				t.Fatalf("prices and categories: %q", note)
			}
			if note := r.press("e:currency", stEditMenu); !strings.Contains(note, "в веб-ивент-центре") {
				t.Fatalf("currency: %q", note)
			}
			// The name and a new date still work; the date's categories are
			// not offered as a copy.
			r.press("e:name", stEvName)
			r.text("Новое имя", stEditMenu)
			r.press("e:date", stSDate)
			r.text("20.12.2026", stSTime)
			r.press("default", stSSame)
			r.press("same", stSTickets)
			if hasButton(render(t, r), "st:same") {
				t.Fatal("the categories are offered as a copy")
			}
			r.press("st:same", stSTickets)
			r.press("e:home", stEditMenu)
			if got := d.sendPlan(); got[0] {
				t.Fatal("the date is in the plan")
			}
			// "Repeat as new" asks for the tickets.
			cp := CopyDraft(d)
			if len(cp.Tickets.Categories) != 0 || cp.Tickets.WebOnly || cp.Scratch.ReturnToSummary {
				t.Fatalf("copy = %+v %+v", cp.Tickets, cp.Scratch)
			}
		})
	}
}

// The places of categories sold in turn are the line's own.
func TestLoad_PlacesOfALine(t *testing.T) {
	r, f := loadRun(t)
	a, b := tierItem("A", 1000, 30, 0), tierItem("B", 2000, 10, 1)
	a.NextTierId = &b.Id
	f.tiers[f.sessions[0].Id] = []openapi.TicketTierItem{a, b}
	d, _, err := r.w.LoadEventDraft(context.Background(), f, r.ws, f.event.Id)
	if err != nil || d.Sessions[0].Capacity != 40 {
		t.Fatalf("places = %d err %v, want 40 of the line and not the 250 of the date", d.Sessions[0].Capacity, err)
	}
}

// The button to the event in the web event center.
func TestCard_WebEventCenterButton(t *testing.T) {
	x := loadTwoDates(t)
	x.f.rules = map[uuid.UUID][]openapi.SmartPriceRule{x.s1.Id: {{Status: "active"}}}
	reload(t, x)
	x.r.w.WithEventCenter("https://events.test/")
	want := "https://events.test/o/" + x.r.ws.OrgID.String() + "/events/" + x.d.Event.EventID
	find := func() bool {
		for _, row := range render(t, x.r).Buttons {
			for _, b := range row {
				if b.URL == want {
					return true
				}
			}
		}
		return false
	}
	if !find() {
		t.Fatal("no button")
	}
	if kb := wizardKeyboard(render(t, x.r)); kb == nil {
		t.Fatal("no keyboard")
	}
	x.r.ws.Superadmin = true
	if find() {
		t.Fatal("a platform superadmin got the button")
	}
	x.r.ws.Superadmin = false

	// The other date is still changed here, one at a time.
	x.r.press("e:tickets", stTDate)
	screen := render(t, x.r)
	if hasButton(screen, "td:1") || !hasButton(screen, "td:2") || hasButton(screen, "td:all") {
		t.Fatalf("date choice = %s", buttonsData(screen))
	}
	if note := x.r.press("td:all", stTDate); !strings.Contains(note, "веб-ивент-центр") {
		t.Fatalf("for every date: %q", note)
	}
	if note := x.r.press("td:1", stTDate); !strings.Contains(note, "веб-ивент-центр") {
		t.Fatalf("a date of an old button: %q", note)
	}
}

// moveDate2 moves the second date on the site by five days and an hour.
func moveDate2(x *twoDates) {
	x.f.sessions[1].StartAt = x.s2.StartAt.AddDate(0, 0, 5).Add(time.Hour)
	x.f.sessions[1].SalesEndAt = x.f.sessions[1].StartAt
}

func TestRefresh_AMoveElsewhereIsTakenOverAndTold(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	r.press("e:tickets", stTDate)
	r.press("td:2", stTCatName)
	enterParallel(r, "Взрослый", "60", "20")
	moveDate2(x)
	found := refresh(t, x, freshPlan)
	if len(found.news) != 1 || !strings.Contains(found.news[0], "Было: 16.12.2026 20:00") || !strings.Contains(found.news[0], "Сейчас: 21.12.2026 21:00") {
		t.Fatalf("news = %q", found.news)
	}
	if s := d.Sessions[1]; s.Date != "2026-12-21" || s.Time != "21:00" || !s.Dirty {
		t.Fatalf("date 2 = %+v", s)
	}
	assertDateLeftAlone(t, BuildBundle(d, 1, 0, "", ""), x.s2.Id.String())
	// Told once.
	if again := refresh(t, x, freshPlan); again.anything() {
		t.Fatalf("told twice: %+v", again)
	}
}

// Sales end, doors and the venue are the site's as well.
func TestRefresh_SalesEndAndDoors(t *testing.T) {
	x := loadTwoDates(t)
	r := x.r
	r.press("e:tickets", stTDate)
	r.press("td:2", stTCatName)
	enterParallel(r, "Взрослый", "60", "20")
	doors := x.s2.StartAt.Add(-30 * time.Minute)
	x.f.sessions[1].DoorsOpenAt = &doors
	x.f.sessions[1].SalesEndAt = x.s2.StartAt.Add(-time.Hour)
	found := refresh(t, x, freshPlan)
	if len(found.news) != 1 || !strings.Contains(found.news[0], "19:00") || !strings.Contains(found.news[0], "19:30") {
		t.Fatalf("news = %q", found.news)
	}
}

// A date outside the plan is refreshed on the screen without a question.
func TestRefresh_ADateOutsideThePlanIsRefreshedSilently(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	r.press("e:name", stEvName)
	r.text("Новое имя", stEditMenu)
	moveDate2(x)
	x.f.tiers[x.s2.Id][0].PriceAmount = 9900
	if found := refresh(t, x, freshPlan); found.anything() || d.Sessions[1].Date != "2026-12-16" {
		t.Fatalf("a save that sends no date read the dates: %+v", found)
	}
	if found := refresh(t, x, freshAll); found.anything() {
		t.Fatalf("news = %+v", found)
	}
	if s := d.Sessions[1]; s.Date != "2026-12-21" || s.Tickets.Categories[0].PriceMinor != 9900 || s.Dirty {
		t.Fatalf("date 2 = %+v %+v", s, s.Tickets)
	}
	if got := changeKeys(d); got != "name" {
		t.Fatalf("changes = %q", got)
	}
}

func TestRefresh_CategoriesChangedElsewhere(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	r.press("e:tickets", stTDate)
	r.press("td:2", stTCatName)
	enterParallel(r, "Дополнительный детский", "60", "20")
	// A sale is not a change.
	x.f.tiers[x.s2.Id][0].Sold = i32p(4)
	if found := refresh(t, x, freshPlan); found.anything() || d.anyClash() {
		t.Fatalf("a sale was taken for a change: %+v", found)
	}
	// Somebody replaced the extra category and changed the other's price.
	added := tierItem("Детский", 1500, 9, 1)
	x.f.tiers[x.s2.Id] = []openapi.TicketTierItem{x.f.tiers[x.s2.Id][0], added}
	x.f.tiers[x.s2.Id][0].PriceAmount = 5500
	if found := refresh(t, x, freshPlan); !found.clash || !d.anyClash() {
		t.Fatalf("the change was not found: %+v", found)
	}
	lines := r.w.clashLines("ru", d)
	if len(lines) != 1 || !strings.Contains(lines[0], "16.12.2026 20:00") || !strings.Contains(lines[0], "Детский") {
		t.Fatalf("lines = %q", lines)
	}
	// "Save anyway" sends the person's categories with the ids that exist now.
	cats := BuildBundle(d, 1, 0, "", "").CategoryList
	if len(cats) != 2 || cats[0].ArenaTierID != "" || cats[0].Price != 60 || cats[1].ArenaTierID != added.Id.String() {
		t.Fatalf("categories = %+v", cats)
	}
	if found := refresh(t, x, freshPlan); found.clash {
		t.Fatal("the same change was found twice")
	}
	if !d.anyClash() {
		t.Fatal("the question was forgotten before the person answered")
	}
	// Taking the change back leaves the site's categories.
	r.press("e:undo:tickets:2", stEditMenu)
	if d.anyClash() || d.Sessions[1].Tickets.Categories[0].PriceMinor != 5500 {
		t.Fatalf("after undo = %+v", d.Sessions[1])
	}
}

func TestRefresh_ACancelledOrDeletedDateIsNotSent(t *testing.T) {
	x := loadTwoDates(t)
	x.f.tiers[x.s2.Id][0].Name = x.f.tiers[x.s1.Id][0].Name
	reload(t, x)
	r, d := x.r, x.d
	r.press("e:tickets", stTDate)
	r.press("td:all", stTCatName)
	enterParallel(r, "Взрослый", "60", "20")
	x.f.sessions[1].Status = "cancelled"
	found := refresh(t, x, freshPlan)
	if len(found.news) != 1 || !strings.Contains(found.news[0], "16.12.2026 20:00 отменили или удалили") {
		t.Fatalf("news = %q", found.news)
	}
	if got := d.sendPlan(); !got[0] || got[1] {
		t.Fatalf("plan = %v", got)
	}
	r.press("publish", stPreview)
	if text := render(t, r).Text; strings.Contains(text, "16.12.2026") {
		t.Fatalf("the preview still shows the date:\n%s", text)
	}
	io := &fakeSave{}
	if out := r.w.Save(context.Background(), io, r.ws, d, "d"); !out.Done || len(io.posts) != 1 || io.posts[0].ActionEvent.ArenaSessionID != x.s1.Id.String() {
		t.Fatalf("save = %+v, posts %+v", out, io.posts)
	}
	// Deleted: the site does not list it at all. A new date keeps its number.
	x.f.sessions = x.f.sessions[1:]
	d.Step = stEditMenu
	addDateAt(r, "18.12.2026", "18:00")
	refresh(t, x, freshAll)
	if !d.Sessions[0].Gone || len(d.Sessions) != 3 {
		t.Fatalf("sessions = %+v", d.Sessions)
	}
	if out := r.w.Save(context.Background(), io, r.ws, d, "d"); !out.Done || len(io.posts) != 2 || io.posts[1].ExternalRef != d.Sessions[2].Ref || io.posts[1].ExternalRef == "" {
		t.Fatalf("save = %+v, posts %d", out, len(io.posts))
	}
}

// A failed read of a date in the plan is an error and changes nothing.
func TestRefresh_AFailedReadStopsOnlyWhatNeedsIt(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	r.press("e:tickets", stTDate)
	r.press("td:2", stTCatName)
	enterParallel(r, "Взрослый", "60", "20")
	moveDate2(x)
	x.f.failTiers = true
	if _, err := r.w.refreshDates(context.Background(), x.f, r.ws, d, freshPlan); err == nil {
		t.Fatal("no error")
	}
	if d.Sessions[1].Date != "2026-12-16" {
		t.Fatal("the draft changed on a failed read: the move would never be told")
	}
	x.f.failTiers, x.f.failSessions = false, true
	if _, err := r.w.refreshDates(context.Background(), x.f, r.ws, d, freshPlan); err == nil {
		t.Fatal("no error for the dates")
	}
	d.Sessions[1].Dirty = false
	if _, err := r.w.refreshDates(context.Background(), x.f, r.ws, d, freshAll); err != nil {
		t.Fatalf("a read nothing depends on: %v", err)
	}
}

// Prices set up in the web event center after the draft was opened (or a
// draft that did not know about them): the person's categories and currency
// are not sent, and they are told.
func TestRefresh_PricesSetUpElsewhereMeanwhile(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	r.press("e:currency", stXCurrency)
	r.press("cur:EUR", stEditMenu)
	r.press("e:tickets", stTDate)
	r.press("td:2", stTCatName)
	enterParallel(r, "Взрослый", "60", "20")
	x.f.rules = map[uuid.UUID][]openapi.SmartPriceRule{x.s2.Id: {{Status: "active"}}}
	found := refresh(t, x, freshPlan)
	all := strings.Join(found.news, "\n")
	if !strings.Contains(all, "Цены сеанса 16.12.2026 20:00 настроены в веб-ивент-центре") || !strings.Contains(all, "Новая валюта не уйдёт") {
		t.Fatalf("news = %q", found.news)
	}
	if d.publishable() || d.Currency != "CZK" || !d.Sessions[1].Tickets.WebOnly {
		t.Fatalf("still to send: %v, currency %s", changeKeys(d), d.Currency)
	}
}

// A draft stored by an older version knows neither the new marks nor the
// currency of its dates: the read decides.
func TestRefresh_ADraftOfAnOlderVersion(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	r.press("e:tickets", stTDate)
	r.press("td:2", stTCatName)
	enterParallel(r, "Взрослый", "60", "20")
	for i := range d.Sessions {
		d.Sessions[i].SaleCurrency = ""
	}
	if !d.unreadDates() {
		t.Fatal("not recognised as unread")
	}
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, prague)
	x.f.windows[x.kid2] = []openapi.TierPriceWindow{{ValidFrom: from, PriceAmount: 100}}
	found := refresh(t, x, freshAll)
	if len(found.news) != 1 || d.Sessions[1].Dirty || !d.Sessions[1].Tickets.WebOnly || d.unreadDates() {
		t.Fatalf("news %q, date 2 = %+v", found.news, d.Sessions[1])
	}
}

// The prices a person typed for a seated date survive a change of the plan's
// other categories.
func TestMergeSeatPrices(t *testing.T) {
	before := DraftTickets{Categories: []DraftCategory{{TierID: "a", PriceMinor: 100}, {TierID: "b", PriceMinor: 200}}}
	mine := DraftTickets{Categories: []DraftCategory{{TierID: "a", PriceMinor: 150}, {TierID: "b", PriceMinor: 200}}}
	site := DraftTickets{Categories: []DraftCategory{{TierID: "b", PriceMinor: 250}, {TierID: "a", PriceMinor: 100}, {TierID: "c", PriceMinor: 5}}}
	got := mergeSeatPrices(mine, before, site).Categories
	if got[0].PriceMinor != 250 || got[1].PriceMinor != 150 || got[2].PriceMinor != 5 {
		t.Fatalf("merged = %+v", got)
	}
}

// "Save anyway" writes the parts the person changed; the others stay as the
// site has them now.
func TestAdoptEvent_OnlyThePersonsPartsAreTheirs(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	r.press("e:name", stEvName)
	r.text("Моё имя", stEditMenu)
	ev := x.f.event
	ev.Name, ev.AgeRating = "Чужое имя", strp("18+")
	ev.UpdatedAt = ev.UpdatedAt.Add(time.Hour)
	d.adoptEvent(ev)
	p := d.eventPatch()
	if p.Name == nil || *p.Name != "Моё имя" || p.AgeRating != nil || d.Event.Age != "18+" || d.Loaded.Event.Name != "Чужое имя" {
		t.Fatalf("patch = %+v, event %+v", p, d.Event)
	}
}

func TestSaveReason_OfTheEventRoute(t *testing.T) {
	x := loadTwoDates(t)
	x.r.press("e:desc", stXDescription)
	x.r.text("Новый текст", stEditMenu)
	io := &fakeSave{failPatch: &APIError{Status: http.StatusUnprocessableEntity, Code: "event.invalid_description", Message: "x", Reason: "too_long"}}
	out := x.r.w.Save(context.Background(), io, x.r.ws, x.d, "d")
	if out.Done || out.FailedIdx != eventFailed || out.Reason != x.r.w.texts.T("ru", "bot.wz.err_description_too_long", nil) {
		t.Fatalf("save = %+v", out)
	}
}
