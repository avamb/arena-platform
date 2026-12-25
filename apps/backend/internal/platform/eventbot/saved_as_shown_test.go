package eventbot

// saved_as_shown_test.go: what a press or a typed answer writes is what the
// screen showed. Every case goes in through the bot's own callback and text
// handlers over a stub Telegram and a stub arena-api.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// shLinkDB answers the person's link and has no other row.
type shLinkDB struct {
	gen.DBTX
	link gen.BotTelegramLinkRow
}

type shLinkRow gen.BotTelegramLinkRow

func (r shLinkRow) Scan(dest ...any) error {
	if _, ok := dest[0].(*int64); !ok || len(dest) != 9 {
		return pgx.ErrNoRows
	}
	*dest[0].(*int64) = r.TelegramUserID
	*dest[1].(*uuid.UUID) = r.UserID
	*dest[3].(*string) = r.Locale
	*dest[5].(**uuid.UUID) = r.CurrentOrgID
	*dest[8].(**time.Time) = r.RevokedAt
	return nil
}

func (d shLinkDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (d shLinkDB) QueryRow(context.Context, string, ...any) pgx.Row { return shLinkRow(d.link) }

// shAPI is the part of arena-api these screens call.
type shAPI struct {
	mu       sync.Mutex
	org      uuid.UUID
	session  openapi.SessionItem
	zone     string // "" = the summary names no zone
	tiers    []openapi.SummaryTierItem
	category openapi.TicketTierItem
	windows  []openapi.TierPriceWindow
	refuse   map[string]string // guest e-mail -> "status code" of the answer
	onIssue  func(email string)
	writes   []string // "METHOD path body"
}

func (a *shAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	path := r.URL.Path
	var body map[string]any
	if r.Method != http.MethodGet {
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		a.writes = append(a.writes, r.Method+" "+path+" "+string(raw))
	}
	switch {
	case path == "/v1/me":
		send(map[string]any{"organization_memberships": []any{map[string]any{"org_id": a.org, "org_name": "Org", "role": membershipRoleOwner}}})
	case strings.HasSuffix(path, "/invitations") && r.Method == http.MethodPost:
		guest, _ := body["guest"].(map[string]any)
		email, _ := guest["email"].(string)
		if a.onIssue != nil {
			a.onIssue(email)
		}
		if answer, ok := a.refuse[email]; ok {
			var status int
			var code string
			_, _ = fmt.Sscan(answer, &status, &code)
			w.WriteHeader(status)
			send(map[string]any{"error": map[string]any{"code": code, "message": "no"}})
			return
		}
		send(map[string]any{"order_id": uuid.New(), "system_id": 7})
	case strings.HasSuffix(path, "/invitations"):
		send(openapi.StaffInvitationOrgListResponse{Items: []openapi.StaffInvitationOrgListItem{}})
	case strings.HasSuffix(path, "/summary"):
		var sum openapi.SessionSummary
		sum.Session.Id, sum.Session.EventName, sum.Session.StartAt = a.session.Id, "Swan Lake", a.session.StartAt
		if a.zone != "" {
			zone := a.zone
			sum.Session.VenueTimezone = &zone
		}
		for _, tier := range a.tiers {
			sum.Tiers = append(sum.Tiers, tier)
		}
		send(sum)
	case strings.HasSuffix(path, "/change-impact"):
		send(openapi.SessionChangeImpact{Kinds: []string{"date"}})
	case strings.HasSuffix(path, "/price-schedule"):
		send(openapi.TierPriceScheduleEnvelope{PriceSchedule: openapi.TierPriceSchedule{Windows: a.windows}})
	case strings.HasSuffix(path, "/tiers"):
		send(openapi.TicketTierListResponse{Tiers: []openapi.TicketTierItem{a.category}})
	case strings.Contains(path, "/tiers/"):
		send(openapi.TicketTierEnvelope{Tier: a.category})
	case strings.HasSuffix(path, "/sessions"):
		send(openapi.SessionListResponse{Sessions: []openapi.SessionItem{a.session}})
	case strings.Contains(path, "/sessions/") && r.Method == http.MethodPatch:
		send(openapi.SessionEnvelope{Session: a.session})
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"no"}}`))
	}
}

func (a *shAPI) set(change func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change()
}

// written returns the writes seen so far and forgets them.
func (a *shAPI) written() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.writes
	a.writes = nil
	return out
}

type shEnv struct {
	b     *Bot
	tg    *feedStub
	api   *shAPI
	from  *models.User
	event uuid.UUID
}

func newShEnv(t *testing.T) *shEnv {
	t.Helper()
	sk := newSkEnv(t)
	kind := "ga"
	quantity := int32(50)
	api := &shAPI{
		org: sk.org, zone: "Europe/Madrid",
		session:  openapi.SessionItem{Id: uuid.New(), Status: "scheduled", StartAt: time.Date(2099, 1, 10, 19, 0, 0, 0, time.UTC)},
		category: openapi.TicketTierItem{Id: uuid.New(), Name: "Standard", PricingMode: "fixed", PriceAmount: 1000, Currency: "EUR", Kind: &kind, Quantity: &quantity},
	}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	sk.apiURL = srv.URL
	b, tg := sk.bot(t)
	b.queries = gen.New(shLinkDB{link: gen.BotTelegramLinkRow{TelegramUserID: 42, UserID: uuid.New(), Locale: "en", CurrentOrgID: &sk.org}})
	b.minter = NewTokenMinter("test-secret", "arena", "arena-api")
	b.sessions = newSessionDialogs(sk.dlg)
	b.wizard = NewWizard(b.texts, nil)
	b.pending = newPendingInvites(time.Minute)
	return &shEnv{b: b, tg: tg, api: api, from: sk.from, event: uuid.New()}
}

func (e *shEnv) invite(data string) { e.b.inviteCallback(context.Background(), 42, 10, e.from, data) }

func (e *shEnv) inviteState(t *testing.T) (inviteDialog, string) {
	t.Helper()
	st, step, found, _ := e.b.loadInvite(context.Background(), 42, e.api.org)
	if !found {
		t.Fatal("no invite dialog")
	}
	return st, step
}

// ─── invitations ──────────────────────────────────────────────────────────────

// Every category of a date can be reached, and a button names its own category
// whichever page is on screen when the press arrives.
func TestInviteTiers_PagesReachEveryCategory(t *testing.T) {
	e := newShEnv(t)
	for i := 0; i < 19; i++ {
		kind := "ga"
		if i == 3 {
			kind = "seated" // is not offered and moves no index
		}
		e.api.tiers = append(e.api.tiers, openapi.SummaryTierItem{Id: uuid.New(), Name: fmt.Sprintf("Cat %d", i), Kind: kind, Places: openapi.SessionPlaceCounts{Available: 5}})
	}
	var want []openapi.SummaryTierItem
	for _, tier := range e.api.tiers {
		if tier.Kind == "ga" {
			want = append(want, tier)
		}
	}
	open := func() {
		e.b.saveInvite(context.Background(), 42, inviteDialog{OrgID: e.api.org, SessionIDs: []uuid.UUID{e.api.session.Id}}, invStepDates)
		e.invite("so:0")
	}
	open()
	seen := map[string]int{} // button -> page
	for page := 1; page <= 3; page++ {
		if page > 1 {
			e.invite(fmt.Sprintf("tp:%d", page))
		}
		_, data := lastCall(t, e.tg)
		for _, d := range data {
			if strings.HasPrefix(d, "iv:to:") {
				seen[d] = page
			}
		}
		if next := fmt.Sprintf("iv:tp:%d", page+1); trContains(data, next) != (page < 3) {
			t.Errorf("page %d buttons: %v", page, data)
		}
	}
	if len(seen) != len(want) {
		t.Fatalf("%d categories have a button, want %d: %v", len(seen), len(want), seen)
	}
	for i, tier := range want {
		for _, shown := range []int{1, 2, 3} { // the page on screen when the press arrives
			open()
			e.invite(fmt.Sprintf("tp:%d", shown))
			e.invite(fmt.Sprintf("to:%d", i))
			st, step := e.inviteState(t)
			if step != invStepQty || st.TierID != tier.Id {
				t.Fatalf("button %d on page %d chose %q at %q, want %q", i, shown, st.TierName, step, tier.Name)
			}
		}
	}
	// "Back" from the quantity returns to the page the person was on.
	open()
	e.invite("tp:3")
	e.invite("to:17")
	e.invite("bk")
	if _, data := lastCall(t, e.tg); !trContains(data, "iv:to:17") {
		t.Errorf("back left the page: %v", data)
	}
}

// ─── the venue's time zone ────────────────────────────────────────────────────

func (e *shEnv) sessionsState(t *testing.T) *sessionDialog {
	t.Helper()
	d, ok, _ := e.b.sessions.get(context.Background(), 42)
	if !ok {
		t.Fatal("no sessions dialog")
	}
	return d
}

func (e *shEnv) putSession(change func(d *sessionDialog)) {
	d := &sessionDialog{OrgID: e.api.org, EventID: e.event, EventName: "Swan Lake", Step: sesStepCard,
		Items: []sesItem{{ID: e.api.session.Id, Start: e.api.session.StartAt, Status: "scheduled", Raw: e.api.session}}}
	if change != nil {
		change(d)
	}
	e.b.sessions.put(context.Background(), 42, d)
}

func TestSessions_NoTimeIsChangedWithoutTheVenueZone(t *testing.T) {
	ctx := context.Background()
	for _, zone := range []string{"", "Nowhere/Land"} {
		e := newShEnv(t)
		e.api.zone = zone
		press := func(data string) { e.b.sessionsCallback(ctx, 42, 10, e.from, data) }
		refused := func(when, retry string) {
			t.Helper()
			text, data := lastCall(t, e.tg)
			if text != e.b.texts.T("en", "bot.ses.no_zone", nil) || !trContains(data, "ses:"+retry) {
				t.Errorf("zone %q, %s: %q %v", zone, when, text, data)
			}
			if w := e.api.written(); len(w) != 0 {
				t.Errorf("zone %q, %s: written %v", zone, when, w)
			}
			if d := e.sessionsState(t); d.Step != sesStepCard {
				t.Errorf("zone %q, %s: step %q", zone, when, d.Step)
			}
		}
		// The questions do not start.
		for _, data := range []string{"mv", "se", "dr"} {
			e.putSession(nil)
			press(data)
			refused(data, data)
		}
		// An answer to a question already on screen is not applied.
		at := func(step, mode string) {
			e.putSession(func(d *sessionDialog) {
				d.Items[0].Tz = zone
				d.Step, d.Mode, d.Date, d.Time, d.Impact = step, mode, "2099-01-12", "20:00", &sesImpact{Kinds: []string{"date"}}
				d.Cal = &Draft{Version: draftSchemaVersion, Step: stSDate, Sessions: []DraftSession{{}}}
			})
		}
		for step, text := range map[string]string{sesStepDate: "12.01.2099", sesStepTime: "20:00"} {
			at(step, sesModeMove)
			e.b.sessionsText(ctx, 42, e.from, text)
			refused("typed "+step, "mv")
		}
		at(sesStepConfirm, sesModeMove)
		press("go")
		refused("go", "mv")
		at(sesStepSalesEnd, "")
		press("se:30")
		refused("se:30", "se")
		at(sesStepSalesEnd, "")
		e.b.sessionsText(ctx, 42, e.from, "20:30")
		refused("typed sales end", "se")
		at(sesStepDoors, "")
		press("dr:30")
		refused("dr:30", "dr")
	}
}

// "Refresh" reads the zone again and starts the question it was asked for.
func TestSessions_RefreshReadsTheZone(t *testing.T) {
	e := newShEnv(t)
	e.api.zone = ""
	e.putSession(nil)
	e.b.sessionsCallback(context.Background(), 42, 10, e.from, "se")
	e.api.set(func() { e.api.zone = "Europe/Madrid" })
	e.b.sessionsCallback(context.Background(), 42, 10, e.from, "se")
	if d := e.sessionsState(t); d.Step != sesStepSalesEnd || d.Items[0].Tz != "Europe/Madrid" {
		t.Fatalf("after refresh: %+v", d)
	}
	e.b.sessionsText(context.Background(), 42, e.from, "20:30") // starts 20:00 in Madrid
	if w := e.api.written(); len(w) != 1 || !strings.Contains(w[0], `"sales_end_at":"2099-01-10T19:30:00Z"`) {
		t.Errorf("written %v", w)
	}
}

// A clock read without a zone is marked as UTC.
func TestSesClock_SaysUTCWithoutAZone(t *testing.T) {
	at := time.Date(2099, 1, 10, 19, 0, 0, 0, time.UTC)
	for tz, want := range map[string]string{"": "19:00 UTC", "Nowhere/Land": "19:00 UTC", "Europe/Madrid": "20:00"} {
		if got := sesClock(at, tz); got != want {
			t.Errorf("sesClock(%q) = %q, want %q", tz, got, want)
		}
	}
}

func (e *shEnv) putCategory(step string, change func(st *categoryDialog)) {
	id := e.api.category.Id
	st := categoryDialog{OrgID: e.api.org, EventID: e.event, SessionID: e.api.session.Id, EventName: "Swan Lake", CardID: &id, Page: 1}
	if change != nil {
		change(&st)
	}
	e.b.saveCategoryState(context.Background(), 42, st, step)
}

// The sale window of a category follows the same rule.
func TestCategoryWindow_NoDateWithoutTheVenueZone(t *testing.T) {
	ctx := context.Background()
	e := newShEnv(t)
	e.api.zone = ""
	tid := e.api.category.Id.String()
	refused := func(when, retry string) {
		t.Helper()
		text, data := lastCall(t, e.tg)
		if text != e.b.texts.T("en", "bot.ses.no_zone", nil) || !trContains(data, "ct:"+retry+":"+tid) {
			t.Errorf("%s: %q %v", when, text, data)
		}
		if w := e.api.written(); len(w) != 0 {
			t.Errorf("%s: written %v", when, w)
		}
	}
	for _, kind := range []string{"ws", "we"} {
		e.putCategory(catStepWindow, nil)
		e.b.categoryCallback(ctx, 42, 10, e.from, kind+":"+tid)
		refused(kind, kind)
	}
	e.putCategory(catStepWEnd, func(st *categoryDialog) {
		st.Cal = &Draft{Version: draftSchemaVersion, Step: stSDate, Sessions: []DraftSession{{}}}
	})
	e.b.categoryCallback(ctx, 42, 10, e.from, "d:2099-01-05")
	refused("a chosen day", "we")
	if _, ok := windowEdge("2099-01-05", "", false); ok {
		t.Error("a window edge was made without a zone")
	}

	// The zone can be read again: the question starts and the day is the venue's.
	e.api.set(func() { e.api.zone = "Europe/Madrid" })
	e.b.categoryCallback(ctx, 42, 10, e.from, "we:"+tid)
	e.b.categoryCallback(ctx, 42, 10, e.from, "d:2099-01-05")
	if w := e.api.written(); len(w) != 1 || !strings.Contains(w[0], `"sale_window_end":"2099-01-05T23:00:00Z"`) {
		t.Errorf("written %v", w)
	}
}

// ─── the price schedule ───────────────────────────────────────────────────────

func TestCategoryPrice_ScheduleIsWrittenOnlyAsShown(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	mid, end := now.Add(48*time.Hour), now.Add(96*time.Hour)
	first := openapi.TierPriceWindow{ValidFrom: now.Add(-48 * time.Hour), ValidTo: &mid, PriceAmount: 1000}
	second := openapi.TierPriceWindow{ValidFrom: mid, ValidTo: &end, PriceAmount: 1500}
	past := now.Add(-time.Hour)
	cases := []struct {
		name          string
		shown, stored []openapi.TierPriceWindow
		write         string // "" = nothing is written
	}{
		{"the same", []openapi.TierPriceWindow{first, second}, []openapi.TierPriceWindow{first, second}, "PUT"},
		{"no schedule", nil, nil, "PATCH"},
		{"another price", []openapi.TierPriceWindow{first, second}, []openapi.TierPriceWindow{first, {ValidFrom: mid, ValidTo: &end, PriceAmount: 1700}}, ""},
		{"a window removed", []openapi.TierPriceWindow{first, second}, []openapi.TierPriceWindow{first}, ""},
		{"a schedule appeared", nil, []openapi.TierPriceWindow{first}, ""},
		{"the schedule is gone", []openapi.TierPriceWindow{first}, nil, ""},
		{"a window moved", []openapi.TierPriceWindow{first}, []openapi.TierPriceWindow{{ValidFrom: first.ValidFrom, ValidTo: &past, PriceAmount: 1000}}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newShEnv(t)
			e.api.windows = c.shown
			e.putCategory(catStepPrice, nil)
			if !e.b.categoryText(ctx, 42, e.from, "20") {
				t.Fatal("the price was not taken")
			}
			save := "ps:" + e.api.category.Id.String()
			if _, data := lastCall(t, e.tg); !trContains(data, "ct:"+save) {
				t.Fatalf("no confirmation: %v", data)
			}
			e.api.set(func() { e.api.windows = c.stored })
			e.b.categoryCallback(ctx, 42, 10, e.from, save)
			w := e.api.written()
			if c.write != "" {
				if len(w) != 1 || !strings.HasPrefix(w[0], c.write+" ") || !strings.Contains(w[0], `"price_amount":2000`) {
					t.Fatalf("written %v, want one %s", w, c.write)
				}
				return
			}
			if len(w) != 0 {
				t.Fatalf("a changed schedule was written over: %v", w)
			}
			text, data := lastCall(t, e.tg)
			if !strings.Contains(text, e.b.texts.T("en", "bot.cat.price_stale", nil)) || !trContains(data, "ct:pr:"+e.api.category.Id.String()) {
				t.Errorf("no word about the change, or not the category's card: %q %v", text, data)
			}
			// The old confirmation is over: its button writes nothing.
			e.b.categoryCallback(ctx, 42, 10, e.from, save)
			if w := e.api.written(); len(w) != 0 {
				t.Errorf("the old confirmation still writes: %v", w)
			}
		})
	}
}

// Two reads of a schedule have one mark only while the same window is in force.
func TestScheduleMark(t *testing.T) {
	from, to := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2099, 2, 1, 0, 0, 0, 0, time.UTC)
	ws := []openapi.TierPriceWindow{{ValidFrom: from, ValidTo: &to, PriceAmount: 1000}, {ValidFrom: to, PriceAmount: 2000}}
	same := []openapi.TierPriceWindow{{Id: uuid.New(), ValidFrom: from.In(time.FixedZone("x", 3600)), ValidTo: &to, PriceAmount: 1000}, {ValidFrom: to, PriceAmount: 2000}}
	if scheduleMark(ws, from) != scheduleMark(same, from.Add(time.Hour)) {
		t.Error("one schedule has two marks")
	}
	if scheduleMark(ws, from) == scheduleMark(ws, to) {
		t.Error("another window in force must change the mark")
	}
}
