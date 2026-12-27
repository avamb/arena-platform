package scannerapp

// copy.go — the offline copy of a date and its changes (spec 69 appendix D,
// MA-15), without the HTTP layer.
//
// The copy is a snapshot plus a cursor. CopyPage opens a download on its
// first page: in ONE transaction it reads the journal bound (horizon, see
// migration 0232), counts the tickets, stores the download and writes the
// audit row; the cursor of every page is (horizon, 0). The pages are read by
// ticket id afterwards, each with the CURRENT state: whatever changed during
// the download has a journal row with xid >= horizon and comes again through
// Changes. Changes reads the journal rows of the date after the cursor (of
// ended transactions only) and answers the current records of their tickets;
// a ticket that is no longer in the scope of the device is removed.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/barcodes/ean13"
)

// Limits and terms of the offline copy. Every number is a proposal of MA-15
// (предложение, решает владелец).
const (
	// CopyPageDefault and CopyPageMax: tickets on one page of the copy. A
	// limit outside 1..CopyPageMax is taken as the default (0 or less) or
	// the maximum.
	CopyPageDefault = 1000
	CopyPageMax     = 2000
	// ChangesDefault and ChangesMax: journal rows read by one Changes call.
	ChangesDefault = 500
	ChangesMax     = 1000
	// CopyDownloadsPerWindow downloads (first pages) of one date by one
	// device are allowed per CopyDownloadWindow; the next one is refused
	// with *TooManyDownloadsError.
	CopyDownloadsPerWindow = 10
	CopyDownloadWindow     = time.Hour
	// CopyPageTokenTTL: the later pages of a download older than this are
	// refused ErrCopyStale.
	CopyPageTokenTTL = time.Hour
	// CopyCursorTTL: a cursor older than this is refused ErrCopyStale.
	CopyCursorTTL = 24 * time.Hour
	// CopyLead: a pass device may download the copy of a date from this long
	// before the entrance window: the start of a standard pass window, or for
	// a standing pass the default window of the date (PassWindowBefore).
	CopyLead = 24 * time.Hour
	// CopyValidity: valid_until of a copy is this after the answer, and not
	// later than the end of the pass window.
	CopyValidity = 12 * time.Hour
	// NamesEraseAfterEnd: names_erase_at is the end of the date plus this.
	NamesEraseAfterEnd = 2 * time.Hour
	// CopyJournalRetention and CopyDownloadRetention: PurgeCopyJournal
	// deletes journal rows and downloads older than these.
	CopyJournalRetention  = 7 * 24 * time.Hour
	CopyDownloadRetention = 30 * 24 * time.Hour
	// CopyJournalLagWarn: Changes logs a warning when a committed journal
	// row of the date waits behind the bound for longer than this.
	CopyJournalLagWarn = time.Minute
	// copyPurgeBatch is how many rows one DELETE of the cleanup takes.
	copyPurgeBatch = 5000
)

// States of a ticket in the copy (appendix D.4), by the rule of the scan
// reason (StatusReason).
const (
	CopyStateActive    = "active"
	CopyStateRefunded  = "refunded"
	CopyStateCancelled = "cancelled"
)

// Sources of a code of a ticket in the copy, in the order a phone prefers
// them when one code belongs to two tickets.
const (
	CodeSourceBarcode = "barcode"
	CodeSourceQR      = "qr"
	CodeSourceHuman   = "human"
	CodeSourceNumber  = "number"
)

// AuditActionCopyDownloaded is the audit action of a started download.
const AuditActionCopyDownloaded = "v1.scanner_app.copy_downloaded"

// Copy refusals.
var (
	// ErrInvalidCursor: a page token or a cursor cannot be read, its
	// signature does not verify for this device on this date, the page token
	// is not of a download of this device on this date, or the cursor is
	// issued later than now plus CopyCursorFutureSkew. The phone downloads
	// the copy again.
	ErrInvalidCursor = errors.New("scannerapp: invalid copy cursor")
	// ErrCopyStale: the cursor is older than CopyCursorTTL, the page token
	// or the cursor is of the unsigned format of an earlier version, the
	// download of a page token older than CopyPageTokenTTL, or the scope of
	// the device on
	// the date changed (categories, the right to names). The phone downloads
	// the copy again.
	ErrCopyStale = errors.New("scannerapp: copy is stale")
	// ErrTooManyDownloads: the download limit is reached; errors.As gives
	// *TooManyDownloadsError with the wait.
	ErrTooManyDownloads = errors.New("scannerapp: too many copy downloads")
)

