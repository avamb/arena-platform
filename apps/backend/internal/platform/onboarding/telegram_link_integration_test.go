//go:build integration

package onboarding

// The bot link of an approved Telegram application: it is written only when
// the e-mailed code was entered in the bot by the Telegram account of the
// application, for its current address. An opened link confirms the address
// and nothing more.
//
//	DATABASE_URL=... go.exe test -tags integration \
//	  ./apps/backend/internal/platform/onboarding/ -run TestTelegramLink

import (
	"context"
	"errors"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// tgLinkCase is one Telegram application with its own address and account id.
type tgLinkCase struct {
	t     *testing.T
	pool  *pgxpool.Pool
	svc   *Service
	email string
	tg    int64
	app   *Application
}

func newTGLinkCase(t *testing.T) *tgLinkCase {
	t.Helper()
	pool := testPool(t)
	id := uuid.New()
	c := &tgLinkCase{
		t: t, pool: pool,
		svc:   New(Options{Pool: pool, SiteURL: "https://site.example.test"}),
		email: "onb-tglink-" + id.String()[:13] + "@example.com",
		tg:    6_000_000_000 + int64(id.ID()),
	}
	cleanupApplication(t, pool, c.email)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM bot_telegram_links WHERE telegram_user_id = $1`, c.tg)
	})
	return c
}

func (c *tgLinkCase) exec(sql string, args ...any) {
	c.t.Helper()
	if _, err := c.pool.Exec(context.Background(), sql, args...); err != nil {
		c.t.Fatalf("%s: %v", sql, err)
	}
}

func (c *tgLinkCase) start() {
	c.t.Helper()
	app, created, err := c.svc.BotStart(context.Background(), BotStartInput{
		TelegramUserID: c.tg, TelegramUsername: "tg_applicant", FirstName: "Ana", LastName: "Li",
		Phone: "+34600111222", Email: c.email, Locale: "en",
	})
	if err != nil || !created {
		c.t.Fatalf("start: created=%v err=%v", created, err)
	}
	c.app = app
}

// openMailedLink asks for the ordinary continue link and opens it.
func (c *tgLinkCase) openMailedLink() string {
	c.t.Helper()
	ctx := context.Background()
	if err := c.svc.Resume(ctx, c.email); err != nil {
		c.t.Fatalf("resume: %v", err)
	}
	st, err := c.svc.Confirm(ctx, mustLatestToken(c.t, c.pool, c.email))
	if err != nil || st.App.ID != c.app.ID || st.App.EmailConfirmedAt == nil {
		c.t.Fatalf("open the link: %+v %v", st, err)
	}
	return st.AccessToken
}

func (c *tgLinkCase) enterCode() {
	c.t.Helper()
	app, err := c.svc.BotConfirmEmail(context.Background(), c.app.ID, c.tg, queuedCode(c.t, c.pool, c.email))
	if err != nil || app.EmailConfirmedAt == nil {
		c.t.Fatalf("enter the code: %+v %v", app, err)
	}
}

func (c *tgLinkCase) answers() map[string]any {
	a := fullAnswers("ES")
	a["org_name"] = "TG Link " + uuid.NewString()[:13]
	return a
}

func (c *tgLinkCase) submitInBot() {
	c.t.Helper()
	ctx := context.Background()
	if _, err := c.svc.BotSaveAnswers(ctx, c.app.ID, c.tg, c.answers()); err != nil {
		c.t.Fatalf("answers: %v", err)
	}
	if _, err := c.svc.BotSubmit(ctx, c.app.ID, c.tg); err != nil {
		c.t.Fatalf("submit: %v", err)
	}
}

func (c *tgLinkCase) submitOnSite(token string) {
	c.t.Helper()
	ctx := context.Background()
	if _, err := c.svc.SaveAnswers(ctx, c.app.ID, token, c.answers()); err != nil {
		c.t.Fatalf("answers: %v", err)
	}
	if _, err := c.svc.Submit(ctx, c.app.ID, token); err != nil {
		c.t.Fatalf("submit: %v", err)
	}
}

func (c *tgLinkCase) approve() *ApproveResult {
	c.t.Helper()
	res, err := c.svc.Approve(context.Background(), c.app.ID, ActorSystem, uuid.Nil)
	if err != nil {
		c.t.Fatalf("approve: %v", err)
	}
	return res
}

// linkedTo returns the account the Telegram id speaks as, uuid.Nil for none.
func (c *tgLinkCase) linkedTo(tg int64) uuid.UUID {
	c.t.Helper()
	var id uuid.UUID
	err := c.pool.QueryRow(context.Background(),
		`SELECT user_id FROM bot_telegram_links WHERE telegram_user_id = $1 AND revoked_at IS NULL`, tg).Scan(&id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		c.t.Fatal(err)
	}
	return id
}

// notices claims the messages waiting for the chat of this application.
func (c *tgLinkCase) notices() []BotNotice {
	c.t.Helper()
	ns, err := c.svc.BotClaimNotices(context.Background(), 100)
	if err != nil {
		c.t.Fatal(err)
	}
	var mine []BotNotice
	for _, x := range ns {
		if x.ApplicationID == c.app.ID {
			mine = append(mine, x)
		}
	}
	return mine
}

// account inserts a user, confirmed and a member of an organization of its
// own when member is true.
func (c *tgLinkCase) account(email string, member bool) uuid.UUID {
	c.t.Helper()
	id := uuid.New()
	c.exec(`INSERT INTO users (id, email, password_hash, email_verified_at) VALUES ($1, $2, 'x', CASE WHEN $3 THEN now() END)`, id, email, member)
	c.t.Cleanup(func() { _, _ = c.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
	if member {
		org := uuid.New()
		c.exec(`INSERT INTO organizations (id, name, slug) VALUES ($1, $2, $3)`, org, "TG Own "+org.String(), "tg-own-"+org.String())
		c.t.Cleanup(func() {
			ctx := context.Background()
			_, _ = c.pool.Exec(ctx, `DELETE FROM memberships WHERE org_id = $1`, org)
			_, _ = c.pool.Exec(ctx, `DELETE FROM organizations WHERE id = $1`, org)
		})
		c.exec(`INSERT INTO memberships (user_id, org_id, role) VALUES ($1, $2, 'org_admin')`, id, org)
	}
	return id
}

func TestTelegramLink_OpenedLinkAloneWritesNoBotLink(t *testing.T) {
	for _, tc := range []struct {
		name            string
		account, member bool
	}{
		{"a no account", false, false},
		{"b unconfirmed unused account", true, false},
		{"c confirmed account with a membership", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTGLinkCase(t)
			var existing uuid.UUID
			if tc.account {
				existing = c.account(c.email, tc.member)
			}
			c.start()
			c.submitOnSite(c.openMailedLink())
			res := c.approve()
			if tc.account && res.OwnerID != existing {
				t.Fatalf("owner = %s, want the existing account %s", res.OwnerID, existing)
			}
			if got := c.linkedTo(c.tg); got != uuid.Nil {
				t.Fatalf("a bot link to %s (owner %s) was written without the code", got, res.OwnerID)
			}
			// The approval letter goes out; the chat is not told to work in the bot.
			var letters int
			if err := c.pool.QueryRow(context.Background(), `SELECT count(*) FROM worker_jobs WHERE job_type = 'onboarding.email'
AND payload->>'email' = $1 AND payload->>'kind' = 'approved'`, c.email).Scan(&letters); err != nil || letters != 1 {
				t.Fatalf("approval letters = %d (%v), want 1", letters, err)
			}
			if ns := c.notices(); len(ns) != 0 {
				t.Fatalf("messages for the chat = %+v, want none", ns)
			}
		})
	}
}

func TestTelegramLink_CodeEnteredInTheBot(t *testing.T) {
	t.Run("the whole form in the bot", func(t *testing.T) {
		c := newTGLinkCase(t)
		c.start()
		c.enterCode()
		c.submitInBot()
		res := c.approve()
		if got := c.linkedTo(c.tg); got != res.OwnerID {
			t.Fatalf("linked to %s, want the owner %s", got, res.OwnerID)
		}
		if ns := c.notices(); len(ns) != 1 || ns[0].Status != StatusApproved || ns[0].ByEmail || ns[0].OrgName == "" {
			t.Fatalf("messages for the chat = %+v, want the approval with the organization", ns)
		}
	})

	t.Run("continued on the website", func(t *testing.T) {
		c := newTGLinkCase(t)
		c.start()
		c.enterCode()
		link, err := c.svc.BotSiteLink(context.Background(), c.app.ID, c.tg)
		if err != nil {
			t.Fatalf("site link: %v", err)
		}
		u, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}
		st, err := c.svc.Confirm(context.Background(), u.Query().Get("token"))
		if err != nil {
			t.Fatalf("open the site link: %v", err)
		}
		c.submitOnSite(st.AccessToken)
		res := c.approve()
		if got := c.linkedTo(c.tg); got != res.OwnerID {
			t.Fatalf("linked to %s, want the owner %s", got, res.OwnerID)
		}
	})

	// The event of an application confirmed before the address was recorded.
	t.Run("an older application", func(t *testing.T) {
		c := newTGLinkCase(t)
		c.start()
		c.enterCode()
		c.submitInBot()
		c.exec(`UPDATE onboarding_application_events SET snapshot = NULL WHERE application_id = $1 AND kind = 'email_confirmed'`, c.app.ID)
		res := c.approve()
		if got := c.linkedTo(c.tg); got != res.OwnerID {
			t.Fatalf("linked to %s, want the owner %s", got, res.OwnerID)
		}
	})
}

func TestTelegramLink_CodeForAnotherAddress(t *testing.T) {
	c := newTGLinkCase(t)
	c.start()
	c.enterCode()
	c.submitInBot()
	// No route changes the address; the rule holds if the row is corrected.
	changed := "new-" + c.email
	cleanupApplication(t, c.pool, changed)
	c.exec(`UPDATE onboarding_applications SET applicant_email = $2 WHERE id = $1`, c.app.ID, changed)
	c.approve()
	if got := c.linkedTo(c.tg); got != uuid.Nil {
		t.Fatalf("linked to %s by the code of the former address", got)
	}
}

func TestTelegramLink_ExistingLinks(t *testing.T) {
	t.Run("the Telegram account speaks as another person", func(t *testing.T) {
		c := newTGLinkCase(t)
		other := c.account("other-"+c.email, false)
		c.start()
		c.enterCode()
		c.submitInBot()
		c.exec(`INSERT INTO bot_telegram_links (telegram_user_id, user_id, locale) VALUES ($1, $2, 'es')`, c.tg, other)
		c.approve()
		if got := c.linkedTo(c.tg); got != other {
			t.Fatalf("linked to %s, want the earlier person %s", got, other)
		}
		if ns := c.notices(); len(ns) != 1 || !ns[0].ByEmail || ns[0].OrgName != "" {
			t.Fatalf("messages for the chat = %+v, want one that names only the e-mail", ns)
		}
	})

	t.Run("a revoked link is free", func(t *testing.T) {
		c := newTGLinkCase(t)
		other := c.account("other-"+c.email, false)
		c.start()
		c.enterCode()
		c.submitInBot()
		c.exec(`INSERT INTO bot_telegram_links (telegram_user_id, user_id, revoked_at) VALUES ($1, $2, now())`, c.tg, other)
		if res := c.approve(); c.linkedTo(c.tg) != res.OwnerID {
			t.Fatal("a revoked link kept the owner from being linked")
		}
	})

	t.Run("the owner account keeps its other Telegram", func(t *testing.T) {
		c := newTGLinkCase(t)
		owner := c.account(c.email, true)
		earlier := c.tg + 5_000_000_000
		c.exec(`INSERT INTO bot_telegram_links (telegram_user_id, user_id) VALUES ($1, $2)`, earlier, owner)
		c.start()
		c.enterCode()
		c.submitInBot()
		c.approve()
		if c.linkedTo(earlier) != owner || c.linkedTo(c.tg) != owner {
			t.Fatalf("links = %s and %s, want both to the owner %s", c.linkedTo(earlier), c.linkedTo(c.tg), owner)
		}
	})
}

// checkAsUnconfirmed proves that the chat sees an empty unconfirmed draft and
// changes nothing.
func (c *tgLinkCase) checkAsUnconfirmed() {
	c.t.Helper()
	ctx := context.Background()
	open, err := c.svc.BotOpen(ctx, c.tg)
	if err != nil {
		c.t.Fatal(err)
	}
	got, err := c.svc.BotGet(ctx, c.app.ID, c.tg)
	if err != nil {
		c.t.Fatal(err)
	}
	for _, a := range []*Application{open, got} {
		if a.ID != c.app.ID || a.EmailConfirmedAt != nil || a.Status != StatusDraft || len(a.Answers) != 0 ||
			a.OrgName != nil || a.InfoRequestMessage != nil || len(a.RequestedFields) != 0 || a.SubmittedAt != nil || a.ProgressPct != 0 {
			c.t.Fatalf("the chat sees %+v, want an empty unconfirmed draft", a)
		}
	}
	if _, err := c.svc.BotSaveAnswers(ctx, c.app.ID, c.tg, map[string]any{"org_name": "From the chat"}); !errors.Is(err, ErrEmailNotConfirmed) {
		c.t.Fatalf("save from the chat: %v", err)
	}
	if _, err := c.svc.BotSubmit(ctx, c.app.ID, c.tg); !errors.Is(err, ErrEmailNotConfirmed) {
		c.t.Fatalf("submit from the chat: %v", err)
	}
	if _, err := c.svc.BotSiteLink(ctx, c.app.ID, c.tg); !errors.Is(err, ErrWrongState) {
		c.t.Fatalf("site link from the chat: %v", err)
	}
}

func TestTelegramLink_LinkFirstThenCode(t *testing.T) {
	c := newTGLinkCase(t)
	ctx := context.Background()
	c.start()
	token := c.openMailedLink()
	answers := c.answers()
	if _, err := c.svc.SaveAnswers(ctx, c.app.ID, token, answers); err != nil {
		t.Fatal(err)
	}
	c.checkAsUnconfirmed()
	site, err := c.svc.Get(ctx, c.app.ID, token)
	if err != nil || site.EmailConfirmedAt == nil || site.Answers.String("org_name") != answers["org_name"] {
		t.Fatalf("the website session: %+v %v", site, err)
	}

	// The code of the first letter still works; a wrong one is refused.
	if _, err := c.svc.BotConfirmEmail(ctx, c.app.ID, c.tg, wrongCode(queuedCode(t, c.pool, c.email))); !errors.Is(err, ErrCodeInvalid) {
		t.Fatalf("a wrong code after the link: %v", err)
	}
	c.checkAsUnconfirmed()
	if err := c.svc.BotSendCode(ctx, c.app.ID, c.tg); err != nil {
		t.Fatalf("a new code after the link: %v", err)
	}
	app, err := c.svc.BotConfirmEmail(ctx, c.app.ID, c.tg, queuedCode(t, c.pool, c.email))
	if err != nil {
		t.Fatalf("the right code after the link: %v", err)
	}
	if !app.EmailConfirmedAt.Equal(*site.EmailConfirmedAt) {
		t.Fatalf("confirmed at %s, want the time of the link %s", app.EmailConfirmedAt, site.EmailConfirmedAt)
	}
	if app.Answers.String("org_name") != answers["org_name"] {
		t.Fatalf("answers after the code = %v", app.Answers)
	}
	if err := c.svc.BotSendCode(ctx, c.app.ID, c.tg); !errors.Is(err, ErrWrongState) {
		t.Fatalf("a code after the code: %v", err)
	}
	// The website session is still the same one.
	if _, err := c.svc.Submit(ctx, c.app.ID, token); err != nil {
		t.Fatalf("submit on the website: %v", err)
	}
	if res := c.approve(); c.linkedTo(c.tg) != res.OwnerID {
		t.Fatal("the code entered after the link wrote no bot link")
	}
}

func TestTelegramLink_CodeWhileTheOperatorDecides(t *testing.T) {
	c := newTGLinkCase(t)
	c.start()
	c.submitOnSite(c.openMailedLink())
	c.checkAsUnconfirmed()
	c.enterCode()
	app, err := c.svc.BotOpen(context.Background(), c.tg)
	if err != nil || app.Status != StatusPendingApproval {
		t.Fatalf("after the code the chat sees %+v %v, want the waiting application", app, err)
	}
	if res := c.approve(); c.linkedTo(c.tg) != res.OwnerID {
		t.Fatal("no bot link")
	}
}

// An application submitted without the code, also one from before the rule:
// the operator and the website go on, the chat is told nothing.
func TestTelegramLink_DetailsRequestedWithoutTheCode(t *testing.T) {
	c := newTGLinkCase(t)
	ctx := context.Background()
	reviewer := c.account("reviewer-"+c.email, false)
	c.start()
	c.submitOnSite(c.openMailedLink())
	if err := c.svc.RequestInfo(ctx, c.app.ID, reviewer, []string{"website"}, "Please send your website"); err != nil {
		t.Fatal(err)
	}
	if ns := c.notices(); len(ns) != 0 {
		t.Fatalf("messages for the chat = %+v, want none", ns)
	}
	c.checkAsUnconfirmed()
	st, err := c.svc.Confirm(ctx, mustLatestToken(t, c.pool, c.email))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.svc.SaveAnswers(ctx, c.app.ID, st.AccessToken, map[string]any{"website": "example.org"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.svc.Submit(ctx, c.app.ID, st.AccessToken); err != nil {
		t.Fatal(err)
	}
	c.approve()
	if got := c.linkedTo(c.tg); got != uuid.Nil {
		t.Fatalf("linked to %s without the code", got)
	}
	if ns := c.notices(); len(ns) != 0 {
		t.Fatalf("messages for the chat = %+v, want none", ns)
	}
}

func TestTelegramLink_CodeWhileDetailsAreRequested(t *testing.T) {
	c := newTGLinkCase(t)
	ctx := context.Background()
	reviewer := c.account("reviewer-"+c.email, false)
	c.start()
	c.submitOnSite(c.openMailedLink())
	if err := c.svc.RequestInfo(ctx, c.app.ID, reviewer, []string{"website"}, "Please send your website"); err != nil {
		t.Fatal(err)
	}
	c.enterCode()
	app, err := c.svc.BotOpen(ctx, c.tg)
	if err != nil || app.Status != StatusInfoRequested || app.InfoRequestMessage == nil {
		t.Fatalf("after the code the chat sees %+v %v, want the question", app, err)
	}
	// The dialog has just shown the question: no second message.
	if ns := c.notices(); len(ns) != 0 {
		t.Fatalf("messages for the chat = %+v, want none", ns)
	}
}

// An application gets a limited number of codes a week, not only per hour.
func TestTelegramLink_CodesPerWeek(t *testing.T) {
	c := newTGLinkCase(t)
	ctx := context.Background()
	c.start() // the first code
	send := func() error {
		if _, err := c.pool.Exec(ctx, `UPDATE onboarding_application_events SET created_at = created_at - interval '2 hours'
WHERE application_id = $1 AND kind = 'code_sent'`, c.app.ID); err != nil {
			t.Fatal(err)
		}
		return c.svc.BotSendCode(ctx, c.app.ID, c.tg)
	}
	for i := 1; i < maxCodesPerWeek; i++ {
		if err := send(); err != nil {
			t.Fatalf("code %d: %v", i+1, err)
		}
	}
	if err := send(); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("one code too many: %v, want ErrRateLimited", err)
	}
	if _, err := c.pool.Exec(ctx, `UPDATE onboarding_application_events SET created_at = created_at - interval '7 days'
WHERE application_id = $1 AND kind = 'code_sent'`, c.app.ID); err != nil {
		t.Fatal(err)
	}
	if err := send(); err != nil {
		t.Fatalf("a code a week later: %v", err)
	}
}
