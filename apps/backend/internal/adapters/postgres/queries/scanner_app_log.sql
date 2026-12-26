-- The scan log and the report after a date (migration 0235, spec 69 MA-1B).

-- name: ListScanLogRows :many
-- Every record of the app for a date (checks left out) and the first admitted
-- scan of each ticket recorded outside the app (MACS, the old scanner), by
-- time. $3 asks for the holder name; the contacts are never selected.
WITH app AS (
    SELECT x.effective_at AS at, x.kind, x.verdict, COALESCE(x.reason, '') AS reason,
           t.system_ticket_id AS ticket_number, CASE WHEN EXISTS (SELECT 1 FROM sessions ps JOIN events pe ON pe.id=ps.event_id WHERE ps.id=t.session_id AND NOT pe.scanner_privacy AND pe.org_id=$1) THEN o.system_id END AS order_number, tt.name AS category,
           t.seat_sector, t.seat_row, t.seat_number,
           x.gate, x.controller_name, d.label AS device_label, 'arena_app'::text AS source,
           x.offline, x.conflict,
           CASE WHEN $3::boolean AND EXISTS (SELECT 1 FROM sessions ps JOIN events pe ON pe.id=ps.event_id WHERE ps.id=t.session_id AND NOT pe.scanner_privacy AND pe.org_id=$1) THEN COALESCE(NULLIF(btrim(t.holder_name), ''), NULLIF(btrim(o.buyer_name), '')) END AS holder_name,
           x.id AS sort_id
    FROM   scanner_scans x
    LEFT   JOIN tickets t ON t.id = x.ticket_id
    LEFT   JOIN orders o ON o.id = t.order_id
    LEFT   JOIN ticket_tiers tt ON tt.id = t.tier_id
    LEFT   JOIN scanner_devices d ON d.id = x.device_id
    WHERE  x.org_id = $1 AND x.session_id = $2 AND x.kind <> 'check'
), outside AS (
    SELECT DISTINCT ON (se.ticket_id)
           se.scanned_at AS at, 'entry'::text AS kind, 'admitted'::text AS verdict, ''::text AS reason,
           t.system_ticket_id AS ticket_number, CASE WHEN EXISTS (SELECT 1 FROM sessions ps JOIN events pe ON pe.id=ps.event_id WHERE ps.id=t.session_id AND NOT pe.scanner_privacy AND pe.org_id=$1) THEN o.system_id END AS order_number, tt.name AS category,
           t.seat_sector, t.seat_row, t.seat_number,
           btrim(se.gate) AS gate, se.scanner_label AS controller_name, NULL::text AS device_label, se.source,
           false AS offline, false AS conflict,
           CASE WHEN $3::boolean AND EXISTS (SELECT 1 FROM sessions ps JOIN events pe ON pe.id=ps.event_id WHERE ps.id=t.session_id AND NOT pe.scanner_privacy AND pe.org_id=$1) THEN COALESCE(NULLIF(btrim(t.holder_name), ''), NULLIF(btrim(o.buyer_name), '')) END AS holder_name,
           se.id AS sort_id
    FROM   scan_events se
    JOIN   tickets t ON t.id = se.ticket_id
    LEFT   JOIN orders o ON o.id = t.order_id
    LEFT   JOIN ticket_tiers tt ON tt.id = t.tier_id
    WHERE  se.org_id = $1 AND COALESCE(se.session_id, t.session_id) = $2 AND se.result = 'admitted'
    ORDER  BY se.ticket_id, se.scanned_at, se.id
)
SELECT at, kind, verdict, reason, ticket_number, order_number, category, seat_sector, seat_row, seat_number,
       gate, controller_name, device_label, source, offline, conflict, holder_name
FROM   (SELECT * FROM app UNION ALL SELECT * FROM outside) u
ORDER  BY at, sort_id
LIMIT  $4;

-- name: ListScanReportCandidates :many
-- Dates that ended at least two hours before $1 and at most 48 hours before
-- it, with records of the app or an admitted scan from MACS or the old scanner, of an organization that has a chat which hears
-- the report, and whose report has not been claimed yet.
SELECT s.id, e.org_id, o.name, e.name, COALESCE(v.name, ''), s.start_at, COALESCE(v.timezone, '')
FROM   sessions s
JOIN   events e ON e.id = s.event_id
JOIN   organizations o ON o.id = e.org_id
LEFT   JOIN venues v ON v.id = s.venue_id
WHERE  s.deleted_at IS NULL AND s.status <> 'cancelled' AND e.deleted_at IS NULL AND o.deleted_at IS NULL
  AND  s.end_at <= $1::timestamptz - interval '2 hours'
  AND  s.end_at >  $1::timestamptz - interval '48 hours'
  AND  (EXISTS (SELECT 1 FROM scanner_scans x WHERE x.session_id = s.id AND x.kind <> 'check')
        OR EXISTS (SELECT 1 FROM scan_events se JOIN tickets st ON st.id = se.ticket_id
                    WHERE se.result = 'admitted' AND COALESCE(se.session_id, st.session_id) = s.id))
  AND  EXISTS (SELECT 1 FROM sales_notification_subscriptions c
                WHERE c.org_id = e.org_id AND c.allowed AND c.deleted_at IS NULL AND c.bot_removed_at IS NULL
                  AND c.on_session_report AND 'tickets' = ANY(c.kinds))
  AND  NOT EXISTS (SELECT 1 FROM sales_notification_deliveries d WHERE d.key = 'scanreport:' || s.id::text)
ORDER  BY s.end_at, s.id
LIMIT  $2;

-- name: ScanReportByCategory :many
SELECT COALESCE(tt.name, ''), count(*) FILTER (WHERE t.used_at IS NOT NULL)::bigint, count(*)::bigint
FROM   tickets t
LEFT   JOIN ticket_tiers tt ON tt.id = t.tier_id
WHERE  t.session_id = $1 AND t.status = 'active'
GROUP  BY 1
ORDER  BY 3 DESC, 1;

-- name: ScanReportByGate :many
SELECT COALESCE(NULLIF(btrim(f.gate), ''), NULLIF(btrim(le.gate), ''), '') AS gate, count(*)::bigint
FROM   tickets t
LEFT   JOIN scanner_ticket_states st ON st.ticket_id = t.id
LEFT   JOIN scanner_scans f ON f.id = st.first_entry_scan
LEFT   JOIN LATERAL (
           SELECT se.gate FROM scan_events se
           WHERE  se.ticket_id = t.id AND se.result = 'admitted' AND se.org_id = $1
           ORDER  BY se.scanned_at, se.id LIMIT 1) le ON true
WHERE  t.session_id = $2 AND t.status = 'active' AND t.used_at IS NOT NULL
GROUP  BY 1
ORDER  BY 2 DESC, 1;

-- name: ScanReportFlags :one
SELECT count(*) FILTER (WHERE conflict)::bigint, count(*) FILTER (WHERE offline)::bigint
FROM   scanner_scans
WHERE  org_id = $1 AND session_id = $2 AND kind <> 'check';

-- name: GetScanLogHeader :one
SELECT e.name, e.slug, s.start_at, s.end_at, v.timezone
FROM      sessions s
JOIN      events   e ON e.id = s.event_id
LEFT JOIN venues   v ON v.id = s.venue_id
WHERE  s.id = $1 AND e.org_id = $2 AND s.deleted_at IS NULL AND e.deleted_at IS NULL;