// TooManyDownloadsError is a first page refused by the download limit.
// RetryAfter is a whole number of seconds, at least one. errors.Is(err,
// ErrTooManyDownloads) holds.
type TooManyDownloadsError struct {
	RetryAfter time.Duration
}

func (e *TooManyDownloadsError) Error() string {
	return fmt.Sprintf("scannerapp: too many copy downloads, retry after %s", e.RetryAfter)
}

// Is makes errors.Is(err, ErrTooManyDownloads) true.
func (e *TooManyDownloadsError) Is(target error) bool { return target == ErrTooManyDownloads }

// CopySession is the date as the copy describes it.
type CopySession struct {
	StartAt     time.Time
	EndAt       time.Time
	DoorsOpenAt *time.Time
	Status      string
	ExitEnabled bool
}

// CopyCategory is a category of the date in the copy.
type CopyCategory struct {
	TierID uuid.UUID
	Name   string
}

// CopyCode is one code of a ticket.
type CopyCode struct {
	Code    string
	Source  string // CodeSourceBarcode | CodeSourceQR | CodeSourceHuman | CodeSourceNumber
	Revoked bool
}

// CopyTicket is the record of a ticket in the copy (appendix D.4).
// HolderName is nil when names are not included; the e-mail and the phone
// of a guest are never in it.
type CopyTicket struct {
	TicketID    uuid.UUID
	Number      string
	OrderNumber *string
	TierID      *uuid.UUID
	Seat        *string
	VIP         bool
	// Message is the ticket's message, falling back to its order's message.
	Message    *string
	RefundedAt *time.Time
	State      string // CopyStateActive | CopyStateRefunded | CopyStateCancelled
	EnteredAt  *time.Time
	Inside     bool
	FirstEntry *FirstEntry
	HolderName *string
	Codes      []CopyCode
}

// Copy is one page of the copy (appendix D.3).
type Copy struct {
	ServerTime    time.Time
	SessionID     uuid.UUID
	Cursor        string
	NextPageToken *string
	ValidUntil    time.Time
	NamesEraseAt  time.Time
	NamesIncluded bool
	Session       CopySession
	Categories    []CopyCategory
	// Samples are the sample codes of the date on the first page; empty on
	// the others.
	Samples []string
	Tickets []CopyTicket
}

// ChangeSet is one answer of Changes (appendix D.5).
type ChangeSet struct {
	ServerTime       time.Time
	SessionID        uuid.UUID
	Cursor           string
	HasMore          bool
	ValidUntil       time.Time
	NamesEraseAt     time.Time
	NamesIncluded    bool
	Session          CopySession
	Categories       []CopyCategory
	Tickets          []CopyTicket
	RemovedTicketIDs []uuid.UUID
	// Samples is nil when the sample codes did not change, else the full
	// new list (maybe empty).
	Samples []string
}

// copyScope is what a device sees of one date: one function for the copy
// and the changes.
type copyScope struct {
	sess         gen.ScannerAppSessionRow
	passID       *uuid.UUID
	sectorPassID *uuid.UUID
	allTiers     bool
	// tierIDs are the categories of a pass that does not take every one;
	// empty otherwise, never nil.
	tierIDs []uuid.UUID
	// namesAllowed is the right to names: an organizer device always, a
	// pass with show_guest_names.
	namesAllowed bool
	// passUntil is the end of the pass window (nil for a demo pass, a
	// standing pass without an end and an organizer device). passFrom is the
	// start of the entrance window on the date (CopyLead); nil: no limit.
	passFrom    *time.Time
	passUntil   *time.Time
	fingerprint string
}

// loadDownloadScope applies the preparation window only to downloads.
func loadDownloadScope(ctx context.Context, db gen.DBTX, d Device, sessionID uuid.UUID, now time.Time) (copyScope, error) {
	sc, err := loadCopyScope(ctx, db, d, sessionID, now)
	if err == nil && sc.passFrom != nil && now.Before(sc.passFrom.Add(-CopyLead)) {
		return copyScope{}, ErrSessionNotFound
	}
	return sc, err
}

