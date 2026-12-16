package shopsub

// login.go — signing in to "my subscription" by e-mail (spec 73 §8.2, stage
// S6b), the same shape as "my tickets" (platform/mytickets):
//
//   - the buyer types an address on the storefront; the answer is 202 for any
//     address, so nobody learns who subscribes. A letter is queued only when
//     the address has a subscription of that organization;
//   - the letter's one-time token is minted by the letter job when it sends
//     (MintLoginToken), works 30 minutes and is spent by the exchange, never
//     by opening the page;
//   - the exchange opens a 4-hour bearer session over every subscription of
//     that address in that organization, with full rights (no code needed).
//
// Limits are counted in the database: 3 letters an hour per address and
// organization, 10 an hour per hashed client address.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// Sign-in rules.
const (
	LoginLinkTTL     = 30 * time.Minute
	SessionTTL       = 4 * time.Hour
	loginsPerAddress = 3
	loginsPerIP      = 10
	loginKeepRows    = 7 * 24 * time.Hour
)

// ErrInvalidEmail refuses an address that cannot be one.
var ErrInvalidEmail = newErr(http.StatusBadRequest, "shop_subscription.invalid_email", "enter a valid e-mail address")

// HashToken is what the tables store of a sign-in or session token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])
}

// newToken mints a 64-character hex token.
func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// LoginInput is one "e-mail me a sign-in link".
type LoginInput struct {
	OrgID  uuid.UUID
	Email  string
	Locale string
	// PageURL is the storefront page the letter links to (already checked by
	// the caller), "" for the default.
	PageURL string
	// IPHash is the salted hash of the client address, "" when unknown.
	IPHash string
}

const countRecentLogins = `SELECT
  (SELECT count(*) FROM shop_subscription_logins WHERE org_id = $1 AND email_norm = $2 AND created_at > $4),
  (SELECT count(*) FROM shop_subscription_logins WHERE $3 <> '' AND ip_hash = $3 AND created_at > $4)`

const addressHasSubscription = `SELECT EXISTS (SELECT 1 FROM shop_subscriptions
WHERE org_id = $1 AND buyer_email_norm = $2 AND status <> 'ended')`

const insertLogin = `INSERT INTO shop_subscription_logins (org_id, email_norm, locale, page_url, ip_hash, created_at)
VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`

// RequestLogin records a sign-in request and queues its letter when the
// address has a subscription of the organization. nil is the only success
// answer whether or not a letter was queued; the limits are silent too.
func (s *Service) RequestLogin(ctx context.Context, in LoginInput) error {
	if s == nil || s.o.DB == nil {
		return errors.New("shopsub: the subscription service is not wired")
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if !plausibleEmail(email) {
		return ErrInvalidEmail
	}
	now := s.o.Now().UTC()
	if _, err := s.o.DB.Exec(ctx, `DELETE FROM shop_subscription_logins WHERE created_at < $1`, now.Add(-loginKeepRows)); err != nil {
		return err
	}
	if _, err := s.o.DB.Exec(ctx, `DELETE FROM shop_subscription_sessions WHERE expires_at < $1`, now.Add(-loginKeepRows)); err != nil {
		return err
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		// Count and insert under one per-address lock.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('shop_subscription_login:' || $1::text || ':' || $2, 0))`,
			in.OrgID, email); err != nil {
			return err
		}
		var byEmail, byIP int
		if err := tx.QueryRow(ctx, countRecentLogins, in.OrgID, email, in.IPHash, now.Add(-time.Hour)).Scan(&byEmail, &byIP); err != nil {
			return err
		}
		if byEmail >= loginsPerAddress || byIP >= loginsPerIP {
			return nil
		}
		var has bool
		if err := tx.QueryRow(ctx, addressHasSubscription, in.OrgID, email).Scan(&has); err != nil {
			return err
		}
		var id uuid.UUID
		if err := tx.QueryRow(ctx, insertLogin, in.OrgID, email, NormalizeLocale(in.Locale), strings.TrimSpace(in.PageURL),
			in.IPHash, now).Scan(&id); err != nil {
			return err
		}
		if !has {
			return nil
		}
		if _, err := worker.EnqueueInTx(ctx, tx, JobEmail, AccessLetterPayload{
			Kind: EmailKindLogin, OrgID: in.OrgID.String(), LoginID: id.String(),
		}, emailMaxAttempts); err != nil {
			return fmt.Errorf("shopsub: queue the sign-in letter: %w", err)
		}
		return nil
	})
}

// ErrLoginGone: the sign-in request is unknown, used or too old to mint.
var ErrLoginGone = errors.New("shopsub: the sign-in request is unknown, used or expired")

