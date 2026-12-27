//go:build integration

package httpserver

// End-to-end proof of the bot's controller screens (spec 69, MA-12; spec 75,
// section 6): a linked manager opens the controllers of an event from the card,
// adds one by typing the name, gets the link with its QR picture, pairs a phone
// through the real pairing route, removes that phone, extends the window,
// turns the controller off and, only by the button that says so, on again with
// a new link (the old link dies), replaces the phone, adds a permanent
// controller, pairs his own phone from "Control app" and removes it. An agent has no buttons and
// a forged press changes nothing. Telegram is the stub, the API is the real
// router.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

const (
	scManagerTG = int64(7871)
	scAgentTG   = int64(7872)
)

var scCodeRe = regexp.MustCompile(`<code>([A-Z0-9]{8})</code>`)

// scCodeIn finds the 8-character pairing code in the lines the bot sent.
func scCodeIn(t *testing.T, lines []string) string {
	t.Helper()
	for _, l := range lines {
		if m := scCodeRe.FindStringSubmatch(l); m != nil {
			return m[1]
		}
	}
	t.Fatalf("no pairing code in %q", lines)
	return ""
}

// scPair exchanges a code for a device through the real, unauthenticated route.
func scPair(t *testing.T, api *httptest.Server, code, label, controller string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"code": code, "platform": "android", "device_label": label, "controller_name": controller})
	res, err := api.Client().Post(api.URL+"/v1/scanner-app/pair", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	defer res.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(res.Body)
	return res.StatusCode, buf.String()
}

// scButtons are the buttons of the newest message of the chat whose keyboard
// holds the given one.
func scButtons(tg *stubTelegram, chat int64, with string) []string {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	newest := 0
	var out []string
	for id, m := range tg.msgs {
		if m.chat == chat && id > newest && scContains(m.data, with) {
			newest, out = id, append([]string(nil), m.data...)
		}
	}
	return out
}

