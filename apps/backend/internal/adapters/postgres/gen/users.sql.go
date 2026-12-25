// Hand-maintained typed query wrapper; follows sqlc output conventions.
// Run `make sqlc-generate` (requires sqlc >= v1.26) to regenerate from source.
// source: users.sql

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

const insertUser = `-- name: InsertUser :one
INSERT INTO users (email, password_hash, preferred_locale)
VALUES ($1, $2, $3)
RETURNING id, display_number, email, preferred_locale, created_at, email_verified_at
`

// InsertUserRow is the result type for InsertUser.
type InsertUserRow struct {
	ID              uuid.UUID  `json:"id"`
	DisplayNumber   int64      `json:"display_number"`
	Email           string     `json:"email"`
	PreferredLocale string     `json:"preferred_locale"`
	CreatedAt       time.Time  `json:"created_at"`
	EmailVerifiedAt *time.Time `json:"email_verified_at"`
}

// InsertUser inserts a new user and returns the created row.
// The caller must supply a normalised (lowercase, trimmed) email and a
// bcrypt hash at cost ≥ 12 as passwordHash.
func (q *Queries) InsertUser(ctx context.Context, email, passwordHash, preferredLocale string) (InsertUserRow, error) {
	row := q.db.QueryRow(ctx, insertUser, email, passwordHash, preferredLocale)
	var i InsertUserRow
	err := row.Scan(
		&i.ID,
		&i.DisplayNumber,
		&i.Email,
		&i.PreferredLocale,
		&i.CreatedAt,
		&i.EmailVerifiedAt,
	)
	return i, err
}

const getUserByEmail = `-- name: GetUserByEmail :one
SELECT id, email, password_hash, preferred_locale, created_at, email_verified_at, deactivated_at
FROM users
WHERE email = $1
`

// GetUserByEmailRow is the result type for GetUserByEmail.
type GetUserByEmailRow struct {
	ID              uuid.UUID  `json:"id"`
	Email           string     `json:"email"`
	PasswordHash    string     `json:"password_hash"`
	PreferredLocale string     `json:"preferred_locale"`
	CreatedAt       time.Time  `json:"created_at"`
	EmailVerifiedAt *time.Time `json:"email_verified_at"`
	DeactivatedAt   *time.Time `json:"deactivated_at"`
}

// GetUserByEmail fetches a user row by normalised email address.
// Returns pgx.ErrNoRows when no matching user exists.
func (q *Queries) GetUserByEmail(ctx context.Context, email string) (GetUserByEmailRow, error) {
	row := q.db.QueryRow(ctx, getUserByEmail, email)
	var i GetUserByEmailRow
	err := row.Scan(
		&i.ID,
		&i.Email,
		&i.PasswordHash,
		&i.PreferredLocale,
		&i.CreatedAt,
		&i.EmailVerifiedAt,
		&i.DeactivatedAt,
	)
	return i, err
}

const insertEmailVerificationToken = `-- name: InsertEmailVerificationToken :exec
INSERT INTO email_verification_tokens (token, user_id, expires_at)
VALUES ($1, $2, $3)
`

// InsertEmailVerificationToken inserts a new email-verification token row.
// token is a 64-character hex string (32 random bytes).
// expiresAt should be now()+24h, set by the application layer.
func (q *Queries) InsertEmailVerificationToken(ctx context.Context, token string, userID uuid.UUID, expiresAt time.Time) error {
	_, err := q.db.Exec(ctx, insertEmailVerificationToken, token, userID, expiresAt)
	return err
}

const getEmailVerificationToken = `-- name: GetEmailVerificationToken :one
SELECT token, user_id, expires_at, used_at
FROM email_verification_tokens
WHERE token = $1
`

