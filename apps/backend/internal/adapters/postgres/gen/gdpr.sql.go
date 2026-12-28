// Hand-maintained typed query wrapper; follows sqlc output conventions.
// Run `make sqlc-generate` (requires sqlc >= v1.26) to regenerate from source.
// source: gdpr.sql

// Package gen contains sqlc-generated typed query wrappers.
// Feature #164 — GDPR data workflows (export / delete / consent).
package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ─────────────────────────────────────────────────────────────────────────────
// Row types
// ─────────────────────────────────────────────────────────────────────────────

// DataSubjectRequestRow is the result type for data_subject_requests queries.
type DataSubjectRequestRow struct {
	ID          uuid.UUID  `json:"id"`
	UserID      uuid.UUID  `json:"user_id"`
	RequestType string     `json:"request_type"`
	Status      string     `json:"status"`
	PayloadURL  *string    `json:"payload_url"`
	ErrorMsg    *string    `json:"error_msg"`
	CreatedAt   time.Time  `json:"created_at"`
	CompletedAt *time.Time `json:"completed_at"`
}

// UserExportDataRow is the result type for GetUserExportData.
// Intentionally excludes password_hash and anonymized_at.
type UserExportDataRow struct {
	ID               uuid.UUID  `json:"id"`
	Email            string     `json:"email"`
	PreferredLocale  string     `json:"preferred_locale"`
	CreatedAt        time.Time  `json:"created_at"`
	EmailVerifiedAt  *time.Time `json:"email_verified_at"`
	ConsentGivenAt   *time.Time `json:"consent_given_at"`
	MarketingConsent bool       `json:"marketing_consent"`
}

// ─────────────────────────────────────────────────────────────────────────────
// SQL constants
// ─────────────────────────────────────────────────────────────────────────────

const insertDataSubjectRequest = `-- name: InsertDataSubjectRequest :one
INSERT INTO data_subject_requests (user_id, request_type)
VALUES ($1, $2)
RETURNING id, user_id, request_type, status, payload_url, error_msg, created_at, completed_at
`

const getDataSubjectRequestByID = `-- name: GetDataSubjectRequestByID :one
SELECT id, user_id, request_type, status, payload_url, error_msg, created_at, completed_at
FROM data_subject_requests
WHERE id = $1 AND user_id = $2
`

const listDataSubjectRequestsByUser = `-- name: ListDataSubjectRequestsByUser :many
SELECT id, user_id, request_type, status, payload_url, error_msg, created_at, completed_at
FROM data_subject_requests
WHERE user_id = $1
ORDER BY created_at DESC
`

const getPendingDataSubjectRequests = `-- name: GetPendingDataSubjectRequests :many
SELECT id, user_id, request_type, status, payload_url, error_msg, created_at, completed_at
FROM data_subject_requests
WHERE status = 'pending'
ORDER BY created_at
FOR UPDATE SKIP LOCKED
LIMIT $1
`

const updateDataSubjectRequestStatus = `-- name: UpdateDataSubjectRequestStatus :one
UPDATE data_subject_requests
SET
    status       = $2,
    payload_url  = $3,
    error_msg    = $4,
    completed_at = CASE WHEN $2 IN ('completed', 'failed') THEN now() ELSE completed_at END
WHERE id = $1
RETURNING id, user_id, request_type, status, payload_url, error_msg, created_at, completed_at
`

const anonymizeUser = `-- name: AnonymizeUser :exec
UPDATE users
SET
    email          = 'deleted-' || id::text || '@arena.invalid',
    password_hash  = '',
    preferred_locale = 'en',
    anonymized_at  = now()
WHERE id = $1
`

const recordUserConsent = `-- name: RecordUserConsent :exec
UPDATE users
SET
    consent_given_at = now(),
    marketing_consent = $2
WHERE id = $1
`

const getUserExportData = `-- name: GetUserExportData :one
SELECT
    id,
    email,
    preferred_locale,
    created_at,
    email_verified_at,
    consent_given_at,
    marketing_consent
FROM users
WHERE id = $1
`

// ─────────────────────────────────────────────────────────────────────────────
// Implementations
// ─────────────────────────────────────────────────────────────────────────────

// scanDataSubjectRequest scans a single DataSubjectRequestRow from a pgx Row.
func scanDataSubjectRequest(row interface {
	Scan(dest ...any) error
}) (DataSubjectRequestRow, error) {
	var r DataSubjectRequestRow
	err := row.Scan(
		&r.ID,
		&r.UserID,
		&r.RequestType,
		&r.Status,
		&r.PayloadURL,
		&r.ErrorMsg,
		&r.CreatedAt,
		&r.CompletedAt,
	)
	return r, err
}

// InsertDataSubjectRequest creates a new pending GDPR request (export or delete).
func (q *Queries) InsertDataSubjectRequest(ctx context.Context, userID uuid.UUID, requestType string) (DataSubjectRequestRow, error) {
	row := q.db.QueryRow(ctx, insertDataSubjectRequest, userID, requestType)
	return scanDataSubjectRequest(row)
}

// GetDataSubjectRequestByID fetches a request by ID, scoped to the given user.
// Returns pgx.ErrNoRows when the request does not exist or belongs to another user.
func (q *Queries) GetDataSubjectRequestByID(ctx context.Context, id, userID uuid.UUID) (DataSubjectRequestRow, error) {
	row := q.db.QueryRow(ctx, getDataSubjectRequestByID, id, userID)
	return scanDataSubjectRequest(row)
}

