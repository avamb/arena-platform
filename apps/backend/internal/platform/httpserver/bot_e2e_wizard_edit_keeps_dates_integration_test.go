//go:build integration

package httpserver

// Editing an existing event in the bot writes what the person changed and
// leaves its dates alone: the start, the length, the categories, their price
// windows, their line, their places and the smart price rules.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventbot"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
)

type keepWorld struct {
	t       *testing.T
	pool    *pgxpool.Pool
	org     uuid.UUID
	user    int64
	tg      *stubTelegram
	direct  *eventbot.ArenaClient
	jwt     string
	venue   string
	country string
	city    string
	base    string
	sent    []sentUpdate
}

type sentUpdate struct {
	at    time.Time
	press bool
}

// withinLimits fails a test that comes near the bot's limits for one account
// (120 presses and 30 messages a minute): on a faster machine it would meet
// them. Such a test is split, one account each.
func (w *keepWorld) withinLimits(upd string) {
	w.t.Helper()
	now := time.Now()
	w.sent = append(w.sent, sentUpdate{at: now, press: strings.Contains(upd, `"callback_query"`)})
	presses, messages := 0, 0
	for _, s := range w.sent {
		switch {
		case now.Sub(s.at) > time.Minute:
		case s.press:
			presses++
		default:
			messages++
		}
	}
	if presses > 100 || messages > 25 {
		w.t.Fatalf("%d presses and %d messages in a minute from one account: split the test", presses, messages)
	}
}

func newKeepWorld(t *testing.T, user int64) *keepWorld {
	return newKeepWorldVia(t, user, func(h http.Handler) http.Handler { return h })
}

// newKeepWorldVia is newKeepWorld whose bot reaches the API through front.
func newKeepWorldVia(t *testing.T, user int64, front func(http.Handler) http.Handler) *keepWorld {
	pool := onboardingIntegrationPool(t)
	f := newBotInviteFixture(t, pool)
	srv := buildBotIntegrationServer(t, pool)
	api := httptest.NewServer(srv.router)
	t.Cleanup(api.Close)
	srv.cfg.AppPublicURL = api.URL
	proxy := httptest.NewServer(front(srv.router))
	t.Cleanup(proxy.Close)
	ctx, cancel := context.WithCancel(context.Background())
	mail := f.newEmail("keep")
	if rec := f.invite(srv, f.ownerID, fmt.Sprintf(`{"email":%q,"role":"manager","locale":"ru"}`, mail)); rec.Code != http.StatusCreated {
		t.Fatalf("invite: %d %s", rec.Code, rec.Body.String())
	}
	code, _ := f.queuedCode(mail)
	if rec := f.accept(srv, botTestServiceToken, fmt.Sprintf(`{"code":%q,"email":%q,"telegram_user_id":%d,"locale":"ru"}`, code, mail, user)); rec.Code != http.StatusOK {
		t.Fatalf("accept: %d %s", rec.Code, rec.Body.String())
	}
	w := &keepWorld{t: t, pool: pool, org: f.orgID, user: user, base: api.URL}
	var mgr, country, city uuid.UUID
	w.row(`SELECT id FROM users WHERE email = $1`, []any{mail}, &mgr)
	w.row(`SELECT id FROM countries WHERE iso2 = 'EE'`, nil, &country)
	w.row(`SELECT id FROM cities WHERE slug = 'tallinn'`, nil, &city)
	w.country, w.city = country.String(), city.String()
	if _, err := pool.Exec(ctx, `UPDATE organizations SET contact_email='org@example.com' WHERE id=$1`, f.orgID); err != nil {
		t.Fatal(err)
	}
	var err error
	w.jwt, err = eventbot.NewTokenMinter(botTestJWTSecret, botTestJWTIssuer, botTestJWTAudience).Mint(mgr)
	if err != nil {
		t.Fatal(err)
	}
	w.direct = eventbot.NewArenaClient(api.URL, botTestServiceToken, api.Client())
	v, err := w.direct.CreateVenue(ctx, w.jwt, f.orgID, eventbot.VenueCreate{CountryID: w.country, CountryISO2: "EE", CityID: w.city,
		Name: "Keep hall " + uuid.NewString()[:6], Capacity: 40, Timezone: "Europe/Tallinn"})
	if err != nil {
		t.Fatal(err)
	}
	w.venue = v.ID
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatal(err)
	}
	w.tg = newStubTelegram(t)
	bot, err := eventbot.New(eventbot.Options{Token: "123:test-token", Queries: gen.New(pool),
		Arena:  eventbot.NewArenaClient(proxy.URL, botTestServiceToken, proxy.Client()),
		Minter: eventbot.NewTokenMinter(botTestJWTSecret, botTestJWTIssuer, botTestJWTAudience),
		Texts:  eventbot.NewTexts(bundle), TelegramServerURL: w.tg.srv.URL, HTTPClient: w.tg.srv.Client(),
		TicketsBaseURL: "https://tickets.test", MessageRateLimit: -1})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- bot.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return w
}

