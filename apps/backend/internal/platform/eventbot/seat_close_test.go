package eventbot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
)

func TestSeatClose_ParseNumbers(t *testing.T) {
	t.Parallel()
	ok := []struct {
		in   string
		want []int
	}{
		{"12", []int{12}},
		{"5-8", []int{5, 6, 7, 8}},
		{"1, 3, 9-11", []int{1, 3, 9, 10, 11}},
		{"8-5", []int{5, 6, 7, 8}},            // a range written backwards
		{"3,3, 2-4", []int{2, 3, 4}},          // duplicates go
		{" 5 - 7 ", []int{5, 6, 7}},           // spaces around the dash
		{"5–6; 9—9", []int{5, 6, 9}},          // en and em dashes, a semicolon
		{"1 2  4", []int{1, 2, 4}},            // spaces only
		{"99999", []int{skMaxSeatNumber}},     // the highest number
		{"1-500", seq(1, skMaxPick)},          // exactly the limit
		{"0007", []int{7}},                    // leading zeros
		{"7,", []int{7}},                      // a trailing comma
		{"2-2", []int{2}},                     // a range of one
		{"10, 1", []int{1, 10}},               // sorted
		{"3-4,4-5", []int{3, 4, 5}},           // overlapping ranges
		{"1-250, 251-500", seq(1, skMaxPick)}, // the limit across items
	}
	for _, c := range ok {
		got, err := skParseNumbers(c.in)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("skParseNumbers(%q) = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
	bad := []struct {
		in   string
		want error
	}{
		{"", errSkEmpty},
		{"  , ;", errSkEmpty},
		{"abc", errSkBad},
		{"12A", errSkBad},
		{"0", errSkBad},
		{"100000", errSkBad},
		{"1-", errSkBad},
		{"-3", errSkBad},
		{"1-2-3", errSkBad},
		{"5.5", errSkBad},
		{"1-501", errSkTooMany},
		{"1-300, 400-700", errSkTooMany},
		{"1-99999", errSkTooMany},
	}
	for _, c := range bad {
		got, err := skParseNumbers(c.in)
		if !errors.Is(err, c.want) {
			t.Errorf("skParseNumbers(%q) = %v, %v; want error %v", c.in, got, err, c.want)
		}
	}
}

func seq(a, z int) []int {
	out := make([]int, 0, z-a+1)
	for n := a; n <= z; n++ {
		out = append(out, n)
	}
	return out
}

func TestSeatClose_Ranges(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   []int
		want string
	}{
		{nil, ""},
		{[]int{7}, "7"},
		{[]int{3, 4, 5, 12}, "3–5, 12"},
		{[]int{12, 5, 4, 3}, "3–5, 12"},
		{[]int{1, 1, 2}, "1–2"},
		{[]int{1, 3, 5}, "1, 3, 5"},
		{[]int{1, 2, 4, 5, 7}, "1–2, 4–5, 7"},
	}
	for _, c := range cases {
		if got := skRanges(c.in); got != c.want {
			t.Errorf("skRanges(%v) = %q; want %q", c.in, got, c.want)
		}
	}
	if got := skSeatList([]string{"12", "3", "4", "12B", "12A", "5"}); got != "3–5, 12, 12A, 12B" {
		t.Errorf("skSeatList = %q", got)
	}
}

func TestSeatClose_NaturalLess(t *testing.T) {
	t.Parallel()
	in := []string{"10", "2", "Row 10", "1", "Row 9", "", "02", "a", "B"}
	want := []string{"", "1", "2", "02", "10", "a", "B", "Row 9", "Row 10"}
	got := append([]string(nil), in...)
	sortStrings(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("natural order = %q; want %q", got, want)
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && naturalLess(s[j], s[j-1]); j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func adminSeat(sec, row, num, status string) openapi.AdminSeatRow {
	return openapi.AdminSeatRow{
		Id: uuid.New(), Kind: "seat", SectorName: sec, RowName: row, SeatNumber: num,
		SeatKey: sec + "|" + row + "|" + num, Status: openapi.AdminSeatRowStatus(status),
	}
}

func TestSeatClose_Group(t *testing.T) {
	t.Parallel()
	ga := adminSeat("Танцпол", "", "1", "available")
	ga.Kind = "ga_unit"
	seats := []openapi.AdminSeatRow{
		adminSeat("Партер", "10", "2", "available"),
		adminSeat("Партер", "2", "10", "unavailable"),
		adminSeat("Партер", "2", "2", "sold"),
		adminSeat("Партер", "2", "1", "held"),
		adminSeat("Балкон", "1", "1", "available"),
		ga,
	}
	secs := skGroup(seats)
	if len(secs) != 2 || secs[0].Name != "Балкон" || secs[1].Name != "Партер" {
		t.Fatalf("sections = %+v", secs)
	}
	p := secs[1]
	if len(p.Rows) != 2 || p.Rows[0].Name != "2" || p.Rows[1].Name != "10" {
		t.Fatalf("rows of Партер = %+v", p.Rows)
	}
	var nums []string
	for _, s := range p.Rows[0].Seats {
		nums = append(nums, s.SeatNumber)
	}
	if !reflect.DeepEqual(nums, []string{"1", "2", "10"}) {
		t.Errorf("seats of row 2 = %v", nums)
	}
	if c := p.Rows[0].skCounts; c != (skCounts{Free: 0, Closed: 1, Taken: 2}) {
		t.Errorf("row 2 counts = %+v", c)
	}
	if c := p.skCounts; c != (skCounts{Free: 1, Closed: 1, Taken: 2}) {
		t.Errorf("Партер counts = %+v", c)
	}
	tot := skTotals(secs)
	if tot != (skCounts{Free: 2, Closed: 1, Taken: 2}) || tot.total() != 5 {
		t.Errorf("totals = %+v (standing places must not count)", tot)
	}
	if got := p.Rows[0].closedNumbers(); !reflect.DeepEqual(got, []string{"10"}) {
		t.Errorf("closed numbers = %v", got)
	}
	if len(skGroup(nil)) != 0 || len(skGroup([]openapi.AdminSeatRow{ga})) != 0 {
		t.Errorf("a hall of standing places only has no sections")
	}
}

func TestSeatClose_Plan(t *testing.T) {
	t.Parallel()
	ga := adminSeat("S", "5", "4", "available")
	ga.Kind = "ga_unit"
	row := []openapi.AdminSeatRow{
		adminSeat("S", "5", "1", "available"),
		adminSeat("S", "5", "2", "available"),
		adminSeat("S", "5", "3", "unavailable"),
		adminSeat("S", "5", "5", "held"),
		adminSeat("S", "5", "6", "sold"),
		adminSeat("S", "5", "7A", "available"),
		ga,
	}
	// The whole row: close takes every available seat, the 7A one too.
	p := skMakePlan(row, skActClose, nil)
	if !reflect.DeepEqual(p.Keys, []string{"S|5|1", "S|5|2", "S|5|7A"}) || p.Already != 1 || p.Taken != 2 || len(p.Missing) != 0 {
		t.Errorf("close whole row = %+v", p)
	}
	p = skMakePlan(row, skActOpen, nil)
	if !reflect.DeepEqual(p.Keys, []string{"S|5|3"}) || p.Already != 3 || p.Taken != 2 {
		t.Errorf("open whole row = %+v", p)
	}
	// Typed numbers: 4 is a standing place and 9 does not exist.
	p = skMakePlan(row, skActClose, []int{2, 3, 4, 5, 6, 9})
	if !reflect.DeepEqual(p.Keys, []string{"S|5|2"}) || p.Already != 1 || p.Taken != 2 || !reflect.DeepEqual(p.Missing, []int{4, 9}) {
		t.Errorf("close picked = %+v", p)
	}
	p = skMakePlan(row, skActOpen, []int{3})
	if !reflect.DeepEqual(p.Keys, []string{"S|5|3"}) || p.Already != 0 || p.Taken != 0 {
		t.Errorf("open picked = %+v", p)
	}
	// Nothing to do: held and sold are never in the changes.
	p = skMakePlan(row, skActClose, []int{5, 6})
	if len(p.Keys) != 0 || p.Taken != 2 {
		t.Errorf("close taken = %+v", p)
	}
	if p := skMakePlan(row, skActClose, []int{}); len(p.Keys) != 0 {
		t.Errorf("an empty pick is not the whole row: %+v", p)
	}

	req := skBatchRequest(skActClose, []string{"a", "b"})
	if req.Kind != "close" || len(req.Changes) != 2 || *req.Changes[0].Status != "unavailable" || req.Changes[1].SeatKey != "b" || req.Changes[0].TierId != nil {
		t.Errorf("close batch = %+v", req)
	}
	req = skBatchRequest(skActOpen, []string{"a"})
	if req.Kind != "open" || *req.Changes[0].Status != "available" || req.NewTiers != nil {
		t.Errorf("open batch = %+v", req)
	}
}

func TestSeatClose_DialogPlans(t *testing.T) {
	t.Parallel()
	row := skRow{Seats: []openapi.AdminSeatRow{
		adminSeat("S", "1", "1", "available"), adminSeat("S", "1", "2", "unavailable"),
	}}
	st := seatCloseDialog{Whole: true, Act: skActOpen}
	plans := st.skPlans(row)
	if len(plans) != 1 || len(plans[skActOpen].Keys) != 1 {
		t.Errorf("whole open = %+v", plans)
	}
	st = seatCloseDialog{Pick: []int{1, 2}}
	plans = st.skPlans(row)
	if len(plans) != 2 || len(plans[skActClose].Keys) != 1 || len(plans[skActOpen].Keys) != 1 {
		t.Errorf("picked = %+v", plans)
	}
}

func TestSeatClose_CallbackDataFits(t *testing.T) {
	t.Parallel()
	data := []string{
		"sk:rv:" + uuid.New().String(), "sk:rq:" + uuid.New().String(), "sk:e:" + uuid.New().String(), "sk:d:" + uuid.New().String(), "sk:r:" + strconv.Itoa(99999), "sk:p:" + strconv.Itoa(99999),
		"sk:s:" + strconv.Itoa(99999), "sk:go:" + skActClose, "sk:go:" + skActOpen, "sk:w:" + skActClose,
		"sk:w:" + skActOpen, "sk:n", "sk:rw", "sk:st", "sk:cl", "sk:op", "sk:sec", "sk:back", "sk:home", "ses:sk",
	}
	for _, d := range data {
		if len(d) > 64 {
			t.Errorf("callback %q is %d bytes, over 64", d, len(d))
		}
	}
	kb := skKeyboard([][]Button{{{Label: "x", Data: "rv:" + uuid.New().String()}}})
	if cd := kb.InlineKeyboard[0][0].CallbackData; !strings.HasPrefix(cd, "sk:rv:") || len(cd) > 64 {
		t.Errorf("keyboard callback = %q", cd)
	}
	for _, d := range data[:len(data)-1] {
		if !dialogOwners[seatCloseDialogKind].owns(d) {
			t.Errorf("press %q does not belong to the seat close dialog", d)
		}
	}
	if dialogOwners[seatCloseDialogKind].owns("sl:go") || dialogTexts[seatCloseDialogKind] == nil {
		t.Errorf("seat close dialog routing is wrong")
	}
}

func TestSeatClose_Rights(t *testing.T) {
	t.Parallel()
	cases := []struct {
		id   *Identity
		want bool
	}{
		{&Identity{Current: &Membership{Role: membershipRoleOwner}}, true},
		{&Identity{Current: &Membership{Role: membershipRoleManager}}, true},
		{&Identity{Current: &Membership{Role: "agent"}}, false},
		{&Identity{Current: &Membership{Role: "agent"}, Superadmin: true}, true},
		{&Identity{}, false},
		{nil, false},
	}
	for i, c := range cases {
		if got := canSeatLayout(c.id); got != c.want {
			t.Errorf("case %d: canSeatLayout = %v; want %v", i, got, c.want)
		}
	}
}

func TestSeatClose_KeysInEveryCatalog(t *testing.T) {
	t.Parallel()
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatalf("i18n.NewBundle: %v", err)
	}
	texts := NewTexts(bundle)
	inMessages := map[string]bool{}
	for _, k := range MessageKeys {
		inMessages[k] = true
	}
	seen := map[string]bool{}
	for _, k := range seatCloseKeys {
		if !strings.HasPrefix(k, "bot.sk.") || seen[k] || !inMessages[k] {
			t.Errorf("key %q: wrong prefix, repeated or not in MessageKeys", k)
		}
		seen[k] = true
		for _, loc := range []string{"en", "ru", "es", "uk"} {
			if got := texts.T(loc, k, map[string]any{}); got == k || got == "" {
				t.Errorf("%s: %q has no text", loc, k)
			}
		}
	}
	if texts.T("ru", "bot.sk.btn", nil) == texts.T("en", "bot.sk.btn", nil) {
		t.Errorf("ru should differ from en for bot.sk.btn")
	}
}

// Every bot.sk.* key names the same {{...}} placeholders in en, ru, es and uk:
// a placeholder lost in one language prints "<no value>" there.
func TestSeatClose_PlaceholdersMatchAcrossCatalogs(t *testing.T) {
	t.Parallel()
	ph := regexp.MustCompile(`\{\{[^}]*\}\}`)
	sets := map[string]map[string]string{}
	for _, loc := range []string{"en", "ru", "es", "uk"} {
		raw, err := os.ReadFile("../i18n/locales/" + loc + ".toml")
		if err != nil {
			t.Fatal(err)
		}
		var cat map[string]map[string]any
		if err := toml.Unmarshal(raw, &cat); err != nil {
			t.Fatalf("%s: %v", loc, err)
		}
		sets[loc] = map[string]string{}
		for _, k := range seatCloseKeys {
			msg, ok := cat[k]
			if !ok {
				t.Errorf("%s: no %s", loc, k)
				continue
			}
			// Every plural form (one, few, many, other) names the same ones.
			var found []string
			for _, v := range msg {
				text, _ := v.(string)
				found = append(found, ph.FindAllString(text, -1)...)
			}
			if _, ok := msg["other"]; !ok {
				t.Errorf("%s: %s has no other form", loc, k)
			}
			seen := map[string]bool{}
			var uniq []string
			for _, p := range found {
				if !seen[p] {
					seen[p] = true
					uniq = append(uniq, p)
				}
			}
			sort.Strings(uniq)
			sets[loc][k] = strings.Join(uniq, " ")
		}
	}
	for _, k := range seatCloseKeys {
		for _, loc := range []string{"ru", "es", "uk"} {
			if sets[loc][k] != sets["en"][k] {
				t.Errorf("%s: %s has %q, en has %q", k, loc, sets[loc][k], sets["en"][k])
			}
		}
	}
}

// ─── the dialog with a stub Telegram and a stub arena-api ─────────────────────

// skStub is the part of arena-api the "Closed seats" screens call: the seats
// of the date, the newest batch, applying a batch and undoing one.
type skStub struct {
	mu       sync.Mutex
	seats    []openapi.AdminSeatRow
	last     *openapi.SeatBatchSummary
	requests int
	applied  []openapi.SeatBatchRequest
	reverted []string
	batchID  uuid.UUID
	// The event's dates for the way in from the event card: the summary and
	// the session list say the same.
	eventName string
	dates     []openapi.EventSummarySession
	// gaPlan are dates with a plan of zones sold as general admission: the
	// summary says has_seating_plan, the session is not seated.
	gaPlan map[uuid.UUID]bool
}

func (s *skStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/events/") && strings.HasSuffix(r.URL.Path, "/summary"):
		var sum openapi.EventSummary
		sum.Event.Name = s.eventName
		sum.Sessions = s.dates
		_ = json.NewEncoder(w).Encode(sum)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sessions"):
		var list openapi.SessionListResponse
		for _, d := range s.dates {
			it := openapi.SessionItem{Id: d.Id, StartAt: d.StartAt, Status: openapi.SessionItemStatus(d.Status), AdmissionMode: "general_admission"}
			if d.HasSeatingPlan {
				plan := uuid.New()
				it.SeatingPlanVersionId, it.AdmissionMode = &plan, "reserved_seating"
				if s.gaPlan[d.Id] {
					it.AdmissionMode = "general_admission"
				}
			}
			list.Sessions = append(list.Sessions, it)
		}
		_ = json.NewEncoder(w).Encode(list)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/seats/admin"):
		_ = json.NewEncoder(w).Encode(openapi.AdminSeatsResponse{Seats: s.seats, SeatStatusVersion: 1})
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/seat-batches"):
		list := openapi.SeatBatchList{Items: []openapi.SeatBatchSummary{}}
		if s.last != nil {
			list.Items = append(list.Items, *s.last)
			list.Total = 1
		}
		_ = json.NewEncoder(w).Encode(list)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/revert"):
		parts := strings.Split(r.URL.Path, "/")
		s.reverted = append(s.reverted, parts[len(parts)-2])
		_ = json.NewEncoder(w).Encode(openapi.SeatBatch{Id: uuid.New(), Kind: "revert", Changes: []openapi.SeatBatchChange{{SeatKey: "x"}}, Skipped: []openapi.SeatBatchSkipped{}})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/seat-batches"):
		var req openapi.SeatBatchRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.applied = append(s.applied, req)
		out := openapi.SeatBatch{Id: s.batchID, Kind: req.Kind, Skipped: []openapi.SeatBatchSkipped{}}
		for _, c := range req.Changes {
			out.Changes = append(out.Changes, openapi.SeatBatchChange{SeatKey: c.SeatKey})
		}
		_ = json.NewEncoder(w).Encode(out)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"no"}}`))
	}
}

func (s *skStub) setSeats(seats ...openapi.AdminSeatRow) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seats = seats
}

func (s *skStub) appliedKeys() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][]string
	for _, req := range s.applied {
		var keys []string
		for _, c := range req.Changes {
			keys = append(keys, c.SeatKey)
		}
		out = append(out, keys)
	}
	return out
}

func (s *skStub) counts() (requests, applied, reverted int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests, len(s.applied), len(s.reverted)
}

// skEnv is one run of the dialog: a bot over a stub API and a stub Telegram.
// A second bot over the same dialog store is the same person after a restart
// of the bot process.
type skEnv struct {
	api    *skStub
	apiURL string
	dlg    DialogStore
	org    uuid.UUID
	id     *Identity
	from   *models.User
}

func newSkEnv(t *testing.T) *skEnv {
	t.Helper()
	api := &skStub{batchID: uuid.New()}
	api.setSeats(
		adminSeat("A", "1", "1", "available"),
		adminSeat("A", "1", "2", "available"),
		adminSeat("A", "1", "3", "sold"),
	)
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	org := uuid.New()
	return &skEnv{
		api: api, apiURL: srv.URL, dlg: newMemDialogStore(&testClock{t: time.Now()}), org: org,
		id:   &Identity{Link: gen.BotTelegramLinkRow{TelegramUserID: 42, Locale: "en"}, Current: &Membership{OrgID: org, Role: membershipRoleOwner}},
		from: &models.User{ID: 42},
	}
}

// bot is a new bot process: its own Telegram stub and feed, the shared store.
func (e *skEnv) bot(t *testing.T) (*Bot, *feedStub) {
	t.Helper()
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatal(err)
	}
	stub := &feedStub{}
	tgSrv := httptest.NewServer(http.HandlerFunc(stub.serve))
	t.Cleanup(tgSrv.Close)
	tg, err := tgbot.New("123:test", tgbot.WithServerURL(tgSrv.URL), tgbot.WithSkipGetMe())
	if err != nil {
		t.Fatal(err)
	}
	feed := newFeedMemory()
	feed.boot -= 10
	return &Bot{
		tg: tg, texts: NewTexts(bundle), arena: NewArenaClient(e.apiURL, "", nil), feed: feed,
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)), dialogs: e.dlg,
	}, stub
}

// start opens the dialog's state on the date as the date's card does.
func (e *skEnv) start(t *testing.T, b *Bot) {
	t.Helper()
	b.saveSeatCloseState(context.Background(), 42, seatCloseDialog{OrgID: e.org, EventID: uuid.New(), SessionID: uuid.New(), EventName: "Swan Lake"}, skStepStart)
}

// state is the stored dialog.
func (e *skEnv) state(t *testing.T) (seatCloseDialog, string) {
	t.Helper()
	var st seatCloseDialog
	step, found, _, err := e.dlg.Load(context.Background(), 42, seatCloseDialogKind, &st)
	if err != nil || !found {
		t.Fatalf("no dialog: found=%v err=%v", found, err)
	}
	return st, step
}

func (e *skEnv) press(b *Bot, msgID int, data string) {
	b.seatClosePress(context.Background(), 42, msgID, e.from, e.id, "jwt", data)
}

// toConfirm walks from the start screen to the confirmation of closing the
// whole row and returns the confirmation's message id.
func (e *skEnv) toConfirm(t *testing.T, b *Bot) int {
	t.Helper()
	e.start(t, b)
	e.press(b, 10, "st")
	for _, data := range []string{"cl", "r:0", "w:" + skActClose} {
		st, _ := e.state(t)
		if st.MsgID == 0 {
			t.Fatalf("no message id stored before %q", data)
		}
		e.press(b, st.MsgID, data)
	}
	st, step := e.state(t)
	if step != skStepConfirm || st.KeysC == "" || st.MsgID == 0 {
		t.Fatalf("not at the confirmation: step=%q state=%+v", step, st)
	}
	return st.MsgID
}

// An agent may not close seats: a press and a typed answer are refused and
// arena-api is never called.
func TestSeatCloseDialog_AgentIsRefused(t *testing.T) {
	e := newSkEnv(t)
	b, tg := e.bot(t)
	e.start(t, b)
	e.id.Current.Role = "agent"
	for _, data := range []string{"st", "w:" + skActClose, "go:" + skActClose, "rv:" + uuid.NewString()} {
		e.press(b, 10, data)
		text, _ := lastCall(t, tg)
		if text != b.texts.T("en", "bot.ec.no_rights", nil) {
			t.Errorf("%s: text = %q", data, text)
		}
	}
	st, _ := e.state(t)
	if b.seatCloseTyped(context.Background(), 42, e.from, e.id, "jwt", st, "1-2") {
		t.Error("an agent's typed numbers were taken")
	}
	if _, found, _, _ := e.dlg.Load(context.Background(), 42, seatCloseDialogKind, nil); found {
		t.Error("the dialog stays after an agent's typed answer")
	}
	if n, _, _ := e.api.counts(); n != 0 {
		t.Errorf("%d calls to arena-api for an agent", n)
	}
}

// A button of an older screen changes nothing and says so; the live
// confirmation still works.
func TestSeatCloseDialog_StaleButtonChangesNothing(t *testing.T) {
	e := newSkEnv(t)
	b, tg := e.bot(t)
	live := e.toConfirm(t, b)
	before, step := e.state(t)
	e.press(b, live-1, "go:"+skActClose)
	text, data := lastCall(t, tg)
	if text != b.texts.T("en", "bot.sk.stale_button", nil) || !trContains(data, "sk:st") {
		t.Errorf("stale press answer = %q %v", text, data)
	}
	if _, applied, _ := e.api.counts(); applied != 0 {
		t.Errorf("an old button applied %d batches", applied)
	}
	after, stepAfter := e.state(t)
	if !reflect.DeepEqual(before, after) || step != stepAfter {
		t.Errorf("an old button changed the dialog: %+v -> %+v", before, after)
	}
	// "To closed seats" on the old message is the way out and is taken.
	e.press(b, live-1, "st")
	if _, s := e.state(t); s != skStepStart {
		t.Errorf("the way out left step %q", s)
	}
}

// The same NUMBER of seats but another set: nothing is written, the new
// confirmation is shown, and its press writes the new set.
func TestSeatCloseDialog_ChangedSetOfSameCountIsNotApplied(t *testing.T) {
	e := newSkEnv(t)
	b, tg := e.bot(t)
	live := e.toConfirm(t, b)
	e.api.setSeats(
		adminSeat("A", "1", "1", "unavailable"),
		adminSeat("A", "1", "2", "available"),
		adminSeat("A", "1", "3", "available"),
	)
	e.press(b, live, "go:"+skActClose)
	if _, applied, _ := e.api.counts(); applied != 0 {
		t.Fatalf("a changed set was applied")
	}
	text, _ := lastCall(t, tg)
	if !strings.Contains(text, b.texts.T("en", "bot.sk.stale", nil)) {
		t.Errorf("no stale note: %q", text)
	}
	st, step := e.state(t)
	if step != skStepConfirm {
		t.Fatalf("step = %q", step)
	}
	e.press(b, st.MsgID, "go:"+skActClose)
	if got := e.api.appliedKeys(); len(got) != 1 || !reflect.DeepEqual(got[0], []string{"A|1|2", "A|1|3"}) {
		t.Errorf("applied = %v", got)
	}
}

// A second "go" writes nothing: neither from the confirmation's message (an
// old button now) nor as a hand-made press on the result.
func TestSeatCloseDialog_SecondGoWritesNothing(t *testing.T) {
	e := newSkEnv(t)
	b, _ := e.bot(t)
	live := e.toConfirm(t, b)
	e.press(b, live, "go:"+skActClose)
	if got := e.api.appliedKeys(); len(got) != 1 || !reflect.DeepEqual(got[0], []string{"A|1|1", "A|1|2"}) {
		t.Fatalf("applied = %v", got)
	}
	st, step := e.state(t)
	if step != skStepDone || st.Batch != e.api.batchID.String() {
		t.Fatalf("after go: step=%q state=%+v", step, st)
	}
	e.press(b, live, "go:"+skActClose)
	if _, applied, _ := e.api.counts(); applied != 1 {
		t.Errorf("%d batches after go on the old confirmation", applied)
	}
	// The result's own "Undo" works at once, without a question.
	e.press(b, st.MsgID, "rv:"+st.Batch)
	if _, _, reverted := e.api.counts(); reverted != 1 {
		t.Errorf("the result's undo made %d reverts", reverted)
	}
	// A hand-made go on the live screen after that is not a confirmation.
	st, _ = e.state(t)
	e.press(b, st.MsgID, "go:"+skActClose)
	if _, applied, _ := e.api.counts(); applied != 1 {
		t.Errorf("%d batches after a repeated go", applied)
	}
}

// The dialog lives in the DialogStore: a new bot process takes the press of
// the confirmation shown by the old one.
func TestSeatCloseDialog_SurvivesARestart(t *testing.T) {
	e := newSkEnv(t)
	old, _ := e.bot(t)
	live := e.toConfirm(t, old)
	fresh, _ := e.bot(t)
	e.press(fresh, live, "go:"+skActClose)
	if got := e.api.appliedKeys(); len(got) != 1 || len(got[0]) != 2 {
		t.Errorf("applied after a restart = %v", got)
	}
	if _, step := e.state(t); step != skStepDone {
		t.Errorf("step = %q", step)
	}
}

// "Undo last" on the start screen asks first, tells what the undo does and
// that the change may not be the bot's; only the answer's button undoes it.
func TestSeatCloseDialog_UndoLastAsksFirst(t *testing.T) {
	e := newSkEnv(t)
	b, tg := e.bot(t)
	batch := uuid.New()
	e.api.last = &openapi.SeatBatchSummary{Id: batch, Kind: "open", ChangedCount: 4, AppliedAt: time.Now()}
	e.start(t, b)
	e.press(b, 10, "st")
	_, data := lastCall(t, tg)
	if !trContains(data, "sk:rq:"+batch.String()) || trContains(data, "sk:rv:"+batch.String()) {
		t.Fatalf("start buttons = %v", data)
	}
	st, _ := e.state(t)
	// A hand-made undo from the start screen is refused.
	e.press(b, st.MsgID, "rv:"+batch.String())
	if _, _, reverted := e.api.counts(); reverted != 0 {
		t.Fatalf("undone without the question")
	}
	st, _ = e.state(t)
	e.press(b, st.MsgID, "rq:"+batch.String())
	text, data := lastCall(t, tg)
	want := b.texts.T("en", "bot.sk.undo_ask_open", map[string]any{"When": "x", "Count": 4})
	if !strings.Contains(text, want[strings.Index(want, "It opened"):]) || !strings.Contains(text, b.texts.T("en", "bot.sk.undo_ask_note", nil)) {
		t.Errorf("question = %q", text)
	}
	if !trContains(data, "sk:rv:"+batch.String()) {
		t.Errorf("question buttons = %v", data)
	}
	if _, _, reverted := e.api.counts(); reverted != 0 {
		t.Fatalf("the question undid the batch")
	}
	st, step := e.state(t)
	if step != skStepUndo {
		t.Fatalf("step = %q", step)
	}
	e.press(b, st.MsgID, "rv:"+batch.String())
	e.api.mu.Lock()
	got := append([]string(nil), e.api.reverted...)
	e.api.mu.Unlock()
	if len(got) != 1 || got[0] != batch.String() {
		t.Errorf("reverted = %v", got)
	}
	// A close batch says the seats open again.
	if s := b.texts.T("en", "bot.sk.undo_ask_close", map[string]any{"When": "x", "Count": 1}); !strings.Contains(s, "open again") {
		t.Errorf("undo_ask_close = %q", s)
	}
}

// The typed seat numbers are read on the confirmation of both actions.
func TestSeatCloseDialog_TypedNumbers(t *testing.T) {
	e := newSkEnv(t)
	b, _ := e.bot(t)
	e.start(t, b)
	e.press(b, 10, "st")
	for _, data := range []string{"cl", "r:0", "n"} {
		st, _ := e.state(t)
		e.press(b, st.MsgID, data)
	}
	st, step := e.state(t)
	if step != skStepPick {
		t.Fatalf("step = %q", step)
	}
	if !b.seatCloseTyped(context.Background(), 42, e.from, e.id, "jwt", st, "2") {
		t.Fatal("typed numbers not taken")
	}
	st, step = e.state(t)
	if step != skStepConfirm || st.KeysC != skKeysHash([]string{"A|1|2"}) || st.KeysO != "" {
		t.Errorf("after typing: step=%q state=%+v", step, st)
	}
}

func TestSeatClose_KeysHash(t *testing.T) {
	t.Parallel()
	if skKeysHash(nil) != "" || skKeysHash([]string{"a", "b"}) != skKeysHash([]string{"b", "a"}) {
		t.Error("the order of the keys must not matter")
	}
	if skKeysHash([]string{"a", "b"}) == skKeysHash([]string{"a", "c"}) || skKeysHash([]string{"ab"}) == skKeysHash([]string{"a", "b"}) {
		t.Error("another set must give another name")
	}
}

// typed walks to the seat numbers question of row 0 and types text; it
// returns the confirmation's text and buttons.
func (e *skEnv) typed(t *testing.T, b *Bot, tg *feedStub, text string) (string, []string) {
	t.Helper()
	e.start(t, b)
	e.press(b, 10, "st")
	for _, data := range []string{"cl", "r:0", "n"} {
		st, _ := e.state(t)
		e.press(b, st.MsgID, data)
	}
	st, _ := e.state(t)
	if !b.seatCloseTyped(context.Background(), 42, e.from, e.id, "jwt", st, text) {
		t.Fatal("typed numbers not taken")
	}
	if _, step := e.state(t); step != skStepConfirm {
		t.Fatalf("step = %q", step)
	}
	return lastCall(t, tg)
}

// skSentence is the start of a text with placeholders, enough to find it.
func skSentence(b *Bot, key string) string {
	s := b.texts.T("en", key, map[string]any{"Count": 1})
	if len(s) > 12 {
		s = s[:12]
	}
	return s
}

// Typed numbers of a row where every seat is free: only "Close", no word of an
// open and no warning about seats closed in another way.
func TestSeatCloseDialog_ConfirmAllFreeOffersOnlyClose(t *testing.T) {
	e := newSkEnv(t)
	e.api.setSeats(adminSeat("A", "1", "1", "available"), adminSeat("A", "1", "2", "available"), adminSeat("A", "1", "3", "available"))
	b, tg := e.bot(t)
	text, data := e.typed(t, b, tg, "1-3")
	if !trContains(data, "sk:go:"+skActClose) || trContains(data, "sk:go:"+skActOpen) {
		t.Errorf("buttons = %v", data)
	}
	if !strings.Contains(text, b.texts.T("en", "bot.sk.will_close", map[string]any{"Count": 3})) ||
		strings.Contains(text, skSentence(b, "bot.sk.will_open")) || strings.Contains(text, "⚠️") {
		t.Errorf("text = %q", text)
	}
	if !strings.Contains(text, "now free 3 of 3, closed 0, sold or held 0") || !strings.Contains(text, b.texts.T("en", "bot.sk.confirm_footer", nil)) {
		t.Errorf("summary or footer missing: %q", text)
	}
}

// Typed numbers of closed seats only: only "Open", with the warning.
func TestSeatCloseDialog_ConfirmAllClosedOffersOnlyOpen(t *testing.T) {
	e := newSkEnv(t)
	e.api.setSeats(adminSeat("A", "1", "1", "unavailable"), adminSeat("A", "1", "2", "unavailable"), adminSeat("A", "1", "3", "sold"))
	b, tg := e.bot(t)
	text, data := e.typed(t, b, tg, "1-3")
	if trContains(data, "sk:go:"+skActClose) || !trContains(data, "sk:go:"+skActOpen) {
		t.Errorf("buttons = %v", data)
	}
	if strings.Contains(text, skSentence(b, "bot.sk.will_close")) ||
		!strings.Contains(text, b.texts.T("en", "bot.sk.will_open", map[string]any{"Count": 2})) ||
		!strings.Contains(text, b.texts.T("en", "bot.sk.open_warn_pick", nil)) {
		t.Errorf("text = %q", text)
	}
	if !strings.Contains(text, "now free 0 of 3, closed 2, sold or held 1") {
		t.Errorf("summary = %q", text)
	}
}

// A mix: both buttons, each sentence with its own count, one summary.
func TestSeatCloseDialog_ConfirmMixOffersBoth(t *testing.T) {
	e := newSkEnv(t)
	e.api.setSeats(adminSeat("A", "1", "1", "available"), adminSeat("A", "1", "2", "unavailable"), adminSeat("A", "1", "3", "unavailable"))
	b, tg := e.bot(t)
	text, data := e.typed(t, b, tg, "1-3, 9")
	if !trContains(data, "sk:go:"+skActClose) || !trContains(data, "sk:go:"+skActOpen) {
		t.Errorf("buttons = %v", data)
	}
	for _, want := range []string{
		b.texts.TN("en", "bot.sk.will_close", 1, map[string]any{"Count": 1}),
		b.texts.TN("en", "bot.sk.will_open", 2, map[string]any{"Count": 2}),
		b.texts.T("en", "bot.sk.open_warn_pick", nil),
		"now free 1 of 3, closed 2, sold or held 0",
		b.texts.T("en", "bot.sk.missing", map[string]any{"Value": "9"}),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
	if strings.Count(text, "⚠️") != 1 {
		t.Errorf("the warning is not shown once: %q", text)
	}
}

// Seats that are all sold: nothing to do, only "Other numbers".
func TestSeatCloseDialog_ConfirmNothingToDo(t *testing.T) {
	e := newSkEnv(t)
	e.api.setSeats(adminSeat("A", "1", "1", "sold"), adminSeat("A", "1", "2", "held"))
	b, tg := e.bot(t)
	text, data := e.typed(t, b, tg, "1-2")
	if trContains(data, "sk:go:"+skActClose) || trContains(data, "sk:go:"+skActOpen) || !trContains(data, "sk:n") {
		t.Errorf("buttons = %v", data)
	}
	if !strings.Contains(text, b.texts.T("en", "bot.sk.nothing", nil)) || strings.Contains(text, "⚠️") {
		t.Errorf("text = %q", text)
	}
}

// The whole row: the warning comes with an open that changes seats, never
// with a close.
func TestSeatCloseDialog_WholeRowWarning(t *testing.T) {
	e := newSkEnv(t)
	e.api.setSeats(adminSeat("A", "1", "1", "available"), adminSeat("A", "1", "2", "unavailable"))
	b, tg := e.bot(t)
	e.toConfirm(t, b)
	text, _ := lastCall(t, tg)
	if strings.Contains(text, "⚠️") || !strings.Contains(text, "The whole row") {
		t.Errorf("close the whole row = %q", text)
	}
	st, _ := e.state(t)
	e.press(b, st.MsgID, "rw")
	st, _ = e.state(t)
	e.press(b, st.MsgID, "w:"+skActOpen)
	text, data := lastCall(t, tg)
	if !strings.Contains(text, b.texts.T("en", "bot.sk.open_warn_row", nil)) || !trContains(data, "sk:go:"+skActOpen) {
		t.Errorf("open the whole row = %q %v", text, data)
	}
}

func skDate(seated bool, status string, day int) openapi.EventSummarySession {
	return openapi.EventSummarySession{Id: uuid.New(), HasSeatingPlan: seated, Status: status, StartAt: time.Date(2099, 1, day, 19, 0, 0, 0, time.UTC)}
}

// "🔒 Seats" of the event card: one seated date opens it at once.
func TestSeatCloseDialog_FromCardOneSeatedDate(t *testing.T) {
	e := newSkEnv(t)
	one := skDate(true, "scheduled", 2)
	e.api.eventName = "Swan Lake"
	e.api.dates = []openapi.EventSummarySession{skDate(false, "scheduled", 1), one, skDate(true, "cancelled", 3)}
	b, _ := e.bot(t)
	ev := uuid.New()
	e.press(b, 10, "e:"+ev.String())
	st, step := e.state(t)
	if step != skStepStart || st.SessionID != one.Id || st.EventID != ev || st.EventName != "Swan Lake" {
		t.Errorf("step=%q state=%+v", step, st)
	}
}

// Several seated dates: the date comes first, then its start screen.
func TestSeatCloseDialog_FromCardSeveralDates(t *testing.T) {
	e := newSkEnv(t)
	a, c := skDate(true, "scheduled", 2), skDate(true, "scheduled", 5)
	ga := skDate(false, "scheduled", 3)
	e.api.dates = []openapi.EventSummarySession{a, ga, c}
	b, tg := e.bot(t)
	ev := uuid.New()
	e.press(b, 10, "e:"+ev.String())
	_, data := lastCall(t, tg)
	if !trContains(data, "sk:d:"+a.Id.String()) || !trContains(data, "sk:d:"+c.Id.String()) || trContains(data, "sk:d:"+ga.Id.String()) {
		t.Fatalf("date buttons = %v", data)
	}
	for _, d := range data {
		if len(d) > 64 {
			t.Errorf("callback %q over 64 bytes", d)
		}
	}
	st, step := e.state(t)
	if step != skStepDates {
		t.Fatalf("step = %q", step)
	}
	e.press(b, st.MsgID, "d:"+c.Id.String())
	st, step = e.state(t)
	if step != skStepStart || st.SessionID != c.Id || st.EventID != ev {
		t.Errorf("after the date: step=%q state=%+v", step, st)
	}
}

// No seated date: nothing to close, and no dialog.
func TestSeatCloseDialog_FromCardNoSeatedDate(t *testing.T) {
	e := newSkEnv(t)
	e.api.dates = []openapi.EventSummarySession{skDate(false, "scheduled", 2)}
	b, tg := e.bot(t)
	ev := uuid.New()
	e.press(b, 10, "e:"+ev.String())
	text, data := lastCall(t, tg)
	if text != b.texts.T("en", "bot.sk.not_seated", nil) || !trContains(data, "ec:o:"+ev.String()) {
		t.Errorf("answer = %q %v", text, data)
	}
	if _, found, _, _ := e.dlg.Load(context.Background(), 42, seatCloseDialogKind, nil); found {
		t.Error("a dialog was left for an event without seats")
	}
}

// The card counts the live seated dates by the dialog's own test: a GA date
// with a plan of zones and a cancelled date are not seated, and the event
// whose only plan date is GA gets no "🔒 Seats" button.
func TestSeatClose_CardSeatedDatesMatchTheDialog(t *testing.T) {
	plan := uuid.New()
	seated := openapi.SessionItem{Id: uuid.New(), SeatingPlanVersionId: &plan, AdmissionMode: "reserved_seating", Status: "scheduled", StartAt: time.Date(2099, 1, 5, 0, 0, 0, 0, time.UTC)}
	early := seated
	early.Id, early.StartAt = uuid.New(), time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	gaZones := seated
	gaZones.Id, gaZones.AdmissionMode = uuid.New(), "general_admission"
	cancelled := seated
	cancelled.Id, cancelled.Status = uuid.New(), "cancelled"
	noPlan := seated
	noPlan.Id, noPlan.SeatingPlanVersionId = uuid.New(), nil
	got := skSeatedSessions([]openapi.SessionItem{seated, gaZones, cancelled, noPlan, early})
	if len(got) != 2 || got[0].Id != early.Id || got[1].Id != seated.Id {
		t.Errorf("seated = %+v", got)
	}

	e := newSkEnv(t)
	ga := skDate(true, "scheduled", 2)
	e.api.dates = []openapi.EventSummarySession{ga, skDate(false, "scheduled", 3)}
	e.api.gaPlan = map[uuid.UUID]bool{ga.Id: true}
	b, tg := e.bot(t)
	ev := uuid.New()
	n := b.cardSeatedDates(context.Background(), e.id, "jwt", ev)
	if n != 0 {
		t.Errorf("a GA date with a zone plan counts as seated: %d", n)
	}
	items := b.cardGroupItems("en", e.id, ev, cardGroupEdit, cardFacts{Status: "published", SalesState: "on_sale", Dates: 2, Seated: n})
	for _, id := range items.ids() {
		if id == "ge.seats" {
			t.Error("the Seats button is shown for a GA event")
		}
	}
	// The way in agrees: nothing to close, "Back" to the card.
	e.press(b, 10, "e:"+ev.String())
	text, data := lastCall(t, tg)
	if text != b.texts.T("en", "bot.sk.not_seated", nil) || !trContains(data, "ec:o:"+ev.String()) {
		t.Errorf("answer = %q %v", text, data)
	}
}

// One seated date from the card: the dialog remembers it came from the card
// ("Back" goes there, not to an empty dialog). A date that is no longer seated
// answers with "Back" to the card and leaves no dialog.
func TestSeatCloseDialog_FromCardBackGoesToTheCard(t *testing.T) {
	e := newSkEnv(t)
	one := skDate(true, "scheduled", 2)
	e.api.dates = []openapi.EventSummarySession{one}
	b, tg := e.bot(t)
	ev := uuid.New()
	e.press(b, 10, "e:"+ev.String())
	st, step := e.state(t)
	if step != skStepStart || st.From != skFromCard {
		t.Fatalf("step=%q from=%q", step, st.From)
	}
	b.seatCloseOpen(context.Background(), 42, nil, e.id, "jwt", ev, uuid.New(), "x")
	text, data := lastCall(t, tg)
	if text != b.texts.T("en", "bot.sk.not_seated", nil) || !trContains(data, "ec:o:"+ev.String()) || trContains(data, "sk:back") {
		t.Errorf("not seated = %q %v", text, data)
	}
	if _, found, _, _ := e.dlg.Load(context.Background(), 42, seatCloseDialogKind, nil); found {
		t.Error("a dialog is left after 'no seats'")
	}
}

// 31 seated dates: two pages of the date choice, no date lost, every press
// within 64 bytes; "Back" from a date chosen on page 2 returns to page 2.
func TestSeatCloseDialog_DateChoicePages(t *testing.T) {
	e := newSkEnv(t)
	var all []openapi.EventSummarySession
	for i := 0; i < 31; i++ {
		d := skDate(true, "scheduled", 1)
		d.StartAt = d.StartAt.Add(time.Duration(i) * time.Hour)
		all = append(all, d)
	}
	e.api.dates = all
	b, tg := e.bot(t)
	ev := uuid.New()
	seen := map[string]bool{}
	collect := func(data []string) {
		for _, d := range data {
			if len(d) > 64 {
				t.Errorf("callback %q over 64 bytes", d)
			}
			if strings.HasPrefix(d, "sk:d:") {
				seen[strings.TrimPrefix(d, "sk:d:")] = true
			}
		}
	}
	e.press(b, 10, "e:"+ev.String())
	text, data := lastCall(t, tg)
	collect(data)
	if !strings.Contains(text, "page 1 of 2") || !trContains(data, "sk:dp:2") || trContains(data, "sk:dp:0") || len(seen) != skDatesPerPage {
		t.Fatalf("page 1: %q %v", text, data)
	}
	st, _ := e.state(t)
	e.press(b, st.MsgID, "dp:2")
	text, data = lastCall(t, tg)
	collect(data)
	if !strings.Contains(text, "page 2 of 2") || !trContains(data, "sk:dp:1") || trContains(data, "sk:dp:3") {
		t.Errorf("page 2: %q %v", text, data)
	}
	if len(seen) != len(all) {
		t.Errorf("%d of %d dates offered", len(seen), len(all))
	}
	for _, d := range all {
		if !seen[d.Id.String()] {
			t.Errorf("date %s is lost", d.Id)
		}
	}
	st, _ = e.state(t)
	last := all[len(all)-1].Id
	e.press(b, st.MsgID, "d:"+last.String())
	st, step := e.state(t)
	if step != skStepStart || st.SessionID != last || st.From != skFromDates || st.DatesPage != 2 {
		t.Fatalf("after the date: step=%q state=%+v", step, st)
	}
	e.press(b, st.MsgID, "back")
	text, _ = lastCall(t, tg)
	if _, step := e.state(t); step != skStepDates || !strings.Contains(text, "page 2 of 2") {
		t.Errorf("back from the date: step=%q text=%q", step, text)
	}
}

// The words after a number follow the language: 1, 2, 5 and 21 seats in
// every catalog, through the go-i18n plural forms.
func TestSeatClose_PluralForms(t *testing.T) {
	t.Parallel()
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatal(err)
	}
	texts := NewTexts(bundle)
	want := map[string]map[int]string{
		"en": {1: "Close 1 seat", 2: "Close 2 seats", 5: "Close 5 seats", 21: "Close 21 seats"},
		"ru": {1: "Закрыть 1 место", 2: "Закрыть 2 места", 5: "Закрыть 5 мест", 21: "Закрыть 21 место"},
		"uk": {1: "Закрити 1 місце", 2: "Закрити 2 місця", 5: "Закрити 5 місць", 21: "Закрити 21 місце"},
		"es": {1: "Cerrar 1 asiento", 2: "Cerrar 2 asientos", 5: "Cerrar 5 asientos", 21: "Cerrar 21 asientos"},
	}
	for loc, forms := range want {
		for n, w := range forms {
			if got := texts.TN(loc, "bot.sk.do_close_btn", n, map[string]any{"Count": n}); got != "🔒 "+w {
				t.Errorf("%s %d: %q, want %q", loc, n, got, "🔒 "+w)
			}
		}
	}
	open := map[string]map[int]string{
		"en": {1: "1 seat", 2: "2 seats", 5: "5 seats", 21: "21 seats"},
		"ru": {1: "1 место", 2: "2 места", 5: "5 мест", 21: "21 место"},
		"uk": {1: "1 місце", 2: "2 місця", 5: "5 місць", 21: "21 місце"},
		"es": {1: "1 asiento", 2: "2 asientos", 5: "5 asientos", 21: "21 asientos"},
	}
	for _, key := range []string{"bot.sk.do_open_btn", "bot.sk.will_close", "bot.sk.will_open", "bot.sk.last_batch", "bot.sk.undo_ask_close", "bot.sk.undo_ask_open"} {
		for loc, forms := range open {
			for n, w := range forms {
				got := texts.TN(loc, key, n, map[string]any{"Count": n, "When": "x"})
				if !strings.Contains(got, w) || got == key {
					t.Errorf("%s %s %d: %q lacks %q", loc, key, n, got, w)
				}
			}
		}
	}
	rows := map[string]map[int]string{
		"en": {1: "1 more row.", 2: "2 more rows.", 5: "5 more rows.", 21: "21 more rows."},
		"ru": {1: "1 ряд.", 2: "2 ряда.", 5: "5 рядов.", 21: "21 ряд."},
		"uk": {1: "1 ряд.", 2: "2 ряди.", 5: "5 рядів.", 21: "21 ряд."},
		"es": {1: "1 fila más.", 2: "2 filas más.", 5: "5 filas más.", 21: "21 filas más."},
	}
	for loc, forms := range rows {
		for n, w := range forms {
			if got := texts.TN(loc, "bot.sk.closed_more", n, map[string]any{"Count": n}); !strings.HasSuffix(got, w) {
				t.Errorf("%s closed_more %d: %q", loc, n, got)
			}
		}
	}
	// The "one" form of ru and uk also serves 21, 31…: its sentence never
	// speaks of a single seat.
	single := map[string][]string{
		"ru": {"это место", "свободное место", "закрытое место", "видят его"},
		"uk": {"це місце", "вільне місце", "закрите місце", "бачать його"},
	}
	for loc, words := range single {
		for _, key := range []string{"bot.sk.will_close", "bot.sk.will_open", "bot.sk.undo_ask_close", "bot.sk.undo_ask_open"} {
			got := texts.TN(loc, key, 21, map[string]any{"Count": 21, "When": "x"})
			for _, w := range words {
				if strings.Contains(got, w) {
					t.Errorf("%s %s 21: %q speaks of one seat (%q)", loc, key, got, w)
				}
			}
		}
	}
}

// The Edit group screen and its help read the same facts: the help lists
// "🔒 Seats" exactly when the screen shows it (a seated date, a person who
// may close seats).
func TestSeatClose_EditGroupFactsForScreenAndHelp(t *testing.T) {
	e := newSkEnv(t)
	seated := skDate(true, "scheduled", 2)
	e.api.dates = []openapi.EventSummarySession{seated}
	b, _ := e.bot(t)
	ctx := context.Background()
	ev := openapi.EventItem{Id: uuid.New(), Status: "published", SalesState: "on_sale"}
	has := func(id *Identity) bool {
		f := b.cardGroupFacts(ctx, id, "jwt", ev, cardGroupEdit)
		for _, it := range b.cardGroupItems("en", id, ev.Id, cardGroupEdit, f) {
			if it.ID == "ge.seats" {
				return true
			}
		}
		return false
	}
	if !has(e.id) {
		t.Error("owner, seated date: no Seats item")
	}
	agent := &Identity{Link: e.id.Link, Current: &Membership{OrgID: e.org, Role: "agent"}}
	if has(agent) {
		t.Error("agent sees the Seats item")
	}
	e.api.dates = []openapi.EventSummarySession{skDate(false, "scheduled", 2)}
	if has(e.id) {
		t.Error("no seated date, but the Seats item is there")
	}
	if got := b.texts.T("en", helpItemKey("ge.seats"), nil); got == helpItemKey("ge.seats") {
		t.Error("the Seats item has no help line")
	}
}

// A date press with a session id that is not among the event's dates (another
// organization's, made up) answers "no seats", ends the dialog and writes
// nothing.
func TestSeatCloseDialog_ForeignDateIsRefused(t *testing.T) {
	e := newSkEnv(t)
	e.api.dates = []openapi.EventSummarySession{skDate(true, "scheduled", 2), skDate(true, "scheduled", 3)}
	b, tg := e.bot(t)
	ev := uuid.New()
	e.press(b, 10, "e:"+ev.String())
	st, step := e.state(t)
	if step != skStepDates {
		t.Fatalf("step = %q", step)
	}
	e.press(b, st.MsgID, "d:"+uuid.NewString())
	text, data := lastCall(t, tg)
	if text != b.texts.T("en", "bot.sk.not_seated", nil) || !trContains(data, "ec:o:"+ev.String()) {
		t.Errorf("answer = %q %v", text, data)
	}
	if _, found, _, _ := e.dlg.Load(ctx0(), 42, seatCloseDialogKind, nil); found {
		t.Error("the dialog stays after a foreign date")
	}
	if _, applied, reverted := e.api.counts(); applied != 0 || reverted != 0 {
		t.Errorf("writes after a foreign date: %d batches, %d reverts", applied, reverted)
	}
}

func ctx0() context.Context { return context.Background() }
