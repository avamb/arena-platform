// Hand-maintained typed query wrapper; follows sqlc output conventions.
// source: scanner_app_ws.sql (migration 0233, spec 69 MA-16)

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ── socket tickets ──────────────────────────────────────────────────────────

const deleteExpiredScannerWsTickets = `-- name: DeleteExpiredScannerWsTickets :execrows
DELETE FROM scanner_ws_tickets WHERE expires_at <= $1
`

// DeleteExpiredScannerWsTickets deletes every socket ticket that expired at
// or before now. Returns the rows deleted.
func (q *Queries) DeleteExpiredScannerWsTickets(ctx context.Context, now time.Time) (int64, error) {
	tag, err := q.db.Exec(ctx, deleteExpiredScannerWsTickets, now)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

const countLiveScannerWsTickets = `-- name: CountLiveScannerWsTickets :one
SELECT count(*) FROM scanner_ws_tickets WHERE device_id = $1 AND expires_at > $2
`

// CountLiveScannerWsTickets counts the tickets of a device not yet expired
// at now.
func (q *Queries) CountLiveScannerWsTickets(ctx context.Context, deviceID uuid.UUID, now time.Time) (int64, error) {
	var n int64
	err := q.db.QueryRow(ctx, countLiveScannerWsTickets, deviceID, now).Scan(&n)
	return n, err
}

const insertScannerWsTicket = `-- name: InsertScannerWsTicket :exec
INSERT INTO scanner_ws_tickets (ticket_hash, org_id, device_id, expires_at)
VALUES ($1, $2, $3, $4)
`

// InsertScannerWsTicket stores the SHA-256 hex of a socket ticket.
func (q *Queries) InsertScannerWsTicket(ctx context.Context, ticketHash string, orgID, deviceID uuid.UUID, expiresAt time.Time) error {
	_, err := q.db.Exec(ctx, insertScannerWsTicket, ticketHash, orgID, deviceID, expiresAt)
	return err
}

// ScannerWsTicketRow is a socket ticket taken by a connect.
type ScannerWsTicketRow struct {
	DeviceID  uuid.UUID `json:"device_id"`
	OrgID     uuid.UUID `json:"org_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

const takeScannerWsTicket = `-- name: TakeScannerWsTicket :one
DELETE FROM scanner_ws_tickets
WHERE  ticket_hash = $1
RETURNING device_id, org_id, expires_at
`

// TakeScannerWsTicket deletes the ticket of the hash and returns it: a
// ticket is taken once. Unknown or already taken: pgx.ErrNoRows.
func (q *Queries) TakeScannerWsTicket(ctx context.Context, ticketHash string) (ScannerWsTicketRow, error) {
	var r ScannerWsTicketRow
	err := q.db.QueryRow(ctx, takeScannerWsTicket, ticketHash).Scan(&r.DeviceID, &r.OrgID, &r.ExpiresAt)
	return r, err
}

// ── the device and its dates ────────────────────────────────────────────────

const getScannerDeviceByID = `-- name: GetScannerDeviceByID :one
SELECT d.id, d.org_id, d.user_id, d.pass_id, d.label, d.platform, d.last_seen_at, d.controller_name, d.pair_confirmed,
       (d.revoked_at IS NOT NULL), d.access_expires_at,
       (o.deleted_at IS NOT NULL),
       (d.user_id IS NOT NULL AND EXISTS (
           SELECT 1
           FROM   memberships m
           JOIN   users u             ON u.id = m.user_id AND u.deactivated_at IS NULL
           JOIN   roles r             ON r.org_id IS NULL AND r.name = m.role
           JOIN   role_permissions rp ON rp.role_id = r.id
           JOIN   permissions p       ON p.id = rp.permission_id AND p.name = 'scan.perform'
           WHERE  m.user_id = d.user_id AND m.org_id = d.org_id AND m.status = 'active'
             AND  m.role NOT IN ('platform_superadmin', 'platform_operator'))),
       COALESCE(sp.revoked_at IS NOT NULL, false), sp.kind, sp.valid_from, sp.valid_until, LEAST(sp.revoked_at, d.replaced_at)
FROM   scanner_devices d
JOIN   organizations o ON o.id = d.org_id
LEFT   JOIN scanner_passes sp ON sp.id = d.pass_id AND sp.org_id = d.org_id
WHERE  d.id = $1
`

// GetScannerDeviceByID reads a device by its id with the same columns as
// GetScannerDeviceForAuth (the socket re-checks its device without a token).
// Unknown id: pgx.ErrNoRows.
func (q *Queries) GetScannerDeviceByID(ctx context.Context, id uuid.UUID) (ScannerDeviceAuthRow, error) {
	var r ScannerDeviceAuthRow
	err := q.db.QueryRow(ctx, getScannerDeviceByID, id).Scan(
		&r.ID, &r.OrgID, &r.UserID, &r.PassID, &r.Label, &r.Platform, &r.LastSeenAt,
		&r.ControllerName, &r.PairConfirmed,
		&r.Revoked, &r.AccessExpiresAt, &r.OrgArchived, &r.UserCanScan,
		&r.PassRevoked, &r.PassKind, &r.PassValidFrom, &r.PassValidUntil, &r.PassRevokedAt)
	return r, err
}

const listScannerSocketSessionIDs = `-- name: ListScannerSocketSessionIDs :many
SELECT s.id
FROM   sessions s
JOIN   events e ON e.id = s.event_id AND e.org_id = $1 AND e.deleted_at IS NULL
WHERE  s.deleted_at IS NULL
  AND  s.status IN ('scheduled', 'completed', 'cancelled')
  AND  s.sales_mode <> 'external'
  AND  (($2::uuid IS NULL AND s.end_at >= $3)
        OR ($2::uuid IS NOT NULL AND EXISTS (
            SELECT 1 FROM scanner_pass_scope ps WHERE ps.pass_id = $2::uuid AND ps.session_id = s.id
              AND (NOT ps.standing OR s.end_at >= $3))))
ORDER  BY abs(extract(epoch FROM (s.start_at - $4::timestamptz))), s.id
LIMIT  $5
`

// ListScannerSocketSessionIDs lists the ids of the dates a device sees, with
// the filter of GetScannerAppSession: an organizer device (passID nil) the
// dates of its organization that end at or after endedAfter, a pass device
// the dates of its pass. The nearest to now first, at most limit.
func (q *Queries) ListScannerSocketSessionIDs(ctx context.Context, orgID uuid.UUID, passID *uuid.UUID, endedAfter, now time.Time, limit int32) ([]uuid.UUID, error) {
	rows, err := q.db.Query(ctx, listScannerSocketSessionIDs, orgID, passID, endedAfter, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

const lockScannerWsTicketsOfDevice = `-- name: LockScannerWsTicketsOfDevice :exec
SELECT pg_advisory_xact_lock(hashtextextended('scanner_ws_tickets:' || $1::text, 0))
`

// LockScannerWsTicketsOfDevice serializes the ticket issues of one device
// until the end of the transaction, so the count and the insert of the
// per-device limit cannot race.
func (q *Queries) LockScannerWsTicketsOfDevice(ctx context.Context, deviceID uuid.UUID) error {
	_, err := q.db.Exec(ctx, lockScannerWsTicketsOfDevice, deviceID)
	return err
}

// ── socket connect attempts ─────────────────────────────────────────────────

const deleteOldScannerWsAttempts = `-- name: DeleteOldScannerWsAttempts :execrows
DELETE FROM scanner_ws_attempts WHERE created_at < $1
`

// DeleteOldScannerWsAttempts deletes the connect attempts made before
// before. Returns the rows deleted.
func (q *Queries) DeleteOldScannerWsAttempts(ctx context.Context, before time.Time) (int64, error) {
	tag, err := q.db.Exec(ctx, deleteOldScannerWsAttempts, before)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

const insertScannerWsAttempt = `-- name: InsertScannerWsAttempt :exec
INSERT INTO scanner_ws_attempts (ip_hash, failed, created_at) VALUES ($1, $2, $3)
`

// InsertScannerWsAttempt records one connect of an address.
func (q *Queries) InsertScannerWsAttempt(ctx context.Context, ipHash string, failed bool, at time.Time) error {
	_, err := q.db.Exec(ctx, insertScannerWsAttempt, ipHash, failed, at)
	return err
}

const countScannerWsAttemptsByIP = `-- name: CountScannerWsAttemptsByIP :one
SELECT count(*), count(*) FILTER (WHERE failed)
FROM   scanner_ws_attempts
WHERE  ip_hash = $1 AND created_at > $2
`

// CountScannerWsAttemptsByIP counts the connects and the failed connects of
// an address after since.
func (q *Queries) CountScannerWsAttemptsByIP(ctx context.Context, ipHash string, since time.Time) (total, failed int64, err error) {
	err = q.db.QueryRow(ctx, countScannerWsAttemptsByIP, ipHash, since).Scan(&total, &failed)
	return total, failed, err
}

// ── the hint poller ─────────────────────────────────────────────────────────

const pollScannerCopyJournalSessions = `-- name: PollScannerCopyJournalSessions :one
WITH b AS (SELECT pg_snapshot_xmin(pg_current_snapshot()) AS hi)
SELECT b.hi::text::bigint,
       ARRAY(SELECT DISTINCT j.session_id
             FROM   scanner_copy_journal j
             WHERE  $1::bigint IS NOT NULL
               AND  j.xid >= $1::bigint::text::xid8
               AND  j.xid < b.hi)::uuid[]
FROM   b
`

// PollScannerCopyJournalSessions returns the xmin of the current snapshot
// (the next after) and the dates with journal rows of transactions with xid
// in [after, that xmin): every such transaction has ended. after nil: only
// the bound, no dates.
func (q *Queries) PollScannerCopyJournalSessions(ctx context.Context, after *int64) (int64, []uuid.UUID, error) {
	var bound int64
	var ids []uuid.UUID
	err := q.db.QueryRow(ctx, pollScannerCopyJournalSessions, after).Scan(&bound, &ids)
	return bound, ids, err
}
