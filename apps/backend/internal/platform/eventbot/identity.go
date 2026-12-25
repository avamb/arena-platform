package eventbot

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
)

// userJWTTTL bounds the token the bot mints per interaction. It is never
// stored and never leaves the bot process except as a request header.
const userJWTTTL = 5 * time.Minute

// Identity is who a Telegram account speaks as.
type Identity struct {
	Link gen.BotTelegramLinkRow
	// Memberships: the organizations the person can WORK in. An archived
	// organization is never in this list, see Archived.
	Memberships []Membership
	// Archived: organizations a platform superadmin archived. Shown as such,
	// never chosen and never offered as an action.
	Archived []Membership
	Current  *Membership
	// Superadmin: the platform operator. Memberships then lists EVERY
	// organization (as owner).
	Superadmin bool
	// OwnRoles: the person's REAL membership role per organization (from
	// /v1/me), filled for a superadmin whose Memberships are synthetic owners.
	OwnRoles map[uuid.UUID]string
}

// Locale is the language the bot answers this account in.
func (id *Identity) Locale() string {
	if id == nil {
		return "en"
	}
	return NormalizeLocale(id.Link.Locale)
}

// TokenMinter issues user JWTs the same way POST /v1/auth/login does: no
// roles in the claim, permissions resolved from memberships by the API.
type TokenMinter struct {
	secret   string
	issuer   string
	audience string
}

// NewTokenMinter configures the minter with the API's own signing values.
func NewTokenMinter(secret, issuer, audience string) *TokenMinter {
	return &TokenMinter{secret: secret, issuer: issuer, audience: audience}
}

// Mint returns a short-lived JWT for userID.
func (m *TokenMinter) Mint(userID uuid.UUID) (string, error) {
	tok, _, err := auth.IssueJWT(m.secret, userID, nil, nil, m.issuer, m.audience, userJWTTTL)
	return tok, err
}

// ErrNotLinked means the Telegram account has no active link.
var ErrNotLinked = errors.New("eventbot: telegram account is not linked")

// resolveIdentity loads the link of a Telegram account, mints its JWT and
// reads its memberships from /v1/me. The current organization is the
// remembered one when the user still belongs to it and it is not archived,
// otherwise the only working membership, otherwise nil (the caller asks).
//
// A platform superadmin (the operator) has no memberships of their own:
// their organization list is every organization of the platform, each as
// owner, and the API lets them through on the X-Admin-Reason the client
// always sends.
func (b *Bot) resolveIdentity(ctx context.Context, telegramUserID int64) (*Identity, string, error) {
	link, err := b.queries.GetBotTelegramLink(ctx, telegramUserID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrNotLinked
		}
		return nil, "", err
	}
	if link.RevokedAt != nil {
		// Nobody is left to continue a started invitation operation, and it holds
		// the guests' addresses (invite_run.go).
		b.dropInviteRun(ctx, telegramUserID)
		return nil, "", ErrNotLinked
	}
	jwt, err := b.minter.Mint(link.UserID)
	if err != nil {
		return nil, "", err
	}
	me, err := b.arena.MeInfo(ctx, jwt)
	if err != nil {
		return nil, "", err
	}
	memberships := me.Memberships
	var ownRoles map[uuid.UUID]string
	if me.Superadmin {
		ownRoles = map[uuid.UUID]string{}
		for _, m := range me.Memberships {
			ownRoles[m.OrgID] = m.Role
		}
		all, err := b.arena.AllOrganizations(ctx, jwt)
		if err != nil {
			return nil, "", err
		}
		memberships = all
	}
	id, remember := buildIdentity(link, memberships, me.Superadmin)
	id.OwnRoles = ownRoles
	if remember != nil {
		_ = b.queries.SetBotTelegramLinkCurrentOrg(ctx, telegramUserID, remember)
		b.an.forget(telegramUserID)
	}
	return id, jwt, nil
}

// buildIdentity splits the memberships into working and archived
// organizations and picks the current one: the remembered organization while
// it is still a working one, otherwise the only working organization (then
// also returned as the id to remember), otherwise none and the caller asks.
// A remembered organization that was archived since is simply not found among
// the working ones, so it never stays current.
func buildIdentity(link gen.BotTelegramLinkRow, all []Membership, superadmin bool) (*Identity, *uuid.UUID) {
	memberships, archived := splitArchived(all)
	id := &Identity{Link: link, Memberships: memberships, Archived: archived, Superadmin: superadmin}
	if link.CurrentOrgID != nil {
		for i := range memberships {
			if memberships[i].OrgID == *link.CurrentOrgID {
				id.Current = &memberships[i]
				break
			}
		}
	}
	if id.Current == nil && len(memberships) == 1 {
		id.Current = &memberships[0]
		orgID := memberships[0].OrgID
		return id, &orgID
	}
	return id, nil
}
