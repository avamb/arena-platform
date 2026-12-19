//go:build integration

package httpserver

// End-to-end proof of the photos and videos of a TOUR in the bot (migration
// 0255) through the real router, the real bot and the stub Telegram: the
// owner opens the tour screen of an event in a tour, presses "Photos & videos
// of the tour" (sr:m:<event>), sees a menu of two parts, adds photos (the bot
// downloads them from Telegram, stores them as event_series media objects and
// attaches them to the tour), moves one, deletes one with a question, adds
// video links (a bad one refused in words) up to the limit of ten and hears
// the refusal; Back returns to the tour screen. The agent sees the screens
// without a button that changes anything and a forged press writes nothing; a
// user of another organization cannot open them. Every effect is read from
// the database.

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

const (
	tmOwnerTG    = int64(91711)
	tmAgentTG    = int64(91713)
	tmOutsiderTG = int64(91714)
)

func TestBotE2E_SeriesMaterials(t *testing.T) {
	pool := onboardingIntegrationPool(t)
	ctx := context.Background()
	f := newBotInviteFixture(t, pool)
	other := newBotInviteFixture(t, pool)
	srv := buildBotIntegrationServer(t, pool)
	api := httptest.NewServer(srv.router)
	defer api.Close()
	linkECBotUser(t, f, srv, tmOwnerTG, "owner")
	linkECBotUser(t, other, srv, tmOutsiderTG, "owner")
	q := gen.New(pool)
	agent, err := q.InsertUser(ctx, f.newEmail("agent"), "x", "ru")
	if err != nil {
		t.Fatalf("InsertUser agent: %v", err)
	}
	if _, err := q.InsertMembership(ctx, agent.ID, f.orgID, "agent"); err != nil {
		t.Fatalf("InsertMembership agent: %v", err)
	}
	if _, err := q.UpsertBotTelegramLink(ctx, tmAgentTG, agent.ID, nil, "ru", &f.orgID); err != nil {
		t.Fatalf("link agent: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM bot_telegram_links WHERE telegram_user_id = $1`, tmAgentTG)
	})

	suffix := uuid.NewString()[:6]
	seriesID := uuid.New()
	seriesName := "TM Tour " + suffix
	if _, err := pool.Exec(ctx, `INSERT INTO event_series (id, org_id, slug, name) VALUES ($1, $2, $3, $4)`,
		seriesID, f.orgID, "tm-tour-"+suffix, seriesName); err != nil {
		t.Fatalf("tour fixture: %v", err)
	}
	eventID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO events (id, org_id, name, status, visibility, slug, series_id) VALUES ($1, $2, $3, 'published', 'public', $4, $5)`,
		eventID, f.orgID, "TM Show "+suffix, "tm-show-"+suffix, seriesID); err != nil {
		t.Fatalf("event fixture: %v", err)
	}
	t.Cleanup(func() {
		c := context.Background()
		for _, sql := range []string{
			`DELETE FROM bot_dialogs WHERE org_id = $1`,
			`DELETE FROM events WHERE org_id = $1`,
			`DELETE FROM event_series WHERE org_id = $1`, // the photos and videos cascade with the tour
			`DELETE FROM media_objects WHERE org_id = $1`,
			`DELETE FROM audit_events WHERE metadata->>'org_id' = $1::text`,
		} {
			if _, err := pool.Exec(c, sql, f.orgID); err != nil {
				t.Logf("series materials cleanup: %s: %v", sql, err)
			}
		}
	})

	tg := newStubTelegram(t)
	tg.poster = e2eWizardPoster(t) // every file id serves this picture
	startPromoTestBot(t, pool, api, tg)
	owner := ecDriver{t, tg, tmOwnerTG}
	agentU := ecDriver{t, tg, tmAgentTG}
	outsider := ecDriver{t, tg, tmOutsiderTG}

	count := func(table string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE series_id = $1`, seriesID).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}
	str := func(sql string, args ...any) string {
		t.Helper()
		var s *string
		if err := pool.QueryRow(ctx, sql, args...).Scan(&s); err != nil {
			t.Fatalf("query %q: %v", sql, err)
		}
		if s == nil {
			return "<nil>"
		}
		return *s
	}
	photo := func(d ecDriver, caption, expect string) string {
		t.Helper()
		m := tg.mark()
		tg.push(e2ePhotoAs(d.id, caption))
		return tg.waitSince(t, m, expect)
	}
	labels := func(d ecDriver) []string {
		t.Helper()
		id, _, _ := tg.lastOf(d.id)
		return tg.labelsOf(id)
	}
	hasLabel := func(d ecDriver, want string) bool {
		for _, l := range labels(d) {
			if strings.Contains(l, want) {
				return true
			}
		}
		return false
	}
	noButton := func(d ecDriver, who string, data ...string) {
		t.Helper()
		_, _, kb := tg.lastOf(d.id)
		for _, want := range data {
			if hasPrefixData(kb, want) {
				t.Errorf("%s must not see the button %q: %v", who, want, kb)
			}
		}
	}
	ev := eventID.String()

	// ── the tour screen offers the button, the menu has two parts ─────────────
	owner.press("sr:e:"+ev, seriesName)
	_, _, kb := tg.lastOf(tmOwnerTG)
	if !hasPrefixData(kb, "sr:m:"+ev) {
		t.Fatalf("the tour screen lacks the photos button: %v", kb)
	}
	text := owner.press("sr:m:"+ev, "Фото и видео тура")
	if !strings.Contains(text, seriesName) {
		t.Errorf("menu lacks the tour name:\n%s", text)
	}
	for _, want := range []string{"Фото 0/30", "Видео 0/10", "К туру"} {
		if !hasLabel(owner, want) {
			t.Errorf("menu lacks the button %q: %v", want, labels(owner))
		}
	}
	for _, absent := range []string{"Карта", "Фотоотчёт", "Где ещё купить"} {
		if hasLabel(owner, absent) {
			t.Errorf("a tour menu must not offer %q: %v", absent, labels(owner))
		}
	}

	// ── photos: add two, move, delete ─────────────────────────────────────────
	owner.press("mt:s:g", "Фото пока нет")
	owner.press("mt:a", "Пришлите фото")
	owner.say("просто текст", "Сейчас я жду фото")
	if n := count("event_series_photos"); n != 0 {
		t.Fatalf("a text where a photo is asked must add nothing, got %d", n)
	}
	photo(owner, "Первый город", "Добавлено. 1 из 30")
	photo(owner, "", "Добавлено. 2 из 30")
	if n := count("event_series_photos"); n != 2 {
		t.Fatalf("tour photos = %d, want 2", n)
	}
	if got := str(`SELECT m.owner_type || '/' || m.content_type FROM event_series_photos p JOIN media_objects m ON m.id = p.media_id WHERE p.series_id = $1 AND p.position = 0`, seriesID); got != "event_series/image/png" {
		t.Errorf("first photo media = %s", got)
	}
	text = owner.press("mt:s:g", "странице тура")
	for _, want := range []string{"1. Первый город", "2 из 30", seriesName} {
		if !strings.Contains(text, want) {
			t.Errorf("photo list lacks %q:\n%s", want, text)
		}
	}
	owner.press("mt:o:1", "Фото 2 из 2")
	owner.press("mt:u", "Перенесено")
	if got := str(`SELECT caption FROM event_series_photos WHERE series_id = $1 AND position = 1`, seriesID); got != "Первый город" {
		t.Errorf("after moving the second photo up, the captioned one is second, got %s", got)
	}
	owner.press("mt:x", "Удалить это фото со страницы тура")
	if n := count("event_series_photos"); n != 2 {
		t.Fatalf("the question alone must delete nothing, rows = %d", n)
	}
	owner.press("mt:y", "Удалено")
	if n := count("event_series_photos"); n != 1 {
		t.Fatalf("tour photos after delete = %d, want 1", n)
	}

	// ── videos: a bad link refused, then up to the limit of ten ───────────────
	owner.press("mt:m", "Фото и видео тура")
	owner.press("mt:s:v", "Видео пока нет")
	owner.press("mt:a", "Пришлите ссылку на видео")
	owner.say("не ссылка", "не подходит")
	owner.say("youtu.be/dQw4w9WgXcQ", "Добавлено")
	if got := str(`SELECT provider || ' ' || url FROM event_series_videos WHERE series_id = $1`, seriesID); got != "youtube https://youtu.be/dQw4w9WgXcQ" {
		t.Errorf("video = %q", got)
	}
	for i := 2; i <= 10; i++ {
		owner.press("mt:a", "Пришлите ссылку на видео")
		owner.say(fmt.Sprintf("https://example.com/v%d", i), "Добавлено")
	}
	if n := count("event_series_videos"); n != 10 {
		t.Fatalf("tour videos = %d, want 10", n)
	}
	noButton(owner, "owner with full videos", "mt:a")
	owner.press("mt:a", "Этот раздел заполнен") // a stale or forged press
	if n := count("event_series_videos"); n != 10 {
		t.Fatalf("full videos took another link: %d", n)
	}

	// ── Back from the menu returns to the tour screen ─────────────────────────
	owner.press("mt:m", "Фото и видео тура")
	owner.press("sr:e:"+ev, seriesName)

	// A press elsewhere ends the dialog: a photo sent after it is not taken.
	owner.press("home", "")
	tg.push(e2ePhotoAs(tmOwnerTG, ""))
	time.Sleep(600 * time.Millisecond)
	if n := count("event_series_photos"); n != 1 {
		t.Fatalf("a photo after the dialog ended was added: %d", n)
	}

	// ── the agent looks, a forged press writes nothing ────────────────────────
	agentU.press("sr:m:"+ev, "Вы можете смотреть материалы")
	agentU.press("mt:s:g", "странице тура")
	noButton(agentU, "an agent", "mt:a")
	agentU.press("mt:o:0", "Фото 1 из 1")
	noButton(agentU, "an agent", "mt:x", "mt:u", "mt:d", "mt:c")
	for _, forged := range []string{"mt:x", "mt:y", "mt:u", "mt:cx", "mt:a"} {
		agentU.press(forged, "Вы можете смотреть материалы")
	}
	tg.push(e2ePhotoAs(tmAgentTG, "подделка"))
	time.Sleep(600 * time.Millisecond)
	if n := count("event_series_photos"); n != 1 {
		t.Fatalf("an agent changed the tour photos: %d rows", n)
	}

	// ── another organization cannot open this tour's photos ───────────────────
	outsider.press("sr:m:"+ev, "Не найдено")
	if n := count("event_series_videos"); n != 10 {
		t.Fatalf("tour videos changed: %d", n)
	}
}
