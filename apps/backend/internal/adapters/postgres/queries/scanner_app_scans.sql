-- Scanner app: the sessions of a device and the scans (migration 0230, spec
-- 69 MA-13 and MA-14). The hand-maintained wrappers live in
-- gen/scanner_app_scans.sql.go; the package that uses them is
-- internal/platform/scannerapp.
--
-- Every code and ticket is resolved inside the organization of the device
-- (sessions -> events.org_id); a ticket of another organization is never read
-- and never locked.

-- ── device context ──────────────────────────────────────────────────────────

-- name: GetScannerDeviceScanContext :one
SELECT d.created_at, d.label, d.controller_name, p.label, p.kind, p.valid_from,
       COALESCE(p.show_guest_names, false)
FROM   scanner_devices d
LEFT   JOIN scanner_passes p ON p.id = d.pass_id AND p.org_id = d.org_id
WHERE  d.id = $1 AND d.org_id = $2;

-- ── scans ───────────────────────────────────────────────────────────────────

-- name: GetScannerScan :one
SELECT id, org_id, device_id, pass_id, scan_id, kind, code, ticket_id, session_id, target_id, decision,
       scanned_at, received_at, effective_at, clock_synced, time_suspect, offline, offline_verdict, offline_reason,
       verdict, reason, marked, counts_as_entry, conflict, gate, controller_name
FROM   scanner_scans
WHERE  device_id = $1 AND scan_id = $2;

-- name: ScannerScanIDOfOtherDevice :one
SELECT EXISTS (SELECT 1 FROM scanner_scans WHERE org_id = $1 AND scan_id = $2 AND device_id <> $3);

-- name: InsertScannerScan :execrows
INSERT INTO scanner_scans (id, org_id, device_id, pass_id, scan_id, kind, code, ticket_id, session_id, target_id, decision,
       scanned_at, received_at, effective_at, clock_synced, time_suspect, offline, offline_verdict, offline_reason,
       verdict, reason, marked, counts_as_entry, conflict, gate, controller_name)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26)
ON CONFLICT (device_id, scan_id) DO NOTHING;

-- name: ListScannerScansOfTicket :many
SELECT s.id, s.device_id, s.kind, s.verdict, s.counts_as_entry, s.conflict, s.effective_at, s.gate, s.controller_name,
       s.target_id,
       EXISTS (SELECT 1 FROM scanner_scans u WHERE u.target_id = s.id AND u.kind = 'undo' AND u.verdict = 'admitted')
FROM   scanner_scans s
WHERE  s.ticket_id = $1
ORDER  BY s.effective_at, s.id;

-- name: SetScannerScanConflicts :exec
UPDATE scanner_scans
SET    conflict = (id = ANY($2::uuid[]))
WHERE  ticket_id = $1
  AND  conflict IS DISTINCT FROM (id = ANY($2::uuid[]));

-- ── code resolution (organization of the device only) ─────────────────────

-- name: ResolveScannerCodeByBarcode :one
SELECT b.ticket_id, (b.status = 'revoked')
FROM   barcodes b
JOIN   tickets  t ON t.id = b.ticket_id
JOIN   sessions s ON s.id = t.session_id
JOIN   events   e ON e.id = s.event_id
WHERE  b.external_ref = ANY($1::text[])
  AND  b.ticket_id IS NOT NULL
  AND  e.org_id = $2
ORDER  BY b.created_at, b.id
LIMIT  1;

-- name: ResolveScannerCodeByCredential :one
SELECT tc.ticket_id, (tc.revoked_at IS NOT NULL)
FROM   ticket_credentials tc
JOIN   tickets  t ON t.id = tc.ticket_id
JOIN   sessions s ON s.id = t.session_id
JOIN   events   e ON e.id = s.event_id
WHERE  tc.type = 'static_qr'
  AND  (tc.payload = $1 OR ($2::text <> '' AND tc.human_code = $2))
  AND  e.org_id = $3
ORDER  BY (tc.payload = $1) DESC, tc.issued_at, tc.id
LIMIT  1;

-- name: ResolveScannerCodeBySystemID :one
SELECT t.id
FROM   tickets  t
JOIN   sessions s ON s.id = t.session_id
JOIN   events   e ON e.id = s.event_id
WHERE  t.system_ticket_id = ANY($1::bigint[])
  AND  e.org_id = $2
ORDER  BY t.system_ticket_id
LIMIT  1;

-- name: ScannerCodeIsSample :one
SELECT EXISTS (
    SELECT 1
    FROM   barcodes b
    JOIN   barcode_authorities a       ON a.id = b.authority_id AND a.type = 'sample'
    JOIN   session_sample_barcodes ssb ON ssb.barcode_id = b.id
    JOIN   sessions s                  ON s.id = ssb.session_id
    JOIN   events   e                  ON e.id = s.event_id
    WHERE  b.external_ref = ANY($1::text[])
      AND  e.org_id = $2);

