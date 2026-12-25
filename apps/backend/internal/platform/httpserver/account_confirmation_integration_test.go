//go:build integration

package httpserver

// Confirmation of an account's e-mail address:
//
//   - POST /v1/organizations/{org_id}/members takes a user id and sends no
//     letter, so it refuses an account whose address was never confirmed,
//     except for a second role in the same organization;
//   - GET /v1/auth/verify changes nothing, POST /v1/auth/verify confirms the
//     address together with a password chosen by the person who has the letter.
//
//	DATABASE_URL=... go test -tags integration ./apps/backend/internal/platform/httpserver/ -run AccountConfirmation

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

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/authemail"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventbot"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/users"
)

// confirmEnv is the fixture of a bot invitation organization plus calls
// through the mounted router.
type confirmEnv struct {
	*botInviteFixture
	srv *Server
}

func newConfirmEnv(t *testing.T) *confirmEnv {
	t.Helper()
	f := newBotInviteFixture(t, onboardingIntegrationPool(t))
	return &confirmEnv{botInviteFixture: f, srv: buildWebInviteServer(t, f)}
}

func (e *confirmEnv) call(method, path, bearer, body string) (int, map[string]any) {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = "192.0.2.77:1"
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	e.srv.router.ServeHTTP(w, r)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w.Code, m
}

// grant calls the members route as the owner of the fixture's organization.
func (e *confirmEnv) grant(user uuid.UUID, role string) (int, string) {
	e.t.Helper()
	tok, err := eventbot.NewTokenMinter(botTestJWTSecret, botTestJWTIssuer, botTestJWTAudience).Mint(e.ownerID)
	if err != nil {
		e.t.Fatal(err)
	}
	c, m := e.call(http.MethodPost, "/v1/organizations/"+e.orgID.String()+"/members", tok,
		fmt.Sprintf(`{"user_id":%q,"role":%q}`, user, role))
	return c, errCode(m)
}

func (e *confirmEnv) login(email, password string) (int, map[string]any) {
	return e.call(http.MethodPost, "/v1/auth/login", "", fmt.Sprintf(`{"email":%q,"password":%q}`, email, password))
}