func (w *keepWorld) row(sql string, args []any, dst ...any) {
	w.t.Helper()
	if err := w.pool.QueryRow(context.Background(), sql, args...).Scan(dst...); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
}

// step sends one update, waits until the bot is quiet and returns all it said.
func (w *keepWorld) step(upd string, expect string) string {
	w.t.Helper()
	w.withinLimits(upd)
	m := w.tg.mark()
	w.tg.push(upd)
	w.tg.waitSince(w.t, m, expect)
	for {
		time.Sleep(100 * time.Millisecond)
		w.tg.mu.Lock()
		q := time.Since(w.tg.lastCall) > 300*time.Millisecond
		w.tg.mu.Unlock()
		if q {
			break
		}
	}
	w.tg.mu.Lock()
	defer w.tg.mu.Unlock()
	out := strings.Join(w.tg.sent[m:], "\n~~~\n")
	return out
}

// press only presses a button that a live message really carries.
func (w *keepWorld) press(data, expect string) string {
	w.t.Helper()
	if !w.tg.waitButton(w.user, data, 3*time.Second) {
		w.tg.mu.Lock()
		defer w.tg.mu.Unlock()
		w.t.Fatalf("no live button %s, the last message:\n%s", data, w.tg.sent[len(w.tg.sent)-1])
	}
	return w.step(e2eCallbackAs(w.user, data), expect)
}

// open presses a button of another screen, after /menu.
func (w *keepWorld) open(data, expect string) string {
	w.t.Helper()
	w.step(e2eMessageAs(w.user, "/menu"), "Что будем делать")
	return w.step(e2eCallbackAs(w.user, data), expect)
}
func (w *keepWorld) say(s, expect string) string {
	w.t.Helper()
	return w.step(e2eMessageAs(w.user, s), expect)
}

func (w *keepWorld) event(name, day, start, end string, cats []bil24compat.ImportSessionCategory) (ev, ses uuid.UUID) {
	w.t.Helper()
	res, err := w.direct.ImportEventBundle(context.Background(), w.jwt, w.org, bil24compat.ImportSessionRequest{
		Source: bil24compat.SourceArena, ExternalRef: "keep-" + uuid.NewString()[:8],
		Action:       bil24compat.ImportSessionAction{ActionName: name, Age: "0+"},
		ActionEvent:  bil24compat.ImportSessionActionEvent{Day: day, Time: start, EndTime: end, Currency: "EUR"},
		Venue:        bil24compat.ImportSessionVenue{ArenaVenueID: w.venue},
		CategoryList: cats, Publish: true})
	if err != nil {
		w.t.Fatalf("import: %v", err)
	}
	return uuid.MustParse(res.EventID), uuid.MustParse(res.SessionID)
}

func keepCat(name string, price float64, n int32) bil24compat.ImportSessionCategory {
	minus := -1
	none := []bil24compat.ImportPriceWindow{}
	return bil24compat.ImportSessionCategory{CategoryPriceName: name, Price: price, Availability: n, NextCategoryIndex: &minus, PriceSchedule: &none}
}

