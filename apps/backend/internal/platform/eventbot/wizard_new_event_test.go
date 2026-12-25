package eventbot

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// The life of a new event's draft: its key, "back" on the ticket questions and
// what follows a save that stopped half way (wizard_new_event.go).

func draftKeyOf(t *testing.T, d *Draft) string {
	t.Helper()
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v.Key
}

func TestDraftKey_EveryDraftHasItsOwn(t *testing.T) {
	r, f := loadRun(t)
	f.tiers[f.sessions[0].Id] = []openapi.TicketTierItem{{Id: uuid.New(), Name: "Вход", PriceAmount: 5000, Currency: "CZK", Capacity: i32p(250)}}
	edit, _, err := r.w.LoadEventDraft(context.Background(), f, r.ws, f.event.Id)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for name, d := range map[string]*Draft{"new": NewDraft(), "new again": NewDraft(), "edit": edit, "copy": CopyDraft(edit), "copy again": CopyDraft(edit)} {
		key := draftKeyOf(t, d)
		if key == "" || seen[key] {
			t.Errorf("%s: key %q is empty or taken", name, key)
		}
		seen[key] = true
	}
}

// ─── "back" on the ticket questions ──────────────────────────────────────────

func toTickets(t *testing.T) *wizardRun {
	t.Helper()
	r := newWizardRun(t, newFakeRefs())
	r.eventHead()
	r.firstDate()
	r.press("next", stTMode)
	return r
}

