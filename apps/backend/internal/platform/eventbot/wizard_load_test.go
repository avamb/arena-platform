package eventbot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// fakeEdit is an in-memory EditIO: one event with its sessions, tiers and
// price windows, exactly as arena-api would answer.
type fakeEdit struct {
	event    openapi.EventItem
	sessions []openapi.SessionItem
	tiers    map[uuid.UUID][]openapi.TicketTierItem
	windows  map[uuid.UUID][]openapi.TierPriceWindow
	rules    map[uuid.UUID][]openapi.SmartPriceRule // by session
	// failSessions and failTiers fail those reads.
	failSessions, failTiers bool
	reads                   int // category reads
}

func (f *fakeEdit) GetEvent(_ context.Context, _ string, id uuid.UUID) (openapi.EventItem, error) {
	if id != f.event.Id {
		return openapi.EventItem{}, &APIError{Status: 404, Code: "event.not_found"}
	}
	return f.event, nil
}
func (f *fakeEdit) ListSessions(context.Context, string, uuid.UUID, uuid.UUID) ([]openapi.SessionItem, error) {
	if f.failSessions {
		return nil, errors.New("no sessions")
	}
	return f.sessions, nil
}
func (f *fakeEdit) TiersWithLinks(_ context.Context, _ string, _, _, sessionID uuid.UUID) ([]openapi.TicketTierItem, error) {
	f.reads++
	if f.failTiers {
		return nil, errors.New("no categories")
	}
	return append([]openapi.TicketTierItem(nil), f.tiers[sessionID]...), nil
}
func (f *fakeEdit) SmartPriceRules(_ context.Context, _ string, _, sessionID uuid.UUID) ([]openapi.SmartPriceRule, error) {
	return f.rules[sessionID], nil
}
func (f *fakeEdit) TierPriceSchedule(_ context.Context, _ string, _, _, _, tierID uuid.UUID) ([]openapi.TierPriceWindow, error) {
	return f.windows[tierID], nil
}

var prague = func() *time.Location { l, _ := time.LoadLocation("Europe/Prague"); return l }()

func strp(s string) *string { return &s }
func i32p(n int32) *int32   { return &n }

// newFakeEvent builds a published event of the fakeRefs organization with
// one session at Palác Akropolis on 15.12.2026 20:00 Prague time.
func newFakeEvent(orgID uuid.UUID) *fakeEdit {
	ev := openapi.EventItem{Id: uuid.New(), OrgId: orgID, Name: "Загруженный концерт", AgeRating: strp("16+"),
		Description: strp("Описание из Arena"), Status: "published", UpdatedAt: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)}
	promoter := uuid.New()
	ev.PromoterId = &promoter
	ev.PromoterName = strp("Lampyris s.r.o.")
	start := time.Date(2026, 12, 15, 20, 0, 0, 0, prague)
	s := openapi.SessionItem{Id: uuid.New(), EventId: ev.Id, VenueId: uuid.MustParse("00000000-0000-0000-0000-00000000a000"),
		StartAt: start.UTC(), EndAt: start.Add(2 * time.Hour).UTC(), Status: "scheduled", AdmissionMode: "general",
		CapacityTotal: 300, CapacityOverride: i32p(250), Currency: "CZK"}
	return &fakeEdit{event: ev, sessions: []openapi.SessionItem{s}, tiers: map[uuid.UUID][]openapi.TicketTierItem{}, windows: map[uuid.UUID][]openapi.TierPriceWindow{}}
}

func loadRun(t *testing.T) (*wizardRun, *fakeEdit) {
	t.Helper()
	refs := newFakeRefs()
	refs.venues[0].ID = "00000000-0000-0000-0000-00000000a000"
	r := newWizardRun(t, refs)
	return r, newFakeEvent(r.ws.OrgID)
}