func (w *keepWorld) paidOrder(ev, ses uuid.UUID) uuid.UUID {
	w.t.Helper()
	ch, res, cs, ord, tk := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for i, s := range []struct {
		q string
		a []any
	}{
		{`INSERT INTO sales_channels (id, org_id, name) VALUES ($1,$2,$3)`, []any{ch, w.org, "Keep channel " + ch.String()[:6]}},
		{`INSERT INTO reservations (id, org_id, channel_id, session_id, quantity, state, expires_at, converted_at) VALUES ($1,$2,$3,$4,1,'converted',now()+interval '1 hour',now())`, []any{res, w.org, ch, ses}},
		{`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state) VALUES ($1,$2,$3,$4,'completed')`, []any{cs, w.org, ch, res}},
		{`INSERT INTO orders (id, org_id, channel_id, event_id, session_id, checkout_session_id, reservation_id, source, status, currency, subtotal, discount, charge, total, buyer_email)
		  VALUES ($1,$2,$3,$4,$5,$6,$7,'public_feed','paid','EUR',2000,0,0,2000,'buyer@example.com')`, []any{ord, w.org, ch, ev, ses, cs, res}},
		{`INSERT INTO tickets (id, checkout_session_id, session_id, holder_email, order_id) VALUES ($1,$2,$3,'buyer@example.com',$4)`, []any{tk, cs, ses, ord}},
	} {
		if _, err := w.pool.Exec(context.Background(), s.q, s.a...); err != nil {
			w.t.Fatalf("paid order %d: %v", i, err)
		}
	}
	return ord
}

func (w *keepWorld) smart(ses uuid.UUID, params string) {
	w.t.Helper()
	var tier uuid.UUID
	w.row(`SELECT id FROM ticket_tiers WHERE session_id=$1 ORDER BY sort_order LIMIT 1`, []any{ses}, &tier)
	req, _ := http.NewRequest(http.MethodPost, w.base+"/v1/organizations/"+w.org.String()+"/sessions/"+ses.String()+"/smart-price",
		strings.NewReader(fmt.Sprintf(`{"tier_ids":[%q],%s}`, tier, params)))
	req.Header.Set("Authorization", "Bearer "+w.jwt)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode >= 300 {
		w.t.Fatalf("smart price: %d %s", res.StatusCode, b)
	}
}

// dates is everything an edit of the event must leave alone on a date, as
// text: the date itself, its change journal and letters, its categories and
// its smart price rules. withCurrency false leaves the currency out.
func (w *keepWorld) dates(ses uuid.UUID, withCurrency bool) string {
	w.t.Helper()
	var out string
	w.row(`SELECT jsonb_pretty(jsonb_build_object(
	  'session', (SELECT jsonb_build_object('start', s.start_at, 'end', s.end_at, 'sales_end', s.sales_end_at, 'doors', s.doors_open_at,
	      'venue', s.venue_id, 'capacity', s.capacity_total, 'status', s.status, 'currency', CASE WHEN $2 THEN s.currency END) FROM sessions s WHERE s.id = $1),
	  'changes', (SELECT count(*) FROM session_changes c WHERE c.session_id = $1),
	  'letters', (SELECT count(*) FROM worker_jobs j JOIN orders o ON j.payload->>'order_id' = o.id::text
	      WHERE j.job_type = 'session.change_email' AND o.session_id = $1),
	  'tiers', (SELECT jsonb_agg(jsonb_build_object('id', t.id, 'name', t.name, 'price', t.price_amount, 'mode', t.pricing_mode, 'open', t.is_open,
	      'capacity', t.capacity, 'from', t.sale_window_start, 'to', t.sale_window_end, 'sort', t.sort_order,
	      'chain', (SELECT jsonb_agg(to_jsonb(c) - 'created_at' - 'updated_at' ORDER BY c.tier_id) FROM ticket_tier_chain c WHERE c.tier_id = t.id),
	      'windows', (SELECT jsonb_agg(jsonb_build_array(p.valid_from, p.valid_to, p.price_amount) ORDER BY p.valid_from) FROM ticket_tier_prices p WHERE p.tier_id = t.id),
	      'free', (SELECT count(*) FROM session_seats x WHERE x.tier_id = t.id AND x.status = 'available')) ORDER BY t.sort_order, t.id)
	      FROM ticket_tiers t WHERE t.session_id = $1 AND t.deleted_at IS NULL),
	  'rules', (SELECT jsonb_agg(jsonb_build_array(r.kind, r.status) ORDER BY r.id) FROM smart_price_rules r WHERE r.session_id = $1)))`,
		[]any{ses, withCurrency}, &out)
	return out
}

