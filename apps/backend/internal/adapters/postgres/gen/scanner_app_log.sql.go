// Hand-maintained typed query wrapper; follows sqlc output conventions.
// source: scanner_app_log.sql (migration 0235, spec 69 MA-1B)

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ScanLogRow is one line of the scan log of a date. Contacts are never
// selected; HolderName is nil unless the caller asked for names.
type ScanLogRow struct {
	At             time.Time `json:"at"`
	Kind           string    `json:"kind"`
	Verdict        string    `json:"verdict"`
	Reason         string    `json:"reason"`
	TicketNumber   *int64    `json:"ticket_number"`
	OrderNumber    *int64    `json:"order_number"`
	Category       *string   `json:"category"`
	SeatSector     *string   `json:"seat_sector"`
	SeatRow        *string   `json:"seat_row"`
	SeatNumber     *string   `json:"seat_number"`
	Gate           *string   `json:"gate"`
	ControllerName *string   `json:"controller_name"`
	DeviceLabel    *string   `json:"device_label"`
	Source         string    `json:"source"`
	Offline        bool      `json:"offline"`
	Conflict       bool      `json:"conflict"`
	HolderName     *string   `json:"holder_name"`
}

const listScanLogRows = `-- name: ListScanLogRows :many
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
LIMIT  $4
`

// ListScanLogRows lists the scan log of a date of orgID by time, at most
// limit rows: every record of the app except checks, plus the first admitted
// scan of each ticket recorded outside the app. withNames selects the holder
// name; e-mail and phone are never selected.
func (q *Queries) ListScanLogRows(ctx context.Context, orgID, sessionID uuid.UUID, withNames bool, limit int32) ([]ScanLogRow, error) {
	rows, err := q.db.Query(ctx, listScanLogRows, orgID, sessionID, withNames, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScanLogRow
	for rows.Next() {
		var r ScanLogRow
		if err := rows.Scan(&r.At, &r.Kind, &r.Verdict, &r.Reason, &r.TicketNumber, &r.OrderNumber, &r.Category,
			&r.SeatSector, &r.SeatRow, &r.SeatNumber, &r.Gate, &r.ControllerName, &r.DeviceLabel, &r.Source,
			&r.Offline, &r.Conflict, &r.HolderName); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ScanReportCandidate is a date whose report is due.
type ScanReportCandidate struct {
	SessionID uuid.UUID `json:"session_id"`
	OrgID     uuid.UUID `json:"org_id"`
	OrgName   string    `json:"org_name"`
	EventName string    `json:"event_name"`
	VenueName string    `json:"venue_name"`
	StartAt   time.Time `json:"start_at"`
	TimeZone  string    `json:"time_zone"`
}

const listScanReportCandidates = `-- name: ListScanReportCandidates :many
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
LIMIT  $2
`

// ListScanReportCandidates lists the dates that ended 2 to 48 hours before
// now, have records of the app or an admitted outside scan, belong to an organization with a chat that
// hears the report, and whose report has not been claimed.
func (q *Queries) ListScanReportCandidates(ctx context.Context, now time.Time, limit int32) ([]ScanReportCandidate, error) {
	rows, err := q.db.Query(ctx, listScanReportCandidates, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScanReportCandidate
	for rows.Next() {
		var c ScanReportCandidate
		if err := rows.Scan(&c.SessionID, &c.OrgID, &c.OrgName, &c.EventName, &c.VenueName, &c.StartAt, &c.TimeZone); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ScanReportLine is one line of a breakdown of the report.
type ScanReportLine struct {
	Name    string `json:"name"`
	Entered int64  `json:"entered"`
	Total   int64  `json:"total"`
}

const scanReportByCategory = `-- name: ScanReportByCategory :many
SELECT COALESCE(tt.name, ''), count(*) FILTER (WHERE t.used_at IS NOT NULL)::bigint, count(*)::bigint
FROM   tickets t
LEFT   JOIN ticket_tiers tt ON tt.id = t.tier_id
WHERE  t.session_id = $1 AND t.status = 'active'
GROUP  BY 1
ORDER  BY 3 DESC, 1
`

// ScanReportByCategory counts the active tickets of a date and those of them
// used, by category, biggest first.
func (q *Queries) ScanReportByCategory(ctx context.Context, sessionID uuid.UUID) ([]ScanReportLine, error) {
	rows, err := q.db.Query(ctx, scanReportByCategory, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScanReportLine
	for rows.Next() {
		var l ScanReportLine
		if err := rows.Scan(&l.Name, &l.Entered, &l.Total); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

const scanReportByGate = `-- name: ScanReportByGate :many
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
ORDER  BY 2 DESC, 1
`

// ScanReportByGate counts the used active tickets of a date by the gate of
// their first entry (the app's, else the first admitted scan outside it).
func (q *Queries) ScanReportByGate(ctx context.Context, orgID, sessionID uuid.UUID) ([]ScanReportLine, error) {
	rows, err := q.db.Query(ctx, scanReportByGate, orgID, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScanReportLine
	for rows.Next() {
		var l ScanReportLine
		if err := rows.Scan(&l.Name, &l.Entered); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

const scanReportFlags = `-- name: ScanReportFlags :one
SELECT count(*) FILTER (WHERE conflict)::bigint, count(*) FILTER (WHERE offline)::bigint
FROM   scanner_scans
WHERE  org_id = $1 AND session_id = $2 AND kind <> 'check'
`

// ScanLogHeaderRow names the date a scan log is about.
type ScanLogHeaderRow struct {
	EventName     string    `json:"event_name"`
	EventSlug     *string   `json:"event_slug"`
	StartAt       time.Time `json:"start_at"`
	EndAt         time.Time `json:"end_at"`
	VenueTimezone *string   `json:"venue_timezone"`
}

const getScanLogHeader = `-- name: GetScanLogHeader :one
SELECT e.name, e.slug, s.start_at, s.end_at, v.timezone
FROM      sessions s
JOIN      events   e ON e.id = s.event_id
LEFT JOIN venues   v ON v.id = s.venue_id
WHERE  s.id = $1 AND e.org_id = $2 AND s.deleted_at IS NULL AND e.deleted_at IS NULL
`

// GetScanLogHeader reads a date scoped to the organization; pgx.ErrNoRows
// means the date does not exist in that organization.
func (q *Queries) GetScanLogHeader(ctx context.Context, sessionID, orgID uuid.UUID) (ScanLogHeaderRow, error) {
	var h ScanLogHeaderRow
	err := q.db.QueryRow(ctx, getScanLogHeader, sessionID, orgID).Scan(&h.EventName, &h.EventSlug, &h.StartAt, &h.EndAt, &h.VenueTimezone)
	return h, err
}

// ScanReportFlags counts the double entries and the offline records of a date.
func (q *Queries) ScanReportFlags(ctx context.Context, orgID, sessionID uuid.UUID) (conflicts, offline int64, err error) {
	err = q.db.QueryRow(ctx, scanReportFlags, orgID, sessionID).Scan(&conflicts, &offline)
	return conflicts, offline, err
}