-- name: ScannerTicketInScope :one
-- The filter of the session list (ListScannerAppSessions): a device never
-- scans a date it cannot see. The second column tells whether the pass
-- takes the ticket's category (always true for an organizer device).
SELECT t.session_id,
       ($4::uuid IS NULL
        OR COALESCE((SELECT ps.all_tiers FROM scanner_pass_sessions ps
                     WHERE ps.pass_id = $4::uuid AND ps.session_id = t.session_id), false)
        OR (t.tier_id IS NULL OR EXISTS (
            SELECT 1 FROM scanner_pass_tiers pt
            WHERE  pt.pass_id = $4::uuid AND pt.session_id = t.session_id AND pt.tier_id = t.tier_id)))
FROM   tickets  t
JOIN   sessions s ON s.id = t.session_id AND s.deleted_at IS NULL AND s.sales_mode <> 'external'
                 AND s.status IN ('scheduled', 'completed', 'cancelled')
JOIN   events   e ON e.id = s.event_id AND e.org_id = $2 AND e.deleted_at IS NULL
WHERE  t.id = $1
  AND  t.session_id = ANY($3::uuid[])
  AND  (($4::uuid IS NULL AND s.end_at >= $5)
        OR ($4::uuid IS NOT NULL AND EXISTS (
            SELECT 1 FROM scanner_pass_sessions ps WHERE ps.pass_id = $4::uuid AND ps.session_id = t.session_id)));

-- ── the locked ticket ───────────────────────────────────────────────────────

-- name: KeyShareScannerSession :exec
SELECT 1 FROM sessions WHERE id = $1 FOR KEY SHARE;

-- name: LockScannerTicket :one
SELECT t.id, t.session_id, s.event_id, t.status, (t.refund_id IS NOT NULL), t.tier_id, t.used_at, t.system_ticket_id, t.vip
FROM   tickets  t
JOIN   sessions s ON s.id = t.session_id
WHERE  t.id = $1
FOR    NO KEY UPDATE OF t;

-- name: EnsureScannerTicketState :exec
INSERT INTO scanner_ticket_states (ticket_id, org_id, session_id, legacy_used_at, updated_at)
SELECT t.id, $2, t.session_id, t.used_at, $3
FROM   tickets t
WHERE  t.id = $1
ON CONFLICT (ticket_id) DO NOTHING;

-- name: GetScannerTicketState :one
SELECT ticket_id, legacy_used_at, first_entry_scan, first_entry_at, inside
FROM   scanner_ticket_states
WHERE  ticket_id = $1;

-- name: UpdateScannerTicketState :exec
UPDATE scanner_ticket_states
SET    first_entry_scan = $2, first_entry_at = $3, inside = $4, updated_at = $5
WHERE  ticket_id = $1
  AND  (first_entry_scan IS DISTINCT FROM $2 OR first_entry_at IS DISTINCT FROM $3 OR inside IS DISTINCT FROM $4);

-- name: SetScannerTicketLegacyUsedAt :exec
UPDATE scanner_ticket_states
SET    legacy_used_at = $2
WHERE  ticket_id = $1
  AND  legacy_used_at IS DISTINCT FROM $2;

-- name: SetScannerTicketUsedAt :execrows
UPDATE tickets
SET    used_at = $2, updated_at = $3
WHERE  id = $1
  AND  used_at IS DISTINCT FROM $2;

-- name: GetScannerTicketUsedAt :one
SELECT used_at, (status = 'active') FROM tickets WHERE id = $1;

-- name: FirstAdmittedScanEventOfTicket :one
SELECT se.scanned_at, COALESCE(NULLIF(btrim(se.gate), ''), se.scanner_label)
FROM   scan_events se
WHERE  se.ticket_id = $1
  AND  se.result = 'admitted'
  AND  se.org_id = $2
ORDER  BY se.scanned_at, se.id
LIMIT  1;

-- ── rules of a date ─────────────────────────────────────────────────────────

-- name: ScannerSessionRules :one
SELECT s.doors_open_at, s.scan_exit_enabled,
       (SELECT ps.all_tiers FROM scanner_pass_sessions ps WHERE ps.pass_id = $2::uuid AND ps.session_id = s.id),
       ($3::uuid IS NULL OR EXISTS (
           SELECT 1 FROM scanner_pass_tiers pt
           WHERE  pt.pass_id = $2::uuid AND pt.session_id = s.id AND pt.tier_id = $3::uuid))
FROM   sessions s
WHERE  s.id = $1;

