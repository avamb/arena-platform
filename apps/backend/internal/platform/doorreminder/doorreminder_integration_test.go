//go:build integration

// The door reminder against a migrated database and a stub Telegram. Each test
// works on its own day far in the future, so the dates of other tests are never
// due. Skips when DATABASE_URL is unset.
package doorreminder

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesnotify"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// tgStub answers sendMessage and records what each chat got.
type tgStub struct {
	mu     sync.Mutex
	got    map[string][]string
	status map[string]int // chat -> HTTP status to fail with
}

func (s *tgStub) serve(w http.ResponseWriter, r *http.Request) {
	var p struct {
		ChatID string `json:"chat_id"`
		Text   string `json:"text"`
	}
	_ = json.NewDecoder(r.Body).Decode(&p)
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if code := s.status[p.ChatID]; code != 0 {
		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"ok":false,"description":"stub","parameters":{"retry_after":1}}`)
		return
	}
	s.got[p.ChatID] = append(s.got[p.ChatID], p.Text)
	_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":7}}`)
}

func (s *tgStub) texts(chat string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.got[chat]...)
}

func (s *tgStub) fail(chat string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status[chat] = status
}

type fix struct {
	t    *testing.T
	pool *pgxpool.Pool
	tg   *tgStub
	job  *Job
	now  time.Time
}

func newFix(t *testing.T) *fix {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	stub := &tgStub{got: map[string][]string{}, status: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(stub.serve))
	t.Cleanup(srv.Close)
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatal(err)
	}
	return &fix{
		t: t, pool: pool, tg: stub,
		job: New(Options{Pool: pool, Sender: salesnotify.NewTelegramSender("1:x", srv.URL), Bundle: bundle,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}),
		now: time.Date(2100, 1, 1, 12, 0, 0, 0, time.UTC).AddDate(0, 0, 3*rand.IntN(30000)), //nolint:gosec // a test day
	}
}

func (f *fix) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

type org struct{ id, venue, event uuid.UUID }

func (f *fix) org(name string) org {
	f.t.Helper()
	o := org{uuid.New(), uuid.New(), uuid.New()}
	f.t.Cleanup(func() {
		sessions := `(SELECT s.id FROM sessions s JOIN events e ON e.id = s.event_id WHERE e.org_id = $1)`
		for _, q := range []string{
			`DELETE FROM tickets WHERE session_id IN ` + sessions,
			`DELETE FROM complimentary_issuances WHERE org_id = $1`,
			`DELETE FROM scanner_copy_journal WHERE session_id IN ` + sessions,
			`DELETE FROM sessions WHERE id IN ` + sessions,
			`DELETE FROM events WHERE org_id = $1`,
			`DELETE FROM venues WHERE org_id = $1`,
			`DELETE FROM organizations WHERE id = $1`,
		} {
			if _, err := f.pool.Exec(context.Background(), q, o.id); err != nil {
				f.t.Logf("cleanup %s: %v", q, err)
			}
		}
	})
	f.exec(`INSERT INTO organizations (id, name, slug) VALUES ($1, $2, $3)`, o.id, name, "doorrem-"+o.id.String()[:12])
	f.exec(`INSERT INTO venues (id, org_id, name, timezone) VALUES ($1, $2, 'Hall', 'Europe/Madrid')`, o.venue, o.id)
	f.exec(`INSERT INTO events (id, org_id, name, status) VALUES ($1, $2, 'Show', 'published')`, o.event, o.id)
	return o
}

