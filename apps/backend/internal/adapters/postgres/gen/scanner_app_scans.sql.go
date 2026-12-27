// Hand-maintained typed query wrapper; follows sqlc output conventions.
// source: scanner_app_scans.sql (migration 0231, spec 69 MA-13 and MA-14)

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ── device context ──────────────────────────────────────────────────────────

// ScannerDeviceScanContextRow is what the scan path needs to know about the
// device and its pass, read once per batch.
type ScannerDeviceScanContextRow struct {
	CreatedAt      time.Time  `json:"created_at"`
	Label          string     `json:"label"`
	ControllerName string     `json:"controller_name"`
	PassLabel      *string    `json:"pass_label"`
	PassKind       *string    `json:"pass_kind"`
	PassValidFrom  *time.Time `json:"pass_valid_from"`
	ShowGuestNames bool       `json:"show_guest_names"`
}

const getScannerDeviceScanContext = `-- name: GetScannerDeviceScanContext :one
SELECT d.created_at, d.label, d.controller_name, p.label, p.kind, p.valid_from,
       COALESCE(p.show_guest_names, false)
FROM   scanner_devices d
LEFT   JOIN scanner_passes p ON p.id = d.pass_id AND p.org_id = d.org_id
WHERE  d.id = $1 AND d.org_id = $2
`

// GetScannerDeviceScanContext reads a device of orgID with its pass.
func (q *Queries) GetScannerDeviceScanContext(ctx context.Context, deviceID, orgID uuid.UUID) (ScannerDeviceScanContextRow, error) {
	var r ScannerDeviceScanContextRow
	err := q.db.QueryRow(ctx, getScannerDeviceScanContext, deviceID, orgID).Scan(
		&r.CreatedAt, &r.Label, &r.ControllerName, &r.PassLabel, &r.PassKind, &r.PassValidFrom, &r.ShowGuestNames)
	return r, err
}

// ── scans ───────────────────────────────────────────────────────────────────

// ScannerScanRow is one record of scanner_scans.
type ScannerScanRow struct {
	ID             uuid.UUID  `json:"id"`
	OrgID          uuid.UUID  `json:"org_id"`
	DeviceID       uuid.UUID  `json:"device_id"`
	PassID         *uuid.UUID `json:"pass_id"`
	ScanID         uuid.UUID  `json:"scan_id"`
	Kind           string     `json:"kind"`
	Code           *string    `json:"code"`
	TicketID       *uuid.UUID `json:"ticket_id"`
	SessionID      *uuid.UUID `json:"session_id"`
	TargetID       *uuid.UUID `json:"target_id"`
	Decision       *string    `json:"decision"`
	ScannedAt      time.Time  `json:"scanned_at"`
	ReceivedAt     time.Time  `json:"received_at"`
	EffectiveAt    time.Time  `json:"effective_at"`
	ClockSynced    bool       `json:"clock_synced"`
	TimeSuspect    bool       `json:"time_suspect"`
	Offline        bool       `json:"offline"`
	OfflineVerdict *string    `json:"offline_verdict"`
	OfflineReason  *string    `json:"offline_reason"`
	Verdict        string     `json:"verdict"`
	Reason         *string    `json:"reason"`
	Marked         bool       `json:"marked"`
	CountsAsEntry  bool       `json:"counts_as_entry"`
	Conflict       bool       `json:"conflict"`
	Gate           string     `json:"gate"`
	ControllerName string     `json:"controller_name"`
}

const scannerScanColumns = `id, org_id, device_id, pass_id, scan_id, kind, code, ticket_id, session_id, target_id, decision,
       scanned_at, received_at, effective_at, clock_synced, time_suspect, offline, offline_verdict, offline_reason,
       verdict, reason, marked, counts_as_entry, conflict, gate, controller_name`

func scanScannerScanRow(row pgx.Row) (ScannerScanRow, error) {
	var r ScannerScanRow
	err := row.Scan(&r.ID, &r.OrgID, &r.DeviceID, &r.PassID, &r.ScanID, &r.Kind, &r.Code, &r.TicketID, &r.SessionID,
		&r.TargetID, &r.Decision, &r.ScannedAt, &r.ReceivedAt, &r.EffectiveAt, &r.ClockSynced, &r.TimeSuspect,
		&r.Offline, &r.OfflineVerdict, &r.OfflineReason, &r.Verdict, &r.Reason, &r.Marked, &r.CountsAsEntry,
		&r.Conflict, &r.Gate, &r.ControllerName)
	return r, err
}

const getScannerScan = `-- name: GetScannerScan :one
SELECT ` + scannerScanColumns + `
FROM   scanner_scans
WHERE  device_id = $1 AND scan_id = $2
`

// GetScannerScan reads the record a device stored under its scan id.
// Unknown: pgx.ErrNoRows.
func (q *Queries) GetScannerScan(ctx context.Context, deviceID, scanID uuid.UUID) (ScannerScanRow, error) {
	return scanScannerScanRow(q.db.QueryRow(ctx, getScannerScan, deviceID, scanID))
}

