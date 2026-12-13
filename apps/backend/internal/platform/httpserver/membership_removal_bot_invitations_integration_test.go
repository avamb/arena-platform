//go:build integration

package httpserver

// A member removed from an organization keeps no pending Telegram-bot
// invitation code there:
//
//	DELETE /v1/organizations/{org_id}/members/{user_id}       (hiam)
//	DELETE /v1/admin/organizations/{org_id}/members/{membership_id}
//
// both revoke every not-yet-accepted, not-revoked invitation of that person
// to that organization in the removal's own transaction, unless the person
// still holds another active membership there. The code then answers
// bot.invitation_not_found. Accepted invitations stay as they are.
//
//	DATABASE_URL=... go test -tags integration -count=1 -v \
//	    ./apps/backend/internal/platform/httpserver/ -run TestMemberRemovalBotInvitation

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
)

type removalInvite struct {
	id     uuid.UUID
	userID uuid.UUID
	email  string
	code   string
}

// inviteManager invites a new manager through the real handler and returns
// the invitation, its user and the clear code from the queued letter.
func (f *botInviteFixture) inviteManager(srv *Server, label string) removalInvite {
	f.t.Helper()
	email := f.newEmail(label)
	rec := f.invite(srv, f.ownerID, fmt.Sprintf(`{"email":%q,"role":"manager","locale":"en"}`, email))
	if rec.Code != http.StatusCreated {
		f.t.Fatalf("invite %s: status = %d body=%s; want 201", label, rec.Code, rec.Body.String())
	}
	var out struct {
		Invitation struct {
			ID     string `json:"id"`
			UserID string `json:"user_id"`
		} `json:"invitation"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		f.t.Fatalf("decode invite: %v", err)
	}
	code, _ := f.queuedCode(email)
	return removalInvite{
		id:     uuid.MustParse(out.Invitation.ID),
		userID: uuid.MustParse(out.Invitation.UserID),
		email:  email,
		code:   code,
	}
}

func (f *botInviteFixture) revokedAt(id uuid.UUID) *time.Time {
	f.t.Helper()
	var at *time.Time
	if err := f.pool.QueryRow(context.Background(), `SELECT revoked_at FROM bot_invitations WHERE id = $1`, id).Scan(&at); err != nil {
		f.t.Fatalf("read invitation %s: %v", id, err)
	}
	return at
}

func (f *botInviteFixture) membershipID(userID uuid.UUID, role string) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(),
		`SELECT id FROM memberships WHERE user_id = $1 AND org_id = $2 AND role = $3 AND status = 'active'`,
		userID, f.orgID, role).Scan(&id); err != nil {
		f.t.Fatalf("read membership %s/%s: %v", userID, role, err)
	}
	return id
}

// routerCall sends one request through the real router as bearer.
func routerCall(t *testing.T, srv *Server, method, path, bearer, reason, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	if reason != "" {
		req.Header.Set("X-Admin-Reason", reason)
	}
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, req)
	return rec
}

func ownerToken(t *testing.T, owner uuid.UUID) string {
	t.Helper()
	tok, _, err := auth.IssueJWT(botTestJWTSecret, owner, nil, nil, botTestJWTIssuer, botTestJWTAudience, time.Hour)
	if err != nil {
		t.Fatalf("IssueJWT: %v", err)
	}
	return tok
}

func (f *botInviteFixture) wantCodeDead(srv *Server, inv removalInvite, tgID int64) {
	f.t.Helper()
	rec := f.accept(srv, botTestServiceToken, fmt.Sprintf(`{"code":%q,"email":%q,"telegram_user_id":%d}`, inv.code, inv.email, tgID))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "bot.invitation_not_found") {
		f.t.Fatalf("accept after removal: status = %d body=%s; want 404 bot.invitation_not_found", rec.Code, rec.Body.String())
	}
}

func (m *invManage) invitationRequestWithOrgLock(method, path, body string, whileWaiting func(context.Context, pgx.Tx)) *httptest.ResponseRecorder {
	t := m.t
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	if err := gen.New(tx).LockOrgOwners(ctx, m.f.orgID); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+ownerToken(t, m.f.ownerID))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.srv.router.ServeHTTP(rec, req)
	}()
	t.Cleanup(func() { <-done })

	waitForDatabaseBlocker(t, ctx, m.pool, tx.Conn().PgConn().PID(), done)
	whileWaiting(ctx, tx)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		return rec
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil
	}
}

func TestBotInvitationRevoke_LocksOrganizationBeforeInvitation(t *testing.T) {
	m := newInvManage(t)
	inv, user := m.invite(m.f, m.f.newEmail("ordered-revoke"), "owner")

	rec := m.invitationRequestWithOrgLock(http.MethodDelete, m.invPath(m.f.orgID, inv, ""), "",
		func(ctx context.Context, tx pgx.Tx) {
			// A transaction holding the organization lock can still lock the invitation.
			var id uuid.UUID
			err := tx.QueryRow(ctx, `SELECT id FROM bot_invitations WHERE id = $1 AND org_id = $2 FOR UPDATE NOWAIT`,
				inv, m.f.orgID).Scan(&id)
			if err != nil {
				t.Fatalf("lock invitation while revoke waits: %v", err)
			}
		})
	if rec.Code != http.StatusOK || m.hasMembership(user) {
		t.Fatalf("revoke: status = %d body=%s; want 200 and membership removed", rec.Code, rec.Body.String())
	}
}

func TestMemberRemovalBotInvitation_CreateReadsMembershipUnderOrgLock(t *testing.T) {
	m := newInvManage(t)
	inv := m.f.inviteManager(m.srv, "ordered-create")
	path := "/v1/organizations/" + m.f.orgID.String() + "/bot-invitations"
	body := fmt.Sprintf(`{"email":%q,"role":"manager","locale":"en"}`, inv.email)

	rec := m.invitationRequestWithOrgLock(http.MethodPost, path, body, func(ctx context.Context, tx pgx.Tx) {
		q := gen.New(tx)
		if _, err := q.RevokeMembership(ctx, inv.userID, m.f.orgID, "organizer"); err != nil {
			t.Fatal(err)
		}
		if _, err := q.RevokePendingBotInvitationsOfFormerMember(ctx, inv.userID, m.f.orgID); err != nil {
			t.Fatal(err)
		}
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("invite after removal: status = %d body=%s; want 201", rec.Code, rec.Body.String())
	}
	var out struct {
		Invitation struct {
			ID uuid.UUID `json:"id"`
		} `json:"invitation"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Invitation.ID == uuid.Nil || out.Invitation.ID == inv.id {
		t.Fatalf("invite after removal: expected a new invitation, got %s", out.Invitation.ID)
	}
	if m.f.revokedAt(inv.id) == nil || m.f.revokedAt(out.Invitation.ID) != nil {
		t.Fatal("expected the earlier invitation to be revoked and the new invitation to be pending")
	}
	m.f.membershipID(inv.userID, "organizer")
}

func TestMemberRemovalBotInvitation_RevokeRouteRevokesPending(t *testing.T) {
	pool := onboardingIntegrationPool(t)
	f := newBotInviteFixture(t, pool)
	srv := buildBotIntegrationServer(t, pool)
	tok := ownerToken(t, f.ownerID)

	inv := f.inviteManager(srv, "rm-hiam")
	rec := routerCall(t, srv, http.MethodDelete,
		"/v1/organizations/"+f.orgID.String()+"/members/"+inv.userID.String(), tok, "", `{"role":"organizer"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke membership: status = %d body=%s; want 200", rec.Code, rec.Body.String())
	}
	if f.revokedAt(inv.id) == nil {
		t.Fatal("the pending invitation must be revoked with the membership")
	}
	f.wantCodeDead(srv, inv, 7100000001)
}

func TestMemberRemovalBotInvitation_AdminRouteRevokesPending(t *testing.T) {
	pool := onboardingIntegrationPool(t)
	f := newBotInviteFixture(t, pool)
	srv := buildBotIntegrationServer(t, pool)
	tok := ownerToken(t, f.ownerID)

	inv := f.inviteManager(srv, "rm-admin")
	mid := f.membershipID(inv.userID, "organizer")
	rec := routerCall(t, srv, http.MethodDelete,
		"/v1/admin/organizations/"+f.orgID.String()+"/members/"+mid.String(), tok, "remove member", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("deactivate membership: status = %d body=%s; want 200", rec.Code, rec.Body.String())
	}
	if f.revokedAt(inv.id) == nil {
		t.Fatal("the pending invitation must be revoked with the membership")
	}
	f.wantCodeDead(srv, inv, 7100000002)
}

// Another active membership of the same person in the organization keeps the
// invitation; an accepted invitation is never touched by a removal.
func TestMemberRemovalBotInvitation_OtherMembershipAndAcceptedStay(t *testing.T) {
	pool := onboardingIntegrationPool(t)
	f := newBotInviteFixture(t, pool)
	srv := buildBotIntegrationServer(t, pool)
	tok := ownerToken(t, f.ownerID)
	ctx := context.Background()

	// (a) A second active membership (agent) remains: both routes keep the code.
	inv := f.inviteManager(srv, "rm-keep")
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, org_id, role) VALUES ($1, $2, 'agent')`, inv.userID, f.orgID); err != nil {
		t.Fatalf("insert second membership: %v", err)
	}
	rec := routerCall(t, srv, http.MethodDelete,
		"/v1/organizations/"+f.orgID.String()+"/members/"+inv.userID.String(), tok, "", `{"role":"organizer"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke organizer: status = %d body=%s; want 200", rec.Code, rec.Body.String())
	}
	if at := f.revokedAt(inv.id); at != nil {
		t.Fatalf("invitation revoked at %v although an active membership remains", at)
	}

	inv2 := f.inviteManager(srv, "rm-keep-admin")
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, org_id, role) VALUES ($1, $2, 'agent')`, inv2.userID, f.orgID); err != nil {
		t.Fatalf("insert second membership: %v", err)
	}
	mid := f.membershipID(inv2.userID, "organizer")
	rec = routerCall(t, srv, http.MethodDelete,
		"/v1/admin/organizations/"+f.orgID.String()+"/members/"+mid.String(), tok, "remove member", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("deactivate organizer: status = %d body=%s; want 200", rec.Code, rec.Body.String())
	}
	if at := f.revokedAt(inv2.id); at != nil {
		t.Fatalf("invitation revoked at %v although an active membership remains", at)
	}
	// The code still redeems.
	if rec := f.accept(srv, botTestServiceToken, fmt.Sprintf(`{"code":%q,"email":%q,"telegram_user_id":%d}`, inv2.code, inv2.email, 7100000003)); rec.Code != http.StatusOK {
		t.Fatalf("accept kept invitation: status = %d body=%s; want 200", rec.Code, rec.Body.String())
	}

	// (b) An accepted invitation is left alone when its member is removed.
	inv3 := f.inviteManager(srv, "rm-accepted")
	if rec := f.accept(srv, botTestServiceToken, fmt.Sprintf(`{"code":%q,"email":%q,"telegram_user_id":%d}`, inv3.code, inv3.email, 7100000004)); rec.Code != http.StatusOK {
		t.Fatalf("accept: status = %d body=%s; want 200", rec.Code, rec.Body.String())
	}
	rec = routerCall(t, srv, http.MethodDelete,
		"/v1/organizations/"+f.orgID.String()+"/members/"+inv3.userID.String(), tok, "", `{"role":"organizer"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke accepted member: status = %d body=%s; want 200", rec.Code, rec.Body.String())
	}
	if at := f.revokedAt(inv3.id); at != nil {
		t.Fatalf("an accepted invitation was revoked at %v", at)
	}
}