func (w *keepWorld) sameDates(label string, ses uuid.UUID, before string, withCurrency bool) {
	w.t.Helper()
	if after := w.dates(ses, withCurrency); after != before {
		w.t.Errorf("%s changed the date.\nbefore: %s\nafter: %s", label, before, after)
	}
}

func (w *keepWorld) eventText(ev uuid.UUID) (name, description, rating string) {
	w.t.Helper()
	w.row(`SELECT name, coalesce(description, ''), coalesce(age_rating, '') FROM events WHERE id = $1`, []any{ev}, &name, &description, &rating)
	return name, description, rating
}

func (w *keepWorld) publish() string {
	w.t.Helper()
	preview := w.press("wz:publish", "Что уйдёт на сайт")
	m := w.tg.mark()
	w.press("wz:publish:go", "Сохранено")
	w.tg.waitSince(w.t, m, "Продано") // the event's card follows
	return preview
}

func (w *keepWorld) rename(ev uuid.UUID, name string) {
	w.t.Helper()
	w.open("wz:edit:"+ev.String(), "Правка мероприятия")
	w.press("wz:e:name", "")
	w.say(name, "Правка мероприятия")
	w.publish()
	if got, _, _ := w.eventText(ev); got != name {
		w.t.Errorf("the name is %q, want %q", got, name)
	}
}

