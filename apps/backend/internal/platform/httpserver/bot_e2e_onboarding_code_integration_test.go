//go:build integration

package httpserver

// The organizer application in the bot after its e-mailed link was opened in a
// browser: the chat still asks for the code, refuses a wrong one, goes on after
// the right one, and names only the e-mail when the Telegram account works for
// another person.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventbot"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/onboarding"
)

func TestBotE2E_OnboardingLinkFirstThenCode(t *testing.T) {
	pool := onboardingIntegrationPool(t)
	srv := buildBotIntegrationServerCfg(t, pool, func(c *config.Config) {
		c.OnboardingEnabled = true
		c.OnboardingSiteURL = "https://site.bot.test"
	})
	api := httptest.NewServer(srv.router)
	defer api.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const tgUser = int64(9102)
	email := fmt.Sprintf("onb-code-%d@arena-integration.test", time.Now().UnixNano())
	other := uuid.New()
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM worker_jobs WHERE payload->>'email' = $1`, email)
		_, _ = pool.Exec(bg, `DELETE FROM onboarding_applications WHERE applicant_email = $1`, email)
		_, _ = pool.Exec(bg, `DELETE FROM bot_telegram_links WHERE telegram_user_id = $1`, tgUser)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, other)
	})

	code, body := onbDo(t, api.Client(), http.MethodPost, api.URL+"/v1/bot/onboarding/applications", botTestServiceToken,
		fmt.Sprintf(`{"telegram_user_id":%d,"first_name":"Ana","last_name":"Li","phone":"+34600111222","email":%q,"locale":"ru"}`, tgUser, email), nil)
	if code != http.StatusCreated {
		t.Fatalf("start: %d %s", code, body)
	}
	svc := onboarding.New(onboarding.Options{Pool: pool})
	if err := svc.Resume(ctx, email); err != nil {
		t.Fatal(err)
	}
	var link, mailed string
	if err := pool.QueryRow(ctx, `SELECT payload->>'token' FROM worker_jobs WHERE job_type = 'onboarding.email' AND payload->>'email' = $1 AND payload->>'kind' = 'confirm'`, email).Scan(&link); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT payload->>'code' FROM worker_jobs WHERE job_type = 'onboarding.email' AND payload->>'email' = $1 AND payload->>'kind' = 'code'`, email).Scan(&mailed); err != nil {
		t.Fatal(err)
	}
	st, err := svc.Confirm(ctx, link)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SaveAnswers(ctx, st.App.ID, st.AccessToken, map[string]any{"org_name": "Site Answer Events"}); err != nil {
		t.Fatal(err)
	}

	// The routes answer an unconfirmed draft without the website's answers.
	code, body = onbDo(t, api.Client(), http.MethodGet, fmt.Sprintf("%s/v1/bot/onboarding/application?telegram_user_id=%d", api.URL, tgUser), botTestServiceToken, "", nil)
	var seen struct {
		Application struct {
			EmailConfirmed bool           `json:"email_confirmed"`
			Answers        map[string]any `json:"answers"`
		} `json:"application"`
	}
	if err := json.Unmarshal([]byte(body), &seen); err != nil || code != http.StatusOK || seen.Application.EmailConfirmed || len(seen.Application.Answers) != 0 {
		t.Fatalf("application for the chat: %d %s", code, body)
	}

	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatal(err)
	}
	tg := newStubTelegram(t)
	tg.restartGap()
	bot, err := eventbot.New(eventbot.Options{
		Token:             "123:test-token",
		Queries:           gen.New(pool),
		Arena:             eventbot.NewArenaClient(api.URL, botTestServiceToken, api.Client()),
		Minter:            eventbot.NewTokenMinter(botTestJWTSecret, botTestJWTIssuer, botTestJWTAudience),
		Texts:             eventbot.NewTexts(bundle),
		TelegramServerURL: tg.srv.URL,
		HTTPClient:        tg.srv.Client(),
		SelfOnboarding:    true,
		NoticeEvery:       200 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = bot.Run(ctx) }()
	say := func(update, needle string) {
		t.Helper()
		m := tg.mark()
		tg.push(update)
		tg.waitSince(t, m, needle)
	}

	say(e2eMessageAs(tgUser, "/start"), "6-значный код")
	wrong := "000000"
	if mailed == wrong {
		wrong = "111111"
	}
	say(e2eMessageAs(tgUser, wrong), "Код неверный")
	say(e2eMessageAs(tgUser, mailed), "готово на")

	// Approved, but this Telegram account works for another person.
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`, other, "other-"+email); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO bot_telegram_links (telegram_user_id, user_id, locale) VALUES ($1, $2, 'ru')`, tgUser, other); err != nil {
		t.Fatal(err)
	}
	m := tg.mark()
	if _, err := pool.Exec(ctx, `UPDATE onboarding_applications SET status = 'approved', updated_at = now() WHERE id = $1`, st.App.ID); err != nil {
		t.Fatal(err)
	}
	tg.waitSince(t, m, "отправили его на ваш e-mail")
}