const scannerScanIDOfOtherDevice = `-- name: ScannerScanIDOfOtherDevice :one
SELECT EXISTS (SELECT 1 FROM scanner_scans WHERE org_id = $1 AND scan_id = $2 AND device_id <> $3)
`

// ScannerScanIDOfOtherDevice reports whether another device of orgID stored
// a record under scanID.
func (q *Queries) ScannerScanIDOfOtherDevice(ctx context.Context, orgID, scanID, deviceID uuid.UUID) (bool, error) {
	var ok bool
	err := q.db.QueryRow(ctx, scannerScanIDOfOtherDevice, orgID, scanID, deviceID).Scan(&ok)
	return ok, err
}

// InsertScannerScanParams are the columns of a new record.
type InsertScannerScanParams = ScannerScanRow

const insertScannerScan = `-- name: InsertScannerScan :execrows
INSERT INTO scanner_scans (` + scannerScanColumns + `)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26)
ON CONFLICT (device_id, scan_id) DO NOTHING
`

// InsertScannerScan stores a record. inserted is false when the device
// already stored a record under the same scan id (a concurrent repeat);
// nothing is written then.
func (q *Queries) InsertScannerScan(ctx context.Context, a InsertScannerScanParams) (inserted bool, err error) {
	tag, err := q.db.Exec(ctx, insertScannerScan, a.ID, a.OrgID, a.DeviceID, a.PassID, a.ScanID, a.Kind, a.Code,
		a.TicketID, a.SessionID, a.TargetID, a.Decision, a.ScannedAt, a.ReceivedAt, a.EffectiveAt, a.ClockSynced,
		a.TimeSuspect, a.Offline, a.OfflineVerdict, a.OfflineReason, a.Verdict, a.Reason, a.Marked, a.CountsAsEntry,
		a.Conflict, a.Gate, a.ControllerName)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// ScannerTicketScanRow is one record of a ticket as the fold reads it.
type ScannerTicketScanRow struct {
	ID             uuid.UUID  `json:"id"`
	DeviceID       uuid.UUID  `json:"device_id"`
	Kind           string     `json:"kind"`
	Verdict        string     `json:"verdict"`
	CountsAsEntry  bool       `json:"counts_as_entry"`
	Conflict       bool       `json:"conflict"`
	EffectiveAt    time.Time  `json:"effective_at"`
	Gate           string     `json:"gate"`
	ControllerName string     `json:"controller_name"`
	TargetID       *uuid.UUID `json:"target_id"`
	// Undone is true when an admitted undo record names this record.
	Undone bool `json:"undone"`
}

const listScannerScansOfTicket = `-- name: ListScannerScansOfTicket :many
SELECT s.id, s.device_id, s.kind, s.verdict, s.counts_as_entry, s.conflict, s.effective_at, s.gate, s.controller_name,
       s.target_id,
       EXISTS (SELECT 1 FROM scanner_scans u WHERE u.target_id = s.id AND u.kind = 'undo' AND u.verdict = 'admitted')
FROM   scanner_scans s
WHERE  s.ticket_id = $1
ORDER  BY s.effective_at, s.id
`

// ListScannerScansOfTicket lists every record of a ticket in fold order
// (effective_at, id).
func (q *Queries) ListScannerScansOfTicket(ctx context.Context, ticketID uuid.UUID) ([]ScannerTicketScanRow, error) {
	rows, err := q.db.Query(ctx, listScannerScansOfTicket, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScannerTicketScanRow
	for rows.Next() {
		var r ScannerTicketScanRow
		if err := rows.Scan(&r.ID, &r.DeviceID, &r.Kind, &r.Verdict, &r.CountsAsEntry, &r.Conflict, &r.EffectiveAt,
			&r.Gate, &r.ControllerName, &r.TargetID, &r.Undone); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const setScannerScanConflicts = `-- name: SetScannerScanConflicts :exec
UPDATE scanner_scans
SET    conflict = (id = ANY($2::uuid[]))
WHERE  ticket_id = $1
  AND  conflict IS DISTINCT FROM (id = ANY($2::uuid[]))
`

// SetScannerScanConflicts sets conflict true on the records in conflictIDs
// and false on every other record of the ticket, writing only the rows whose
// flag changes.
func (q *Queries) SetScannerScanConflicts(ctx context.Context, ticketID uuid.UUID, conflictIDs []uuid.UUID) error {
	if conflictIDs == nil {
		conflictIDs = []uuid.UUID{}
	}
	_, err := q.db.Exec(ctx, setScannerScanConflicts, ticketID, conflictIDs)
	return err
}

// ── code resolution (organization of the device only) ─────────────────────

const resolveScannerCodeByBarcode = `-- name: ResolveScannerCodeByBarcode :one
SELECT b.ticket_id, (b.status = 'revoked')
FROM   barcodes b
JOIN   tickets  t ON t.id = b.ticket_id
JOIN   sessions s ON s.id = t.session_id
JOIN   events   e ON e.id = s.event_id
WHERE  b.external_ref = ANY($1::text[])
  AND  b.ticket_id IS NOT NULL
  AND  e.org_id = $2
ORDER  BY b.created_at, b.id
LIMIT  1
`

// ResolveScannerCodeByBarcode finds the ticket of orgID that carries one of
// the codes in barcodes.external_ref (any authority). revoked tells whether
// that code was taken back. None: pgx.ErrNoRows.
func (q *Queries) ResolveScannerCodeByBarcode(ctx context.Context, codes []string, orgID uuid.UUID) (ticketID uuid.UUID, revoked bool, err error) {
	err = q.db.QueryRow(ctx, resolveScannerCodeByBarcode, codes, orgID).Scan(&ticketID, &revoked)
	return ticketID, revoked, err
}

const resolveScannerCodeByCredential = `-- name: ResolveScannerCodeByCredential :one
SELECT tc.ticket_id, (tc.revoked_at IS NOT NULL)
FROM   ticket_credentials tc
JOIN   tickets  t ON t.id = tc.ticket_id
JOIN   sessions s ON s.id = t.session_id
JOIN   events   e ON e.id = s.event_id
WHERE  tc.type = 'static_qr'
  AND  (tc.payload = $1 OR ($2::text <> '' AND tc.human_code = $2))
  AND  e.org_id = $3
ORDER  BY (tc.payload = $1) DESC, tc.issued_at, tc.id
LIMIT  1
`

// ResolveScannerCodeByCredential finds the ticket of orgID whose static QR
// payload is payload, or whose human code is humanCode (canonical form; ""
// skips it). None: pgx.ErrNoRows.
func (q *Queries) ResolveScannerCodeByCredential(ctx context.Context, payload, humanCode string, orgID uuid.UUID) (ticketID uuid.UUID, revoked bool, err error) {
	err = q.db.QueryRow(ctx, resolveScannerCodeByCredential, payload, humanCode, orgID).Scan(&ticketID, &revoked)
	return ticketID, revoked, err
}

const resolveScannerCodeBySystemID = `-- name: ResolveScannerCodeBySystemID :one
SELECT t.id
FROM   tickets  t
JOIN   sessions s ON s.id = t.session_id
JOIN   events   e ON e.id = s.event_id
WHERE  t.system_ticket_id = ANY($1::bigint[])
  AND NOT EXISTS (SELECT 1 FROM barcodes b WHERE b.ticket_id = t.id)
  AND NOT EXISTS (SELECT 1 FROM ticket_credentials tc WHERE tc.ticket_id = t.id AND tc.type IN ('ean13','static_qr'))
  AND  e.org_id = $2
ORDER  BY t.system_ticket_id
LIMIT  1
`

// ResolveScannerCodeBySystemID finds a ticket of orgID by one of the
// system_ticket_id values. None: pgx.ErrNoRows.
func (q *Queries) ResolveScannerCodeBySystemID(ctx context.Context, ids []int64, orgID uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := q.db.QueryRow(ctx, resolveScannerCodeBySystemID, ids, orgID).Scan(&id)
	return id, err
}

const scannerCodeIsSample = `-- name: ScannerCodeIsSample :one
SELECT EXISTS (
    SELECT 1
    FROM   barcodes b
    JOIN   barcode_authorities a       ON a.id = b.authority_id AND a.type = 'sample'
    JOIN   session_sample_barcodes ssb ON ssb.barcode_id = b.id
    JOIN   sessions s                  ON s.id = ssb.session_id
    JOIN   events   e                  ON e.id = s.event_id
    WHERE  b.external_ref = ANY($1::text[])
      AND  e.org_id = $2)
`

// ScannerCodeIsSample reports whether one of the codes is the sample code of
// a session of orgID.
func (q *Queries) ScannerCodeIsSample(ctx context.Context, codes []string, orgID uuid.UUID) (bool, error) {
	var ok bool
	err := q.db.QueryRow(ctx, scannerCodeIsSample, codes, orgID).Scan(&ok)
	return ok, err
}

const scannerTicketInScope = `-- name: ScannerTicketInScope :one
SELECT t.session_id,
       scanner_pass_ticket_allowed($4::uuid, t.session_id, t.tier_id, t.seat_key, t.id)
FROM   tickets  t
JOIN   sessions s ON s.id = t.session_id AND s.deleted_at IS NULL AND s.sales_mode <> 'external'
                 AND s.status IN ('scheduled', 'completed', 'cancelled')
JOIN   events   e ON e.id = s.event_id AND e.org_id = $2 AND e.deleted_at IS NULL
WHERE  t.id = $1
  AND  t.session_id = ANY($3::uuid[])
  AND  (($4::uuid IS NULL AND s.end_at >= $5)
        OR ($4::uuid IS NOT NULL AND EXISTS (
            SELECT 1 FROM scanner_pass_scope ps WHERE ps.pass_id = $4::uuid AND ps.session_id = t.session_id
              AND (NOT ps.standing OR s.end_at >= $5))))
`

// ScannerTicketScopeRow is a ticket found in the dates of a device.
type ScannerTicketScopeRow struct {
	SessionID uuid.UUID `json:"session_id"`
	// TierInPass is true for an organizer device, and for a pass device
	// whose pass takes the ticket's category on its date (all categories or
	// the ticket's own). A ticket without a category passes every pass of
	// its date (spec 69 section 5.7, MA-15).
	TierInPass bool `json:"tier_in_pass"`
}

// ScannerTicketInScope returns the session of a ticket when the ticket is of
// orgID and its date is one of sessionIDs and a date the device sees, with
// the filter of the session list (ListScannerAppSessions): not a draft, not
// deleted, not sold by a partner, and for an organizer device (passID nil)
// ended at endedSince or later, for a pass device a date of the pass.
// Otherwise pgx.ErrNoRows.
func (q *Queries) ScannerTicketInScope(ctx context.Context, ticketID, orgID uuid.UUID, sessionIDs []uuid.UUID, passID *uuid.UUID, endedSince time.Time) (ScannerTicketScopeRow, error) {
	var r ScannerTicketScopeRow
	err := q.db.QueryRow(ctx, scannerTicketInScope, ticketID, orgID, sessionIDs, passID, endedSince).Scan(&r.SessionID, &r.TierInPass)
	return r, err
}

// ── the locked ticket ───────────────────────────────────────────────────────

const keyShareScannerSession = `-- name: KeyShareScannerSession :exec
SELECT 1 FROM sessions WHERE id = $1 FOR KEY SHARE
`

// KeyShareScannerSession takes the key-share lock the foreign keys of the
// scan rows take on the session anyway, BEFORE the ticket lock, so the scan
// path locks sessions first like every other path.
func (q *Queries) KeyShareScannerSession(ctx context.Context, sessionID uuid.UUID) error {
	_, err := q.db.Exec(ctx, keyShareScannerSession, sessionID)
	return err
}

// ScannerLockedTicketRow is a ticket read under its row lock.
type ScannerLockedTicketRow struct {
	NonAdmitting   bool
	ID             uuid.UUID  `json:"id"`
	SessionID      uuid.UUID  `json:"session_id"`
	EventID        uuid.UUID  `json:"event_id"`
	Status         string     `json:"status"`
	Refunded       bool       `json:"refunded"`
	TierID         *uuid.UUID `json:"tier_id"`
	UsedAt         *time.Time `json:"used_at"`
	SystemTicketID int64      `json:"system_ticket_id"`
	VIP            bool       `json:"vip"`
}

const lockScannerTicket = `-- name: LockScannerTicket :one
SELECT t.id, t.session_id, s.event_id, t.status, (t.refund_id IS NOT NULL), t.tier_id, t.used_at, t.system_ticket_id, t.vip, NOT NOT EXISTS (SELECT 1 FROM ticket_tiers goods WHERE goods.id=t.tier_id AND NOT goods.admits) AS non_admitting
FROM   tickets  t
JOIN   sessions s ON s.id = t.session_id
WHERE  t.id = $1
FOR    NO KEY UPDATE OF t
`

// LockScannerTicket reads a ticket under FOR NO KEY UPDATE: two devices that
// scan the same ticket serialize on it.
func (q *Queries) LockScannerTicket(ctx context.Context, ticketID uuid.UUID) (ScannerLockedTicketRow, error) {
	var r ScannerLockedTicketRow
	err := q.db.QueryRow(ctx, lockScannerTicket, ticketID).Scan(&r.ID, &r.SessionID, &r.EventID, &r.Status,
		&r.Refunded, &r.TierID, &r.UsedAt, &r.SystemTicketID, &r.VIP, &r.NonAdmitting)
	return r, err
}

const ensureScannerTicketState = `-- name: EnsureScannerTicketState :exec
INSERT INTO scanner_ticket_states (ticket_id, org_id, session_id, legacy_used_at, updated_at)
SELECT t.id, $2, t.session_id, t.used_at, $3
FROM   tickets t
WHERE  t.id = $1
ON CONFLICT (ticket_id) DO NOTHING
`

// EnsureScannerTicketState creates the state row of a ticket when it has
// none, with legacy_used_at = the current tickets.used_at. Called under the
// ticket lock before the app writes anything for the ticket.
func (q *Queries) EnsureScannerTicketState(ctx context.Context, ticketID, orgID uuid.UUID, at time.Time) error {
	_, err := q.db.Exec(ctx, ensureScannerTicketState, ticketID, orgID, at)
	return err
}

// ScannerTicketStateRow is the state of a ticket folded from its records.
type ScannerTicketStateRow struct {
	TicketID       uuid.UUID  `json:"ticket_id"`
	LegacyUsedAt   *time.Time `json:"legacy_used_at"`
	FirstEntryScan *uuid.UUID `json:"first_entry_scan"`
	FirstEntryAt   *time.Time `json:"first_entry_at"`
	Inside         bool       `json:"inside"`
}

const getScannerTicketState = `-- name: GetScannerTicketState :one
SELECT ticket_id, legacy_used_at, first_entry_scan, first_entry_at, inside
FROM   scanner_ticket_states
WHERE  ticket_id = $1
`

// GetScannerTicketState reads the state row of a ticket. None:
// pgx.ErrNoRows.
func (q *Queries) GetScannerTicketState(ctx context.Context, ticketID uuid.UUID) (ScannerTicketStateRow, error) {
	var r ScannerTicketStateRow
	err := q.db.QueryRow(ctx, getScannerTicketState, ticketID).Scan(&r.TicketID, &r.LegacyUsedAt, &r.FirstEntryScan,
		&r.FirstEntryAt, &r.Inside)
	return r, err
}

const updateScannerTicketState = `-- name: UpdateScannerTicketState :exec
UPDATE scanner_ticket_states
SET    first_entry_scan = $2, first_entry_at = $3, inside = $4, updated_at = $5
WHERE  ticket_id = $1
  AND  (first_entry_scan IS DISTINCT FROM $2 OR first_entry_at IS DISTINCT FROM $3 OR inside IS DISTINCT FROM $4)
`

// UpdateScannerTicketState writes the folded state of a ticket when it
// changed.
func (q *Queries) UpdateScannerTicketState(ctx context.Context, ticketID uuid.UUID, firstScan *uuid.UUID, firstAt *time.Time, inside bool, at time.Time) error {
	_, err := q.db.Exec(ctx, updateScannerTicketState, ticketID, firstScan, firstAt, inside, at)
	return err
}

const setScannerTicketLegacyUsedAt = `-- name: SetScannerTicketLegacyUsedAt :exec
UPDATE scanner_ticket_states
SET    legacy_used_at = $2
WHERE  ticket_id = $1
  AND  legacy_used_at IS DISTINCT FROM $2
`

// SetScannerTicketLegacyUsedAt stores the entry an old path wrote into
// tickets.used_at after the state row was made, so the next projection keeps
// it. Called under the ticket lock.
func (q *Queries) SetScannerTicketLegacyUsedAt(ctx context.Context, ticketID uuid.UUID, legacyUsedAt *time.Time) error {
	_, err := q.db.Exec(ctx, setScannerTicketLegacyUsedAt, ticketID, legacyUsedAt)
	return err
}

const setScannerTicketUsedAt = `-- name: SetScannerTicketUsedAt :execrows
UPDATE tickets
SET    used_at = $2, updated_at = $3
WHERE  id = $1
  AND  used_at IS DISTINCT FROM $2
`

// SetScannerTicketUsedAt writes the projection of the folded state into
// tickets.used_at when it differs. It reports whether it wrote.
func (q *Queries) SetScannerTicketUsedAt(ctx context.Context, ticketID uuid.UUID, usedAt *time.Time, at time.Time) (bool, error) {
	tag, err := q.db.Exec(ctx, setScannerTicketUsedAt, ticketID, usedAt, at)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

const getScannerTicketUsedAt = `-- name: GetScannerTicketUsedAt :one
SELECT used_at, (status = 'active') FROM tickets WHERE id = $1
`

// GetScannerTicketUsedAt reads tickets.used_at of a ticket (without app
// state it is still the value written outside the app) and whether the
// ticket is active (the app projects used_at of an active ticket only).
func (q *Queries) GetScannerTicketUsedAt(ctx context.Context, ticketID uuid.UUID) (*time.Time, bool, error) {
	var at *time.Time
	var active bool
	err := q.db.QueryRow(ctx, getScannerTicketUsedAt, ticketID).Scan(&at, &active)
	return at, active, err
}

// ScannerLegacyEntryRow is the first admitted scan_events row of a ticket.
type ScannerLegacyEntryRow struct {
	ScannedAt time.Time `json:"scanned_at"`
	Gate      string    `json:"gate"`
}

const firstAdmittedScanEventOfTicket = `-- name: FirstAdmittedScanEventOfTicket :one
SELECT se.scanned_at, COALESCE(NULLIF(btrim(se.gate), ''), se.scanner_label)
FROM   scan_events se
WHERE  se.ticket_id = $1
  AND  se.result = 'admitted'
  AND  se.org_id = $2
ORDER  BY se.scanned_at, se.id
LIMIT  1
`

// FirstAdmittedScanEventOfTicket reads the earliest admitted scan event of a
// ticket recorded for orgID (the old scanner and MACS). None:
// pgx.ErrNoRows.
func (q *Queries) FirstAdmittedScanEventOfTicket(ctx context.Context, ticketID, orgID uuid.UUID) (ScannerLegacyEntryRow, error) {
	var r ScannerLegacyEntryRow
	err := q.db.QueryRow(ctx, firstAdmittedScanEventOfTicket, ticketID, orgID).Scan(&r.ScannedAt, &r.Gate)
	return r, err
}

// ── rules of a date ─────────────────────────────────────────────────────────

// ScannerSessionRulesRow is what the verdict reads about the date of a
// ticket: the doors, the exit mode and, for a pass, whether the pass takes
// the category.
type ScannerSessionRulesRow struct {
	Cancelled       bool
	DoorsOpenAt     *time.Time `json:"doors_open_at"`
	ScanExitEnabled bool       `json:"scan_exit_enabled"`
	// PassAllTiers is NULL without a pass (or when the pass has no such date).
	PassAllTiers *bool `json:"pass_all_tiers"`
	// TierInPass: the category is one of the pass's categories of the date,
	// or the ticket has no category (it passes every pass of its date).
	TierInPass bool `json:"tier_in_pass"`
}

const scannerSessionRules = `-- name: ScannerSessionRules :one
SELECT COALESCE(s.doors_open_at, s.start_at - interval '1 hour') AS doors_open_at, s.scan_exit_enabled, s.status = 'cancelled',
       (SELECT ps.all_tiers AND ps.sector_plan_version_id IS NULL FROM scanner_pass_scope ps WHERE ps.pass_id = $2::uuid AND ps.session_id = s.id),
       scanner_pass_ticket_allowed($2::uuid, s.id, $3::uuid, (SELECT seat_key FROM tickets WHERE id = $4), $4)
FROM   sessions s
WHERE  s.id = $1
`

// ScannerSessionRules reads the rules of a date for a ticket of category
// tierID, as seen by the pass passID (nil for an organizer device).
func (q *Queries) ScannerSessionRules(ctx context.Context, sessionID uuid.UUID, passID, tierID *uuid.UUID, ticketID uuid.UUID) (ScannerSessionRulesRow, error) {
	var r ScannerSessionRulesRow
	err := q.db.QueryRow(ctx, scannerSessionRules, sessionID, passID, tierID, ticketID).Scan(&r.DoorsOpenAt, &r.ScanExitEnabled, &r.Cancelled,
		&r.PassAllTiers, &r.TierInPass)
	return r, err
}

const scannerAllowedGates = `-- name: ScannerAllowedGates :many
SELECT DISTINCT p.label
FROM   scanner_passes p
JOIN   scanner_pass_scope ps ON ps.pass_id = p.id AND ps.session_id = $2
WHERE  p.org_id = $1
  AND  p.id <> $4
  AND  p.revoked_at IS NULL
  AND  p.kind <> 'standing' AND p.controller_name IS NULL
  AND  (p.kind = 'demo' OR p.valid_until > $5)
  AND  scanner_pass_ticket_allowed(p.id, ps.session_id, $3::uuid, (SELECT seat_key FROM tickets WHERE id = $6), $6)
ORDER  BY p.label
`

// ScannerAllowedGates lists the labels of the other open passes of orgID on
// the date that take the category tierID, in alphabetical order.
func (q *Queries) ScannerAllowedGates(ctx context.Context, orgID, sessionID uuid.UUID, tierID *uuid.UUID, exceptPass uuid.UUID, now time.Time, ticketID uuid.UUID) ([]string, error) {
	rows, err := q.db.Query(ctx, scannerAllowedGates, orgID, sessionID, tierID, exceptPass, now, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ── card and counters ───────────────────────────────────────────────────────

// ScannerTicketCardRow is the ticket card of a scan answer.
type ScannerTicketCardRow struct {
	RefundedAt      *time.Time `json:"refunded_at"`
	TicketID        uuid.UUID  `json:"ticket_id"`
	SystemTicketID  int64      `json:"system_ticket_id"`
	OrderSystemID   *int64     `json:"order_system_id"`
	SessionID       uuid.UUID  `json:"session_id"`
	Category        *string    `json:"category"`
	SeatSector      *string    `json:"seat_sector"`
	SeatRow         *string    `json:"seat_row"`
	SeatNumber      *string    `json:"seat_number"`
	VIP             bool       `json:"vip"`
	Message         *string    `json:"message"`
	HolderName      *string    `json:"holder_name"`
	OrderID         *uuid.UUID `json:"order_id"`
	OrderIndex      int64      `json:"order_index"`
	OrderTotal      int64      `json:"order_total"`
	OrderNotEntered int64      `json:"order_not_entered"`
	TierID          *uuid.UUID `json:"tier_id"`
	SeatKey         *string    `json:"seat_key"`
}

const getScannerTicketCard = `-- name: GetScannerTicketCard :one
SELECT t.id, t.system_ticket_id, CASE WHEN NOT ev.scanner_privacy THEN o.system_id END, t.session_id, tt.name, t.seat_sector, t.seat_row, t.seat_number, t.vip, CASE WHEN NOT ev.scanner_privacy AND $2::boolean AND COALESCE(cs.org_id, ci.org_id, ev.org_id) = ev.org_id AND scanner_pass_ticket_allowed($3::uuid, t.session_id, t.tier_id, t.seat_key, t.id) THEN COALESCE(t.scanner_message, o.scanner_message) END,
       CASE WHEN NOT ev.scanner_privacy THEN COALESCE(NULLIF(btrim(t.holder_name), ''), NULLIF(btrim(o.buyer_name), '')) END,
       t.order_id,
       (SELECT count(*) FROM tickets x
        WHERE  x.order_id = t.order_id AND NOT EXISTS (SELECT 1 FROM ticket_tiers goods WHERE goods.id=x.tier_id AND NOT goods.admits) AND (x.status = 'active' OR x.id = t.id) AND x.system_ticket_id <= t.system_ticket_id),
       (SELECT count(*) FROM tickets x
        WHERE  x.order_id = t.order_id AND NOT EXISTS (SELECT 1 FROM ticket_tiers goods WHERE goods.id=x.tier_id AND NOT goods.admits) AND (x.status = 'active' OR x.id = t.id)),
       (SELECT count(*) FROM tickets x
        WHERE  x.order_id = t.order_id AND NOT EXISTS (SELECT 1 FROM ticket_tiers goods WHERE goods.id=x.tier_id AND NOT goods.admits) AND x.status = 'active' AND x.used_at IS NULL),
       t.tier_id, t.seat_key, (SELECT COALESCE(r.settled_at, t.refund_date) FROM refunds r WHERE r.id=t.refund_id AND r.org_id=ev.org_id AND r.state='succeeded')
FROM   tickets t
JOIN   sessions sess ON sess.id = t.session_id
JOIN   events ev ON ev.id = sess.event_id
LEFT   JOIN checkout_sessions cs ON cs.id = t.checkout_session_id
LEFT   JOIN complimentary_issuances ci ON ci.id = t.complimentary_issuance_id
LEFT   JOIN orders o        ON o.id = t.order_id AND o.org_id = ev.org_id
LEFT   JOIN ticket_tiers tt ON tt.id = t.tier_id
WHERE  t.id = $1
`

// GetScannerTicketCard reads the card of a ticket. The order position
// counts the active tickets of the order (and this one) by
// system_ticket_id; order_not_entered the active tickets of the order
// without used_at. The order counts are 0 for a ticket without an order.
func (q *Queries) GetScannerTicketCard(ctx context.Context, ticketID uuid.UUID, messageAllowed bool, passID *uuid.UUID) (ScannerTicketCardRow, error) {
	var r ScannerTicketCardRow
	err := q.db.QueryRow(ctx, getScannerTicketCard, ticketID, messageAllowed, passID).Scan(&r.TicketID, &r.SystemTicketID, &r.OrderSystemID,
		&r.SessionID, &r.Category, &r.SeatSector, &r.SeatRow, &r.SeatNumber, &r.VIP, &r.Message, &r.HolderName, &r.OrderID,
		&r.OrderIndex, &r.OrderTotal, &r.OrderNotEntered, &r.TierID, &r.SeatKey, &r.RefundedAt)
	return r, err
}

// ScannerSessionCountersRow are the door counters of one date.
type ScannerSessionCountersRow struct {
	SessionID    uuid.UUID `json:"session_id"`
	TicketsTotal int64     `json:"tickets_total"`
	Entered      int64     `json:"entered"`
}

const scannerSessionCounters = `-- name: ScannerSessionCounters :many
SELECT x.id,
       count(t.id) FILTER (WHERE t.status = 'active')::bigint,
       count(t.id) FILTER (WHERE t.status = 'active' AND t.used_at IS NOT NULL)::bigint
FROM   unnest($1::uuid[]) AS x(id)
LEFT   JOIN tickets t ON t.session_id = x.id AND NOT EXISTS (SELECT 1 FROM ticket_tiers goods WHERE goods.id=t.tier_id AND NOT goods.admits)
GROUP  BY x.id
`

// ScannerSessionCounters counts, for every date, the active tickets and the
// active tickets with used_at (the projection of the app's state).
func (q *Queries) ScannerSessionCounters(ctx context.Context, sessionIDs []uuid.UUID) ([]ScannerSessionCountersRow, error) {
	rows, err := q.db.Query(ctx, scannerSessionCounters, sessionIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScannerSessionCountersRow
	for rows.Next() {
		var r ScannerSessionCountersRow
		if err := rows.Scan(&r.SessionID, &r.TicketsTotal, &r.Entered); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ── sessions of a device (MA-13) ────────────────────────────────────────────

// ScannerAppSessionRow is one date as the app lists it.
type ScannerAppSessionRow struct {
	ScannerPrivacy  bool       `json:"scanner_privacy"`
	SessionID       uuid.UUID  `json:"session_id"`
	EventID         uuid.UUID  `json:"event_id"`
	Title           string     `json:"title"`
	VenueName       *string    `json:"venue_name"`
	VenueTimezone   *string    `json:"venue_timezone"`
	StartAt         time.Time  `json:"start_at"`
	EndAt           time.Time  `json:"end_at"`
	DoorsOpenAt     *time.Time `json:"doors_open_at"`
	Status          string     `json:"status"`
	SalesMode       string     `json:"sales_mode"`
	ScanExitEnabled bool       `json:"scan_exit_enabled"`
}

// The filter of the sessions a device sees: live dates of the organization,
// not drafts, not sold by a partner; an organizer device sees the dates that
// ended at most 30 days ago (see endedSince) and every later one, a pass
// device only the dates of its pass (scanner_pass_scope; a standing pass with
// the limit of an organizer device).
const scannerAppSessionsFrom = `
FROM   sessions s
JOIN   events e ON e.id = s.event_id AND e.org_id = $1 AND e.deleted_at IS NULL
LEFT   JOIN venues v ON v.id = s.venue_id
WHERE  s.deleted_at IS NULL
  AND  s.status IN ('scheduled', 'completed', 'cancelled')
  AND  s.sales_mode <> 'external'
  AND  (($2::uuid IS NULL AND s.end_at >= $3)
        OR ($2::uuid IS NOT NULL AND EXISTS (
            SELECT 1 FROM scanner_pass_scope ps WHERE ps.pass_id = $2::uuid AND ps.session_id = s.id
              AND (NOT ps.standing OR s.end_at >= $3))))`

const scannerAppSessionColumns = `s.id, s.event_id, e.name, v.name, v.timezone, s.start_at, s.end_at, s.doors_open_at, s.status,
       s.sales_mode, s.scan_exit_enabled, e.scanner_privacy`

func scanScannerAppSessionRow(row pgx.Row) (ScannerAppSessionRow, error) {
	var r ScannerAppSessionRow
	err := row.Scan(&r.SessionID, &r.EventID, &r.Title, &r.VenueName, &r.VenueTimezone, &r.StartAt, &r.EndAt,
		&r.DoorsOpenAt, &r.Status, &r.SalesMode, &r.ScanExitEnabled, &r.ScannerPrivacy)
	return r, err
}

const listScannerAppSessions = `-- name: ListScannerAppSessions :many
SELECT ` + scannerAppSessionColumns + scannerAppSessionsFrom + `
ORDER  BY abs(extract(epoch FROM (s.start_at - $4::timestamptz))), s.start_at, s.id
LIMIT  $5
`

// ListScannerAppSessions lists up to limit dates a device of orgID sees
// (passID nil: an organizer device, the dates that end at or after
// endedSince; passID set: the dates of that pass), the ones nearest to now
// first. The caller sorts them by start.
func (q *Queries) ListScannerAppSessions(ctx context.Context, orgID uuid.UUID, passID *uuid.UUID, endedSince, now time.Time, limit int32) ([]ScannerAppSessionRow, error) {
	rows, err := q.db.Query(ctx, listScannerAppSessions, orgID, passID, endedSince, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScannerAppSessionRow
	for rows.Next() {
		r, err := scanScannerAppSessionRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const getScannerAppSession = `-- name: GetScannerAppSession :one
SELECT ` + scannerAppSessionColumns + scannerAppSessionsFrom + `
  AND  s.id = $4
`

// GetScannerAppSession reads one date a device sees, by the filter of
// ListScannerAppSessions. Not seen: pgx.ErrNoRows.
func (q *Queries) GetScannerAppSession(ctx context.Context, orgID uuid.UUID, passID *uuid.UUID, endedSince time.Time, sessionID uuid.UUID) (ScannerAppSessionRow, error) {
	return scanScannerAppSessionRow(q.db.QueryRow(ctx, getScannerAppSession, orgID, passID, endedSince, sessionID))
}

// ── passes (migration 0231) ─────────────────────────────────────────────────

const setScannerPassShowGuestNames = `-- name: SetScannerPassShowGuestNames :execrows
UPDATE scanner_passes SET show_guest_names = $3 WHERE id = $1 AND org_id = $2
`

// SetScannerPassShowGuestNames turns the guest names on the ticket card of
// the pass's devices on or off.
func (q *Queries) SetScannerPassShowGuestNames(ctx context.Context, passID, orgID uuid.UUID, show bool) (int64, error) {
	tag, err := q.db.Exec(ctx, setScannerPassShowGuestNames, passID, orgID, show)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