func TestLoadEventDraft_SingleCategoryWithSchedule(t *testing.T) {
	r, f := loadRun(t)
	s := f.sessions[0]
	tier := openapi.TicketTierItem{Id: uuid.New(), SessionId: s.Id, Name: "Вход", PriceAmount: 50000, Currency: "CZK", Capacity: i32p(250)}
	f.tiers[s.Id] = []openapi.TicketTierItem{tier}
	december := time.Date(2026, 12, 1, 0, 0, 0, 0, prague).UTC()
	f.windows[tier.Id] = []openapi.TierPriceWindow{
		{Id: uuid.New(), TierId: tier.Id, ValidFrom: time.Date(2026, 12, 1, 0, 0, 0, 0, prague).UTC(), PriceAmount: 70000},
		{Id: uuid.New(), TierId: tier.Id, ValidFrom: time.Date(2026, 11, 1, 0, 0, 0, 0, prague).UTC(), ValidTo: &december, PriceAmount: 60000},
	}

	d, notes, err := r.w.LoadEventDraft(context.Background(), f, r.ws, f.event.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 || d.Mode != ModeEdit || d.Step != stEditMenu || !d.Publish {
		t.Fatalf("draft head = mode %s step %s publish %v notes %v", d.Mode, d.Step, d.Publish, notes)
	}
	if d.Event.EventID != f.event.Id.String() || d.Event.Name != "Загруженный концерт" || d.Event.Age != "16+" || d.Event.PromoterName != "Lampyris s.r.o." || d.Event.Description != "Описание из Arena" || d.Event.UpdatedAt != "2026-10-01T12:00:00Z" {
		t.Fatalf("event = %+v", d.Event)
	}
	if len(d.Sessions) != 1 {
		t.Fatalf("sessions = %+v", d.Sessions)
	}
	ds := d.Sessions[0]
	if ds.SessionID != s.Id.String() || ds.Date != "2026-12-15" || ds.Time != "20:00" || ds.VenueName != "Palác Akropolis" || ds.Timezone != "Europe/Prague" || ds.Capacity != 250 || ds.CountryISO2 != "CZ" || ds.Currency != "CZK" {
		t.Fatalf("session = %+v", ds)
	}
	if d.Currency != "CZK" || d.Tickets.Mode != ModeSingle || len(d.Tickets.Categories) != 1 || d.Tickets.Categories[0].TierID != tier.Id.String() || d.Tickets.Categories[0].PriceMinor != 50000 {
		t.Fatalf("tickets = %+v", d.Tickets)
	}
	if len(d.Tickets.Schedule) != 2 || d.Tickets.Schedule[0].From != "2026-11-01" || d.Tickets.Schedule[0].PriceMinor != 60000 || d.Tickets.Schedule[1].From != "2026-12-01" {
		t.Fatalf("schedule (must be sorted) = %+v", d.Tickets.Schedule)
	}

	// The edit card renders the loaded event; nothing can be published from
	// it until something has been changed.
	r.d = d
	screen, err := r.w.Render(context.Background(), r.ws, d)
	if err != nil || !strings.Contains(screen.Text, "Загруженный концерт") || strings.Contains(fmt.Sprint(screen.Buttons), "publish") || !strings.Contains(fmt.Sprint(screen.Buttons), "e:name") {
		t.Fatalf("edit card = %+v %v", screen, err)
	}

	// Re-pricing the single category keeps its id, whatever it is called.
	r.press("e:tickets", stTName)
	r.text("Вход в зал", stTPrice)
	r.text("550", stTChanges)
	r.press("no", stEditMenu) // back to the card, not on into the description
	c := d.Tickets.Categories[0]
	if c.TierID != tier.Id.String() || c.Name != "Вход в зал" || c.PriceMinor != 55000 || len(d.Tickets.Schedule) != 0 {
		t.Fatalf("re-entered category = %+v schedule=%v", c, d.Tickets.Schedule)
	}

	// Each part of the event is one screen: the answer returns to the card.
	r.press("e:name", stEvName)
	r.text("Новое имя", stEditMenu)
	r.press("e:age", stEvAge)
	r.press("keep", stEvAge) // no remembered default: ignored
	r.press("age:18+", stEditMenu)
	r.press("e:promoter", stEvPromoter)
	r.press("prom:org", stEditMenu)
	for _, want := range []string{"tickets", "name", "age", "promoter"} {
		if !contains(d.Changed, want) {
			t.Fatalf("Changed = %v, lacks %q", d.Changed, want)
		}
	}
	if d.Event.Name != "Новое имя" || d.Event.Age != "18+" || d.Event.PromoterID != "" {
		t.Fatalf("event after edit = %+v", d.Event)
	}

	// The bundle addresses everything by arena id and carries no key.
	req := BuildBundle(d, 0, 0, "", "would-be-ref")
	if req.ExternalRef != "" || req.Action.ArenaEventID != f.event.Id.String() || req.ActionEvent.ArenaSessionID != s.Id.String() || req.CategoryList[0].ArenaTierID != tier.Id.String() {
		t.Fatalf("bundle ids = ref %q event %q session %q tier %q", req.ExternalRef, req.Action.ArenaEventID, req.ActionEvent.ArenaSessionID, req.CategoryList[0].ArenaTierID)
	}
	if req.CategoryList[0].Availability != 0 || // the places of the date were not asked: they stay
		req.CategoryList[0].Price != 550 || len(*req.CategoryList[0].PriceSchedule) != 0 {
		t.Fatalf("bundle category = %+v", req.CategoryList[0])
	}

	// Adding a date: existing ones stay, the new one is asked from scratch
	// and the wizard comes back to the summary.
	r.press("e:date", stSDate)
	r.text("16.12.2026", stSTime)
	r.press("default", stSSame)
	r.press("same", stSTickets)
	r.press("st:same", stSConfirm) // the categories of the date before, as new ones
	r.press("sc:next", stSMore)
	r.press("next", stEditMenu)
	if nt := d.Sessions[1].Tickets; nt == nil || len(nt.Categories) != 1 || nt.Categories[0].TierID != "" || nt.Categories[0].Name != "Вход в зал" {
		t.Fatalf("the added date's categories = %+v", nt)
	}
	if len(d.Sessions) != 2 || d.Sessions[0].SessionID == "" || d.Sessions[1].SessionID != "" || d.Sessions[1].VenueID != ds.VenueID {
		t.Fatalf("sessions after add = %+v", d.Sessions)
	}

	// Save re-sends the existing date by id and creates the new one under
	// a key of its own; a retry after a failure re-sends only the new one.
	io := &fakeSave{failDay: map[string]error{"16.12.2026": errors.New("boom")}}
	out := r.w.Save(context.Background(), io, r.ws, d, "d9")
	if out.Done || out.FailedIdx != 1 || len(io.posts) != 1 || io.posts[0].ExternalRef != "" || io.posts[0].ActionEvent.ArenaSessionID != s.Id.String() {
		t.Fatalf("first save = %+v posts=%+v", out, io.posts)
	}
	io.failDay = nil
	out = r.w.Save(context.Background(), io, r.ws, d, "d9")
	if !out.Done || len(io.posts) != 2 || io.posts[1].ExternalRef != d.Sessions[1].Ref || !strings.HasPrefix(io.posts[1].ExternalRef, "tg:"+r.ws.OrgID.String()+":d9:") || io.posts[1].ActionEvent.ArenaSessionID != "" || io.posts[1].Action.ArenaEventID != f.event.Id.String() {
		t.Fatalf("retry = %+v posts=%+v", out, io.posts)
	}
	if d.Sessions[1].SessionID != "session-2" {
		t.Fatalf("the added date must now carry its id: %+v", d.Sessions[1])
	}
}

func TestLoadEventDraft_SequenceAndParallelAndCopy(t *testing.T) {
	r, f := loadRun(t)
	s := f.sessions[0]
	early, regular, last := uuid.New(), uuid.New(), uuid.New()
	endEarly := time.Date(2027, 1, 1, 0, 0, 0, 0, prague).UTC()
	f.tiers[s.Id] = []openapi.TicketTierItem{
		// Deliberately out of order: the chain, not the list order, decides.
		{Id: last, Name: "Last minute", PriceAmount: 4000, SaleWindowEnd: &s.StartAt, SortOrder: 2},
		{Id: regular, Name: "Regular", PriceAmount: 3000, NextTierId: &last, SaleWindowEnd: &s.StartAt, SellLimit: i32p(0), SortOrder: 1},
		{Id: early, Name: "Early bird", PriceAmount: 2000, NextTierId: &regular, SaleWindowEnd: &endEarly, SellLimit: i32p(20), SortOrder: 0},
	}
	d, _, err := r.w.LoadEventDraft(context.Background(), f, r.ws, f.event.Id)
	if err != nil {
		t.Fatal(err)
	}
	cats := d.Tickets.Categories
	if d.Tickets.Mode != ModeSequence || len(cats) != 3 || cats[0].Name != "Early bird" || cats[1].Name != "Regular" || cats[2].Name != "Last minute" {
		t.Fatalf("sequence = %+v", d.Tickets)
	}
	if cats[0].SellUntil != "2026-12-31" || cats[0].SellLimit != 20 || cats[1].SellUntil != "" || cats[2].SellUntil != "" || cats[0].TierID != early.String() {
		t.Fatalf("sequence rules = %+v", cats)
	}

	// A line keeps its categories by position, whatever they are called now.
	r.d = d
	r.press("e:tickets", stTCatName)
	r.text("Early bird", stTCatPrice)
	r.text("25", stTCatUntil)
	r.text("30.11.2026", stTCatName)
	r.text("Regular", stTCatPrice)
	r.text("30", stTCatLast)
	r.press("next", stTCatUntil)
	r.text("5", stTCatName)
	r.text("Door price", stTCatPrice)
	r.text("45", stTCatLast)
	r.press("last", stEditMenu)
	cats = d.Tickets.Categories
	if len(cats) != 3 || cats[0].TierID != early.String() || cats[0].PriceMinor != 2500 || cats[2].TierID != last.String() || cats[2].Name != "Door price" {
		t.Fatalf("re-entered sequence = %+v", cats)
	}
	req := BuildBundle(d, 0, 0, "", "")
	if req.CategoryList[0].ArenaTierID != early.String() || req.CategoryList[2].ArenaTierID != last.String() || req.CategoryList[0].Availability != 0 || *req.CategoryList[0].SellLimit != 0 || *req.CategoryList[0].NextCategoryIndex != 1 {
		t.Fatalf("sequence bundle = %+v", req.CategoryList)
	}

	// Parallel: places come from the category capacity; a second date with
	// other tickets is reported.
	g := newFakeEvent(r.ws.OrgID)
	s1 := g.sessions[0]
	s2 := s1
	s2.Id = uuid.New()
	s2.StartAt = s1.StartAt.Add(24 * time.Hour)
	cancelled := s1
	cancelled.Id = uuid.New()
	cancelled.Status = "cancelled"
	g.sessions = []openapi.SessionItem{s2, cancelled, s1} // unsorted, one cancelled
	p1, p2 := uuid.New(), uuid.New()
	g.tiers[s1.Id] = []openapi.TicketTierItem{{Id: p2, Name: "Балкон", PriceAmount: 800, Capacity: i32p(100), SortOrder: 1}, {Id: p1, Name: "Партер", PriceAmount: 1200, Capacity: i32p(200), SortOrder: 0}}
	g.tiers[s2.Id] = []openapi.TicketTierItem{{Id: uuid.New(), Name: "Партер", PriceAmount: 1500, Capacity: i32p(200)}}
	d2, notes, err := r.w.LoadEventDraft(context.Background(), g, r.ws, g.event.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(d2.Sessions) != 2 || d2.Sessions[0].SessionID != s1.Id.String() || d2.Sessions[1].Date != "2026-12-16" {
		t.Fatalf("sessions = %+v", d2.Sessions)
	}
	if d2.Tickets.Mode != ModeParallel || len(d2.Tickets.Categories) != 2 || d2.Tickets.Categories[0].Name != "Партер" || d2.Tickets.Categories[0].Places != 200 || d2.Tickets.Categories[1].Places != 100 {
		t.Fatalf("parallel = %+v", d2.Tickets)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "разные категории") {
		t.Fatalf("notes = %v", notes)
	}
	// Each date keeps its own categories with its own ids.
	if t2 := d2.Sessions[1].Tickets; t2 == nil || t2.Mode != ModeSingle || len(t2.Categories) != 1 || t2.Categories[0].PriceMinor != 1500 || t2.Categories[0].TierID != g.tiers[s2.Id][0].Id.String() {
		t.Fatalf("second date tickets = %+v", t2)
	}

	// The copy: no ids, no dates, the tickets kept, straight to the first
	// date and then to the summary.
	c := CopyDraft(d2)
	if c.Mode != ModeCreate || c.Step != stSDate || c.Event.EventID != "" || len(c.Sessions) != 0 || c.Tickets.Categories[0].TierID != "" || c.Tickets.Categories[0].Places != 200 || !c.Publish {
		t.Fatalf("copy = %+v", c)
	}
	if d2.Tickets.Categories[0].TierID == "" {
		t.Fatal("the copy must not strip the source's ids")
	}
	r.d = c
	r.text("10.01.2027", stSTime)
	r.text("19:00", stSCountry)
	r.press("country:cz", stSCity)
	r.press("city:prg", stSVenue)
	r.press("venue:00000000-0000-0000-0000-00000000a000", stSCapacity)
	r.press("keep", stSMore)
	r.press("next", stSummary)
	req = BuildBundle(c, 0, 0, "", "tg:copy:1")
	if req.ExternalRef != "tg:copy:1" || req.Action.ArenaEventID != "" || req.ActionEvent.ArenaSessionID != "" || req.CategoryList[0].ArenaTierID != "" || req.ActionEvent.Day != "10.01.2027" {
		t.Fatalf("copy bundle = %+v", req)
	}
}

func TestLoadEventDraft_RefusesForeignAndUnknown(t *testing.T) {
	r, f := loadRun(t)
	f.event.OrgId = uuid.New()
	if _, _, err := r.w.LoadEventDraft(context.Background(), f, r.ws, f.event.Id); !errors.Is(err, ErrNotEditable) {
		t.Fatalf("foreign: %v", err)
	}
	if _, _, err := r.w.LoadEventDraft(context.Background(), f, r.ws, uuid.New()); !IsAPIError(err, 404) {
		t.Fatalf("unknown: %v", err)
	}
}