// date adds a date starting in after now, with one valid ticket unless tickets
// is false.
func (f *fix) date(o org, in time.Duration, tickets bool) uuid.UUID {
	f.t.Helper()
	id, tier := uuid.New(), uuid.New()
	start := f.now.Add(in)
	f.exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, currency, currency_source, status)
	        VALUES ($1, $2, $3, $4, $5, 100, 'EUR', 'override', 'scheduled')`, id, o.event, o.venue, start, start.Add(2*time.Hour))
	f.exec(`INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, currency) VALUES ($1, $2, 'General', 'fixed', 'EUR')`, tier, id)
	if tickets {
		iss := uuid.New()
		f.exec(`INSERT INTO complimentary_issuances (id, org_id, session_id, tier_id, qty, batch_id) VALUES ($1, $2, $3, $4, 1, $5)`, iss, o.id, id, tier, "doorrem-"+iss.String())
		f.exec(`INSERT INTO tickets (id, session_id, tier_id, status, complimentary_issuance_id, issued_at) VALUES ($1, $2, $3, 'active', $4, now())`, uuid.New(), id, tier, iss)
	}
	return id
}

// member adds an active member with a bot link and answers the user and chat.
func (f *fix) member(o org, role, locale string) (uuid.UUID, string) {
	f.t.Helper()
	u := uuid.New()
	chatID := 5_000_000_000_000 + rand.Int64N(1_000_000_000_000) //nolint:gosec // a test chat
	f.exec(`INSERT INTO users (id, email, password_hash, email_verified_at) VALUES ($1, $2, 'x', now())`, u, "doorrem+"+u.String()[:12]+"@example.com")
	f.t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, u) })
	f.exec(`INSERT INTO memberships (user_id, org_id, role, status) VALUES ($1, $2, $3, 'active')`, u, o.id, role)
	f.exec(`INSERT INTO bot_telegram_links (telegram_user_id, user_id, locale) VALUES ($1, $2, $3)`, chatID, u, locale)
	return u, itoa(chatID)
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

// run is one pass of the job; it fails the test on an error unless wantErr.
func (f *fix) run(wantErr bool) int {
	f.t.Helper()
	n, err := f.job.RunOnce(context.Background(), f.now)
	if (err != nil) != wantErr {
		f.t.Fatalf("RunOnce: %v, want an error: %v", err, wantErr)
	}
	return n
}

func (f *fix) want(chat string, n int, about string) []string {
	f.t.Helper()
	got := f.tg.texts(chat)
	if len(got) != n {
		f.t.Fatalf("%s: %d messages, want %d: %q", about, len(got), n, got)
	}
	return got
}

func (f *fix) claims(user uuid.UUID) (n int) {
	f.t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM scanner_reminders WHERE user_id = $1`, user).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fix) standing(o org, name string) {
	f.t.Helper()
	ctx := context.Background()
	id, err := scannerapp.CreatePass(ctx, f.pool, scannerapp.CreatePassParams{OrgID: o.id, ControllerName: name, Kind: scannerapp.PassKindStanding, MaxDevices: 1}, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	code, err := scannerapp.IssuePassCode(ctx, f.pool, o.id, id, nil, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	f.pair(code.Code)
}

func (f *fix) pair(code string) {
	f.t.Helper()
	if _, err := scannerapp.Pair(context.Background(), f.pool, scannerapp.PairParams{Code: code, Platform: scannerapp.PlatformAndroid, DeviceLabel: "Pixel"}, f.now); err != nil {
		f.t.Fatal(err)
	}
}

func TestReminder_DayOnceForOwnersAndManagersOnly(t *testing.T) {
	f := newFix(t)
	a, b := f.org("Org A"), f.org("Org B")
	f.date(a, 23*time.Hour, true)
	f.date(a, 22*time.Hour, true)
	f.standing(a, "Olga")
	owner, ownerChat := f.member(a, "org_admin", "ru")
	_, managerChat := f.member(a, "organizer", "es")
	_, agentChat := f.member(a, "agent", "ru")
	_, otherChat := f.member(b, "org_admin", "ru")
	gone, goneChat := f.member(a, "organizer", "ru")
	f.exec(`UPDATE memberships SET status = 'suspended' WHERE user_id = $1`, gone)
	_, unlinkedChat := f.member(a, "organizer", "ru")
	f.exec(`UPDATE bot_telegram_links SET revoked_at = now() WHERE telegram_user_id = $1::text::bigint`, unlinkedChat)

	if n := f.run(false); n != 2 {
		t.Fatalf("%d people, want 2", n)
	}
	if n := f.run(false); n != 0 {
		t.Fatalf("second run told %d people", n)
	}
	text := f.want(ownerChat, 1, "owner")[0]
	if !strings.Contains(text, "Скоро вход на мероприятие") || strings.Count(text, "<b>Show</b>") != 2 || strings.Count(text, "Olga") != 1 {
		t.Fatalf("two dates in one message, the permanent controller once:\n%s", text)
	}
	if got := f.want(managerChat, 1, "manager")[0]; !strings.Contains(got, "Controladores permanentes") {
		t.Fatalf("the manager's language:\n%s", got)
	}
	f.want(agentChat, 0, "agent")
	f.want(otherChat, 0, "another organization")
	f.want(goneChat, 0, "former manager")
	f.want(unlinkedChat, 0, "revoked link")
	if n := f.claims(owner); n != 2 {
		t.Fatalf("%d claims, want 2", n)
	}
}

func TestReminder_SkipsDates(t *testing.T) {
	f := newFix(t)
	o := f.org("Org")
	_, chat := f.member(o, "org_admin", "en")
	cancelled, external, draft, refunded := f.date(o, 22*time.Hour, true), f.date(o, 22*time.Hour, true), f.date(o, 22*time.Hour, true), f.date(o, 22*time.Hour, true)
	f.exec(`UPDATE sessions SET status = 'cancelled' WHERE id = $1`, cancelled)
	f.exec(`UPDATE sessions SET sales_mode = 'external', external_ticket_url = 'https://tickets.example.test/x', external_seller_name = 'Box office' WHERE id = $1`, external)
	f.exec(`UPDATE sessions SET status = 'draft' WHERE id = $1`, draft)
	f.exec(`UPDATE tickets SET status = 'cancelled' WHERE session_id = $1`, refunded)
	f.date(o, 22*time.Hour, false)
	f.date(o, 25*time.Hour, true) // not yet
	f.date(o, 10*time.Hour, true) // between the windows
	if n := f.run(false); n != 0 {
		t.Fatalf("%d people told", n)
	}
	f.want(chat, 0, "nothing is due")

	// The doors time decides, not the start.
	early := f.date(o, 25*time.Hour, true)
	f.exec(`UPDATE sessions SET doors_open_at = start_at - interval '2 hours' WHERE id = $1`, early)
	f.run(false)
	f.want(chat, 1, "doors in 23 hours")
}

func TestReminder_SoonOnlyWithoutPhones(t *testing.T) {
	f := newFix(t)
	none, permanent, own := f.org("None"), f.org("Permanent"), f.org("Own")
	_, noneChat := f.member(none, "organizer", "ru")
	_, permanentChat := f.member(permanent, "organizer", "ru")
	ownUser, ownChat := f.member(own, "org_admin", "ru")
	for _, o := range []org{none, permanent, own} {
		f.date(o, 2*time.Hour, true)
	}
	f.standing(permanent, "Olga")
	code, err := scannerapp.IssueOrganizerCode(context.Background(), f.pool, own.id, ownUser, f.now)
	if err != nil {
		t.Fatal(err)
	}
	f.pair(code.Code)

	f.run(false)
	if got := f.want(noneChat, 1, "no phone")[0]; !strings.Contains(got, "телефон для проверки билетов не подключён") {
		t.Fatalf("text:\n%s", got)
	}
	f.want(permanentChat, 0, "a permanent controller's phone")
	f.want(ownChat, 0, "the organizer's own phone")
	if n := f.claims(ownUser); n != 0 {
		t.Fatalf("a silenced reminder is not a sent one: %d claims", n)
	}

	// The phone is gone while the window is open: now it is said.
	f.exec(`UPDATE scanner_devices SET revoked_at = $2, revoke_reason = 'self_unpaired' WHERE org_id = $1`, own.id, f.now)
	f.run(false)
	f.want(ownChat, 1, "the own phone was removed")
	f.want(noneChat, 1, "told once")
}

// f.now is noon UTC, so 23 hours later is 12:00 in Madrid (or 13:00) of the
// next day.
func TestReminder_DayTakesTheWholeCalendarDay(t *testing.T) {
	f := newFix(t)
	o, other := f.org("Org"), f.org("Other")
	user, chat := f.member(o, "org_admin", "en")
	_, otherChat := f.member(other, "org_admin", "en")
	f.date(o, 23*time.Hour, true)
	f.date(o, 31*time.Hour, true)  // the evening show of the same day
	f.date(o, 37*time.Hour, true)  // after midnight in Madrid: the next day
	f.date(o, 30*time.Hour, false) // no tickets
	cancelled := f.date(o, 32*time.Hour, true)
	f.exec(`UPDATE sessions SET status = 'cancelled' WHERE id = $1`, cancelled)
	f.date(other, 31*time.Hour, true) // nothing of its own is due
	f.run(false)
	if got := f.want(chat, 1, "the day")[0]; strings.Count(got, "<b>Show</b>") != 2 {
		t.Fatalf("both shows of the day, nothing else:\n%s", got)
	}
	f.want(otherChat, 0, "another organization")
	if n := f.claims(user); n != 2 {
		t.Fatalf("%d claims, want 2", n)
	}
	// The evening show enters its own window later: it was told already.
	f.now = f.now.Add(8 * time.Hour)
	f.run(false)
	f.want(chat, 1, "the evening show")
	// A show added to the day afterwards waits for its own window.
	f.date(o, 25*time.Hour, true) // next day, 21:00 UTC
	f.run(false)
	f.want(chat, 1, "not due yet")
}

func TestReminder_SoonStaysPerDate(t *testing.T) {
	f := newFix(t)
	o := f.org("Org")
	_, chat := f.member(o, "org_admin", "en")
	f.date(o, 2*time.Hour, true)
	f.date(o, 6*time.Hour, true)
	f.run(false)
	if got := f.want(chat, 1, "soon")[0]; strings.Count(got, "<b>Show</b>") != 1 {
		t.Fatalf("only the date that is near:\n%s", got)
	}
	f.now = f.now.Add(4 * time.Hour)
	f.run(false)
	f.want(chat, 2, "the second date")
}

// Two halls opening an hour apart make one message; the date held back is told
// later when it still has no phone.
func TestReminder_SoonOncePerThreeHours(t *testing.T) {
	f := newFix(t)
	o, other := f.org("Org"), f.org("Other")
	user, chat := f.member(o, "org_admin", "en")
	f.exec(`INSERT INTO memberships (user_id, org_id, role, status) VALUES ($1, $2, 'organizer', 'active')`, user, other.id)
	f.date(o, 170*time.Minute, true)
	f.date(o, 175*time.Minute, true)
	f.run(false)
	if got := f.want(chat, 1, "first")[0]; strings.Count(got, "<b>Show</b>") != 2 {
		t.Fatalf("both dates in the window:\n%s", got)
	}
	f.now = f.now.Add(time.Hour)
	f.date(o, 170*time.Minute, true)
	f.run(false)
	f.want(chat, 1, "an hour later")
	if n := f.claims(user); n != 2 {
		t.Fatalf("%d claims: the date held back must not be claimed", n)
	}
	f.date(other, 170*time.Minute, true)
	f.run(false)
	f.want(chat, 2, "another organization")
	f.now = f.now.Add(2 * time.Hour) // 3 hours after the first; 50 minutes left
	f.run(false)
	if got := f.want(chat, 3, "the date held back")[2]; strings.Count(got, "<b>Show</b>") != 1 {
		t.Fatalf("only the untold date:\n%s", got)
	}
}

// A phone not seen for a month may be lost: it neither silences "soon" nor
// counts as the spare one.
func TestReminder_PhonesNotSeenForAMonthDoNotCount(t *testing.T) {
	f := newFix(t)
	seen := func(o org, days int) {
		f.exec(`UPDATE scanner_devices SET created_at = $2::timestamptz - interval '90 days', last_seen_at = $2::timestamptz - make_interval(days => $3)
		        WHERE org_id = $1`, o.id, f.now, days)
	}
	lost, used, fresh := f.org("Lost"), f.org("Used"), f.org("Fresh")
	_, lostChat := f.member(lost, "org_admin", "en")
	_, usedChat := f.member(used, "org_admin", "en")
	_, freshChat := f.member(fresh, "org_admin", "en")
	for _, o := range []org{lost, used, fresh} {
		f.date(o, 2*time.Hour, true)
		f.standing(o, "Olga")
	}
	seen(lost, 31)
	seen(used, 29)
	f.exec(`UPDATE scanner_devices SET last_seen_at = NULL, created_at = $2 WHERE org_id = $1`, fresh.id, f.now)
	f.run(false)
	f.want(lostChat, 1, "the phone was not seen for a month")
	f.want(usedChat, 0, "seen lately")
	f.want(freshChat, 0, "never seen, just paired")

	two, stale := f.org("Two"), f.org("Stale")
	_, twoChat := f.member(two, "org_admin", "en")
	_, staleChat := f.member(stale, "org_admin", "en")
	for _, o := range []org{two, stale} {
		f.date(o, 22*time.Hour, true)
		f.standing(o, "Olga")
		f.standing(o, "Ivan")
	}
	seen(two, 1)
	seen(stale, 31)
	f.run(false)
	advise := f.job.texts.t("en", keyAdvice, nil)
	if got := f.want(twoChat, 1, "day")[0]; strings.Contains(got, advise) {
		t.Fatalf("two phones in use need no advice:\n%s", got)
	}
	if got := f.want(staleChat, 1, "day")[0]; !strings.Contains(got, advise) {
		t.Fatalf("no advice:\n%s", got)
	}
}

func TestReminder_MovedDateRemindsAgain(t *testing.T) {
	f := newFix(t)
	o := f.org("Org")
	_, chat := f.member(o, "org_admin", "en")
	d := f.date(o, 22*time.Hour, true)
	f.run(false)
	f.exec(`UPDATE sessions SET start_at = start_at + interval '1 hour', end_at = end_at + interval '1 hour' WHERE id = $1`, d)
	f.run(false)
	f.run(false)
	f.want(chat, 2, "one message per start time")
}

func TestReminder_FailuresAndRefusals(t *testing.T) {
	f := newFix(t)
	o, other := f.org("Org"), f.org("Other")
	busy, busyChat := f.member(o, "org_admin", "en")
	limited, limitedChat := f.member(o, "organizer", "en")
	blocked, blockedChat := f.member(o, "organizer", "en")
	_, fineChat := f.member(o, "organizer", "en")
	_, otherChat := f.member(other, "org_admin", "en")
	f.date(o, 22*time.Hour, true)
	f.date(other, 22*time.Hour, true)
	f.tg.fail(busyChat, http.StatusBadGateway)
	f.tg.fail(limitedChat, http.StatusTooManyRequests)
	f.tg.fail(blockedChat, http.StatusForbidden)

	if n := f.run(true); n != 2 {
		t.Fatalf("%d people told, want 2", n)
	}
	f.want(fineChat, 1, "another person")
	f.want(otherChat, 1, "another organization")
	if f.claims(busy) != 0 || f.claims(limited) != 0 || f.claims(blocked) != 1 {
		t.Fatalf("claims: busy %d, limited %d, blocked %d", f.claims(busy), f.claims(limited), f.claims(blocked))
	}

	for _, c := range []string{busyChat, limitedChat, blockedChat} {
		f.tg.fail(c, 0)
	}
	f.run(false)
	f.want(busyChat, 1, "retried after 502")
	f.want(limitedChat, 1, "retried after 429")
	f.want(blockedChat, 0, "403 is not retried")
	f.want(fineChat, 1, "told once")
}

func TestReminder_ReleasesTheClaimOfACancelledRun(t *testing.T) {
	f := newFix(t)
	o := f.org("Org")
	user, chat := f.member(o, "org_admin", "en")
	f.date(o, 22*time.Hour, true)
	ctx, cancel := context.WithCancel(context.Background())
	good := f.job.sender
	f.job.sender = senderFunc(func(context.Context, string, string, [][]salesnotify.Button) (int64, error) {
		cancel()
		return 0, context.Canceled
	})
	if _, err := f.job.RunOnce(ctx, f.now); err == nil {
		t.Fatal("no error")
	}
	if f.claims(user) != 0 {
		t.Fatal("the claim stayed")
	}
	f.job.sender = good
	f.run(false)
	f.want(chat, 1, "the next run")
}

func TestReminder_WithoutTokenDoesNothing(t *testing.T) {
	f := newFix(t)
	o := f.org("Org")
	user, _ := f.member(o, "org_admin", "en")
	f.date(o, 22*time.Hour, true)
	f.job.sender = nil
	if n := f.run(false); n != 0 || f.claims(user) != 0 {
		t.Fatal("a job without a sender must not claim")
	}
}

type senderFunc func(context.Context, string, string, [][]salesnotify.Button) (int64, error)

func (s senderFunc) SendCard(ctx context.Context, chat, text string, rows [][]salesnotify.Button) (int64, error) {
	return s(ctx, chat, text, rows)
}
