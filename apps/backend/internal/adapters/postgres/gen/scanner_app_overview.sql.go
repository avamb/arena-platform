// Hand-maintained typed query wrapper; follows sqlc output conventions.
// source: scanner_app_overview.sql (migration 0268, spec 75)

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ScannerOverviewSessionRow is a date as the overview and the letter name it.
type ScannerOverviewSessionRow struct {
	SessionID     uuid.UUID  `json:"session_id"`
	EventID       uuid.UUID  `json:"event_id"`
	EventName     string     `json:"event_name"`
	StartAt       time.Time  `json:"start_at"`
	VenueTimezone *string    `json:"venue_timezone"`
	VenueName     *string    `json:"venue_name"`
	DoorsOpenAt   *time.Time `json:"doors_open_at"`
}

func (q *Queries) scannerOverviewSessions(ctx context.Context, sql string, args ...any) ([]ScannerOverviewSessionRow, error) {
	rows, err := q.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScannerOverviewSessionRow
	for rows.Next() {
		var r ScannerOverviewSessionRow
		if err := rows.Scan(&r.SessionID, &r.EventID, &r.EventName, &r.StartAt, &r.VenueTimezone, &r.VenueName, &r.DoorsOpenAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const listScannerOverviewSessions = `-- name: ListScannerOverviewSessions :many
SELECT s.id, s.event_id, e.name, s.start_at, v.timezone, v.name, s.doors_open_at
FROM   sessions s
JOIN   events e ON e.id = s.event_id AND e.org_id = $1 AND e.deleted_at IS NULL
LEFT   JOIN venues v ON v.id = s.venue_id
WHERE  s.deleted_at IS NULL
  AND  s.status IN ('scheduled', 'completed')
  AND  s.sales_mode <> 'external'
  AND  s.start_at >= $3
  AND  ($2::uuid IS NULL OR s.event_id = $2::uuid)
ORDER  BY s.start_at, s.id
LIMIT  $4
`

// ListScannerOverviewSessions lists up to limit live dates of orgID (of one
// event when eventID is set) that start at or after since, by start: no
// draft, cancelled or partner date.
func (q *Queries) ListScannerOverviewSessions(ctx context.Context, orgID uuid.UUID, eventID *uuid.UUID, since time.Time, limit int32) ([]ScannerOverviewSessionRow, error) {
	return q.scannerOverviewSessions(ctx, listScannerOverviewSessions, orgID, eventID, since, limit)
}

// ScannerControllerRow is an open pass with its connected phones. SessionID
// and AllTiers are set by ListScannerControllersOfSessions only.
type ScannerControllerRow struct {
	SessionID  uuid.UUID  `json:"session_id"`
	AllTiers   bool       `json:"all_tiers"`
	PassID     uuid.UUID  `json:"pass_id"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`
	ValidFrom  *time.Time `json:"valid_from"`
	ValidUntil *time.Time `json:"valid_until"`
	MaxDevices int32      `json:"max_devices"`
	CreatedAt  time.Time  `json:"created_at"`
	Phones     int64      `json:"phones"`
	// RecentPhones are the Phones seen after the seenSince of the query (a
	// phone never seen counts from its pairing).
	RecentPhones int64      `json:"recent_phones"`
	LastSeenAt   *time.Time `json:"last_seen_at"`
}

const listScannerControllersOfSessions = `-- name: ListScannerControllersOfSessions :many
-- The open passes with stored dates (standard, demo) of the dates $2.
SELECT ps.session_id, (ps.all_tiers AND ps.sector_plan_version_id IS NULL),
       p.id, COALESCE(p.controller_name, p.label), p.kind, p.valid_from, p.valid_until, p.max_devices, p.created_at,
       c.phones, c.recent_phones, c.last_seen_at
FROM   scanner_pass_scope ps
JOIN   scanner_passes p ON p.id = ps.pass_id AND p.org_id = $1
CROSS  JOIN LATERAL (
           SELECT count(*) FILTER (WHERE d.refresh_expires_at IS NULL OR d.refresh_expires_at > $3) AS phones,
                  count(*) FILTER (WHERE (d.refresh_expires_at IS NULL OR d.refresh_expires_at > $3)
                                     AND COALESCE(d.last_seen_at, d.created_at) > $4) AS recent_phones,
                  max(d.last_seen_at) AS last_seen_at
           FROM   scanner_devices d
           WHERE  d.pass_id = p.id AND d.revoked_at IS NULL AND d.replaced_at IS NULL) c
WHERE  ps.session_id = ANY($2::uuid[])
  AND  NOT ps.standing
  AND  p.revoked_at IS NULL
  AND  (p.kind = 'demo' OR p.valid_until > $3)
ORDER  BY p.created_at, p.id
`

// ListScannerControllersOfSessions lists the passes of orgID open at now on
// each of the dates, one row per date and pass; standing passes are left out
// (ListStandingScannerControllers).
func (q *Queries) ListScannerControllersOfSessions(ctx context.Context, orgID uuid.UUID, sessionIDs []uuid.UUID, now, seenSince time.Time) ([]ScannerControllerRow, error) {
	rows, err := q.db.Query(ctx, listScannerControllersOfSessions, orgID, sessionIDs, now, seenSince)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScannerControllerRow
	for rows.Next() {
		var r ScannerControllerRow
		if err := rows.Scan(&r.SessionID, &r.AllTiers, &r.PassID, &r.Name, &r.Kind, &r.ValidFrom, &r.ValidUntil,
			&r.MaxDevices, &r.CreatedAt, &r.Phones, &r.RecentPhones, &r.LastSeenAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const listStandingScannerControllers = `-- name: ListStandingScannerControllers :many
SELECT p.id, COALESCE(p.controller_name, p.label), p.kind, p.valid_from, p.valid_until, p.max_devices, p.created_at,
       c.phones, c.recent_phones, c.last_seen_at
FROM   scanner_passes p
CROSS  JOIN LATERAL (
           SELECT count(*) FILTER (WHERE d.refresh_expires_at IS NULL OR d.refresh_expires_at > $2) AS phones,
                  count(*) FILTER (WHERE (d.refresh_expires_at IS NULL OR d.refresh_expires_at > $2)
                                     AND COALESCE(d.last_seen_at, d.created_at) > $3) AS recent_phones,
                  max(d.last_seen_at) AS last_seen_at
           FROM   scanner_devices d
           WHERE  d.pass_id = p.id AND d.revoked_at IS NULL AND d.replaced_at IS NULL) c
WHERE  p.org_id = $1
  AND  p.kind = 'standing'
  AND  p.revoked_at IS NULL
  AND  (p.valid_until IS NULL OR p.valid_until > $2)
ORDER  BY p.created_at, p.id
`

// ListStandingScannerControllers lists the standing passes of orgID open at
// now, oldest first.
func (q *Queries) ListStandingScannerControllers(ctx context.Context, orgID uuid.UUID, now, seenSince time.Time) ([]ScannerControllerRow, error) {
	rows, err := q.db.Query(ctx, listStandingScannerControllers, orgID, now, seenSince)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScannerControllerRow
	for rows.Next() {
		r := ScannerControllerRow{AllTiers: true}
		if err := rows.Scan(&r.PassID, &r.Name, &r.Kind, &r.ValidFrom, &r.ValidUntil,
			&r.MaxDevices, &r.CreatedAt, &r.Phones, &r.RecentPhones, &r.LastSeenAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const countScannerOrganizerPhones = `-- name: CountScannerOrganizerPhones :one
-- The connected personal phones of the people who may scan in the organization.
SELECT count(*), count(*) FILTER (WHERE COALESCE(d.last_seen_at, d.created_at) > $3)
FROM   scanner_devices d
WHERE  d.org_id = $1
  AND  d.user_id IS NOT NULL
  AND  d.revoked_at IS NULL
  AND  (d.refresh_expires_at IS NULL OR d.refresh_expires_at > $2)
  AND  EXISTS (
           SELECT 1
           FROM   memberships m
           JOIN   users u             ON u.id = m.user_id AND u.deactivated_at IS NULL
           JOIN   roles r             ON r.org_id IS NULL AND r.name = m.role
           JOIN   role_permissions rp ON rp.role_id = r.id
           JOIN   permissions p       ON p.id = rp.permission_id AND p.name = 'scan.perform'
           WHERE  m.user_id = d.user_id AND m.org_id = d.org_id AND m.status = 'active'
             AND  m.role NOT IN ('platform_superadmin', 'platform_operator'))
`

// CountScannerOrganizerPhones counts the connected personal phones of orgID
// whose person may still scan there; recent are the ones seen after seenSince.
func (q *Queries) CountScannerOrganizerPhones(ctx context.Context, orgID uuid.UUID, now, seenSince time.Time) (all, recent int64, err error) {
	err = q.db.QueryRow(ctx, countScannerOrganizerPhones, orgID, now, seenSince).Scan(&all, &recent)
	return all, recent, err
}

// ── the letter with a pairing link ──────────────────────────────────────────

const lockScannerPassEmailLimit = `-- name: LockScannerPassEmailLimit :exec
SELECT pg_advisory_xact_lock(hashtextextended('scanner_pass_email:' || $1::text, 0))
`

// LockScannerPassEmailLimit serializes the letters of one limit key (an
// organization or an address hash) until the transaction ends.
func (q *Queries) LockScannerPassEmailLimit(ctx context.Context, key string) error {
	_, err := q.db.Exec(ctx, lockScannerPassEmailLimit, key)
	return err
}

const countScannerPassEmailsOfOrg = `-- name: CountScannerPassEmailsOfOrg :one
SELECT count(*), min(created_at) FROM scanner_pass_emails WHERE org_id = $1 AND created_at > $2
`

// CountScannerPassEmailsOfOrg counts the letters of orgID after since and
// the time of the oldest of them (nil for none).
func (q *Queries) CountScannerPassEmailsOfOrg(ctx context.Context, orgID uuid.UUID, since time.Time) (int64, *time.Time, error) {
	var n int64
	var oldest *time.Time
	err := q.db.QueryRow(ctx, countScannerPassEmailsOfOrg, orgID, since).Scan(&n, &oldest)
	return n, oldest, err
}

const countScannerPassEmailsTo = `-- name: CountScannerPassEmailsTo :one
SELECT count(*), min(created_at) FROM scanner_pass_emails WHERE email_hash = $1 AND created_at > $2
`

// CountScannerPassEmailsTo is CountScannerPassEmailsOfOrg for one address, of
// every organization.
func (q *Queries) CountScannerPassEmailsTo(ctx context.Context, emailHash string, since time.Time) (int64, *time.Time, error) {
	var n int64
	var oldest *time.Time
	err := q.db.QueryRow(ctx, countScannerPassEmailsTo, emailHash, since).Scan(&n, &oldest)
	return n, oldest, err
}

const insertScannerPassEmail = `-- name: InsertScannerPassEmail :exec
INSERT INTO scanner_pass_emails (org_id, pass_id, email_hash, created_at) VALUES ($1, $2, $3, $4)
`

// InsertScannerPassEmail records one letter; the address is a hash.
func (q *Queries) InsertScannerPassEmail(ctx context.Context, orgID, passID uuid.UUID, emailHash string, at time.Time) error {
	_, err := q.db.Exec(ctx, insertScannerPassEmail, orgID, passID, emailHash, at)
	return err
}

const deleteOldScannerPassEmails = `-- name: DeleteOldScannerPassEmails :exec
DELETE FROM scanner_pass_emails WHERE org_id = $1 AND created_at < $2
`

// DeleteOldScannerPassEmails deletes the records of orgID older than before.
func (q *Queries) DeleteOldScannerPassEmails(ctx context.Context, orgID uuid.UUID, before time.Time) error {
	_, err := q.db.Exec(ctx, deleteOldScannerPassEmails, orgID, before)
	return err
}

const listScannerPassEmailDates = `-- name: ListScannerPassEmailDates :many
-- The live dates of a pass with stored dates, for the text of its letter.
SELECT s.id, s.event_id, e.name, s.start_at, v.timezone, v.name, s.doors_open_at
FROM   scanner_pass_scope ps
JOIN   sessions s ON s.id = ps.session_id AND s.deleted_at IS NULL
JOIN   events e ON e.id = s.event_id AND e.org_id = $2 AND e.deleted_at IS NULL
LEFT   JOIN venues v ON v.id = s.venue_id
WHERE  ps.pass_id = $1
  AND  NOT ps.standing
ORDER  BY s.start_at, s.id
`

// ListScannerPassEmailDates lists the live dates of a standard or demo pass
// that belong to orgID, by start.
func (q *Queries) ListScannerPassEmailDates(ctx context.Context, passID, orgID uuid.UUID) ([]ScannerOverviewSessionRow, error) {
	return q.scannerOverviewSessions(ctx, listScannerPassEmailDates, passID, orgID)
}

const getScannerPassEmailOrg = `-- name: GetScannerPassEmailOrg :one
SELECT name, default_locale FROM organizations WHERE id = $1
`

// GetScannerPassEmailOrg reads the name and the language of an organization.
func (q *Queries) GetScannerPassEmailOrg(ctx context.Context, orgID uuid.UUID) (name, locale string, err error) {
	err = q.db.QueryRow(ctx, getScannerPassEmailOrg, orgID).Scan(&name, &locale)
	return name, locale, err
}
