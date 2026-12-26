// Hand-maintained typed query wrapper; follows sqlc output conventions.
// source: scanner_app_copy.sql (migration 0232, spec 69 MA-15)

package gen

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ── scope of a pass on a date ───────────────────────────────────────────────

// ScannerCopyPassRow is what the copy reads about the pass of a device on
// one of its dates.
type ScannerCopyPassRow struct {
	ValidFrom      *time.Time
	Kind           string     `json:"kind"`
	ValidUntil     *time.Time `json:"valid_until"`
	ShowGuestNames bool       `json:"show_guest_names"`
	AllTiers       bool       `json:"all_tiers"`
	// TierIDs are the categories of the pass on the date, sorted; never nil.
	TierIDs              []uuid.UUID `json:"tier_ids"`
	PlanVersionID        *uuid.UUID
	CurrentPlanVersionID *uuid.UUID
	SectorKeys           []string
}

const getScannerCopyPass = `-- name: GetScannerCopyPass :one
SELECT p.kind, p.valid_from, p.valid_until, p.show_guest_names, ps.all_tiers,
       COALESCE((SELECT array_agg(pt.tier_id ORDER BY pt.tier_id) FROM scanner_pass_tiers pt
                 WHERE pt.pass_id = p.id AND pt.session_id = ps.session_id), '{}')::uuid[], ps.sector_plan_version_id, s.seating_plan_version_id, ps.sector_keys
FROM   scanner_passes p
JOIN   scanner_pass_sessions ps ON ps.pass_id = p.id AND ps.session_id = $3
JOIN   sessions s ON s.id = ps.session_id
WHERE  p.id = $1 AND p.org_id = $2
`

// GetScannerCopyPass reads the pass passID of orgID on the date sessionID.
// Not a date of the pass: pgx.ErrNoRows.
func (q *Queries) GetScannerCopyPass(ctx context.Context, passID, orgID, sessionID uuid.UUID) (ScannerCopyPassRow, error) {
	var r ScannerCopyPassRow
	err := q.db.QueryRow(ctx, getScannerCopyPass, passID, orgID, sessionID).Scan(&r.Kind, &r.ValidFrom, &r.ValidUntil,
		&r.ShowGuestNames, &r.AllTiers, &r.TierIDs, &r.PlanVersionID, &r.CurrentPlanVersionID, &r.SectorKeys)
	if r.TierIDs == nil {
		r.TierIDs = []uuid.UUID{}
	}
	return r, err
}

// ── the journal ─────────────────────────────────────────────────────────────

const scannerCopyHorizon = `-- name: ScannerCopyHorizon :one
SELECT pg_snapshot_xmin(pg_current_snapshot())::text::bigint
`

// ScannerCopyHorizon reads the bound of the journal: every transaction with
// a smaller id has ended. Read it as the first statement of a transaction
// that has written nothing yet.
func (q *Queries) ScannerCopyHorizon(ctx context.Context) (int64, error) {
	var h int64
	err := q.db.QueryRow(ctx, scannerCopyHorizon).Scan(&h)
	return h, err
}

const scannerCopyNextXid = `-- name: ScannerCopyNextXid :one
SELECT pg_snapshot_xmax(pg_current_snapshot())::text::bigint
`

// ScannerCopyNextXid reads the next transaction id of the server: a cursor or
// a download horizon above it comes from another life of the database (a
// restore from a dump restarts the counter).
func (q *Queries) ScannerCopyNextXid(ctx context.Context) (int64, error) {
	var x int64
	err := q.db.QueryRow(ctx, scannerCopyNextXid).Scan(&x)
	return x, err
}

// ScannerCopyJournalRow is one row of the journal. TicketID nil: the sample
// codes of the date changed.
type ScannerCopyJournalRow struct {
	Xid      int64      `json:"xid"`
	ID       int64      `json:"id"`
	TicketID *uuid.UUID `json:"ticket_id"`
}