func listOf(tk DraftTickets) string {
	var out []string
	for _, c := range tk.Categories {
		s := c.Name + "/" + itoa(int(c.PriceMinor)) + "/" + itoa(c.Places)
		if c.SellLimit > 0 {
			s += "/limit" + itoa(c.SellLimit)
		}
		if c.SellUntil != "" {
			s += "/until" + c.SellUntil
		}
		if c.Addon {
			s += "/addon"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func wantList(t *testing.T, r *wizardRun, want string) {
	t.Helper()
	if got := listOf(r.d.Tickets); got != want {
		t.Fatalf("categories = %q, want %q", got, want)
	}
}

func TestBack_AfterThePlacesCorrectsTheSameCategory(t *testing.T) {
	r := toTickets(t)
	r.press("mode:multi", stTKind)
	r.press("kind:parallel", stTCatName)
	r.text("Взрослый", stTCatPrice)
	r.text("50", stTCatPlaces)
	r.text("10", stTCatMore)
	r.press("back", stTCatPlaces)
	if text := render(t, r).Text; !strings.Contains(text, "Взрослый") {
		t.Fatalf("the question does not name the category:\n%s", text)
	}
	r.text("20", stTCatMore)
	wantList(t, r, "Взрослый/5000/20")

	r.press("more", stTCatName)
	r.text("Парковка", stTCatPrice)
	r.text("5", stTCatPlaces)
	r.text("7", stTCatMore)
	r.press("addon", stTCatAddon)
	r.press("ad:1", stTCatAddon)
	r.press("done", stTCatMore)
	r.press("back", stTCatAddon)
	r.press("back", stTCatMore)
	r.press("back", stTCatPlaces)
	r.press("back", stTCatPrice)
	r.text("6", stTCatPlaces)
	r.text("8", stTCatMore)
	wantList(t, r, "Взрослый/5000/20 Парковка/600/8/addon")

	// A category entered after that is a new one, not an add-on.
	r.press("more", stTCatName)
	r.text("Детский", stTCatPrice)
	r.text("30", stTCatPlaces)
	r.text("5", stTCatMore)
	wantList(t, r, "Взрослый/5000/20 Парковка/600/8/addon Детский/3000/5")
}

func TestBack_AfterAStageCorrectsTheSameStage(t *testing.T) {
	r := toTickets(t)
	r.press("mode:multi", stTKind)
	r.press("kind:sequence", stTCatName)
	r.text("Ранний", stTCatPrice)
	r.text("10", stTCatUntil)
	r.text("15", stTCatName) // 15 tickets
	r.press("back", stTCatUntil)
	r.text("25", stTCatName)
	wantList(t, r, "Ранний/1000/0/limit25")

	r.text("Обычный", stTCatPrice)
	r.text("20", stTCatLast)
	r.press("next", stTCatUntil)
	r.press("back", stTCatLast) // nothing was closed: the first stage stays
	wantList(t, r, "Ранний/1000/0/limit25")
	r.press("last", stXDescription)
	r.press("back", stTCatLast)
	wantList(t, r, "Ранний/1000/0/limit25")
	r.press("last", stXDescription)
	wantList(t, r, "Ранний/1000/0/limit25 Обычный/2000/0")
}

func TestBack_AfterAPriceStepCorrectsTheSameStep(t *testing.T) {
	r := toTickets(t)
	r.press("mode:single", stTName)
	r.press("default", stTPrice)
	r.text("10", stTChanges)
	r.press("yes", stTChangeDate)
	r.text("01.12.2026", stTChangePrice)
	r.text("20", stTChangeMore)
	r.press("back", stTChangePrice)
	if text := render(t, r).Text; !strings.Contains(text, "01.12.2026") {
		t.Fatalf("the question does not name the day:\n%s", text)
	}
	r.text("25", stTChangeMore)
	if got := r.d.Tickets.Schedule; len(got) != 1 || got[0] != (DraftPriceStep{From: "2026-12-01", PriceMinor: 2500}) {
		t.Fatalf("schedule = %+v", got)
	}
}

// A draft stored by an older version stands on "how many places" with nothing
// in hand: the answer belongs to the last category, or its name is asked.
func TestTickets_ACategoryWithoutANameIsNotTaken(t *testing.T) {
	r := toTickets(t)
	r.d.Tickets = DraftTickets{Mode: ModeParallel, Categories: []DraftCategory{{Name: "Взрослый", PriceMinor: 5000, Places: 10}}}
	r.d.Step = stTCatPlaces
	r.text("20", stTCatMore)
	wantList(t, r, "Взрослый/5000/20")

	r.d.Tickets.Categories, r.d.Step = nil, stTCatPlaces
	if note := r.text("20", stTCatName); !strings.Contains(note, "нет названия") {
		t.Fatalf("note = %q", note)
	}
	wantList(t, r, "")

	r.d.Tickets, r.d.Step = DraftTickets{Mode: ModeSingle, Categories: []DraftCategory{{Name: "Вход", PriceMinor: 1000}}}, stTChangePrice
	if note := r.text("20", stTChangeDate); !strings.Contains(note, "нет даты") || len(r.d.Tickets.Schedule) != 0 {
		t.Fatalf("note = %q, schedule %+v", note, r.d.Tickets.Schedule)
	}
}

func TestSave_AnUnfilledTicketPartIsNotSent(t *testing.T) {
	for want, tk := range map[string]DraftTickets{
		"нет названия": {Mode: ModeParallel, Categories: []DraftCategory{{Name: "Взрослый", PriceMinor: 5000, Places: 10}, {Places: 20}}},
		"нет даты":     {Mode: ModeSingle, Categories: []DraftCategory{{Name: "Вход", PriceMinor: 5000}}, Schedule: []DraftPriceStep{{PriceMinor: 7000}}},
	} {
		r := toTickets(t)
		r.d.Tickets, r.d.Currency, r.d.Step = tk, "CZK", stSummary
		io := &fakeSave{}
		out := r.w.Save(context.Background(), io, r.ws, r.d, "d1")
		if out.Done || len(io.posts) != 0 || !strings.Contains(out.Reason, want) {
			t.Errorf("%s: save = %+v, posts %d", want, out, len(io.posts))
		}
	}
}

func TestSummary_ACategoryWithoutAPriceIsCalledFree(t *testing.T) {
	for _, tk := range []DraftTickets{
		{Mode: ModeSingle, Categories: []DraftCategory{{Name: "Вход"}}},
		{Mode: ModeParallel, Categories: []DraftCategory{{Name: "Взрослый", PriceMinor: 5000, Places: 10}, {Name: "Дети", Places: 5}}},
	} {
		r := toTickets(t)
		r.d.Tickets, r.d.Currency, r.d.Step = tk, "CZK", stSummary
		if text := render(t, r).Text; !strings.Contains(text, "бесплатно") {
			t.Errorf("the summary does not say it is free:\n%s", text)
		}
	}
}

// ─── a save that stopped half way ─────────────────────────────────────────────

// createdSite answers the save of a new event: what is posted appears on the
// site. lost posts reach the site, but their answer does not come.
type createdSite struct {
	*fakeEdit
	fakeSave
	lost   map[string]bool   // by day
	refs   map[string]string // key -> session
	down   bool              // the site answers no lookup
	looked int
}

func (s *createdSite) LookUpImport(_ context.Context, _ string, _ uuid.UUID, ref string) (ImportLookup, error) {
	s.looked++
	if s.down {
		return ImportLookup{}, errors.New("no answer")
	}
	id := s.refs[ref]
	if id == "" {
		return ImportLookup{}, nil
	}
	return ImportLookup{EventID: s.event.Id.String(), SessionID: id}, nil
}

func (s *createdSite) ImportEventBundle(ctx context.Context, jwt string, org uuid.UUID, req bil24compat.ImportSessionRequest) (ImportResult, error) {
	res, err := s.fakeSave.ImportEventBundle(ctx, jwt, org, req)
	if err != nil {
		return res, err
	}
	res.EventID = s.event.Id.String()
	if req.ActionEvent.ArenaSessionID != "" {
		return res, nil
	}
	at, err := time.ParseInLocation("02.01.2006 15:04", req.ActionEvent.Day+" "+req.ActionEvent.Time, prague)
	if err != nil {
		return res, err
	}
	id, err := uuid.Parse(s.refs[req.ExternalRef])
	if err != nil {
		id = uuid.New()
		s.sessions = append(s.sessions, openapi.SessionItem{Id: id, EventId: s.event.Id, VenueId: uuid.MustParse(req.Venue.ArenaVenueID),
			StartAt: at.UTC(), EndAt: at.Add(2 * time.Hour).UTC(), SalesEndAt: at.UTC(), Status: "scheduled", CapacityTotal: 250, Currency: req.ActionEvent.Currency})
	}
	s.tiers[id] = nil
	for _, c := range req.CategoryList {
		s.tiers[id] = append(s.tiers[id], openapi.TicketTierItem{Id: uuid.New(), SessionId: id, Name: c.CategoryPriceName,
			PriceAmount: int64(c.Price * 100), Currency: req.ActionEvent.Currency, Capacity: i32p(c.Availability)})
	}
	if s.refs == nil {
		s.refs = map[string]string{}
	}
	s.refs[req.ExternalRef] = id.String()
	if s.lost[req.ActionEvent.Day] {
		return ImportResult{}, errors.New("no answer")
	}
	res.SessionID = id.String()
	return res, nil
}

// newEvent is a new event with two dates at 50 on its summary.
func newEvent(t *testing.T) (*wizardRun, *createdSite) {
	t.Helper()
	r, f := loadRun(t)
	f.sessions, f.event.Name, f.event.Description, f.event.PromoterId, f.event.PromoterName = nil, "Концерт", nil, nil, nil
	r.text("Концерт", stEvAge)
	r.press("age:16+", stEvPromoter)
	r.press("prom:org", stEvPoster)
	r.press("skip", stSDate)
	r.text("15.12.2026", stSTime)
	r.press("default", stSCountry)
	r.press("country:cz", stSCity)
	r.press("city:prg", stSVenue)
	r.press("venue:00000000-0000-0000-0000-00000000a000", stSCapacity)
	r.press("keep", stSMore)
	r.press("more", stSDate)
	r.text("16.12.2026", stSTime)
	r.press("default", stSSame)
	r.press("same", stSMore)
	r.press("next", stTMode)
	r.press("mode:single", stTName)
	r.press("default", stTPrice)
	r.text("50", stTChanges)
	r.press("no", stXDescription)
	r.press("skip", stXCurrency)
	r.press("cur:CZK", stXPublish)
	r.press("pub:now", stSummary)
	return r, &createdSite{fakeEdit: f}
}

// halfCreated saves that event with its second date refused.
func halfCreated(t *testing.T) (*wizardRun, *createdSite) {
	t.Helper()
	r, site := newEvent(t)
	site.failDay = map[string]error{"16.12.2026": &APIError{Status: 422, Code: "import.invalid_venue", Message: "boom"}}
	if out := r.w.Save(context.Background(), site, r.ws, r.d, "d1"); out.Done || out.FailedIdx != 1 {
		t.Fatalf("first save = %+v", out)
	}
	site.failDay, site.posts = nil, nil
	return r, site
}

func TestHalfCreated_CorrectionsReachTheWrittenDate(t *testing.T) {
	r, site := halfCreated(t)
	d := r.d
	if d.Mode != ModeEdit || d.Step != stEditMenu || d.Event.EventID != site.event.Id.String() || len(d.Sessions) != 2 {
		t.Fatalf("the draft is not an edit of the created event: mode %s step %s sessions %d", d.Mode, d.Step, len(d.Sessions))
	}
	card := render(t, r)
	for _, want := range []string{"15.12.2026 20:00", "Новая дата 16.12.2026 20:00", "Часть изменений уже на сайте"} {
		if !strings.Contains(card.Text, want) {
			t.Errorf("the card lacks %q:\n%s", want, card.Text)
		}
	}
	r.press("e:name", stEvName)
	r.text("Концерт, новое имя", stEditMenu)
	r.press("e:tickets", stTDate)
	r.press("td:all", stTName)
	r.press("default", stTPrice)
	r.text("70", stTChanges)
	r.press("no", stEditMenu)
	if out := r.w.Save(context.Background(), site, r.ws, d, "d1"); !out.Done {
		t.Fatalf("second save = %+v", out)
	}
	if len(site.patches) != 1 || site.patches[0].Name == nil || *site.patches[0].Name != "Концерт, новое имя" {
		t.Errorf("patches = %+v, want the new name", site.patches)
	}
	if len(site.posts) != 2 {
		t.Fatalf("posts = %d, want both dates", len(site.posts))
	}
	first, second := site.posts[0], site.posts[1]
	assertDateLeftAlone(t, first, site.sessions[0].Id.String())
	if first.CategoryList[0].Price != 70 || first.CategoryList[0].ArenaTierID == "" {
		t.Errorf("the written date = %+v, want 70 in the same category", first.CategoryList)
	}
	if second.ExternalRef != d.Sessions[1].Ref || second.ExternalRef == "" || second.CategoryList[0].Price != 70 {
		t.Errorf("the missing date: ref %s, %+v", second.ExternalRef, second.CategoryList)
	}
}

// The dates that are on the site stay in the draft when dates are changed.
func TestHalfCreated_DatesOnTheSiteStay(t *testing.T) {
	r, site := halfCreated(t)
	if data := buttonsData(render(t, r)); !strings.Contains(data, "e:drop:2") || strings.Contains(data, "e:drop:1") {
		t.Fatalf("buttons = %s: only the missing date may be taken out", data)
	}
	r.press("e:drop:1", stEditMenu)
	dropped := r.d.Sessions[1].Ref
	r.press("e:drop:2", stEditMenu)
	addDateAt(r, "18.12.2026", "18:00")
	if got := changeKeys(r.d); got != "date:2" {
		t.Fatalf("changes = %q", got)
	}
	if out := r.w.Save(context.Background(), site, r.ws, r.d, "d1"); !out.Done || len(site.posts) != 1 || site.posts[0].ExternalRef == dropped {
		t.Fatalf("save = %+v, posts %+v", out, site.posts)
	}
	if len(site.sessions) != 2 {
		t.Fatalf("%d dates on the site, want 2", len(site.sessions))
	}
}