// GetEmailVerificationTokenRow is the result type for GetEmailVerificationToken.
type GetEmailVerificationTokenRow struct {
	Token     string     `json:"token"`
	UserID    uuid.UUID  `json:"user_id"`
	ExpiresAt time.Time  `json:"expires_at"`
	UsedAt    *time.Time `json:"used_at"`
}

// GetEmailVerificationToken fetches the token row so the handler can verify
// expiry, check that it has not been used, and retrieve the associated user_id.
// Returns pgx.ErrNoRows when the token does not exist.
func (q *Queries) GetEmailVerificationToken(ctx context.Context, token string) (GetEmailVerificationTokenRow, error) {
	row := q.db.QueryRow(ctx, getEmailVerificationToken, token)
	var i GetEmailVerificationTokenRow
	err := row.Scan(
		&i.Token,
		&i.UserID,
		&i.ExpiresAt,
		&i.UsedAt,
	)
	return i, err
}

const markEmailVerifiedIfUnset = `-- name: MarkEmailVerifiedIfUnset :exec
UPDATE users
SET email_verified_at = now()
WHERE id = $1 AND email_verified_at IS NULL
`

// MarkEmailVerifiedIfUnset sets email_verified_at = now() when it is still
// NULL and leaves an earlier confirmation as it is. Used when a password is
// set through an e-mailed link: the link proves the address.
func (q *Queries) MarkEmailVerifiedIfUnset(ctx context.Context, id uuid.UUID) error {
	_, err := q.db.Exec(ctx, markEmailVerifiedIfUnset, id)
	return err
}

const consumeEmailVerificationToken = `-- name: ConsumeEmailVerificationToken :one
UPDATE email_verification_tokens
SET used_at = now()
WHERE token = $1 AND used_at IS NULL AND expires_at > now()
RETURNING user_id
`

// ConsumeEmailVerificationToken stamps used_at on an unused, unexpired token
// and returns its owner. A token is consumed at most once. Returns
// pgx.ErrNoRows when the token is unknown, already used or expired.
func (q *Queries) ConsumeEmailVerificationToken(ctx context.Context, token string) (uuid.UUID, error) {
	row := q.db.QueryRow(ctx, consumeEmailVerificationToken, token)
	var userID uuid.UUID
	err := row.Scan(&userID)
	return userID, err
}

const invalidateUserVerificationTokens = `-- name: InvalidateUserVerificationTokens :exec
UPDATE email_verification_tokens
SET used_at = now()
WHERE user_id = $1 AND used_at IS NULL
`

// InvalidateUserVerificationTokens closes every verification token of the
// user that is still unused.
func (q *Queries) InvalidateUserVerificationTokens(ctx context.Context, userID uuid.UUID) error {
	_, err := q.db.Exec(ctx, invalidateUserVerificationTokens, userID)
	return err
}

const lockUserEmailState = `-- name: LockUserEmailState :one
SELECT email_verified_at
FROM users
WHERE id = $1
FOR NO KEY UPDATE
`

// LockUserEmailState locks the user row against changes until the transaction
// ends and returns when the address was confirmed (nil = never). Returns
// pgx.ErrNoRows when the user does not exist.
func (q *Queries) LockUserEmailState(ctx context.Context, id uuid.UUID) (*time.Time, error) {
	row := q.db.QueryRow(ctx, lockUserEmailState, id)
	var emailVerifiedAt *time.Time
	err := row.Scan(&emailVerifiedAt)
	return emailVerifiedAt, err
}

const updateUserPassword = `-- name: UpdateUserPassword :exec
UPDATE users
SET password_hash = $2
WHERE id = $1
`

// UpdateUserPassword replaces the bcrypt password_hash for the user identified
// by id. Used by the password-reset confirm handler (feature #116).
// The caller must supply a hash generated by bcrypt at cost ≥ 12.
func (q *Queries) UpdateUserPassword(ctx context.Context, id uuid.UUID, passwordHash string) error {
	_, err := q.db.Exec(ctx, updateUserPassword, id, passwordHash)
	return err
}