func scContains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// The entrance limit of a controller (spec 69, 5.6; spec 75, section 6): a new
// controller checks every category, the limit is a setting. A date without a
// marked category is refused, dates added later take the limit, and the limit
// is changed back; sectors appear only with the server's flag.
func TestBotE2E_ScannerPassEntranceLimit(t *testing.T) {
	t.Setenv("SCANNER_SECTORS_ENABLED", "")
	pool := onboardingIntegrationPool(t)
	f := newBotInviteFixture(t, pool)
	srv := buildBotIntegrationServer(t, pool)
	api := httptest.NewServer(srv.router)
	defer api.Close()
	ctx := context.Background()
	seed := seedPromoOrg(t, pool, f.orgID)
	plan, version := uuid.New(), uuid.New()
	t.Cleanup(func() {
		// Before the seed's cleanup (LIFO): the passes, then the hall plan.
		for _, q := range []struct {
			sql string
			arg uuid.UUID
		}{
			{`DELETE FROM scanner_pairing_codes WHERE org_id = $1`, f.orgID},
			{`DELETE FROM scanner_passes WHERE org_id = $1`, f.orgID},
			{`UPDATE sessions SET seating_plan_version_id = NULL WHERE seating_plan_version_id = $1`, version},
			{`DELETE FROM seating_plan_versions WHERE id = $1`, version},
			{`DELETE FROM seating_plans WHERE id = $1`, plan},
		} {
			if _, err := pool.Exec(context.Background(), q.sql, q.arg); err != nil {
				t.Logf("scanner entrance cleanup: %s: %v", q.sql, err)
			}
		}
	})
	// A VIP category on the first two dates of event A, none on the third.
	vips := []uuid.UUID{uuid.New(), uuid.New()}
	for i, id := range vips {
		seed.exec(`INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, price_amount, currency, capacity, unit_seq, is_open, sort_order)
		           VALUES ($1, $2, 'VIP', 'fixed', 9000, 'EUR', 10, 2, true, 1)`, id, seed.sessA[i])
	}
	linkECBotUser(t, f, srv, scManagerTG, "manager")

	tg := newStubTelegram(t)
	startPromoTestBot(t, pool, api, tg)
	manager := ecDriver{t, tg, scManagerTG}
	ev, evB := seed.eventA.String(), seed.eventB.String()

	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}
	passOf := func(label string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT id FROM scanner_passes WHERE org_id = $1 AND label = $2`, f.orgID, label).Scan(&id); err != nil {
			t.Fatalf("the pass %q was not made: %v", label, err)
		}
		return id
	}

	// add makes a one-off controller for every date of the event: only the name
	// is asked.
	add := func(event, name, dates string) uuid.UUID {
		t.Helper()
		manager.press("sp:n:"+event, "Кого добавить?")
		if q := manager.press("sp:ne:"+event, "Напишите имя контролёра"); dates != "" && !strings.Contains(q, dates) {
			t.Errorf("the question does not name the dates %s:\n%s", dates, q)
		}
		manager.say(name, "Контролёр «"+name+"» добавлен")
		return passOf(name)
	}

	// ── a new controller checks everything; the limit is in the settings ──────
	vipPass := add(ev, "Вера", "(3)")
	pid := vipPass.String()
	if n := count(`SELECT count(*) FROM scanner_pass_sessions WHERE pass_id = $1 AND all_tiers`, vipPass); n != 3 {
		t.Fatalf("open dates = %d, want 3", n)
	}
	manager.press("sp:v:"+pid, "Вход: все категории")
	manager.press("sp:cfg:"+pid, "Настройки: Вера")
	if b := scButtons(tg, scManagerTG, "sp:en:"+pid); !scContains(b, "sp:dt:"+pid) || !scContains(b, "sp:ex:"+pid+":2") {
		t.Fatalf("settings: %q", b)
	}
	manager.press("sp:en:"+pid, "Отметьте категории")
	if b := scButtons(tg, scManagerTG, "sp:ok"); !scContains(b, "sp:c:1") || scContains(b, "sp:sm") {
		t.Fatalf("category screen without sectors: %q", b)
	}
	manager.press("sp:c:1", "Вход: категории VIP")
	manager.press("sp:ok", "нет ни одной отмеченной категории") // the third date has no VIP
	if n := count(`SELECT count(*) FROM scanner_pass_sessions WHERE pass_id = $1 AND NOT all_tiers`, vipPass); n != 0 {
		t.Fatalf("a refused limit was written to %d dates", n)
	}

	// ── without the third date the limit fits ─────────────────────────────────
	manager.press("sp:dt:"+pid, "Включено дат: 3")
	manager.press("sp:t:2", "Включено дат: 2")
	manager.press("sp:ds", "Сохранено")
	manager.press("sp:en:"+pid, "Отметьте категории")
	manager.press("sp:c:1", "Вход: категории VIP")
	manager.press("sp:ok", "Вход изменён")
	if n := count(`SELECT count(*) FROM scanner_pass_sessions WHERE pass_id = $1 AND NOT all_tiers`, vipPass); n != 2 {
		t.Fatalf("limited dates = %d, want 2", n)
	}
	if n := count(`SELECT count(*) FROM scanner_pass_sessions WHERE pass_id = $1`, vipPass); n != 2 {
		t.Fatalf("dates = %d, want 2", n)
	}
	for i, tier := range vips {
		if n := count(`SELECT count(*) FROM scanner_pass_tiers WHERE pass_id = $1 AND session_id = $2 AND tier_id = $3`, vipPass, seed.sessA[i], tier); n != 1 {
			t.Fatalf("date %d does not carry its VIP category", i)
		}
	}
	if n := count(`SELECT count(*) FROM scanner_pass_tiers WHERE pass_id = $1`, vipPass); n != 2 {
		t.Fatalf("category rows = %d, want 2", n)
	}

	// ── the third date comes back: the VIP mark does not fit and is not dropped
	manager.press("sp:dt:"+pid, "Включено дат: 2")
	manager.press("sp:t:2", "Включено дат: 3")
	manager.press("sp:ds", "нельзя перенести на новую дату")
	if n := count(`SELECT count(*) FROM scanner_pass_sessions WHERE pass_id = $1`, vipPass); n != 2 {
		t.Fatalf("a date without the marked category was added: %d dates", n)
	}
	// With a VIP category of its own the date takes the limit along.
	seed.exec(`UPDATE ticket_tiers SET name = 'VIP' WHERE session_id = $1`, seed.sessA[2])
	manager.press("sp:ds", "Сохранено")
	if n := count(`SELECT count(*) FROM scanner_pass_sessions WHERE pass_id = $1 AND session_id = $2 AND NOT all_tiers`, vipPass, seed.sessA[2]); n != 1 {
		t.Fatalf("the added date is not limited: %d", n)
	}
	manager.press("sp:dt:"+pid, "Включено дат: 3")
	manager.press("sp:t:2", "Включено дат: 2")
	manager.press("sp:ds", "Сохранено")

	// ── change it on the card: back to every category ─────────────────────────
	manager.press("sp:v:"+pid, "Вход: категории VIP")
	manager.press("sp:en:"+pid, "Вход: категории VIP")
	manager.press("sp:ca", "Вход: все категории")
	manager.press("sp:ok", "Вход изменён")
	if n := count(`SELECT count(*) FROM scanner_pass_sessions WHERE pass_id = $1 AND all_tiers`, vipPass); n != 2 {
		t.Fatalf("open dates = %d, want 2", n)
	}
	if n := count(`SELECT count(*) FROM scanner_pass_tiers WHERE pass_id = $1`, vipPass); n != 0 {
		t.Fatalf("category rows left: %d", n)
	}

	// A pass whose categories are gone is not opened by "Done" alone.
	seed.exec(`UPDATE scanner_pass_sessions SET all_tiers = false WHERE pass_id = $1`, vipPass)
	manager.press("sp:en:"+pid, "никого не пропускает")
	manager.press("sp:ok", "Отметьте хотя бы один пункт")
	if n := count(`SELECT count(*) FROM scanner_pass_sessions WHERE pass_id = $1 AND all_tiers`, vipPass); n != 0 {
		t.Fatalf("Done alone opened %d shut dates", n)
	}

	// ── a hall with sectors, and the flag off: nothing to choose ──────────────
	seed.exec(`INSERT INTO seating_plans (id, venue_id, owner_org_id, name, plan_type, status) VALUES ($1, $2, $3, 'Bot sectors', 'assigned_seats', 'active')`, plan, seed.venue, f.orgID)
	seed.exec(`INSERT INTO seating_plan_versions (id, seating_plan_id, version_number, geometry, geometry_checksum, capacity_seated) VALUES ($1, $2, 1, $3::jsonb, $4, 2)`,
		version, plan, `{"sections":[{"key":"k-balcony","name":"Балкон","rows":[{"key":"r","name":"1","seats":[{"key":"b:1","number":"1"}]}]},{"key":"k-parter","name":"Партер","rows":[{"key":"r","name":"1","seats":[{"key":"p:1","number":"1"}]}]}]}`, version.String())
	seed.exec(`UPDATE sessions SET seating_plan_version_id = $2 WHERE id = $1`, seed.sessB, version)

	open := add(evB, "Павел", "").String()
	manager.press("sp:en:"+open, "Отметьте категории")
	if b := scButtons(tg, scManagerTG, "sp:ok"); scContains(b, "sp:sm") || scContains(b, "sp:cm") {
		t.Errorf("sectors offered with the flag off: %q", b)
	}

	// ── the flag on: a pass for one sector ────────────────────────────────────
	t.Setenv("SCANNER_SECTORS_ENABLED", "true")
	sectorPass := add(evB, "Белла", "")
	manager.press("sp:en:"+sectorPass.String(), "Вход")
	manager.press("sp:sm", "Билет без места проходит")
	manager.press("sp:c:0", "Вход: секторы Балкон")
	card := manager.press("sp:ok", "Вход изменён")
	if !strings.Contains(card, "Вход: секторы Балкон") {
		t.Errorf("card of the sector controller:\n%s", card)
	}
	var storedVersion uuid.UUID
	var keys []string
	if err := pool.QueryRow(ctx, `SELECT sector_plan_version_id, sector_keys FROM scanner_pass_sessions WHERE pass_id = $1 AND session_id = $2`, sectorPass, seed.sessB).Scan(&storedVersion, &keys); err != nil {
		t.Fatalf("sector columns: %v", err)
	}
	if storedVersion != version || len(keys) != 1 || keys[0] != "k-balcony" {
		t.Fatalf("stored sectors: %s %q", storedVersion, keys)
	}
	manager.press("sp:en:"+sectorPass.String(), "Вход: секторы Балкон")
	// A switch of the mode drops the marks: "Done" alone opens nothing.
	switched := manager.press("sp:cm", "Ничего не отмечено")
	if strings.Contains(switched, "никого не пропускает") {
		t.Errorf("a switch of the mode says the categories are gone:\n%s", switched)
	}
	manager.press("sp:ok", "Отметьте хотя бы один пункт")
	if n := count(`SELECT count(*) FROM scanner_pass_sessions WHERE pass_id = $1 AND sector_plan_version_id = $2 AND sector_keys = ARRAY['k-balcony']`, sectorPass, version); n != 1 {
		t.Fatal("Done after a switch of the mode changed the stored limit")
	}
	manager.press("sp:sm", "Билет без места проходит")
	manager.press("sp:c:1", "Вход: секторы Партер")
	manager.press("sp:ok", "Вход изменён")
	if n := count(`SELECT count(*) FROM scanner_pass_sessions WHERE pass_id = $1 AND sector_keys = ARRAY['k-parter']`, sectorPass); n != 1 {
		t.Fatal("the sector was not changed")
	}
}

// scHasButton reports whether any message of the chat carries the button.
func scHasButton(tg *stubTelegram, chat int64, data string) bool {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	for _, m := range tg.msgs {
		if m.chat != chat {
			continue
		}
		for _, d := range m.data {
			if d == data {
				return true
			}
		}
	}
	return false
}

func TestBotE2E_ScannerPassesAndControlApp(t *testing.T) {
	pool := onboardingIntegrationPool(t)
	f := newBotInviteFixture(t, pool)
	srv := buildBotIntegrationServer(t, pool)
	api := httptest.NewServer(srv.router)
	defer api.Close()
	ctx := context.Background()
	seed := seedPromoOrg(t, pool, f.orgID)
	t.Cleanup(func() {
		// Runs before the fixture's cleanup (LIFO): devices, codes and passes first.
		for _, sql := range []string{
			`DELETE FROM scanner_pairing_codes WHERE org_id = $1`,
			`DELETE FROM scanner_devices WHERE org_id = $1`,
			`DELETE FROM scanner_passes WHERE org_id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), sql, f.orgID); err != nil {
				t.Logf("scanner bot cleanup: %s: %v", sql, err)
			}
		}
	})
	linkECBotUser(t, f, srv, scManagerTG, "manager")

	// An agent, linked to Telegram directly (the bot invitation never makes one).
	q := gen.New(pool)
	agent, err := q.InsertUser(ctx, f.newEmail("agent"), "x", "ru")
	if err != nil {
		t.Fatalf("InsertUser agent: %v", err)
	}
	if _, err := q.InsertMembership(ctx, agent.ID, f.orgID, "agent"); err != nil {
		t.Fatalf("InsertMembership agent: %v", err)
	}
	if _, err := q.UpsertBotTelegramLink(ctx, scAgentTG, agent.ID, nil, "ru", &f.orgID); err != nil {
		t.Fatalf("link agent: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM bot_telegram_links WHERE telegram_user_id = $1`, scAgentTG)
	})

	tg := newStubTelegram(t)
	startPromoTestBot(t, pool, api, tg)
	manager := ecDriver{t, tg, scManagerTG}
	agentD := ecDriver{t, tg, scAgentTG}
	ev := seed.eventA.String()

	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return n
	}

	// ── the event card has the button on its first screen, the list is empty ──
	manager.press("ec:o:"+ev, "PM Swan")
	if !tg.waitButton(scManagerTG, "sp:l:"+ev, 3*time.Second) {
		t.Fatal("the event card has no Controllers button")
	}
	manager.press("sp:l:"+ev, "Контролёров пока нет")

	// ── a new controller: the name, and the link is there ─────────────────────
	manager.press("sp:n:"+ev, "Кого добавить?")
	manager.press("sp:ne:"+ev, "все будущие даты этого мероприятия (3)")
	mark := tg.mark()
	manager.say("Главный вход", "Контролёр «Главный вход» добавлен")
	link := qlSentSince(tg, mark, "Вы проверяете билеты на входе")
	code := scCodeIn(t, link)
	if len(link) != 1 || !strings.HasPrefix(link[0], "[photo ") || strings.Contains(link[0], "7 дней") {
		t.Errorf("the link must go out once, as the caption of the QR picture: %q", link)
	}

	var passID uuid.UUID
	var maxDevices int
	if err := pool.QueryRow(ctx, `SELECT id, max_devices FROM scanner_passes WHERE org_id = $1 AND controller_name = 'Главный вход' AND revoked_at IS NULL`, f.orgID).Scan(&passID, &maxDevices); err != nil {
		t.Fatalf("the pass was not made: %v", err)
	}
	if maxDevices != 1 || count(`SELECT count(*) FROM scanner_pass_sessions WHERE pass_id = $1`, passID) != 3 {
		t.Fatalf("one controller, one phone, three dates: %d phones", maxDevices)
	}
	pid := passID.String()

	// ── a phone pairs with the link, the card counts it, a press removes it ──
	if status, body := scPair(t, api, code, "Pixel 8", "Ана"); status != http.StatusCreated {
		t.Fatalf("pair with the pass code: %d %s", status, body)
	}
	card := manager.press("sp:v:"+pid, "телефонов: 1 из 1")
	if !strings.Contains(card, "Главный вход") || !strings.Contains(card, "включён") {
		t.Errorf("card:\n%s", card)
	}
	// The phone has the name the organizer gave, not the one typed in the app.
	if phones := manager.press("sp:dv:"+pid, "Телефоны контролёра"); strings.Contains(phones, "Ана") {
		t.Errorf("phones:\n%s", phones)
	}
	var devID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM scanner_devices WHERE pass_id = $1 AND revoked_at IS NULL`, passID).Scan(&devID); err != nil {
		t.Fatalf("no live phone on the pass: %v", err)
	}
	manager.press("sp:rv:"+devID.String(), "Убрать телефон?")
	if n := count(`SELECT count(*) FROM scanner_devices WHERE id = $1 AND revoked_at IS NULL`, devID); n != 1 {
		t.Fatal("phone was removed before confirmation")
	}
	manager.press("sp:rvyes:"+devID.String(), "Телефон убран")
	if n := count(`SELECT count(*) FROM scanner_devices WHERE id = $1 AND revoked_at IS NOT NULL`, devID); n != 1 {
		t.Fatalf("the phone was not removed")
	}
	manager.press("sp:rv:"+devID.String(), "уже убран") // a second press says so and changes nothing

	// ── extend the window by two hours ────────────────────────────────────────
	var before, after time.Time
	_ = pool.QueryRow(ctx, `SELECT valid_until FROM scanner_passes WHERE id = $1`, passID).Scan(&before)
	manager.press("sp:ex:"+pid+":2", "Работает до")
	_ = pool.QueryRow(ctx, `SELECT valid_until FROM scanner_passes WHERE id = $1`, passID).Scan(&after)
	if !after.Equal(before.Add(2 * time.Hour)) {
		t.Fatalf("valid_until moved from %s to %s, want +2h", before, after)
	}

	// ── turn off after confirmation, turn on with a new link; the old link dies ──
	manager.press("sp:off:"+pid, "Отключить контролёра?")
	if n := count(`SELECT count(*) FROM scanner_passes WHERE id = $1 AND revoked_at IS NULL`, passID); n != 1 {
		t.Fatal("pass was disabled before confirmation")
	}
	off := manager.press("sp:offyes:"+pid, "Контролёр отключён")
	if !strings.Contains(off, "24 часа") || !strings.Contains(off, "Включить и сделать новую ссылку") {
		t.Errorf("the turn-off text must say the phones still upload for 24 hours and how to turn it on:\n%s", off)
	}
	if n := count(`SELECT count(*) FROM scanner_passes WHERE id = $1 AND revoked_at IS NOT NULL`, passID); n != 1 {
		t.Fatal("the pass is not turned off")
	}
	mark = tg.mark()
	// "Send" and an old "New link" button say that the controller is off, and
	// leave it off.
	for _, data := range []string{"sp:snd:" + pid, "sp:ln:" + pid, "sp:lk:" + pid} {
		manager.press(data, "Контролёр выключен")
		if n := count(`SELECT count(*) FROM scanner_passes WHERE id = $1 AND revoked_at IS NOT NULL`, passID); n != 1 {
			t.Fatalf("%s turned the controller on", data)
		}
	}
	manager.press("sp:on:"+pid, "Новая ссылка готова")
	newCode := scCodeIn(t, qlSentSince(tg, mark, "Вы проверяете билеты на входе"))
	if newCode == code {
		t.Fatal("a new link must carry a new code")
	}
	if n := count(`SELECT count(*) FROM scanner_passes WHERE id = $1 AND revoked_at IS NULL`, passID); n != 1 {
		t.Fatal("the new link did not turn the pass on again")
	}
	if status, _ := scPair(t, api, code, "Old", "Old"); status != http.StatusNotFound {
		t.Errorf("the old link still pairs: %d", status)
	}
	if status, body := scPair(t, api, newCode, "Pixel 9", "Борис"); status != http.StatusCreated {
		t.Errorf("the new link does not pair: %d %s", status, body)
	}

	// ── another phone: the old one works until the new one connects ───────────
	manager.press("sp:ln:"+pid, "старый телефон проверяет билеты, пока не подключится новый")
	mark = tg.mark()
	manager.press("sp:lr:"+pid, "Новая ссылка готова")
	third := scCodeIn(t, qlSentSince(tg, mark, "Вы проверяете билеты на входе"))
	working := `SELECT count(*) FROM scanner_devices WHERE pass_id = $1 AND revoked_at IS NULL AND replaced_at IS NULL AND label = $2`
	if n := count(working, passID, "Pixel 9"); n != 1 {
		t.Fatal("the old phone stopped before the new one connected")
	}
	if status, body := scPair(t, api, third, "Pixel 10", ""); status != http.StatusCreated {
		t.Fatalf("the replacing link: %d %s", status, body)
	}
	if count(working, passID, "Pixel 9") != 0 || count(working, passID, "Pixel 10") != 1 {
		t.Fatal("the new phone did not take the place of the old one")
	}

	// ── a permanent controller: the name and the term; the link works 7 days ──
	manager.press("sp:ns", "Постоянный контролёр")
	manager.say("Ольга", "Как долго")
	mark = tg.mark()
	manager.press("sp:u:0", "Контролёр «Ольга» добавлен")
	if l := qlSentSince(tg, mark, "Вы проверяете билеты на входе"); len(l) != 1 || !strings.Contains(l[0], "7 дней") || !strings.Contains(l[0], "для одного телефона") {
		t.Errorf("the link of a permanent controller: %q", l)
	}
	if n := count(`SELECT count(*) FROM scanner_passes WHERE org_id = $1 AND kind = 'standing' AND valid_until IS NULL AND controller_name = 'Ольга'`, f.orgID); n != 1 {
		t.Fatal("the permanent controller was not made")
	}
	manager.press("sp:st", "Ольга")

	// ── the list shows the pass; the card of a stranger's pass is "gone" ─────
	manager.press("sp:l:"+ev, "Главный вход")
	manager.press("sp:v:"+uuid.NewString(), "больше нет")

	// ── Control app: the manager's own phone ─────────────────────────────────
	manager.press("scanner", "Сканер билетов")
	if !tg.waitButton(scManagerTG, "sp:me", 3*time.Second) {
		t.Fatal("the Scanner screen has no Control app button for the manager")
	}
	manager.press("sp:me", "Привяжите свой телефон")
	mark = tg.mark()
	manager.press("sp:pc", "Код работает один раз")
	own := scCodeIn(t, qlSentSince(tg, mark, "Ваш телефон"))
	if status, body := scPair(t, api, own, "Мой Pixel", ""); status != http.StatusCreated {
		t.Fatalf("pair with the organizer code: %d %s", status, body)
	}
	if status, _ := scPair(t, api, own, "Twice", ""); status != http.StatusNotFound {
		t.Errorf("an organizer code worked twice: %d", status)
	}
	// "My devices" shows only the organizer's phone, not the controllers'.
	mine := manager.press("sp:md", "Ваши телефоны")
	if !strings.Contains(mine, "Мой Pixel") || strings.Contains(mine, "Pixel 10") {
		t.Errorf("my devices:\n%s", mine)
	}
	var ownDev uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM scanner_devices WHERE org_id = $1 AND pass_id IS NULL AND revoked_at IS NULL`, f.orgID).Scan(&ownDev); err != nil {
		t.Fatalf("no organizer phone: %v", err)
	}
	manager.press("sp:rv:"+ownDev.String(), "Убрать телефон?")
	if n := count(`SELECT count(*) FROM scanner_devices WHERE id = $1 AND revoked_at IS NULL`, ownDev); n != 1 {
		t.Fatal("phone was removed before confirmation")
	}
	manager.press("sp:rvyes:"+ownDev.String(), "Телефон убран")
	if n := count(`SELECT count(*) FROM scanner_devices WHERE id = $1 AND revoked_at IS NOT NULL`, ownDev); n != 1 {
		t.Fatal("the organizer's phone was not removed")
	}

	// ── an agent: no button, and forged presses change nothing ───────────────
	passes := count(`SELECT count(*) FROM scanner_passes WHERE org_id = $1`, f.orgID)
	devices := count(`SELECT count(*) FROM scanner_devices WHERE org_id = $1 AND revoked_at IS NULL`, f.orgID)
	agentD.press("scanner", "Сканер билетов")
	if scHasButton(tg, scAgentTG, "sp:me") {
		t.Error("an agent sees the Control app button")
	}
	for _, data := range []string{"sp:l:" + ev, "sp:n:" + ev, "sp:off:" + pid, "sp:ln:" + pid, "sp:pc", "sp:rv:" + uuid.NewString()} {
		agentD.press(data, "Ваша роль")
	}
	if n := count(`SELECT count(*) FROM scanner_passes WHERE org_id = $1`, f.orgID); n != passes {
		t.Errorf("an agent changed the passes: %d -> %d", passes, n)
	}
	if n := count(`SELECT count(*) FROM scanner_devices WHERE org_id = $1 AND revoked_at IS NULL`, f.orgID); n != devices {
		t.Errorf("an agent changed the devices: %d -> %d", devices, n)
	}
	if n := count(`SELECT count(*) FROM scanner_passes WHERE id = $1 AND revoked_at IS NULL`, passID); n != 1 {
		t.Error("an agent turned the pass off")
	}
}