const listScannerCopyJournal = `-- name: ListScannerCopyJournal :many
SELECT j.xid::text::bigint, j.id, j.ticket_id
FROM   scanner_copy_journal j
WHERE  j.session_id = $1
  AND  (j.xid, j.id) > ($2::bigint::text::xid8, $3::bigint)
  AND  j.xid < pg_snapshot_xmin(pg_current_snapshot())
ORDER  BY j.xid, j.id
LIMIT  $4
`

// ListScannerCopyJournal lists up to limit rows of the date after the cursor
// (afterXid, afterID), in cursor order, of ended transactions only.
func (q *Queries) ListScannerCopyJournal(ctx context.Context, sessionID uuid.UUID, afterXid, afterID int64, limit int32) ([]ScannerCopyJournalRow, error) {
	rows, err := q.db.Query(ctx, listScannerCopyJournal, sessionID, afterXid, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScannerCopyJournalRow
	for rows.Next() {
		var r ScannerCopyJournalRow
		if err := rows.Scan(&r.Xid, &r.ID, &r.TicketID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const scannerCopyJournalOldestWaiting = `-- name: ScannerCopyJournalOldestWaiting :one
SELECT min(j.created_at)::timestamptz
FROM   scanner_copy_journal j
WHERE  j.session_id = $1
  AND  (j.xid, j.id) > ($2::bigint::text::xid8, $3::bigint)
  AND  j.xid >= pg_snapshot_xmin(pg_current_snapshot())
`

// ScannerCopyJournalOldestWaiting is the creation time of the oldest
// committed row of the date after the cursor that the bound still holds
// back (nil when none).
func (q *Queries) ScannerCopyJournalOldestWaiting(ctx context.Context, sessionID uuid.UUID, afterXid, afterID int64) (*time.Time, error) {
	var at *time.Time
	err := q.db.QueryRow(ctx, scannerCopyJournalOldestWaiting, sessionID, afterXid, afterID).Scan(&at)
	return at, err
}

const purgeScannerCopyJournal = `-- name: PurgeScannerCopyJournal :execrows
DELETE FROM scanner_copy_journal
WHERE  id IN (SELECT id FROM scanner_copy_journal WHERE created_at < $1 ORDER BY created_at LIMIT $2)
`

// PurgeScannerCopyJournal deletes up to limit journal rows created before
// before.
func (q *Queries) PurgeScannerCopyJournal(ctx context.Context, before time.Time, limit int32) (int64, error) {
	tag, err := q.db.Exec(ctx, purgeScannerCopyJournal, before, limit)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ── downloads ───────────────────────────────────────────────────────────────

const scannerCopyDownloadLimitHit = `-- name: ScannerCopyDownloadLimitHit :one
SELECT started_at
FROM   scanner_copy_downloads
WHERE  device_id = $1 AND session_id = $2 AND started_at > $3
ORDER  BY started_at DESC
OFFSET $4
LIMIT  1
`

// ScannerCopyDownloadLimitHit reads the start of the download that is the
// (skip+1)-th newest of the device on the date since since. None (the limit
// is not reached): pgx.ErrNoRows.
func (q *Queries) ScannerCopyDownloadLimitHit(ctx context.Context, deviceID, sessionID uuid.UUID, since time.Time, skip int32) (time.Time, error) {
	var at time.Time
	err := q.db.QueryRow(ctx, scannerCopyDownloadLimitHit, deviceID, sessionID, since, skip).Scan(&at)
	return at, err
}

// InsertScannerCopyDownloadParams are the columns of a new download.
type InsertScannerCopyDownloadParams struct {
	ID           uuid.UUID `json:"id"`
	OrgID        uuid.UUID `json:"org_id"`
	DeviceID     uuid.UUID `json:"device_id"`
	SessionID    uuid.UUID `json:"session_id"`
	Horizon      int64     `json:"horizon"`
	Scope        string    `json:"scope"`
	Names        bool      `json:"names"`
	TicketsTotal int32     `json:"tickets_total"`
	StartedAt    time.Time `json:"started_at"`
}

const insertScannerCopyDownload = `-- name: InsertScannerCopyDownload :exec
INSERT INTO scanner_copy_downloads (id, org_id, device_id, session_id, horizon, scope, names, tickets_total, started_at)
VALUES ($1, $2, $3, $4, $5::bigint::text::xid8, $6, $7, $8, $9)
`

// InsertScannerCopyDownload stores a started download.
func (q *Queries) InsertScannerCopyDownload(ctx context.Context, a InsertScannerCopyDownloadParams) error {
	_, err := q.db.Exec(ctx, insertScannerCopyDownload, a.ID, a.OrgID, a.DeviceID, a.SessionID, a.Horizon, a.Scope,
		a.Names, a.TicketsTotal, a.StartedAt)
	return err
}

// ScannerCopyDownloadRow is a started download as its later pages read it.
type ScannerCopyDownloadRow struct {
	Horizon   int64     `json:"horizon"`
	Scope     string    `json:"scope"`
	Names     bool      `json:"names"`
	StartedAt time.Time `json:"started_at"`
}

const getScannerCopyDownload = `-- name: GetScannerCopyDownload :one
SELECT horizon::text::bigint, scope, names, started_at
FROM   scanner_copy_downloads
WHERE  id = $1 AND device_id = $2 AND session_id = $3
`

// GetScannerCopyDownload reads a download of the device on the date. Not
// this device's or not this date's: pgx.ErrNoRows.
func (q *Queries) GetScannerCopyDownload(ctx context.Context, id, deviceID, sessionID uuid.UUID) (ScannerCopyDownloadRow, error) {
	var r ScannerCopyDownloadRow
	err := q.db.QueryRow(ctx, getScannerCopyDownload, id, deviceID, sessionID).Scan(&r.Horizon, &r.Scope, &r.Names, &r.StartedAt)
	return r, err
}

const purgeScannerCopyDownloads = `-- name: PurgeScannerCopyDownloads :execrows
DELETE FROM scanner_copy_downloads
WHERE  id IN (SELECT id FROM scanner_copy_downloads WHERE started_at < $1 ORDER BY started_at LIMIT $2)
`

// PurgeScannerCopyDownloads deletes up to limit downloads started before
// before.
func (q *Queries) PurgeScannerCopyDownloads(ctx context.Context, before time.Time, limit int32) (int64, error) {
	tag, err := q.db.Exec(ctx, purgeScannerCopyDownloads, before, limit)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ── the tickets of the copy ─────────────────────────────────────────────────

const sectorCopyJoins = `
LEFT JOIN scanner_ticket_seat_provenance prov ON prov.ticket_id=t.id AND prov.session_id=t.session_id AND prov.seat_key=t.seat_key
LEFT JOIN session_seats ss ON ss.session_id=t.session_id AND ss.seat_key=t.seat_key
LEFT JOIN scanner_pass_sessions ps ON ps.pass_id=SECTOR_PASS AND ps.session_id=t.session_id
LEFT JOIN sessions sector_session ON sector_session.id=t.session_id AND sector_session.seating_plan_version_id=ps.sector_plan_version_id
LEFT JOIN scanner_pass_sector_seats sx ON sx.pass_id=ps.pass_id AND sx.session_id=t.session_id AND sx.seat_key=t.seat_key
`
const sectorCopyPredicate = ` AND ps.sector_plan_version_id IS NOT NULL AND (t.seat_key IS NULL OR (prov.ticket_id IS NOT NULL AND
 ((prov.kind='ga_unit' AND (ss.kind IS NULL OR ss.kind='ga_unit')) OR
  (prov.kind='seat' AND ss.kind='seat' AND sector_session.id IS NOT NULL AND sx.seat_key IS NOT NULL)))) `

const countScannerCopyTickets = `SELECT count(*) FROM tickets t SECTOR_JOINS
WHERE t.session_id=$1 AND NOT EXISTS (SELECT 1 FROM ticket_tiers goods WHERE goods.id=t.tier_id AND NOT goods.admits) AND ($2::boolean OR t.tier_id IS NULL OR t.tier_id=ANY($3::uuid[])) SECTOR_FILTER`

func sectorCopySQL(query, parameter string, restricted bool) string {
	if restricted {
		query = strings.Replace(query, "SECTOR_JOINS", strings.Replace(sectorCopyJoins, "SECTOR_PASS", parameter, 1), 1)
		return strings.Replace(query, "SECTOR_FILTER", sectorCopyPredicate, 1)
	}
	query = strings.Replace(query, "SECTOR_JOINS", "", 1)
	return strings.Replace(query, "SECTOR_FILTER", "", 1)
}

// CountScannerCopyTickets counts the tickets of the date in the scope: every
// ticket with allTiers, else the tickets without a category and those of the
// categories tierIDs.
func (q *Queries) CountScannerCopyTickets(ctx context.Context, sessionID uuid.UUID, allTiers bool, tierIDs []uuid.UUID, passID *uuid.UUID) (int64, error) {
	if tierIDs == nil {
		tierIDs = []uuid.UUID{}
	}
	var n int64
	args := []any{sessionID, allTiers, tierIDs}
	if passID != nil {
		args = append(args, *passID)
	}
	err := q.db.QueryRow(ctx, sectorCopySQL(countScannerCopyTickets, "$4", passID != nil), args...).Scan(&n)
	return n, err
}

// ScannerCopyTicketRow is one ticket as the copy reads it.
type ScannerCopyTicketRow struct {
	TicketID       uuid.UUID  `json:"ticket_id"`
	UseNumber      bool       `json:"use_number"`
	SystemTicketID int64      `json:"system_ticket_id"`
	OrderSystemID  *int64     `json:"order_system_id"`
	TierID         *uuid.UUID `json:"tier_id"`
	SeatSector     *string    `json:"seat_sector"`
	SeatRow        *string    `json:"seat_row"`
	SeatNumber     *string    `json:"seat_number"`
	VIP            bool       `json:"vip"`
	Message        *string    `json:"message"`
	Status         string     `json:"status"`
	RefundedAt     *time.Time `json:"refunded_at"`
	Refunded       bool       `json:"refunded"`
	UsedAt         *time.Time `json:"used_at"`
	// Inside and FirstEntryAt are of the app's state row (nil without one).
	Inside       *bool      `json:"inside"`
	FirstEntryAt *time.Time `json:"first_entry_at"`
	// FirstGate and FirstController are of the app record of the first entry.
	FirstGate       *string `json:"first_gate"`
	FirstController *string `json:"first_controller"`
	// HolderName is nil unless names were asked for.
	HolderName *string `json:"holder_name"`
}

const scannerCopyTicketSelect = `SELECT t.id, t.system_ticket_id, (NOT EXISTS (SELECT 1 FROM barcodes b WHERE b.ticket_id = t.id)
  AND NOT EXISTS (SELECT 1 FROM ticket_credentials tc WHERE tc.ticket_id = t.id AND tc.type IN ('ean13','static_qr'))) AS use_number, CASE WHEN NOT ev.scanner_privacy THEN o.system_id END, t.tier_id, t.seat_sector, t.seat_row, t.seat_number, t.vip, CASE WHEN NOT ev.scanner_privacy AND COALESCE(cs.org_id, ci.org_id, ev.org_id) = ev.org_id THEN COALESCE(t.scanner_message, o.scanner_message) END,
       t.status, (t.refund_id IS NOT NULL), (SELECT COALESCE(r.settled_at, t.refund_date) FROM refunds r WHERE r.id=t.refund_id AND r.org_id=ev.org_id AND r.state='succeeded'), t.used_at,
       st.inside, st.first_entry_at, fs.gate, fs.controller_name,
       CASE WHEN NOT ev.scanner_privacy AND $4::boolean THEN COALESCE(NULLIF(btrim(t.holder_name), ''), NULLIF(btrim(o.buyer_name), '')) END
FROM   tickets t
SECTOR_JOINS
JOIN   sessions sess ON sess.id = t.session_id
JOIN   events ev ON ev.id = sess.event_id
LEFT   JOIN checkout_sessions cs ON cs.id = t.checkout_session_id
LEFT   JOIN complimentary_issuances ci ON ci.id = t.complimentary_issuance_id
LEFT   JOIN orders o                 ON o.id = t.order_id AND o.org_id = ev.org_id
LEFT   JOIN scanner_ticket_states st ON st.ticket_id = t.id
LEFT   JOIN scanner_scans fs         ON fs.id = st.first_entry_scan
WHERE  t.session_id = $1 AND NOT EXISTS (SELECT 1 FROM ticket_tiers goods WHERE goods.id=t.tier_id AND NOT goods.admits)
  AND  ($2::boolean OR t.tier_id IS NULL OR t.tier_id = ANY($3::uuid[]))`

const listScannerCopyTickets = scannerCopyTicketSelect + `
  SECTOR_FILTER AND t.id > $5 ORDER BY t.id LIMIT $6`
const getScannerCopyTickets = scannerCopyTicketSelect + `
  SECTOR_FILTER AND t.id = ANY($5::uuid[]) ORDER BY t.id`

func (q *Queries) scannerCopyTickets(ctx context.Context, sql string, args ...any) ([]ScannerCopyTicketRow, error) {
	rows, err := q.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScannerCopyTicketRow
	for rows.Next() {
		var r ScannerCopyTicketRow
		if err := rows.Scan(&r.TicketID, &r.SystemTicketID, &r.UseNumber, &r.OrderSystemID, &r.TierID, &r.SeatSector, &r.SeatRow,
			&r.SeatNumber, &r.VIP, &r.Message, &r.Status, &r.Refunded, &r.RefundedAt, &r.UsedAt, &r.Inside, &r.FirstEntryAt, &r.FirstGate,
			&r.FirstController, &r.HolderName); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListScannerCopyTickets lists up to limit tickets of the date in the scope
// (see CountScannerCopyTickets) with an id after afterID, by id. names
// fills HolderName.
func (q *Queries) ListScannerCopyTickets(ctx context.Context, sessionID uuid.UUID, allTiers bool, tierIDs []uuid.UUID, names bool, afterID uuid.UUID, limit int32, passID *uuid.UUID) ([]ScannerCopyTicketRow, error) {
	if tierIDs == nil {
		tierIDs = []uuid.UUID{}
	}
	args := []any{sessionID, allTiers, tierIDs, names, afterID, limit}
	if passID != nil {
		args = append(args, *passID)
	}
	return q.scannerCopyTickets(ctx, sectorCopySQL(listScannerCopyTickets, "$7", passID != nil), args...)
}

// GetScannerCopyTickets reads the tickets ids that are of the date and in
// the scope, by id; an id that is not is left out.
func (q *Queries) GetScannerCopyTickets(ctx context.Context, sessionID uuid.UUID, allTiers bool, tierIDs []uuid.UUID, names bool, ids []uuid.UUID, passID *uuid.UUID) ([]ScannerCopyTicketRow, error) {
	if tierIDs == nil {
		tierIDs = []uuid.UUID{}
	}
	if ids == nil {
		ids = []uuid.UUID{}
	}
	args := []any{sessionID, allTiers, tierIDs, names, ids}
	if passID != nil {
		args = append(args, *passID)
	}
	return q.scannerCopyTickets(ctx, sectorCopySQL(getScannerCopyTickets, "$6", passID != nil), args...)
}

// ScannerCopyCodeRow is one code of a ticket. Source is barcode, qr or
// human.
type ScannerCopyCodeRow struct {
	TicketID uuid.UUID `json:"ticket_id"`
	Code     string    `json:"code"`
	Source   string    `json:"source"`
	Revoked  bool      `json:"revoked"`
}

const listScannerCopyCodes = `-- name: ListScannerCopyCodes :many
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
ORDER  BY c.ticket_id, c.ord, c.at, c.id
`

// ListScannerCopyCodes lists the stored codes of the tickets: every barcode
// (any authority), then the static QR payload, then the human code, each
// group by creation.
func (q *Queries) ListScannerCopyCodes(ctx context.Context, ticketIDs []uuid.UUID) ([]ScannerCopyCodeRow, error) {
	if ticketIDs == nil {
		ticketIDs = []uuid.UUID{}
	}
	rows, err := q.db.Query(ctx, listScannerCopyCodes, ticketIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScannerCopyCodeRow
	for rows.Next() {
		var r ScannerCopyCodeRow
		if err := rows.Scan(&r.TicketID, &r.Code, &r.Source, &r.Revoked); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ScannerCopyScanEventRow is the first admitted scan event of a ticket.
type ScannerCopyScanEventRow struct {
	TicketID  uuid.UUID `json:"ticket_id"`
	ScannedAt time.Time `json:"scanned_at"`
	Gate      string    `json:"gate"`
}

const listScannerCopyFirstScanEvents = `-- name: ListScannerCopyFirstScanEvents :many
SELECT DISTINCT ON (se.ticket_id) se.ticket_id, se.scanned_at, COALESCE(NULLIF(btrim(se.gate), ''), se.scanner_label)
FROM   scan_events se
WHERE  se.ticket_id = ANY($1::uuid[])
  AND  se.result = 'admitted'
  AND  se.org_id = $2
ORDER  BY se.ticket_id, se.scanned_at, se.id
`

// ListScannerCopyFirstScanEvents reads, per ticket, the earliest admitted
// scan event recorded for orgID (the old scanner and MACS).
func (q *Queries) ListScannerCopyFirstScanEvents(ctx context.Context, ticketIDs []uuid.UUID, orgID uuid.UUID) ([]ScannerCopyScanEventRow, error) {
	if ticketIDs == nil {
		ticketIDs = []uuid.UUID{}
	}
	rows, err := q.db.Query(ctx, listScannerCopyFirstScanEvents, ticketIDs, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScannerCopyScanEventRow
	for rows.Next() {
		var r ScannerCopyScanEventRow
		if err := rows.Scan(&r.TicketID, &r.ScannedAt, &r.Gate); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ScannerCopyCategoryRow is one category of the date.
type ScannerCopyCategoryRow struct {
	TierID uuid.UUID `json:"tier_id"`
	Name   string    `json:"name"`
}

const listScannerCopyCategories = `-- name: ListScannerCopyCategories :many
SELECT tt.id, tt.name
FROM   ticket_tiers tt
WHERE  tt.session_id = $1 AND tt.admits
  AND  ($2::boolean OR tt.id = ANY($3::uuid[]))
ORDER  BY tt.name, tt.id
`

// ListScannerCopyCategories lists the categories of the date (all with
// allTiers, else only tierIDs), by name then id.
func (q *Queries) ListScannerCopyCategories(ctx context.Context, sessionID uuid.UUID, allTiers bool, tierIDs []uuid.UUID) ([]ScannerCopyCategoryRow, error) {
	if tierIDs == nil {
		tierIDs = []uuid.UUID{}
	}
	rows, err := q.db.Query(ctx, listScannerCopyCategories, sessionID, allTiers, tierIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScannerCopyCategoryRow
	for rows.Next() {
		var r ScannerCopyCategoryRow
		if err := rows.Scan(&r.TierID, &r.Name); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const listScannerCopySamples = `-- name: ListScannerCopySamples :many
SELECT b.external_ref
FROM   session_sample_barcodes ssb
JOIN   barcodes b            ON b.id = ssb.barcode_id
JOIN   barcode_authorities a ON a.id = b.authority_id AND a.type = 'sample'
WHERE  ssb.session_id = $1
ORDER  BY b.external_ref
`

// ListScannerCopySamples lists the sample codes of the date; never nil.
func (q *Queries) ListScannerCopySamples(ctx context.Context, sessionID uuid.UUID) ([]string, error) {
	rows, err := q.db.Query(ctx, listScannerCopySamples, sessionID)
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
