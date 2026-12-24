//go:build integration

package httpserver

import (
	"context"
	"encoding/base64"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
)

// The "Ads and sales" screens of the bot against the real server: the owner
// walks the organization funnel (empty and with data), its sources, the event
// funnel with its session picker and the clicks to box offices, and changes the
// period; a manager reads the funnel but has no ad account.
func TestBotE2E_SalesFunnelScreens(t *testing.T) {
	pool := onboardingIntegrationPool(t)
	f := newBotInviteFixture(t, pool)
	srv := buildBotIntegrationServerCfg(t, pool, func(c *config.Config) {
		// The ad account button needs the Meta connection switched on.
		c.MetaAppID, c.MetaAppSecret, c.MetaLoginConfigID = "app", "secret", "cfg"
		c.MetaGraphVersion = "v23.0"
		c.MetaOAuthRedirectURL = "https://app.bot.test/v1/integrations/meta/callback"
		c.MetaTokenEncKey = "v1:" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	})
	api := httptest.NewServer(srv.router)
	defer api.Close()
	linkECBotUser(t, f, srv, ecOwnerTG, "owner")
	linkECBotUser(t, f, srv, ecManagerTG, "manager")
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Cleanup(func() {
		for _, stmt := range []string{
			`DELETE FROM outbound_clicks_daily WHERE org_id = $1`,
			`DELETE FROM sales_funnel_daily WHERE org_id = $1`,
			`DELETE FROM org_meta_connections WHERE org_id = $1`,
			`DELETE FROM sessions WHERE event_id IN (SELECT id FROM events WHERE org_id = $1)`,
			`DELETE FROM events WHERE org_id = $1`,
			`DELETE FROM venues WHERE org_id = $1`,
		} {
			if _, err := pool.Exec(ctx, stmt, f.orgID); err != nil {
				t.Logf("cleanup: %s: %v", stmt, err)
			}
		}
	})

	event, session, venue := uuid.New(), uuid.New(), uuid.New()
	start := time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Hour)
	exec(`INSERT INTO venues (id, org_id, name, timezone) VALUES ($1, $2, 'Funnel Hall', 'Europe/Prague')`, venue, f.orgID)
	exec(`INSERT INTO events (id, org_id, name, status, visibility) VALUES ($1, $2, 'Funnel Show', 'published', 'public')`, event, f.orgID)
	exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, currency, currency_source)
	      VALUES ($1, $2, $3, $4, $4::timestamptz + interval '2 hours', 5, 'scheduled', 'EUR', 'override')`, session, event, venue, start)
	exec(`INSERT INTO org_meta_connections (org_id, meta_user_id, access_token_enc) VALUES ($1, 'mu', 'sealed')`, f.orgID)

	tg := newStubTelegram(t)
	stop := startDialogTestBot(t, pool, api, tg)
	defer func() { stop() }()
	owner := ecDriver{t, tg, ecOwnerTG}
	manager := ecDriver{t, tg, ecManagerTG}

	ev := event.String()
	orgFunnel := "fn:m:30:0:1:o"
	evFunnel := "fn:m:30:0:1:" + ev

	// screen checks the newest message: its text and its buttons.
	screen := func(who string, chat int64, title string, texts, buttons []string) []string {
		t.Helper()
		text, data, _ := menuScreen(t, tg, who, chat, title)
		for _, want := range texts {
			if !strings.Contains(text, want) {
				t.Errorf("%s: %s lacks %q:\n%s", who, title, want, text)
			}
		}
		for _, want := range buttons {
			if !containsData(data, want) {
				t.Errorf("%s: %s lacks the button %q (has %v)", who, title, want, data)
			}
		}
		return data
	}
	own := func(title string, texts, buttons []string) []string {
		t.Helper()
		return screen("владелец", ecOwnerTG, title, texts, buttons)
	}

	// ── the section and the empty organization funnel
	owner.say("/start", "Что будем делать?")
	owner.press("mn:ads", "Реклама и продажи")
	own("раздел", nil, []string{orgFunnel, "fn:e:1", "ma:h", "home"})
	owner.press(orgFunnel, "Воронка по всей организации")
	own("пустая воронка организации", []string{"пока ничего не посчитано"},
		[]string{"fn:m:1:0:1:o", "fn:m:7:0:1:o", "fn:m:90:0:1:o", "mn:ads", "home"})

	// ── data of three days ago: in 7 and 30 days, not in today
	exec(`INSERT INTO sales_funnel_daily (org_id, event_id, day, step, surface, utm_source, utm_campaign, hits)
	      VALUES ($1, $2, current_date - 3, 'view', 'widget', 'facebook', 'autumn', 18),
	             ($1, $2, current_date - 3, 'session_open', 'widget', 'facebook', 'autumn', 9),
	             ($1, $2, current_date - 3, 'outbound_click', 'external_site', 'facebook', 'autumn', 5),
	             ($1, $2, current_date - 3, 'view', 'external_site', '', '', 10)`, f.orgID, event)
	exec(`INSERT INTO outbound_clicks_daily (org_id, event_id, day, seller, hits) VALUES ($1, $2, current_date - 3, 'Karabas', 5)`, f.orgID, event)

	owner.press("fn:m:7:0:1:o", "Увидели мероприятие")
	own("организация, 7 дней", []string{"Увидели мероприятие: <b>28</b>", "Открыли сеанс: <b>9</b>"}, []string{"fn:s:7:0:1:o"})
	owner.press("fn:s:7:0:1:o", "Кампания: autumn")
	own("источники", []string{"Откуда пришли покупатели", "Увидели мероприятие: 18"}, []string{"fn:m:7:0:1:o", "home"})
	owner.press("fn:m:7:0:1:o", "Увидели мероприятие")
	owner.press("fn:m:1:0:1:o", "пока ничего не посчитано")
	owner.press("fn:m:90:0:1:o", "Увидели мероприятие")

	// ── one event: picker, funnel, period, session, clicks
	owner.press("mn:ads", "Реклама и продажи")
	owner.press("fn:e:1", "Выберите мероприятие.")
	own("выбор мероприятия", nil, []string{evFunnel, "mn:ads"})
	owner.press(evFunnel, "Воронка продаж: Funnel Show")
	own("воронка мероприятия", []string{"Увидели мероприятие: <b>28</b>"},
		[]string{"fn:p:30:0:1:" + ev, "fn:c:30:0:1:" + ev, "fn:s:30:0:1:" + ev, "ec:g:" + ev + ":" + "s"})
	owner.press("fn:m:1:0:1:"+ev, "пока ничего не посчитано")
	owner.press("fn:m:7:0:1:"+ev, "Увидели мероприятие")
	owner.press("fn:s:7:0:1:"+ev, "Кампания: autumn")
	owner.press("fn:c:7:0:1:"+ev, "Переходов на кассы: <b>5</b>")
	own("переходы на кассы", []string{"Karabas: 5"}, []string{"fn:m:7:0:1:" + ev})

	key := session.String()[28:]
	owner.press("fn:p:7:0:1:"+ev, "Выберите сеанс.")
	own("выбор сеанса", nil, []string{"fn:m:7:0:1:" + ev, "fn:m:7:" + key + ":1:" + ev})
	owner.press("fn:m:7:"+key+":1:"+ev, "Сеанс: ")
	owner.press("fn:m:30:"+key+":1:"+ev, "Сеанс: ")

	// ── the manager: the funnel yes, the ad account no
	manager.say("/start", "Что будем делать?")
	manager.press("mn:ads", "Реклама и продажи")
	mdata := screen("менеджер", ecManagerTG, "раздел", nil, []string{orgFunnel, "fn:e:1"})
	if dataWithPrefix(mdata, "ma:") != "" {
		t.Errorf("the manager sees the ad account: %v", mdata)
	}
	manager.press(orgFunnel, "Увидели мероприятие")
	manager.press("fn:e:1", "Выберите мероприятие.")
	manager.press(evFunnel, "Увидели мероприятие")
	manager.press("fn:c:30:0:1:"+ev, "Переходов на кассы")
	manager.press("ma:h", "Ваша роль в этой организации") // a made-up press is refused
}
