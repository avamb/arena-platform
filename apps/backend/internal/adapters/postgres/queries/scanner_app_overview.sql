-- Scanner app: door controllers of an organization (migration 0268, spec 75
-- section 4): the overview of the next dates and the letter with a pairing
-- link. The hand-maintained wrappers live in gen/scanner_app_overview.sql.go;
-- the package that uses them is internal/platform/scannerapp.
--
-- A phone counts as connected while it is not revoked and its refresh token
-- has not expired: a phone that was not used for the whole refresh term can
-- no longer check tickets.

-- name: ListScannerOverviewSessions :many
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
LIMIT  $4;

-- name: ListScannerControllersOfSessions :many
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
ORDER  BY p.created_at, p.id;

-- name: ListStandingScannerControllers :many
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
ORDER  BY p.created_at, p.id;

-- name: CountScannerOrganizerPhones :one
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
             AND  m.role NOT IN ('platform_superadmin', 'platform_operator'));

-- ── the letter with a pairing link ──────────────────────────────────────────

-- name: LockScannerPassEmailLimit :exec
SELECT pg_advisory_xact_lock(hashtextextended('scanner_pass_email:' || $1::text, 0));

-- name: CountScannerPassEmailsOfOrg :one
SELECT count(*), min(created_at) FROM scanner_pass_emails WHERE org_id = $1 AND created_at > $2;

-- name: CountScannerPassEmailsTo :one
SELECT count(*), min(created_at) FROM scanner_pass_emails WHERE email_hash = $1 AND created_at > $2;

-- name: InsertScannerPassEmail :exec
INSERT INTO scanner_pass_emails (org_id, pass_id, email_hash, created_at) VALUES ($1, $2, $3, $4);

-- name: DeleteOldScannerPassEmails :exec
DELETE FROM scanner_pass_emails WHERE org_id = $1 AND created_at < $2;

-- name: ListScannerPassEmailDates :many
-- The live dates of a pass with stored dates, for the text of its letter.
SELECT s.id, s.event_id, e.name, s.start_at, v.timezone, v.name, s.doors_open_at
FROM   scanner_pass_scope ps
JOIN   sessions s ON s.id = ps.session_id AND s.deleted_at IS NULL
JOIN   events e ON e.id = s.event_id AND e.org_id = $2 AND e.deleted_at IS NULL
LEFT   JOIN venues v ON v.id = s.venue_id
WHERE  ps.pass_id = $1
  AND  NOT ps.standing
ORDER  BY s.start_at, s.id;

-- name: GetScannerPassEmailOrg :one
SELECT name, default_locale FROM organizations WHERE id = $1;
