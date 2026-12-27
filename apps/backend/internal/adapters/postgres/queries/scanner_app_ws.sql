-- scanner_app_ws.sql — the hint socket of the door-control app (migration
-- 0233, spec 69 section 5.3, MA-16).

-- name: DeleteExpiredScannerWsTickets :execrows
DELETE FROM scanner_ws_tickets WHERE expires_at <= $1;

-- name: CountLiveScannerWsTickets :one
SELECT count(*) FROM scanner_ws_tickets WHERE device_id = $1 AND expires_at > $2;

-- name: InsertScannerWsTicket :exec
INSERT INTO scanner_ws_tickets (ticket_hash, org_id, device_id, expires_at)
VALUES ($1, $2, $3, $4);

-- name: TakeScannerWsTicket :one
DELETE FROM scanner_ws_tickets
WHERE  ticket_hash = $1
RETURNING device_id, org_id, expires_at;

-- name: GetScannerDeviceByID :one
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
WHERE  d.id = $1;

-- name: ListScannerSocketSessionIDs :many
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
LIMIT  $5;

-- name: LockScannerWsTicketsOfDevice :exec
SELECT pg_advisory_xact_lock(hashtextextended('scanner_ws_tickets:' || $1::text, 0));

-- name: DeleteOldScannerWsAttempts :execrows
DELETE FROM scanner_ws_attempts WHERE created_at < $1;

-- name: InsertScannerWsAttempt :exec
INSERT INTO scanner_ws_attempts (ip_hash, failed, created_at) VALUES ($1, $2, $3);

-- name: CountScannerWsAttemptsByIP :one
SELECT count(*), count(*) FILTER (WHERE failed)
FROM   scanner_ws_attempts
WHERE  ip_hash = $1 AND created_at > $2;

-- name: PollScannerCopyJournalSessions :one
WITH b AS (SELECT pg_snapshot_xmin(pg_current_snapshot()) AS hi)
SELECT b.hi::text::bigint,
       ARRAY(SELECT DISTINCT j.session_id
             FROM   scanner_copy_journal j
             WHERE  $1::bigint IS NOT NULL
               AND  j.xid >= $1::bigint::text::xid8
               AND  j.xid < b.hi)::uuid[]
FROM   b;