// register creates an account through the public route and returns its id and
// the token of its verification letter.
func (e *confirmEnv) register(email, password string) (uuid.UUID, string) {
	e.t.Helper()
	if c, m := e.call(http.MethodPost, "/v1/auth/register", "", fmt.Sprintf(`{"email":%q,"password":%q}`, email, password)); c != http.StatusCreated {
		e.t.Fatalf("register: %d %v", c, m)
	}
	e.t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM worker_jobs WHERE job_type = $1 AND payload->>'email' = $2`, authemail.JobTypeEmailVerification, email)
	})
	var id uuid.UUID
	if err := e.pool.QueryRow(e.t.Context(), `SELECT id FROM users WHERE email = $1`, email).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	jobs := e.jobPayloads(authemail.JobTypeEmailVerification, email)
	if len(jobs) != 1 {
		e.t.Fatalf("verification letters = %d, want 1", len(jobs))
	}
	var p authemail.VerificationEmailPayload
	if err := json.Unmarshal(jobs[0], &p); err != nil {
		e.t.Fatal(err)
	}
	return id, p.Token
}

// snapshot is everything about an account that a refused or read-only
// request must leave as it is.
func (e *confirmEnv) snapshot(id uuid.UUID) string {
	e.t.Helper()
	var s string
	if err := e.pool.QueryRow(context.Background(), `SELECT concat_ws('|', u::text,
  (SELECT string_agg(m::text, ',' ORDER BY m.id) FROM memberships m WHERE m.user_id = u.id),
  (SELECT string_agg(r::text, ',' ORDER BY r.token) FROM refresh_tokens r WHERE r.user_id = u.id),
  (SELECT string_agg(v::text, ',' ORDER BY v.token) FROM email_verification_tokens v WHERE v.user_id = u.id),
  (SELECT string_agg(p::text, ',' ORDER BY p.token) FROM password_reset_tokens p WHERE p.user_id = u.id))
FROM users u WHERE u.id = $1`, id).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func TestAccountConfirmationIntegration_GrantNeedsAConfirmedAddress(t *testing.T) {
	e := newConfirmEnv(t)

	unconfirmed := newClaimAccount(t, e.pool, e.newEmail("confirm-no"), false)
	before := e.snapshot(unconfirmed.id)
	if c, code := e.grant(unconfirmed.id, "agent"); c != http.StatusConflict || code != "membership.email_not_confirmed" {
		t.Fatalf("unconfirmed account: %d %s, want 409 membership.email_not_confirmed", c, code)
	}
	if after := e.snapshot(unconfirmed.id); after != before {
		t.Fatalf("a refused grant changed the account:\n%s\n%s", before, after)
	}
	if letters := setupLetters(t, e.pool, unconfirmed.email); len(letters) != 0 {
		t.Fatalf("letters = %d, want 0", len(letters))
	}

	// A membership in ANOTHER organization, or a closed one here, is no reason
	// to add the person directly.
	other := newBotInviteFixture(t, e.pool)
	elsewhere := newClaimAccount(t, e.pool, e.newEmail("confirm-else"), false)
	if _, err := gen.New(e.pool).InsertMembership(t.Context(), elsewhere.id, other.orgID, "organizer"); err != nil {
		t.Fatal(err)
	}
	former := newClaimAccount(t, e.pool, e.newEmail("confirm-former"), false)
	if _, err := e.pool.Exec(t.Context(), `INSERT INTO memberships (user_id, org_id, role, status) VALUES ($1, $2, 'organizer', 'revoked')`,
		former.id, e.orgID); err != nil {
		t.Fatal(err)
	}
	for _, a := range []claimAccount{elsewhere, former} {
		if c, code := e.grant(a.id, "agent"); c != http.StatusConflict || code != "membership.email_not_confirmed" {
			t.Fatalf("%s: %d %s, want 409", a.email, c, code)
		}
	}

	confirmed := newClaimAccount(t, e.pool, e.newEmail("confirm-yes"), true)
	if c, code := e.grant(confirmed.id, "agent"); c != http.StatusCreated {
		t.Fatalf("confirmed account: %d %s, want 201", c, code)
	}
	assertUntouched(t, e.pool, confirmed)
	if c, code := e.grant(confirmed.id, "agent"); c != http.StatusConflict || code != "membership.duplicate" {
		t.Fatalf("same role twice: %d %s, want 409 membership.duplicate", c, code)
	}

	// A second role of a member here works without a confirmed address.
	member := newClaimAccount(t, e.pool, e.newEmail("confirm-member"), false)
	if _, err := gen.New(e.pool).InsertMembership(t.Context(), member.id, e.orgID, "organizer"); err != nil {
		t.Fatal(err)
	}
	if c, code := e.grant(member.id, "agent"); c != http.StatusCreated {
		t.Fatalf("second role: %d %s, want 201", c, code)
	}
	assertUntouched(t, e.pool, member)

	if c, code := e.grant(uuid.New(), "agent"); c != http.StatusUnprocessableEntity || code != "membership.invalid_reference" {
		t.Fatalf("unknown user: %d %s, want 422 membership.invalid_reference", c, code)
	}
}

// An invitation to an address that is already registered.
func TestAccountConfirmationIntegration_LaterInvitationReachesThePerson(t *testing.T) {
	invites := newConfirmEnv(t)
	other := &confirmEnv{botInviteFixture: newBotInviteFixture(t, invites.pool), srv: invites.srv}
	const first, chosen = "first-password-1", "chosen-password-2"

	email := invites.newEmail("confirm-chain")
	id, _ := invites.register(email, first)
	if c, code := other.grant(id, "agent"); c != http.StatusConflict || code != "membership.email_not_confirmed" {
		t.Fatalf("grant in another organization: %d %s, want 409 membership.email_not_confirmed", c, code)
	}
	if rec := invites.invite(invites.srv, invites.ownerID, `{"email":"`+email+`","role":"owner","channel":"web"}`); rec.Code != http.StatusCreated {
		t.Fatalf("invite: %d %s", rec.Code, rec.Body.String())
	}
	if c, _ := invites.login(email, first); c != http.StatusUnauthorized {
		t.Fatalf("sign-in with the first password after the invitation: %d, want 401", c)
	}
	letters := setupLetters(t, invites.pool, email)
	if len(letters) != 1 {
		t.Fatalf("setup letters = %d, want 1", len(letters))
	}
	if c, m := invites.call(http.MethodPost, "/v1/auth/password-reset/confirm", "",
		fmt.Sprintf(`{"token":%q,"new_password":%q}`, letters[0].Token, chosen)); c != http.StatusOK {
		t.Fatalf("set password: %d %v", c, m)
	}
	c, m := invites.login(email, chosen)
	if c != http.StatusOK {
		t.Fatalf("sign-in with the chosen password: %d %v", c, m)
	}
	access, _ := m["access_token"].(string)
	if c, m := invites.call(http.MethodGet, "/v1/organizations/"+invites.orgID.String()+"/members", access, ""); c != http.StatusOK {
		t.Fatalf("members as the invited owner: %d %v", c, m)
	}
}

func TestAccountConfirmationIntegration_VerifyChecksThenSetsThePassword(t *testing.T) {
	e := newConfirmEnv(t)
	const first, chosen = "first-password-1", "chosen-password-2"
	email := e.newEmail("confirm-verify")
	id, token := e.register(email, first)
	c, m := e.login(email, first)
	if c != http.StatusOK {
		t.Fatalf("sign-in before the confirmation: %d %v", c, m)
	}
	refresh, _ := m["refresh_token"].(string)
	resetToken := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	otherVerify := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	q := gen.New(e.pool)
	if err := q.InsertPasswordResetToken(t.Context(), users.TokenHash(resetToken), id, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := q.InsertEmailVerificationToken(t.Context(), users.TokenHash(otherVerify), id, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	before := e.snapshot(id)
	for i := 0; i < 3; i++ {
		c, m := e.call(http.MethodGet, "/v1/auth/verify?token="+token, "", "")
		if c != http.StatusOK || m["password_required"] != true || m["expires_at"] == nil || len(m) != 2 {
			t.Fatalf("check %d: %d %v", i, c, m)
		}
	}
	if after := e.snapshot(id); after != before {
		t.Fatalf("GET changed the account:\n%s\n%s", before, after)
	}

	post := func(tok, password string) (int, map[string]any) {
		return e.call(http.MethodPost, "/v1/auth/verify", "", fmt.Sprintf(`{"token":%q,"new_password":%q}`, tok, password))
	}
	if c, m := post(token, "short"); c != http.StatusBadRequest || errCode(m) != "validation.password_too_short" {
		t.Fatalf("short password: %d %v", c, m)
	}
	if c, m := post("unknown", chosen); c != http.StatusNotFound || errCode(m) != "auth.token_not_found" {
		t.Fatalf("unknown token: %d %v", c, m)
	}
	if after := e.snapshot(id); after != before {
		t.Fatal("a refused POST changed the account")
	}

	c, m = post(token, chosen)
	if c != http.StatusOK || m["user_id"] != id.String() || m["email"] != email || m["email_verified_at"] == nil || m["message"] == nil {
		t.Fatalf("confirm: %d %v", c, m)
	}
	var verified *time.Time
	if err := e.pool.QueryRow(t.Context(), `SELECT email_verified_at FROM users WHERE id = $1`, id).Scan(&verified); err != nil || verified == nil {
		t.Fatalf("email_verified_at = %v, %v", verified, err)
	}
	if c, _ := e.login(email, first); c != http.StatusUnauthorized {
		t.Fatalf("sign-in with the first password: %d, want 401", c)
	}
	if c, m := e.login(email, chosen); c != http.StatusOK {
		t.Fatalf("sign-in with the chosen password: %d %v", c, m)
	}
	if c, _ := e.call(http.MethodPost, "/v1/auth/refresh", "", fmt.Sprintf(`{"refresh_token":%q}`, refresh)); c != http.StatusUnauthorized {
		t.Fatalf("refresh with a session from before: %d, want 401", c)
	}
	for _, tok := range []string{token, otherVerify} {
		if c, m := post(tok, "third-password-3"); c != http.StatusGone || errCode(m) != "auth.token_already_used" {
			t.Fatalf("a closed verification token: %d %v", c, m)
		}
		if c, _ := e.call(http.MethodGet, "/v1/auth/verify?token="+tok, "", ""); c != http.StatusGone {
			t.Fatalf("check of a closed token: %d, want 410", c)
		}
	}
	if c, m := e.call(http.MethodPost, "/v1/auth/password-reset/confirm", "",
		fmt.Sprintf(`{"token":%q,"new_password":"third-password-3"}`, resetToken)); c != http.StatusGone {
		t.Fatalf("a reset token from before: %d %v, want 410", c, m)
	}
}

// A completed reset ends the registration letter's link.
func TestAccountConfirmationIntegration_ResetClosesTheVerificationLink(t *testing.T) {
	e := newConfirmEnv(t)
	const chosen = "chosen-password-2"
	email := e.newEmail("confirm-reset")
	id, token := e.register(email, "first-password-1")
	resetToken := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	if err := gen.New(e.pool).InsertPasswordResetToken(t.Context(), users.TokenHash(resetToken), id, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if c, m := e.call(http.MethodPost, "/v1/auth/password-reset/confirm", "",
		fmt.Sprintf(`{"token":%q,"new_password":%q}`, resetToken, chosen)); c != http.StatusOK {
		t.Fatalf("reset: %d %v", c, m)
	}
	if c, m := e.call(http.MethodPost, "/v1/auth/verify", "",
		fmt.Sprintf(`{"token":%q,"new_password":"third-password-3"}`, token)); c != http.StatusGone || errCode(m) != "auth.token_already_used" {
		t.Fatalf("verification link after the reset: %d %v, want 410", c, m)
	}
	if c, m := e.login(email, chosen); c != http.StatusOK {
		t.Fatalf("sign-in: %d %v", c, m)
	}
}

func TestAccountConfirmationIntegration_ParallelConfirmationsHaveOneWinner(t *testing.T) {
	e := newConfirmEnv(t)
	email := e.newEmail("confirm-race")
	id, token := e.register(email, "first-password-1")
	resetToken := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	if err := gen.New(e.pool).InsertPasswordResetToken(t.Context(), users.TokenHash(resetToken), id, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	const n = 4
	codes := make([]int, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes[i], _ = e.call(http.MethodPost, "/v1/auth/verify", "", fmt.Sprintf(`{"token":%q,"new_password":"parallel-password-%d"}`, token, i))
		}()
	}
	// A reset link of the same person at the same moment either comes first or
	// is closed; it never ends in a server error.
	var resetCode int
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		resetCode, _ = e.call(http.MethodPost, "/v1/auth/password-reset/confirm", "", fmt.Sprintf(`{"token":%q,"new_password":"parallel-password-r"}`, resetToken))
	}()
	close(start)
	wg.Wait()

	winner := -1
	for i, c := range codes {
		switch {
		case c == http.StatusOK && winner < 0:
			winner = i
		case c != http.StatusGone:
			t.Fatalf("codes = %v, want one 200 and the rest 410", codes)
		}
	}
	if winner < 0 {
		t.Fatalf("codes = %v, want one 200", codes)
	}
	if resetCode != http.StatusOK && resetCode != http.StatusGone {
		t.Fatalf("reset = %d, want 200 or 410", resetCode)
	}
	// The confirmation closes the reset link: a reset that succeeded ran
	// before it, so the winner's password is the last one.
	if c, m := e.login(email, fmt.Sprintf("parallel-password-%d", winner)); c != http.StatusOK {
		t.Fatalf("sign-in with the winner's password: %d %v", c, m)
	}
}

// Nothing about an account changes while nobody uses the letter.
func TestAccountConfirmationIntegration_UnconfirmedMemberGoesOnAsBefore(t *testing.T) {
	e := newConfirmEnv(t)
	const password = "known-password-123" // newClaimAccount
	a := newClaimAccount(t, e.pool, e.newEmail("confirm-asis"), false)
	if _, err := gen.New(e.pool).InsertMembership(t.Context(), a.id, e.orgID, "org_admin"); err != nil {
		t.Fatal(err)
	}
	c, m := e.login(a.email, password)
	if c != http.StatusOK {
		t.Fatalf("sign-in: %d %v", c, m)
	}
	access, _ := m["access_token"].(string)
	if c, m := e.call(http.MethodGet, "/v1/organizations/"+e.orgID.String()+"/members", access, ""); c != http.StatusOK {
		t.Fatalf("members: %d %v", c, m)
	}
	refresh, _ := m["refresh_token"].(string)
	if c, m := e.call(http.MethodPost, "/v1/auth/refresh", "", fmt.Sprintf(`{"refresh_token":%q}`, refresh)); c != http.StatusOK {
		t.Fatalf("refresh: %d %v", c, m)
	}
	if changed, _, tokens := a.state(t, e.pool); changed || tokens != 0 {
		t.Fatalf("the account changed: password=%v setup tokens=%d", changed, tokens)
	}
}

// An erased account cannot be opened by a link of an earlier letter.
func TestAccountConfirmationIntegration_ErasureClosesTheLinks(t *testing.T) {
	e := newConfirmEnv(t)
	id, token := e.register(e.newEmail("confirm-erase"), "first-password-1")
	q := gen.New(e.pool)
	if _, err := q.InsertDataSubjectRequest(t.Context(), id, "delete"); err != nil {
		t.Fatal(err)
	}
	if _, err := NewGDPRProcessor(e.pool, q, nil).ProcessPendingRequests(t.Context(), 100); err != nil {
		t.Fatal(err)
	}
	if c, m := e.call(http.MethodPost, "/v1/auth/verify", "",
		fmt.Sprintf(`{"token":%q,"new_password":"third-password-3"}`, token)); c != http.StatusGone {
		t.Fatalf("link after the erasure: %d %v, want 410", c, m)
	}
}
