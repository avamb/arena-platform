-- Scanner app: the offline copy of a date and the journal of its changes
-- (migration 0232, spec 69 MA-15). The hand-maintained wrappers live in
-- gen/scanner_app_copy.sql.go; the package that uses them is
-- internal/platform/scannerapp (copy.go).
--
-- The date is checked first by GetScannerAppSession (organization of the
-- device, pass dates); every query here reads ONE date by its id.
--
-- xid8 never crosses into Go: it goes out as xid::text::bigint and comes in
-- as $n::bigint::text::xid8.

-- ── scope of a pass on a date ───────────────────────────────────────────────

-- name: GetScannerCopyPass :one
SELECT p.kind, p.valid_from, p.valid_until, p.show_guest_names, ps.all_tiers,
       COALESCE((SELECT array_agg(pt.tier_id ORDER BY pt.tier_id) FROM scanner_pass_tiers pt
                 WHERE pt.pass_id = p.id AND pt.session_id = ps.session_id), '{}')::uuid[], ps.sector_plan_version_id, s.seating_plan_version_id, ps.sector_keys
FROM   scanner_passes p
JOIN   scanner_pass_sessions ps ON ps.pass_id = p.id AND ps.session_id = $3
JOIN   sessions s ON s.id = ps.session_id
WHERE  p.id = $1 AND p.org_id = $2;

-- ── the journal ─────────────────────────────────────────────────────────────

-- name: ScannerCopyHorizon :one
SELECT pg_snapshot_xmin(pg_current_snapshot())::text::bigint;

-- name: ScannerCopyNextXid :one
SELECT pg_snapshot_xmax(pg_current_snapshot())::text::bigint;

-- name: ListScannerCopyJournal :many
SELECT j.xid::text::bigint, j.id, j.ticket_id
FROM   scanner_copy_journal j
WHERE  j.session_id = $1
  AND  (j.xid, j.id) > ($2::bigint::text::xid8, $3::bigint)
  AND  j.xid < pg_snapshot_xmin(pg_current_snapshot())
ORDER  BY j.xid, j.id
LIMIT  $4;

-- name: ScannerCopyJournalOldestWaiting :one
SELECT min(j.created_at)::timestamptz
FROM   scanner_copy_journal j
WHERE  j.session_id = $1
  AND  (j.xid, j.id) > ($2::bigint::text::xid8, $3::bigint)
  AND  j.xid >= pg_snapshot_xmin(pg_current_snapshot());

-- name: PurgeScannerCopyJournal :execrows
DELETE FROM scanner_copy_journal
WHERE  id IN (SELECT id FROM scanner_copy_journal WHERE created_at < $1 ORDER BY created_at LIMIT $2);

-- ── downloads ───────────────────────────────────────────────────────────────

-- name: ScannerCopyDownloadLimitHit :one
SELECT started_at
FROM   scanner_copy_downloads
WHERE  device_id = $1 AND session_id = $2 AND started_at > $3
ORDER  BY started_at DESC
OFFSET $4
LIMIT  1;

-- name: InsertScannerCopyDownload :exec
INSERT INTO scanner_copy_downloads (id, org_id, device_id, session_id, horizon, scope, names, tickets_total, started_at)
VALUES ($1, $2, $3, $4, $5::bigint::text::xid8, $6, $7, $8, $9);

-- name: GetScannerCopyDownload :one
SELECT horizon::text::bigint, scope, names, started_at
FROM   scanner_copy_downloads
WHERE  id = $1 AND device_id = $2 AND session_id = $3;

-- name: PurgeScannerCopyDownloads :execrows
DELETE FROM scanner_copy_downloads
WHERE  id IN (SELECT id FROM scanner_copy_downloads WHERE started_at < $1 ORDER BY started_at LIMIT $2);

-- ── the tickets of the copy ─────────────────────────────────────────────────
-- Scope: $2 all categories, else a ticket without a category or of one of
-- the categories $3. Names only when $4.

-- name: CountScannerCopyTickets :one
SELECT count(*)
FROM   tickets t
LEFT JOIN scanner_ticket_seat_provenance prov ON prov.ticket_id=t.id AND prov.session_id=t.session_id AND prov.seat_key=t.seat_key
LEFT JOIN session_seats ss ON ss.session_id=t.session_id AND ss.seat_key=t.seat_key
LEFT JOIN scanner_pass_sessions ps ON ps.pass_id=$4 AND ps.session_id=t.session_id
LEFT JOIN sessions sector_session ON sector_session.id=t.session_id AND sector_session.seating_plan_version_id=ps.sector_plan_version_id
LEFT JOIN scanner_pass_sector_seats sx ON sx.pass_id=ps.pass_id AND sx.session_id=t.session_id AND sx.seat_key=t.seat_key
WHERE  t.session_id = $1 AND NOT EXISTS (SELECT 1 FROM ticket_tiers goods WHERE goods.id=t.tier_id AND NOT goods.admits)
  AND  ($2::boolean OR t.tier_id IS NULL OR t.tier_id = ANY($3::uuid[]))
  AND  ($4::uuid IS NULL OR (ps.sector_plan_version_id IS NOT NULL AND (t.seat_key IS NULL OR (prov.ticket_id IS NOT NULL AND
       ((prov.kind='ga_unit' AND (ss.kind IS NULL OR ss.kind='ga_unit')) OR
        (prov.kind='seat' AND ss.kind='seat' AND sector_session.id IS NOT NULL AND sx.seat_key IS NOT NULL))))));