-- name: ScannerAllowedGates :many
SELECT DISTINCT p.label
FROM   scanner_passes p
JOIN   scanner_pass_sessions ps ON ps.pass_id = p.id AND ps.session_id = $2
WHERE  p.org_id = $1
  AND  p.id <> $4
  AND  p.revoked_at IS NULL
  AND  (p.kind = 'demo' OR p.valid_until > $5)
  AND  (ps.all_tiers OR ($3::uuid IS NOT NULL AND EXISTS (
           SELECT 1 FROM scanner_pass_tiers pt
           WHERE  pt.pass_id = p.id AND pt.session_id = ps.session_id AND pt.tier_id = $3::uuid)))
ORDER  BY p.label;

-- ── card and counters ───────────────────────────────────────────────────────

-- name: GetScannerTicketCard :one
SELECT t.id, t.system_ticket_id, o.system_id, t.session_id, tt.name, t.seat_sector, t.seat_row, t.seat_number, t.vip, CASE WHEN COALESCE(cs.org_id, ci.org_id, ev.org_id) = ev.org_id THEN COALESCE(t.scanner_message, o.scanner_message) END,
       COALESCE(NULLIF(btrim(t.holder_name), ''), NULLIF(btrim(o.buyer_name), '')),
       t.order_id,
       (SELECT count(*) FROM tickets x
        WHERE  x.order_id = t.order_id AND (x.status = 'active' OR x.id = t.id) AND x.system_ticket_id <= t.system_ticket_id),
       (SELECT count(*) FROM tickets x
        WHERE  x.order_id = t.order_id AND (x.status = 'active' OR x.id = t.id)),
       (SELECT count(*) FROM tickets x
        WHERE  x.order_id = t.order_id AND x.status = 'active' AND x.used_at IS NULL),
       t.tier_id
FROM   tickets t
JOIN   sessions sess ON sess.id = t.session_id
JOIN   events ev ON ev.id = sess.event_id
LEFT   JOIN checkout_sessions cs ON cs.id = t.checkout_session_id
LEFT   JOIN complimentary_issuances ci ON ci.id = t.complimentary_issuance_id
LEFT   JOIN orders o        ON o.id = t.order_id AND o.org_id = ev.org_id
LEFT   JOIN ticket_tiers tt ON tt.id = t.tier_id
WHERE  t.id = $1;

-- name: ScannerSessionCounters :many
SELECT x.id,
       count(t.id) FILTER (WHERE t.status = 'active')::bigint,
       count(t.id) FILTER (WHERE t.status = 'active' AND t.used_at IS NOT NULL)::bigint
FROM   unnest($1::uuid[]) AS x(id)
LEFT   JOIN tickets t ON t.session_id = x.id
GROUP  BY x.id;

-- ── sessions of a device (MA-13) ────────────────────────────────────────────

-- name: ListScannerAppSessions :many
SELECT s.id, s.event_id, e.name, v.name, v.timezone, s.start_at, s.end_at, s.doors_open_at, s.status,
       s.sales_mode, s.scan_exit_enabled
FROM   sessions s
JOIN   events e ON e.id = s.event_id AND e.org_id = $1 AND e.deleted_at IS NULL
LEFT   JOIN venues v ON v.id = s.venue_id
WHERE  s.deleted_at IS NULL
  AND  s.status IN ('scheduled', 'completed', 'cancelled')
  AND  s.sales_mode <> 'external'
  AND  (($2::uuid IS NULL AND s.end_at >= $3)
        OR ($2::uuid IS NOT NULL AND EXISTS (
            SELECT 1 FROM scanner_pass_sessions ps WHERE ps.pass_id = $2::uuid AND ps.session_id = s.id)))
ORDER  BY abs(extract(epoch FROM (s.start_at - $4::timestamptz))), s.start_at, s.id
LIMIT  $5;

-- name: GetScannerAppSession :one
SELECT s.id, s.event_id, e.name, v.name, v.timezone, s.start_at, s.end_at, s.doors_open_at, s.status,
       s.sales_mode, s.scan_exit_enabled
FROM   sessions s
JOIN   events e ON e.id = s.event_id AND e.org_id = $1 AND e.deleted_at IS NULL
LEFT   JOIN venues v ON v.id = s.venue_id
WHERE  s.deleted_at IS NULL
  AND  s.status IN ('scheduled', 'completed', 'cancelled')
  AND  s.sales_mode <> 'external'
  AND  (($2::uuid IS NULL AND s.end_at >= $3)
        OR ($2::uuid IS NOT NULL AND EXISTS (
            SELECT 1 FROM scanner_pass_sessions ps WHERE ps.pass_id = $2::uuid AND ps.session_id = s.id)))
  AND  s.id = $4;

-- ── passes (migration 0230) ─────────────────────────────────────────────────

-- name: SetScannerPassShowGuestNames :execrows
UPDATE scanner_passes SET show_guest_names = $3 WHERE id = $1 AND org_id = $2;