const mintLogin = `UPDATE shop_subscription_logins
SET    token_sha256 = $2, expires_at = $3
WHERE  id = $1 AND used_at IS NULL AND created_at > $4
RETURNING org_id, email_norm, locale, page_url`

// MintedLogin is a sign-in token ready for its letter.
type MintedLogin struct {
	OrgID     uuid.UUID
	Email     string
	Locale    string
	PageURL   string
	Token     string
	ExpiresAt time.Time
}

// MintLoginToken draws the one-time token of a sign-in request; the letter job
// calls it when it sends (a retried letter draws a new token, the old one
// stops working). ErrLoginGone for an unknown, used or day-old request.
func MintLoginToken(ctx context.Context, db gen.DBTX, loginID uuid.UUID, now time.Time) (MintedLogin, error) {
	token, err := newToken()
	if err != nil {
		return MintedLogin{}, err
	}
	out := MintedLogin{Token: token, ExpiresAt: now.UTC().Add(LoginLinkTTL)}
	err = db.QueryRow(ctx, mintLogin, loginID, HashToken(token), out.ExpiresAt, now.UTC().Add(-24*time.Hour)).
		Scan(&out.OrgID, &out.Email, &out.Locale, &out.PageURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return MintedLogin{}, ErrLoginGone
	}
	if err != nil {
		return MintedLogin{}, err
	}
	return out, nil
}

// Session is a signed-in subscriber.
type Session struct {
	ID    uuid.UUID
	OrgID uuid.UUID
	Email string
}

const spendLogin = `UPDATE shop_subscription_logins SET used_at = $2
WHERE  token_sha256 = $1 AND used_at IS NULL AND expires_at > $2
RETURNING org_id, email_norm`

const insertSession = `INSERT INTO shop_subscription_sessions (org_id, email_norm, token_sha256, created_at, expires_at)
VALUES ($1, $2, $3, $4, $5)`

// ExchangeLogin spends a sign-in token and opens a session; it answers the
// bearer token and its end. An unknown, used or expired token is
// ErrUnauthorized.
func (s *Service) ExchangeLogin(ctx context.Context, token string) (string, time.Time, error) {
	if s == nil || s.o.DB == nil {
		return "", time.Time{}, errors.New("shopsub: the subscription service is not wired")
	}
	token = strings.TrimSpace(token)
	if len(token) != 64 {
		return "", time.Time{}, ErrUnauthorized
	}
	now := s.o.Now().UTC()
	var bearer string
	var expires time.Time
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var org uuid.UUID
		var email string
		err := tx.QueryRow(ctx, spendLogin, HashToken(token), now).Scan(&org, &email)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnauthorized
		}
		if err != nil {
			return err
		}
		if bearer, err = newToken(); err != nil {
			return err
		}
		expires = now.Add(SessionTTL)
		_, err = tx.Exec(ctx, insertSession, org, email, HashToken(bearer), now, expires)
		return err
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return bearer, expires, nil
}

const getSession = `SELECT id, org_id, email_norm FROM shop_subscription_sessions
WHERE token_sha256 = $1 AND revoked_at IS NULL AND expires_at > $2`

// AuthenticateSession resolves a bearer token to its live session
// (ErrUnauthorized otherwise).
func (s *Service) AuthenticateSession(ctx context.Context, token string) (Session, error) {
	if s == nil || s.o.DB == nil {
		return Session{}, errors.New("shopsub: the subscription service is not wired")
	}
	token = strings.TrimSpace(token)
	if len(token) != 64 {
		return Session{}, ErrUnauthorized
	}
	var sess Session
	err := s.o.DB.QueryRow(ctx, getSession, HashToken(token), s.o.Now().UTC()).Scan(&sess.ID, &sess.OrgID, &sess.Email)
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrUnauthorized
	}
	return sess, err
}

const listSessionSubscriptions = `SELECT id FROM shop_subscriptions
WHERE org_id = $1 AND buyer_email_norm = $2
ORDER BY created_at DESC, id`

// SessionSubscriptions lists the subscriptions a session covers, newest first.
func (s *Service) SessionSubscriptions(ctx context.Context, sess Session) ([]gen.ShopSubscriptionRow, error) {
	if s == nil || s.o.DB == nil {
		return nil, errors.New("shopsub: the subscription service is not wired")
	}
	rows, err := s.o.DB.Query(ctx, listSessionSubscriptions, sess.OrgID, sess.Email)
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	q := gen.New(s.o.DB)
	out := make([]gen.ShopSubscriptionRow, 0, len(ids))
	for _, id := range ids {
		sub, err := q.GetShopSubscription(ctx, id, sess.OrgID)
		if err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, nil
}