-- name: ListScannerCopyTickets :many
SELECT t.id, t.system_ticket_id, (NOT EXISTS (SELECT 1 FROM barcodes b WHERE b.ticket_id = t.id)
  AND NOT EXISTS (SELECT 1 FROM ticket_credentials tc WHERE tc.ticket_id = t.id AND tc.type IN ('ean13','static_qr'))) AS use_number, CASE WHEN NOT ev.scanner_privacy THEN o.system_id END, t.tier_id, t.seat_sector, t.seat_row, t.seat_number, t.vip, CASE WHEN NOT ev.scanner_privacy AND COALESCE(cs.org_id, ci.org_id, ev.org_id) = ev.org_id THEN COALESCE(t.scanner_message, o.scanner_message) END,
       t.status, (t.refund_id IS NOT NULL), (SELECT COALESCE(r.settled_at, t.refund_date) FROM refunds r WHERE r.id=t.refund_id AND r.org_id=ev.org_id AND r.state='succeeded'), t.used_at,
       st.inside, st.first_entry_at, fs.gate, fs.controller_name,
       CASE WHEN NOT ev.scanner_privacy AND $4::boolean THEN COALESCE(NULLIF(btrim(t.holder_name), ''), NULLIF(btrim(o.buyer_name), '')) END
FROM   tickets t
LEFT JOIN scanner_ticket_seat_provenance prov ON prov.ticket_id=t.id AND prov.session_id=t.session_id AND prov.seat_key=t.seat_key
LEFT JOIN session_seats ss ON ss.session_id=t.session_id AND ss.seat_key=t.seat_key
LEFT JOIN scanner_pass_sessions ps ON ps.pass_id=$7 AND ps.session_id=t.session_id
LEFT JOIN sessions sector_session ON sector_session.id=t.session_id AND sector_session.seating_plan_version_id=ps.sector_plan_version_id
LEFT JOIN scanner_pass_sector_seats sx ON sx.pass_id=ps.pass_id AND sx.session_id=t.session_id AND sx.seat_key=t.seat_key
JOIN   sessions sess ON sess.id = t.session_id
JOIN   events ev ON ev.id = sess.event_id
LEFT   JOIN checkout_sessions cs ON cs.id = t.checkout_session_id
LEFT   JOIN complimentary_issuances ci ON ci.id = t.complimentary_issuance_id
LEFT   JOIN orders o                 ON o.id = t.order_id AND o.org_id = ev.org_id
LEFT   JOIN scanner_ticket_states st ON st.ticket_id = t.id
LEFT   JOIN scanner_scans fs         ON fs.id = st.first_entry_scan
WHERE  t.session_id = $1 AND NOT EXISTS (SELECT 1 FROM ticket_tiers goods WHERE goods.id=t.tier_id AND NOT goods.admits)
  AND  ($2::boolean OR t.tier_id IS NULL OR t.tier_id = ANY($3::uuid[]))
  AND  ($7::uuid IS NULL OR (ps.sector_plan_version_id IS NOT NULL AND (t.seat_key IS NULL OR (prov.ticket_id IS NOT NULL AND
       ((prov.kind='ga_unit' AND (ss.kind IS NULL OR ss.kind='ga_unit')) OR
        (prov.kind='seat' AND ss.kind='seat' AND sector_session.id IS NOT NULL AND sx.seat_key IS NOT NULL))))))
  AND  t.id > $5
ORDER  BY t.id
LIMIT  $6;

-- name: GetScannerCopyTickets :many
SELECT t.id, t.system_ticket_id, (NOT EXISTS (SELECT 1 FROM barcodes b WHERE b.ticket_id = t.id)
  AND NOT EXISTS (SELECT 1 FROM ticket_credentials tc WHERE tc.ticket_id = t.id AND tc.type IN ('ean13','static_qr'))) AS use_number, CASE WHEN NOT ev.scanner_privacy THEN o.system_id END, t.tier_id, t.seat_sector, t.seat_row, t.seat_number, t.vip, CASE WHEN NOT ev.scanner_privacy AND COALESCE(cs.org_id, ci.org_id, ev.org_id) = ev.org_id THEN COALESCE(t.scanner_message, o.scanner_message) END,
       t.status, (t.refund_id IS NOT NULL), (SELECT COALESCE(r.settled_at, t.refund_date) FROM refunds r WHERE r.id=t.refund_id AND r.org_id=ev.org_id AND r.state='succeeded'), t.used_at,
       st.inside, st.first_entry_at, fs.gate, fs.controller_name,
       CASE WHEN NOT ev.scanner_privacy AND $4::boolean THEN COALESCE(NULLIF(btrim(t.holder_name), ''), NULLIF(btrim(o.buyer_name), '')) END