// shapes creates one date of every shape an edit must leave alone.
func (w *keepWorld) shapes() map[string][2]uuid.UUID {
	w.t.Helper()
	out := map[string][2]uuid.UUID{}
	window := func(ev, ses uuid.UUID) {
		var tier uuid.UUID
		w.row(`SELECT id FROM ticket_tiers WHERE session_id = $1 ORDER BY sort_order LIMIT 1`, []any{ses}, &tier)
		to := time.Date(2099, 12, 1, 9, 30, 0, 0, time.UTC)
		if err := w.direct.PutTierSchedule(context.Background(), w.jwt, w.org, ev, ses, tier, []openapi.TierPriceWindow{
			{ValidFrom: time.Now().UTC().Add(-time.Hour).Truncate(time.Second), ValidTo: &to, PriceAmount: 3500}}); err != nil {
			w.t.Fatalf("schedule: %v", err)
		}
	}
	two := func() []bil24compat.ImportSessionCategory {
		return []bil24compat.ImportSessionCategory{keepCat("Adult", 20, 40), keepCat("Child", 10, 20)}
	}
	ev, ses := w.event("Two with windows", "15.12.2099", "12:00", "18:00", two())
	window(ev, ses)
	out["two categories with price windows"] = [2]uuid.UUID{ev, ses}

	ev, ses = w.event("One with a window", "16.12.2099", "12:00", "18:00", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	window(ev, ses)
	out["one category with a window that ends"] = [2]uuid.UUID{ev, ses}

	next, limit := 1, int32(10)
	early := keepCat("Early", 15, 40)
	early.NextCategoryIndex, early.SellLimit = &next, &limit
	ev, ses = w.event("Line and VIP", "17.12.2099", "12:00", "18:00",
		[]bil24compat.ImportSessionCategory{early, keepCat("Regular", 20, 0), keepCat("VIP", 90, 5)})
	out["a line and a category beside it"] = [2]uuid.UUID{ev, ses}

	soon := time.Now().UTC().AddDate(0, 0, 60).Format("02.01.2006")
	for name, params := range map[string]string{
		"smart price by days":  `"kind":"by_days","step_percent":10,"every":7,"cap_percent":50`,
		"smart price by sales": `"kind":"by_sales","step_percent":10,"every":10,"cap_percent":50`,
	} {
		ev, ses = w.event(name, soon, "12:00", "18:00", two())
		w.smart(ses, params)
		out[name] = [2]uuid.UUID{ev, ses}
	}
	for name, id := range out {
		var hours float64
		w.row(`SELECT extract(epoch FROM end_at - start_at)::float8 / 3600 FROM sessions WHERE id = $1`, []any{id[1]}, &hours)
		if hours != 6 {
			w.t.Fatalf("%s lasts %v hours, want 6", name, hours)
		}
	}
	return out
}

func TestBotE2E_WizardEditKeepsAMoveFromTheSessionsScreen(t *testing.T) {
	w := newKeepWorld(t, 9201)
	ev, ses := w.event("Move in the bot", "15.12.2099", "12:00", "18:00", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	w.paidOrder(ev, ses)
	w.open("wz:edit:"+ev.String(), "Правка мероприятия")
	w.press("wz:e:name", "")
	w.say("Move in the bot, new name", "Правка мероприятия")
	before := w.dates(ses, true)
	w.press("wz:e:sessions", "")
	w.press("ses:o:0", "")
	w.press("ses:mv", "")
	w.say("20.12.2099", "Вы написали")
	w.press("ses:dc:2099-12-20", "Во сколько")
	w.say("19:00", "")
	w.press("ses:go", "Сеанс перенесён")
	moved := w.dates(ses, true)
	if moved == before || !strings.Contains(moved, `"changes": 1`) || !strings.Contains(moved, `"letters": 1`) {
		t.Fatalf("the move did not happen: %s", moved)
	}
	w.open("wz:new", "")
	w.press("wz:resume", "")
	w.publish()
	w.sameDates("publishing after the move", ses, moved, true)
	if name, _, _ := w.eventText(ev); name != "Move in the bot, new name" {
		t.Errorf("name = %q", name)
	}
}

func TestBotE2E_WizardEditKeepsAMoveMadeElsewhere(t *testing.T) {
	w := newKeepWorld(t, 9202)
	ev, ses := w.event("Move elsewhere", "15.12.2099", "12:00", "18:00", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	w.paidOrder(ev, ses)
	move := func(day int) string {
		t.Helper()
		if _, err := w.direct.MoveSession(context.Background(), w.jwt, w.org, ev, ses, time.Date(2099, 12, day, 17, 0, 0, 0, time.UTC), "move"); err != nil {
			t.Fatal(err)
		}
		return w.dates(ses, true)
	}
	w.open("wz:edit:"+ev.String(), "Правка мероприятия")
	w.press("wz:e:age", "")
	w.press("wz:age:6+", "")
	moved := move(20)
	if preview := w.publish(); !strings.Contains(preview, "20.12.2099") {
		t.Errorf("the preview does not name the new day:\n%s", preview)
	}
	w.sameDates("publishing after a move elsewhere", ses, moved, true)

	// The date moves between the preview and the save.
	w.open("wz:edit:"+ev.String(), "Правка мероприятия")
	w.press("wz:e:age", "")
	w.press("wz:age:12+", "")
	w.press("wz:publish", "Что уйдёт на сайт")
	moved = move(22)
	if said := w.press("wz:publish:go", ""); !strings.Contains(said, "Сохранено") {
		w.press("wz:publish:go", "Сохранено")
	}
	w.sameDates("a move after the preview", ses, moved, true)
	if _, _, rating := w.eventText(ev); rating != "12+" {
		t.Errorf("age = %q", rating)
	}
}

func TestBotE2E_WizardRenameKeepsEveryShapeOfADate(t *testing.T) {
	w := newKeepWorld(t, 9203)
	for name, id := range w.shapes() {
		before := w.dates(id[1], true)
		w.rename(id[0], name+", renamed")
		w.sameDates(name+": a rename", id[1], before, true)
	}
}

// Taking the description away clears it, and the event keeps the rest.
func TestBotE2E_WizardEditClearsTheDescription(t *testing.T) {
	w := newKeepWorld(t, 9204)
	ev, ses := w.event("With a text", "15.12.2099", "12:00", "18:00", []bil24compat.ImportSessionCategory{keepCat("Entry", 20, 40)})
	if _, err := w.pool.Exec(context.Background(), `UPDATE events SET description = '<p>A text</p>' WHERE id = $1`, ev); err != nil {
		t.Fatal(err)
	}
	before := w.dates(ses, true)
	w.open("wz:edit:"+ev.String(), "Правка мероприятия")
	w.press("wz:e:desc", "")
	w.press("wz:clear", "Правка мероприятия")
	w.publish()
	if name, description, _ := w.eventText(ev); description != "" || name != "With a text" {
		t.Errorf("name %q, description %q", name, description)
	}
	w.sameDates("clearing the description", ses, before, true)
}

// A bundle that names every category by its id, name and base price and gives
// another currency changes the currency and nothing else.
func TestEventBundle_CurrencyOnlyKeepsTheDate(t *testing.T) {
	w := newKeepWorld(t, 9205)
	for name, id := range w.shapes() {
		before := w.dates(id[1], false)
		req := bil24compat.ImportSessionRequest{Source: bil24compat.SourceArena,
			Action:      bil24compat.ImportSessionAction{ArenaEventID: id[0].String(), ActionName: name},
			ActionEvent: bil24compat.ImportSessionActionEvent{ArenaSessionID: id[1].String(), Currency: "CZK"}}
		rows, err := w.pool.Query(context.Background(), `SELECT id::text, name, price_amount FROM ticket_tiers WHERE session_id = $1 AND deleted_at IS NULL ORDER BY sort_order`, id[1])
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var c bil24compat.ImportSessionCategory
			var minor int64
			if err := rows.Scan(&c.ArenaTierID, &c.CategoryPriceName, &minor); err != nil {
				t.Fatal(err)
			}
			c.Price = float64(minor) / 100
			req.CategoryList = append(req.CategoryList, c)
		}
		rows.Close()
		if _, err := w.direct.ImportEventBundle(context.Background(), w.jwt, w.org, req); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		w.sameDates(name+": a currency", id[1], before, false)
		var session, tiers string
		w.row(`SELECT s.currency, (SELECT string_agg(DISTINCT t.currency, ',') FROM ticket_tiers t WHERE t.session_id = s.id) FROM sessions s WHERE s.id = $1`, []any{id[1]}, &session, &tiers)
		if strings.TrimSpace(session) != "CZK" || strings.TrimSpace(tiers) != "CZK" {
			t.Errorf("%s: currency %q, categories %q", name, session, tiers)
		}
	}
}

// The same through the bot, for categories sold in turn.
func TestBotE2E_WizardCurrencyKeepsTheDate(t *testing.T) {
	w := newKeepWorld(t, 9206)
	next, limit := 1, int32(10)
	early := keepCat("Early", 15, 40)
	early.NextCategoryIndex, early.SellLimit = &next, &limit
	ev, ses := w.event("Line", "17.12.2099", "12:00", "18:00", []bil24compat.ImportSessionCategory{early, keepCat("Regular", 20, 0)})
	before := w.dates(ses, false)
	w.open("wz:edit:"+ev.String(), "Правка мероприятия")
	w.press("wz:e:currency", "")
	w.press("wz:cur:CZK", "Правка мероприятия")
	w.publish()
	w.sameDates("a new currency", ses, before, false)
	var currency string
	w.row(`SELECT currency FROM sessions WHERE id = $1`, []any{ses}, &currency)
	if strings.TrimSpace(currency) != "CZK" {
		t.Errorf("currency = %q", currency)
	}
}