func loadCopyScope(ctx context.Context, db gen.DBTX, d Device, sessionID uuid.UUID, now time.Time) (copyScope, error) {
	q := gen.New(db)
	pass := devicePass(d)
	if d.Kind == KindPass && pass == nil {
		return copyScope{}, ErrSessionNotFound
	}
	r, err := q.GetScannerAppSession(ctx, d.OrgID, pass, now.Add(-OrganizerSessionsPast), sessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return copyScope{}, ErrSessionNotFound
	}
	if err != nil {
		return copyScope{}, fmt.Errorf("scannerapp: read session: %w", err)
	}
	sc := copyScope{sess: r, allTiers: true, tierIDs: []uuid.UUID{}, namesAllowed: true}
	var sectorVersion, currentVersion *uuid.UUID
	var sectorKeys []string
	if pass != nil {
		p, err := q.GetScannerCopyPass(ctx, *pass, d.OrgID, sessionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return copyScope{}, ErrSessionNotFound
		}
		if err != nil {
			return copyScope{}, fmt.Errorf("scannerapp: read pass scope: %w", err)
		}
		sc.passID = pass
		sectorVersion, currentVersion, sectorKeys = p.PlanVersionID, p.CurrentPlanVersionID, p.SectorKeys
		sc.allTiers = p.AllTiers
		if !p.AllTiers {
			sc.tierIDs = p.TierIDs
		}
		sc.namesAllowed = p.ShowGuestNames
		switch p.Kind {
		case PassKindStandard:
			sc.passUntil = p.ValidUntil
			sc.passFrom = p.ValidFrom
		case PassKindStanding:
			sc.passUntil = p.ValidUntil
			sc.passFrom = standingFrom(r.StartAt, r.DoorsOpenAt, p.ValidFrom)
		}
	}
	if r.ScannerPrivacy {
		sc.namesAllowed = false
	}
	sc.fingerprint = scopeFingerprint(d.Kind, sc.passID, sessionID, sc.allTiers, sc.tierIDs, sc.namesAllowed)
	if r.ScannerPrivacy {
		sc.fingerprint = scopeFingerprint("private-"+d.Kind, sc.passID, sessionID, sc.allTiers, sc.tierIDs, false)
	}
	if sectorVersion != nil {
		sc.sectorPassID = sc.passID
		sc.fingerprint = sectorScopeFingerprint(sc.fingerprint, sectorVersion, currentVersion, sectorKeys)
	}
	return sc, nil
}

// standingFrom is the start of the entrance window of a standing pass on one
// date: the default window of the date (doors, else the start, minus
// PassWindowBefore), and never before the pass itself starts.
func standingFrom(startAt time.Time, doorsOpenAt, validFrom *time.Time) *time.Time {
	from := startAt
	if doorsOpenAt != nil {
		from = *doorsOpenAt
	}
	from = from.Add(-PassWindowBefore)
	if validFrom != nil && validFrom.After(from) {
		from = *validFrom
	}
	return &from
}

// validUntil is the end of the life of a copy answered at now.
func (s copyScope) validUntil(now time.Time) time.Time {
	return CopyValidUntil(now, s.passUntil)
}

func (s copyScope) namesEraseAt() time.Time { return s.sess.EndAt.Add(NamesEraseAfterEnd).UTC() }

// namesIncluded: the right to names and before names_erase_at.
func (s copyScope) namesIncluded(now time.Time) bool {
	return s.namesAllowed && now.Before(s.namesEraseAt())
}

func (s copyScope) session() CopySession {
	opens := s.sess.DoorsOpenAt
	if opens == nil {
		t := s.sess.StartAt.Add(-time.Hour)
		opens = &t
	}
	return CopySession{
		StartAt: s.sess.StartAt.UTC(), EndAt: s.sess.EndAt.UTC(), DoorsOpenAt: utcPtr(opens),
		Status: s.sess.Status, ExitEnabled: s.sess.ScanExitEnabled,
	}
}