FROM   tickets t
LEFT JOIN scanner_ticket_seat_provenance prov ON prov.ticket_id=t.id AND prov.session_id=t.session_id AND prov.seat_key=t.seat_key
LEFT JOIN session_seats ss ON ss.session_id=t.session_id AND ss.seat_key=t.seat_key
LEFT JOIN scanner_pass_sessions ps ON ps.pass_id=$6 AND ps.session_id=t.session_id
LEFT JOIN sessions sector_session ON sector_session.id=t.session_id AND sector_session.seating_plan_version_id=ps.sector_plan_version_id
LEFT JOIN scanner_pass_sector_seats sx ON sx.pass_id=ps.pass_id AND sx.session_id=t.session_id AND sx.seat_key=t.seat_key
JOIN   sessions sess ON sess.id = t.session_id
JOIN   events ev ON ev.id = sess.event_id
LEFT   JOIN checkout_sessions cs ON cs.id = t.checkout_session_id
LEFT   JOIN complimentary_issuances ci ON ci.id = t.complimentary_issuance_id
LEFT   JOIN orders o                 ON o.id = t.order_id AND o.org_id = ev.org_id
LEFT   JOIN scanner_ticket_states st ON st.ticket_id = t.id
LEFT   JOIN scanner_scans fs         ON fs.id = st.first_entry_scan
WHERE  t.session_id = $1 AND NOT EXISTS (SELECT 1 FROM ticket_tiers goods WHERE goods.id=t.tier_id AND NOT goods.admits)
  AND  ($2::boolean OR t.tier_id IS NULL OR t.tier_id = ANY($3::uuid[]))
  AND  ($6::uuid IS NULL OR (ps.sector_plan_version_id IS NOT NULL AND (t.seat_key IS NULL OR (prov.ticket_id IS NOT NULL AND
       ((prov.kind='ga_unit' AND (ss.kind IS NULL OR ss.kind='ga_unit')) OR
        (prov.kind='seat' AND ss.kind='seat' AND sector_session.id IS NOT NULL AND sx.seat_key IS NOT NULL))))))
  AND  t.id = ANY($5::uuid[])
ORDER  BY t.id;

-- name: ListScannerCopyCodes :many
SELECT c.ticket_id, c.code, c.source, c.revoked
FROM (
    SELECT b.ticket_id, b.external_ref AS code, 'barcode' AS source, (b.status = 'revoked') AS revoked,
           0 AS ord, b.created_at AS at, b.id
    FROM   barcodes b
    WHERE  b.ticket_id = ANY($1::uuid[])
    UNION ALL
    SELECT tc.ticket_id, tc.payload, 'qr', (tc.revoked_at IS NOT NULL), 1, tc.issued_at, tc.id
    FROM   ticket_credentials tc
    WHERE  tc.ticket_id = ANY($1::uuid[]) AND tc.type = 'static_qr'
    UNION ALL
    SELECT tc.ticket_id, tc.human_code, 'human', (tc.revoked_at IS NOT NULL), 2, tc.issued_at, tc.id
    FROM   ticket_credentials tc
    WHERE  tc.ticket_id = ANY($1::uuid[]) AND tc.type = 'static_qr' AND tc.human_code IS NOT NULL
) c
ORDER  BY c.ticket_id, c.ord, c.at, c.id;

-- name: ListScannerCopyFirstScanEvents :many
SELECT DISTINCT ON (se.ticket_id) se.ticket_id, se.scanned_at, COALESCE(NULLIF(btrim(se.gate), ''), se.scanner_label)
FROM   scan_events se
WHERE  se.ticket_id = ANY($1::uuid[])
  AND  se.result = 'admitted'
  AND  se.org_id = $2
ORDER  BY se.ticket_id, se.scanned_at, se.id;

-- name: ListScannerCopyCategories :many
SELECT tt.id, tt.name
FROM   ticket_tiers tt
WHERE  tt.session_id = $1 AND tt.admits
  AND  ($2::boolean OR tt.id = ANY($3::uuid[]))
ORDER  BY tt.name, tt.id;

-- name: ListScannerCopySamples :many
SELECT b.external_ref
FROM   session_sample_barcodes ssb
JOIN   barcodes b            ON b.id = ssb.barcode_id
JOIN   barcode_authorities a ON a.id = b.authority_id AND a.type = 'sample'
WHERE  ssb.session_id = $1
ORDER  BY b.external_ref;