// ListDataSubjectRequestsByUser lists all GDPR requests for a user, newest first.
func (q *Queries) ListDataSubjectRequestsByUser(ctx context.Context, userID uuid.UUID) ([]DataSubjectRequestRow, error) {
	rows, err := q.db.Query(ctx, listDataSubjectRequestsByUser, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []DataSubjectRequestRow
	for rows.Next() {
		r, err := scanDataSubjectRequest(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, r)
	}
	return items, rows.Err()
}

// GetPendingDataSubjectRequests fetches up to limit pending requests for the worker,
// locking them with FOR UPDATE SKIP LOCKED.
func (q *Queries) GetPendingDataSubjectRequests(ctx context.Context, limit int32) ([]DataSubjectRequestRow, error) {
	rows, err := q.db.Query(ctx, getPendingDataSubjectRequests, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []DataSubjectRequestRow
	for rows.Next() {
		r, err := scanDataSubjectRequest(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, r)
	}
	return items, rows.Err()
}

// UpdateDataSubjectRequestStatus transitions a request to a new status.
// payloadURL is set for export completions; errorMsg for failures.
func (q *Queries) UpdateDataSubjectRequestStatus(ctx context.Context, id uuid.UUID, status string, payloadURL, errorMsg *string) (DataSubjectRequestRow, error) {
	row := q.db.QueryRow(ctx, updateDataSubjectRequestStatus, id, status, payloadURL, errorMsg)
	return scanDataSubjectRequest(row)
}

// AnonymizeUser replaces a user's PII with placeholder values.
// Financial records referencing user_id are retained.
func (q *Queries) AnonymizeUser(ctx context.Context, id uuid.UUID) error {
	_, err := q.db.Exec(ctx, anonymizeUser, id)
	return err
}

// RecordUserConsent records consent acceptance for a user.
func (q *Queries) RecordUserConsent(ctx context.Context, id uuid.UUID, marketingConsent bool) error {
	_, err := q.db.Exec(ctx, recordUserConsent, id, marketingConsent)
	return err
}

// GetUserExportData fetches the safe user data fields for a GDPR export dump.
// Does NOT include password_hash.
func (q *Queries) GetUserExportData(ctx context.Context, id uuid.UUID) (UserExportDataRow, error) {
	row := q.db.QueryRow(ctx, getUserExportData, id)
	var r UserExportDataRow
	err := row.Scan(
		&r.ID,
		&r.Email,
		&r.PreferredLocale,
		&r.CreatedAt,
		&r.EmailVerifiedAt,
		&r.ConsentGivenAt,
		&r.MarketingConsent,
	)
	return r, err
}

const forgetUserRefundScanTraces = `-- name: ForgetUserRefundScanTraces :exec
WITH blocks AS (
    UPDATE refund_scan_blocks SET actor_label = NULL
    WHERE actor_key = 'user:' || $1::uuid::text AND actor_label IS NOT NULL
    RETURNING 1
)
DELETE FROM refund_scan_notice_sends
WHERE lower(email) = (SELECT lower(email) FROM users WHERE id = $1::uuid)
`

const forgetUserShopOrders = `-- name: ForgetUserShopOrders :execrows
WITH contexts AS (
    UPDATE shop_order_buyer_contexts bc SET context = '{}'::jsonb
    FROM   shop_orders o
    WHERE  o.id = bc.order_id AND bc.context <> '{}'::jsonb AND o.buyer_email <> ''
      AND  lower(btrim(o.buyer_email)) = (SELECT lower(btrim(email)) FROM users WHERE id = $1::uuid)
    RETURNING 1
)
UPDATE shop_orders
SET    buyer_name = '', buyer_email = '', buyer_phone = '',
       ship_name = '', ship_address1 = '', ship_address2 = '', ship_city = '', ship_postal = '',
       delivery_note = '', staff_note = '', staff_note_by = '', staff_note_at = NULL,
       metadata = metadata || jsonb_build_object('anonymized_at', now()),
       updated_at = now()
WHERE  buyer_email <> ''
  AND  lower(btrim(buyer_email)) = (SELECT lower(btrim(email)) FROM users WHERE id = $1::uuid)
  AND  (status IN ('shipped', 'cancelled', 'expired', 'refunded') OR shipped_at IS NOT NULL)
`

// ForgetUserShopOrders erases the buyer's and the delivery details of the
// merchandise shop orders a user who is being erased placed under their
// address (SA-30): name, e-mail, phone, delivery address and the notes. Only
// orders that are over are touched (shipped, cancelled, expired, refunded):
// one still waiting to be paid or handed over needs its address, and the
// request is not repeated for it. The order itself, its lines and its money
// stay (accounting records). The browser context kept for the Meta conversion
// (IP, User-Agent, cookies) is emptied for ALL their orders, open ones
// included: no delivery needs it. Run it BEFORE AnonymizeUser, which replaces the
// address the orders are found by. Returns how many orders were erased.
func (q *Queries) ForgetUserShopOrders(ctx context.Context, id uuid.UUID) (int64, error) {
	tag, err := q.db.Exec(ctx, forgetUserShopOrders, id)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ForgetUserRefundScanTraces forgets a user who is being erased in the journal
// of scan-blocked refunds: the attempts they made lose their name (the counts
// stay) and the marks of notices delivered to their address are deleted. Run
// it BEFORE AnonymizeUser, which replaces the address.
func (q *Queries) ForgetUserRefundScanTraces(ctx context.Context, id uuid.UUID) error {
	_, err := q.db.Exec(ctx, forgetUserRefundScanTraces, id)
	return err
}
