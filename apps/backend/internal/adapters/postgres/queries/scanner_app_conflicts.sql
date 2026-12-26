-- Double entries of a date (migration 0234, spec 69 MA-18).

-- name: ListScannerConflicts :many
SELECT x.id, t.id, t.system_ticket_id,
       x.effective_at, x.gate, x.controller_name, x.device_id, d.label, x.offline, x.time_suspect,
       CASE WHEN EXISTS (SELECT 1 FROM sessions ps JOIN events pe ON pe.id=ps.event_id WHERE ps.id=t.session_id AND NOT pe.scanner_privacy AND pe.org_id=$1) THEN COALESCE(NULLIF(btrim(t.holder_name), ''), NULLIF(btrim(o.buyer_name), '')) END,
       f.effective_at, f.gate, f.controller_name, f.device_id, fd.label, f.offline, f.time_suspect,
       st.legacy_used_at, le.scanned_at, le.gate, le.scanner_label, le.source
FROM   scanner_scans x
JOIN   tickets t ON t.id = x.ticket_id
LEFT   JOIN orders o ON o.id = t.order_id
LEFT   JOIN scanner_devices d ON d.id = x.device_id
LEFT   JOIN scanner_ticket_states st ON st.ticket_id = t.id
LEFT   JOIN scanner_scans f ON f.id = st.first_entry_scan
LEFT   JOIN scanner_devices fd ON fd.id = f.device_id
LEFT   JOIN LATERAL (
           SELECT se.scanned_at, COALESCE(NULLIF(btrim(se.gate), ''), se.scanner_label) AS gate, se.scanner_label, se.source
           FROM   scan_events se
           WHERE  se.ticket_id = t.id AND se.result = 'admitted' AND se.org_id = x.org_id
           ORDER  BY se.scanned_at, se.id
           LIMIT  1) le ON true
WHERE  x.org_id = $1 AND x.session_id = $2 AND x.conflict
ORDER  BY x.effective_at, x.id
LIMIT  $3;
