// Hand-maintained typed query wrapper; follows sqlc output conventions.
// source: scanner_app_conflicts.sql (migration 0234, spec 69 MA-18)

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ScannerConflictRow is one conflicting entry of a date with the first entry
// of its ticket. The first entry is the app's own (First*) or one recorded
// outside the app (Legacy*, the old scanner or MACS); the caller picks the
// earlier.
type ScannerConflictRow struct {
	ID             uuid.UUID  `json:"id"`
	TicketID       uuid.UUID  `json:"ticket_id"`
	TicketNumber   int64      `json:"ticket_number"`
	At             time.Time  `json:"at"`
	Gate           string     `json:"gate"`
	ControllerName string     `json:"controller_name"`
	DeviceID       uuid.UUID  `json:"device_id"`
	DeviceLabel    *string    `json:"device_label"`
	Offline        bool       `json:"offline"`
	TimeSuspect    bool       `json:"time_suspect"`
	HolderName     *string    `json:"holder_name"`
	FirstAt        *time.Time `json:"first_at"`
	FirstGate      *string    `json:"first_gate"`
	FirstCtl       *string    `json:"first_controller_name"`
	FirstDeviceID  *uuid.UUID `json:"first_device_id"`
	FirstDevLabel  *string    `json:"first_device_label"`
	FirstOffline   *bool      `json:"first_offline"`
	FirstSuspect   *bool      `json:"first_time_suspect"`
	LegacyAt       *time.Time `json:"legacy_at"`
	LegacySeAt     *time.Time `json:"legacy_scan_event_at"`
	LegacyGate     *string    `json:"legacy_gate"`
	LegacyLabel    *string    `json:"legacy_label"`
	LegacySource   *string    `json:"legacy_source"`
}

const listScannerConflicts = `-- name: ListScannerConflicts :many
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
LIMIT  $3
`

// ListScannerConflicts lists the conflicting entries of a date of orgID by
// time, at most limit.
func (q *Queries) ListScannerConflicts(ctx context.Context, orgID, sessionID uuid.UUID, limit int32) ([]ScannerConflictRow, error) {
	rows, err := q.db.Query(ctx, listScannerConflicts, orgID, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScannerConflictRow
	for rows.Next() {
		var r ScannerConflictRow
		if err := rows.Scan(&r.ID, &r.TicketID, &r.TicketNumber, &r.At, &r.Gate, &r.ControllerName, &r.DeviceID,
			&r.DeviceLabel, &r.Offline, &r.TimeSuspect, &r.HolderName,
			&r.FirstAt, &r.FirstGate, &r.FirstCtl, &r.FirstDeviceID, &r.FirstDevLabel, &r.FirstOffline, &r.FirstSuspect,
			&r.LegacyAt, &r.LegacySeAt, &r.LegacyGate, &r.LegacyLabel, &r.LegacySource); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