// CopyValidUntil is valid_until of a copy answered at now: now +
// CopyValidity, and not later than passUntil (the end of the pass window; nil
// for a demo pass, a standing pass without an end and an organizer device).
func CopyValidUntil(now time.Time, passUntil *time.Time) time.Time {
	v := now.Add(CopyValidity).UTC()
	if passUntil != nil && passUntil.Before(v) {
		return passUntil.UTC()
	}
	return v
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

// clampLimit takes a limit of a request: 0 or less is def, more than most is
// most.
func clampLimit(limit, def, most int) int {
	switch {
	case limit <= 0:
		return def
	case limit > most:
		return most
	default:
		return limit
	}
}

// downloadRetryAfter is the wait of a refused download: until the download
// that filled the window (started at started) leaves it, in whole seconds,
// at least one.
func downloadRetryAfter(started, now time.Time) time.Duration {
	wait := started.Add(CopyDownloadWindow).Sub(now)
	secs := (wait + time.Second - 1) / time.Second
	if secs < 1 {
		secs = 1
	}
	return secs * time.Second
}

// CopyPage answers one page of the copy of the date for device d. Without
// pageToken it opens a download (the limit, then the download row and its
// audit row in one transaction of db); with it, it continues that download.
// limit is the number of tickets on the page (see CopyPageDefault). now is
// the server clock. key signs the page tokens and the cursor (see
// CursorKey); it must not be empty. Refusals: ErrSessionNotFound,
// ErrInvalidCursor, ErrCopyStale, *TooManyDownloadsError.
func CopyPage(ctx context.Context, db TxDB, key []byte, d Device, sessionID uuid.UUID, pageToken string, limit int, now time.Time, sinks ScanSinks) (Copy, error) {
	if len(key) == 0 {
		return Copy{}, errNoCursorKey
	}
	if pageToken != "" {
		if _, err := decodePageToken(cursorBinding{key: key, deviceID: d.ID, sessionID: sessionID}, pageToken); err != nil {
			return Copy{}, err
		}
	}
	first := pageToken == ""
	if first {
		if len(key) == 0 {
			return Copy{}, errNoCursorKey
		}
		now = now.UTC().Truncate(time.Microsecond)
		sc, err := loadDownloadScope(ctx, db, d, sessionID, now)
		if err != nil {
			return Copy{}, err
		}
		_, downloadID, err := openDownload(ctx, db, d, sc, sessionID, sc.namesIncluded(now), now, sinks)
		if err != nil {
			return Copy{}, err
		}
		pageToken = encodePageToken(cursorBinding{key: key, deviceID: d.ID, sessionID: sessionID}, pagePos{DownloadID: downloadID})
	}
	var out Copy
	err := inTx(ctx, db, func(tx pgx.Tx) error {
		if _, nested := db.(pgx.Tx); nested {
			if err := lockCopyScope(ctx, tx, d, sessionID); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY`); err != nil {
			return err
		}
		var err error
		out, err = copyPage(ctx, tx, key, d, sessionID, pageToken, limit, now)
		if err == nil && first {
			out.Samples, err = gen.New(tx).ListScannerCopySamples(ctx, sessionID)
		}
		return err
	})
	return out, err
}

// Hold the pass and session stable for all queries in a response. Pass PATCH
// locks the pass first; a seating rebind locks the session. SHARE remains
// compatible with the KEY SHARE locks used by ticket and scan foreign keys.
func lockCopyScope(ctx context.Context, tx pgx.Tx, d Device, sessionID uuid.UUID) error {
	if pass := devicePass(d); pass != nil {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM scanner_passes WHERE id=$1 AND org_id=$2 FOR SHARE`, *pass, d.OrgID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id=$1 FOR SHARE`, sessionID); err != nil {
			return err
		}
	}
	return nil
}

func copyPage(ctx context.Context, db TxDB, key []byte, d Device, sessionID uuid.UUID, pageToken string, limit int, now time.Time) (Copy, error) {
	if len(key) == 0 {
		return Copy{}, errNoCursorKey
	}
	bind := cursorBinding{key: key, deviceID: d.ID, sessionID: sessionID}
	now = now.UTC().Truncate(time.Microsecond)
	limit = clampLimit(limit, CopyPageDefault, CopyPageMax)
	var tok pagePos
	if pageToken != "" {
		var err error
		if tok, err = decodePageToken(bind, pageToken); err != nil {
			return Copy{}, err
		}
	}
	sc, err := loadDownloadScope(ctx, db, d, sessionID, now)
	if err != nil {
		return Copy{}, err
	}
	q := gen.New(db)
	names := sc.namesIncluded(now)
	var cur changeCursor
	{
		dl, err := q.GetScannerCopyDownload(ctx, tok.DownloadID, d.ID, sessionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return Copy{}, ErrInvalidCursor
		}
		if err != nil {
			return Copy{}, fmt.Errorf("scannerapp: read copy download: %w", err)
		}
		if dl.StartedAt.Before(now.Add(-CopyPageTokenTTL)) || dl.Scope != sc.fingerprint {
			return Copy{}, ErrCopyStale
		}
		if err := checkXidKnown(ctx, q, dl.Horizon); err != nil {
			return Copy{}, err
		}
		cur = changeCursor{Xid: dl.Horizon, Issued: dl.StartedAt, Scope: dl.Scope}
	}

	rows, err := q.ListScannerCopyTickets(ctx, sessionID, sc.allTiers, sc.tierIDs, names, tok.LastTicketID, int32(limit+1), sc.sectorPassID) //nolint:gosec // limit is clamped to CopyPageMax
	if err != nil {
		return Copy{}, fmt.Errorf("scannerapp: read copy tickets: %w", err)
	}
	out := Copy{
		ServerTime: now, SessionID: sessionID, Cursor: encodeCursor(bind, cur),
		ValidUntil: sc.validUntil(now), NamesEraseAt: sc.namesEraseAt(), NamesIncluded: names,
		Session: sc.session(), Samples: []string{},
	}
	if len(rows) > limit {
		rows = rows[:limit]
		next := encodePageToken(bind, pagePos{DownloadID: tok.DownloadID, LastTicketID: rows[len(rows)-1].TicketID})
		out.NextPageToken = &next
	}
	if out.Tickets, err = loadCopyTickets(ctx, q, d.OrgID, sc, rows); err != nil {
		return Copy{}, err
	}
	if out.Categories, err = copyCategories(ctx, q, sessionID, sc); err != nil {
		return Copy{}, err
	}
	return out, nil
}

// openDownload checks the download limit and stores a new download with its
// audit row; it returns the cursor of the download and its id.
func openDownload(ctx context.Context, db TxDB, d Device, sc copyScope, sessionID uuid.UUID, names bool, now time.Time, sinks ScanSinks) (changeCursor, uuid.UUID, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return changeCursor{}, uuid.Nil, fmt.Errorf("scannerapp: new download id: %w", err)
	}
	var cur changeCursor
	err = inTx(ctx, db, func(tx pgx.Tx) error {
		q := gen.New(tx)
		// The limit is checked under a lock of the device and the date, so
		// parallel first pages cannot all pass it.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, d.ID.String()+":"+sessionID.String()); err != nil {
			return fmt.Errorf("scannerapp: lock copy downloads: %w", err)
		}
		started, err := q.ScannerCopyDownloadLimitHit(ctx, d.ID, sessionID, now.Add(-CopyDownloadWindow), CopyDownloadsPerWindow-1)
		switch {
		case err == nil:
			return &TooManyDownloadsError{RetryAfter: downloadRetryAfter(started, now)}
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("scannerapp: read copy downloads: %w", err)
		}
		// The bound before this transaction writes anything.
		h, err := q.ScannerCopyHorizon(ctx)
		if err != nil {
			return fmt.Errorf("scannerapp: read journal bound: %w", err)
		}
		n, err := q.CountScannerCopyTickets(ctx, sessionID, sc.allTiers, sc.tierIDs, sc.sectorPassID)
		if err != nil {
			return fmt.Errorf("scannerapp: count copy tickets: %w", err)
		}
		if err := q.InsertScannerCopyDownload(ctx, gen.InsertScannerCopyDownloadParams{
			ID: id, OrgID: d.OrgID, DeviceID: d.ID, SessionID: sessionID, Horizon: h, Scope: sc.fingerprint,
			Names: names, TicketsTotal: int32(min(n, math.MaxInt32)), StartedAt: now, //nolint:gosec // capped at MaxInt32
		}); err != nil {
			return fmt.Errorf("scannerapp: store copy download: %w", err)
		}
		cur = changeCursor{Xid: h, Issued: now, Scope: sc.fingerprint}
		if sinks.Audit == nil {
			return nil
		}
		var passID any
		if sc.passID != nil {
			passID = sc.passID.String()
		}
		if err := sinks.Audit.WriteTx(ctx, tx, audit.Event{
			OccurredAt:   now,
			ActorType:    auditActorDevice,
			ActorID:      d.ID.String(),
			Action:       AuditActionCopyDownloaded,
			ResourceType: "session",
			ResourceID:   sessionID.String(),
			RequestID:    sinks.RequestID,
			TraceID:      sinks.TraceID,
			IP:           sinks.IP,
			Metadata: map[string]any{
				"org_id":         d.OrgID.String(),
				"download_id":    id.String(),
				"tickets_total":  n,
				"names_included": names,
				"pass_id":        passID,
			},
		}); err != nil {
			return fmt.Errorf("scannerapp: audit: %w", err)
		}
		return nil
	})
	if err != nil {
		return changeCursor{}, uuid.Nil, err
	}
	return cur, id, nil
}

// Changes answers the changes of the date for device d after the cursor
// after: the current records of the tickets whose journal rows follow it
// (at most limit rows, see ChangesDefault), the tickets no longer in the
// copy of d, the sample codes when they changed, and the new cursor. now is
// the server clock; logger gets the warning of a journal held back (nil:
// slog.Default()); key verifies and signs the cursor (see CursorKey) and
// must not be empty. Refusals: ErrInvalidCursor, ErrSessionNotFound,
// ErrCopyStale.
func Changes(ctx context.Context, db TxDB, key []byte, d Device, sessionID uuid.UUID, after string, limit int, now time.Time, logger *slog.Logger) (ChangeSet, error) {
	if len(key) == 0 {
		return ChangeSet{}, errNoCursorKey
	}
	if after == "" {
		return ChangeSet{}, ErrInvalidCursor
	}
	var out ChangeSet
	err := inTx(ctx, db, func(tx pgx.Tx) error {
		if _, nested := db.(pgx.Tx); nested {
			if err := lockCopyScope(ctx, tx, d, sessionID); err != nil {
				return err
			}
		} else if _, err := tx.Exec(ctx, `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY`); err != nil {
			return err
		}
		var err error
		out, err = changes(ctx, tx, key, d, sessionID, after, limit, now, logger)
		return err
	})
	return out, err
}

func changes(ctx context.Context, db TxDB, key []byte, d Device, sessionID uuid.UUID, after string, limit int, now time.Time, logger *slog.Logger) (ChangeSet, error) {
	if len(key) == 0 {
		return ChangeSet{}, errNoCursorKey
	}
	bind := cursorBinding{key: key, deviceID: d.ID, sessionID: sessionID}
	now = now.UTC().Truncate(time.Microsecond)
	if logger == nil {
		logger = slog.Default()
	}
	limit = clampLimit(limit, ChangesDefault, ChangesMax)
	if after == "" {
		return ChangeSet{}, ErrInvalidCursor
	}
	// A date the device does not see is ErrSessionNotFound whatever the
	// cursor is.
	sc, err := loadDownloadScope(ctx, db, d, sessionID, now)
	if err != nil {
		return ChangeSet{}, err
	}
	cur, err := readCursor(bind, after, now)
	if err != nil {
		return ChangeSet{}, err
	}
	if cur.Issued.Before(now.Add(-CopyCursorTTL)) || cur.Scope != sc.fingerprint {
		return ChangeSet{}, ErrCopyStale
	}
	q := gen.New(db)
	if err := checkXidKnown(ctx, q, cur.Xid); err != nil {
		return ChangeSet{}, err
	}
	rows, err := q.ListScannerCopyJournal(ctx, sessionID, cur.Xid, cur.ID, int32(limit+1)) //nolint:gosec // limit is clamped to ChangesMax
	if err != nil {
		return ChangeSet{}, fmt.Errorf("scannerapp: read copy journal: %w", err)
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	ids := make([]uuid.UUID, 0, len(rows))
	seen := make(map[uuid.UUID]bool, len(rows))
	samplesChanged := false
	for _, r := range rows {
		if r.TicketID == nil {
			samplesChanged = true
			continue
		}
		if !seen[*r.TicketID] {
			seen[*r.TicketID] = true
			ids = append(ids, *r.TicketID)
		}
	}
	names := sc.namesIncluded(now)
	out := ChangeSet{
		ServerTime: now, SessionID: sessionID, HasMore: hasMore,
		ValidUntil: sc.validUntil(now), NamesEraseAt: sc.namesEraseAt(), NamesIncluded: names,
		Session: sc.session(), Tickets: []CopyTicket{}, RemovedTicketIDs: []uuid.UUID{},
	}
	if len(ids) > 0 {
		trows, err := q.GetScannerCopyTickets(ctx, sessionID, sc.allTiers, sc.tierIDs, names, ids, sc.sectorPassID)
		if err != nil {
			return ChangeSet{}, fmt.Errorf("scannerapp: read changed tickets: %w", err)
		}
		recs, err := loadCopyTickets(ctx, q, d.OrgID, sc, trows)
		if err != nil {
			return ChangeSet{}, err
		}
		byID := make(map[uuid.UUID]CopyTicket, len(recs))
		for _, r := range recs {
			byID[r.TicketID] = r
		}
		for _, id := range ids {
			if r, ok := byID[id]; ok {
				out.Tickets = append(out.Tickets, r)
			} else {
				out.RemovedTicketIDs = append(out.RemovedTicketIDs, id)
			}
		}
	}
	if samplesChanged {
		if out.Samples, err = q.ListScannerCopySamples(ctx, sessionID); err != nil {
			return ChangeSet{}, fmt.Errorf("scannerapp: read samples: %w", err)
		}
	}
	if out.Categories, err = copyCategories(ctx, q, sessionID, sc); err != nil {
		return ChangeSet{}, err
	}
	next := changeCursor{Xid: cur.Xid, ID: cur.ID, Issued: now, Scope: sc.fingerprint}
	if len(rows) > 0 {
		last := rows[len(rows)-1]
		next.Xid, next.ID = last.Xid, last.ID
	}
	out.Cursor = encodeCursor(bind, next)
	if !hasMore {
		oldest, err := q.ScannerCopyJournalOldestWaiting(ctx, sessionID, next.Xid, next.ID)
		if err != nil {
			return ChangeSet{}, fmt.Errorf("scannerapp: read journal lag: %w", err)
		}
		if oldest != nil && now.Sub(*oldest) > CopyJournalLagWarn && lagWarnings.allow(sessionID, now) {
			logger.Warn("scannerapp: copy journal held back by an open transaction",
				"session_id", sessionID.String(), "lag_seconds", int64(now.Sub(*oldest)/time.Second))
		}
	}
	return out, nil
}

// readCursor decodes and verifies the cursor after of bind and refuses one
// issued later than now plus CopyCursorFutureSkew (ErrInvalidCursor).
func readCursor(bind cursorBinding, after string, now time.Time) (changeCursor, error) {
	cur, err := decodeCursor(bind, after)
	if err != nil {
		return changeCursor{}, err
	}
	if cur.Issued.After(now.Add(CopyCursorFutureSkew)) {
		return changeCursor{}, ErrInvalidCursor
	}
	return cur, nil
}

// checkXidKnown refuses ErrCopyStale for a transaction id the server has not
// reached yet: the database was restored from a dump and its counter started
// again, so the cursor or the download horizon comes from another life.
func checkXidKnown(ctx context.Context, q *gen.Queries, xid int64) error {
	next, err := q.ScannerCopyNextXid(ctx)
	if err != nil {
		return fmt.Errorf("scannerapp: read next xid: %w", err)
	}
	if xid > next {
		return ErrCopyStale
	}
	return nil
}

// lagThrottle lets one warning per key through each interval (in one
// process).
type lagThrottle struct {
	mu       sync.Mutex
	interval time.Duration
	last     map[uuid.UUID]time.Time
}

func newLagThrottle(interval time.Duration) *lagThrottle {
	return &lagThrottle{interval: interval, last: map[uuid.UUID]time.Time{}}
}

// allow reports whether a warning for key at now may be logged, and counts it.
func (l *lagThrottle) allow(key uuid.UUID, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t, ok := l.last[key]; ok && now.Sub(t) < l.interval && !now.Before(t) {
		return false
	}
	if len(l.last) > 1024 {
		for k, t := range l.last {
			if now.Sub(t) >= l.interval {
				delete(l.last, k)
			}
		}
	}
	l.last[key] = now
	return true
}

// lagWarnings throttles the journal-lag warning to once a minute per date.
var lagWarnings = newLagThrottle(time.Minute)

func copyCategories(ctx context.Context, q *gen.Queries, sessionID uuid.UUID, sc copyScope) ([]CopyCategory, error) {
	rows, err := q.ListScannerCopyCategories(ctx, sessionID, sc.allTiers, sc.tierIDs)
	if err != nil {
		return nil, fmt.Errorf("scannerapp: read copy categories: %w", err)
	}
	out := make([]CopyCategory, 0, len(rows))
	for _, r := range rows {
		out = append(out, CopyCategory{TierID: r.TierID, Name: r.Name})
	}
	return out, nil
}

// loadCopyTickets turns ticket rows into copy records, with their codes and
// the gate of an entry recorded outside the app, in the order of rows.
func loadCopyTickets(ctx context.Context, q *gen.Queries, orgID uuid.UUID, sc copyScope, rows []gen.ScannerCopyTicketRow) ([]CopyTicket, error) {
	out := make([]CopyTicket, 0, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.TicketID)
	}
	codeRows, err := q.ListScannerCopyCodes(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("scannerapp: read copy codes: %w", err)
	}
	codes := make(map[uuid.UUID][]gen.ScannerCopyCodeRow, len(rows))
	for _, c := range codeRows {
		codes[c.TicketID] = append(codes[c.TicketID], c)
	}
	evRows, err := q.ListScannerCopyFirstScanEvents(ctx, ids, orgID)
	if err != nil {
		return nil, fmt.Errorf("scannerapp: read first scan events: %w", err)
	}
	events := make(map[uuid.UUID]*gen.ScannerCopyScanEventRow, len(evRows))
	for i := range evRows {
		events[evRows[i].TicketID] = &evRows[i]
	}
	exitMode := sc.sess.ScanExitEnabled
	for _, r := range rows {
		out = append(out, buildCopyTicket(r, codes[r.TicketID], events[r.TicketID], exitMode))
	}
	return out, nil
}

// buildCopyTicket is the record of one ticket (appendix D.4). codes are its
// stored codes in preference order, ev its first admitted scan event (nil
// for none), exitMode the exit mode of the date.
func buildCopyTicket(r gen.ScannerCopyTicketRow, codes []gen.ScannerCopyCodeRow, ev *gen.ScannerCopyScanEventRow, exitMode bool) CopyTicket {
	t := CopyTicket{
		TicketID: r.TicketID, Number: strconv.FormatInt(r.SystemTicketID, 10), TierID: r.TierID,
		Seat: seatLine(r.SeatSector, r.SeatRow, r.SeatNumber), VIP: r.VIP, Message: r.Message, HolderName: r.HolderName,
		RefundedAt: utcPtr(r.RefundedAt), State: copyState(r.Status, r.Refunded), EnteredAt: utcPtr(r.UsedAt),
	}
	if r.OrderSystemID != nil {
		s := strconv.FormatInt(*r.OrderSystemID, 10)
		t.OrderNumber = &s
	}
	if r.UsedAt != nil {
		fe := &FirstEntry{At: r.UsedAt.UTC()}
		if r.FirstEntryAt != nil && r.FirstEntryAt.Equal(*r.UsedAt) {
			fe.Gate, fe.ControllerName = deref(r.FirstGate), deref(r.FirstController)
		} else if ev != nil {
			fe.Gate = ev.Gate
		}
		t.FirstEntry = fe
	}
	t.Inside = r.UsedAt != nil
	if exitMode && r.Inside != nil {
		t.Inside = *r.Inside
	}
	var number int64
	if r.UseNumber {
		number = r.SystemTicketID
	}
	t.Codes = copyCodes(codes, number)
	return t
}

// copyState is the state of a ticket by the rule of the scan reason.
func copyState(status string, refunded bool) string {
	switch StatusReason(TicketFacts{Status: status, Refunded: refunded}) {
	case "":
		return CopyStateActive
	case ScanReasonRefunded:
		return CopyStateRefunded
	default:
		return CopyStateCancelled
	}
}

// copyCodes lists the codes of a ticket: the stored ones in their order,
// or the fallback by ticket number for unassigned tickets (when the number
// fits it, the same rule as legacySystemID); a code already listed is not
// listed again. Never nil.
func copyCodes(stored []gen.ScannerCopyCodeRow, systemTicketID int64) []CopyCode {
	out := make([]CopyCode, 0, len(stored)+1)
	seen := make(map[string]bool, len(stored)+1)
	add := func(code, source string, revoked bool) {
		if code == "" || seen[code] {
			return
		}
		seen[code] = true
		out = append(out, CopyCode{Code: code, Source: source, Revoked: revoked})
	}
	for _, c := range stored {
		add(c.Code, c.Source, c.Revoked)
	}
	if systemTicketID > 0 && len(stored) == 0 {
		code := ean13.PlatformCode(systemTicketID)
		if id, ok := legacySystemID(code); ok && id == systemTicketID {
			add(code, CodeSourceNumber, false)
		}
	}
	return out
}

// PurgeCopyJournal deletes the journal rows older than CopyJournalRetention
// and the downloads older than CopyDownloadRetention, in batches; it
// returns how many rows it deleted. The daily cleanup calls it.
func PurgeCopyJournal(ctx context.Context, db gen.DBTX, now time.Time) (int64, error) {
	q := gen.New(db)
	var total int64
	for _, step := range []struct {
		name string
		run  func() (int64, error)
	}{
		{"journal", func() (int64, error) {
			return q.PurgeScannerCopyJournal(ctx, now.Add(-CopyJournalRetention), copyPurgeBatch)
		}},
		{"downloads", func() (int64, error) {
			return q.PurgeScannerCopyDownloads(ctx, now.Add(-CopyDownloadRetention), copyPurgeBatch)
		}},
	} {
		for {
			n, err := step.run()
			if err != nil {
				return total, fmt.Errorf("scannerapp: purge copy %s: %w", step.name, err)
			}
			total += n
			if n < copyPurgeBatch {
				break
			}
		}
	}
	return total, nil
}
