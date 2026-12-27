package scannerapp

// sessions.go — the dates a device sees and their door counters (spec 69
// appendix B, MA-13).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// SessionListLimit is how many dates the list returns at most; with more,
// the ones nearest to now are kept and has_more is set.
const SessionListLimit = 200

// OrganizerSessionsPast is how long after its end a date stays in the list
// of an organizer device. A pass device sees the dates of its pass whenever
// they are.
const OrganizerSessionsPast = 30 * 24 * time.Hour

// ErrSessionNotFound: the date does not exist, is of another organization,
// is not a date the device sees, or the id is not valid. One answer for all.
var ErrSessionNotFound = errors.New("scannerapp: session not found")

// Counters are the door counters of one date: the active tickets
// (TicketsTotal) and those of them already used (Entered, by
// tickets.used_at, the projection of the app's state). They count the whole
// date, whatever categories the pass takes.
type Counters struct {
	SessionID    uuid.UUID
	TicketsTotal int64
	Entered      int64
}

// AppSession is one date as the app lists it.
type AppSession struct {
	SessionID     uuid.UUID
	EventID       uuid.UUID
	Title         string
	VenueName     *string
	VenueTimezone *string
	StartAt       time.Time
	EndAt         time.Time
	DoorsOpenAt   *time.Time
	Status        string
	ControlOnly   bool
	// ExitEnabled is sessions.scan_exit_enabled: the app may record exits.
	ExitEnabled bool
	Counters    Counters
}

// devicePass is the pass of a pass device, nil for an organizer device.
func devicePass(d Device) *uuid.UUID {
	if d.Kind == KindPass && d.PassID != nil {
		id := *d.PassID
		return &id
	}
	return nil
}

// ListSessions lists the dates d sees, by start then id: for an organizer
// device the scheduled, completed and cancelled dates of its organization
// that ended at most OrganizerSessionsPast ago and every later one; for a
// pass device the dates of its pass (a standing pass: every date an organizer
// device sees). Partner dates (sales_mode external) and
// drafts are never listed. With more than SessionListLimit dates the ones
// nearest to now are returned and hasMore is true.
func ListSessions(ctx context.Context, db gen.DBTX, d Device, now time.Time) ([]AppSession, bool, error) {
	rows, hasMore, err := listSessionRows(ctx, db, d.OrgID, devicePass(d), now)
	if err != nil {
		return nil, false, err
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.SessionID)
	}
	counters, err := SessionCounters(ctx, db, ids)
	if err != nil {
		return nil, false, err
	}
	out := make([]AppSession, 0, len(rows))
	for _, r := range rows {
		out = append(out, appSession(r, counters[r.SessionID]))
	}
	return out, hasMore, nil
}

// listSessionRows is the list of ListSessions without its counters: the dates
// of a device of orgID (passID nil: an organizer device) in date order.
func listSessionRows(ctx context.Context, db gen.DBTX, orgID uuid.UUID, passID *uuid.UUID, now time.Time) ([]gen.ScannerAppSessionRow, bool, error) {
	rows, err := gen.New(db).ListScannerAppSessions(ctx, orgID, passID, now.Add(-OrganizerSessionsPast), now, SessionListLimit+1)
	if err != nil {
		return nil, false, fmt.Errorf("scannerapp: list sessions: %w", err)
	}
	hasMore := len(rows) > SessionListLimit
	if hasMore {
		rows = rows[:SessionListLimit]
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].StartAt.Equal(rows[j].StartAt) {
			return rows[i].StartAt.Before(rows[j].StartAt)
		}
		return bytes.Compare(rows[i].SessionID[:], rows[j].SessionID[:]) < 0
	})
	return rows, hasMore, nil
}

// GetSession reads one date d sees (the filter of ListSessions); anything
// else is ErrSessionNotFound.
func GetSession(ctx context.Context, db gen.DBTX, d Device, sessionID uuid.UUID, now time.Time) (AppSession, error) {
	r, err := gen.New(db).GetScannerAppSession(ctx, d.OrgID, devicePass(d), now.Add(-OrganizerSessionsPast), sessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return AppSession{}, ErrSessionNotFound
	}
	if err != nil {
		return AppSession{}, fmt.Errorf("scannerapp: read session: %w", err)
	}
	counters, err := SessionCounters(ctx, db, []uuid.UUID{sessionID})
	if err != nil {
		return AppSession{}, err
	}
	return appSession(r, counters[sessionID]), nil
}

func appSession(r gen.ScannerAppSessionRow, c Counters) AppSession {
	c.SessionID = r.SessionID
	return AppSession{
		SessionID: r.SessionID, EventID: r.EventID, Title: r.Title,
		VenueName: r.VenueName, VenueTimezone: r.VenueTimezone,
		StartAt: r.StartAt, EndAt: r.EndAt, DoorsOpenAt: r.DoorsOpenAt, Status: r.Status,
		ControlOnly: controlOnly(r.SalesMode), ExitEnabled: r.ScanExitEnabled,
		Counters: c,
	}
}

// SessionCounters counts the door counters of the dates, one entry per id
// (zero counts for a date without tickets).
func SessionCounters(ctx context.Context, db gen.DBTX, sessionIDs []uuid.UUID) (map[uuid.UUID]Counters, error) {
	out := make(map[uuid.UUID]Counters, len(sessionIDs))
	if len(sessionIDs) == 0 {
		return out, nil
	}
	rows, err := gen.New(db).ScannerSessionCounters(ctx, sessionIDs)
	if err != nil {
		return nil, fmt.Errorf("scannerapp: count tickets: %w", err)
	}
	for _, r := range rows {
		out[r.SessionID] = Counters{SessionID: r.SessionID, TicketsTotal: r.TicketsTotal, Entered: r.Entered}
	}
	return out, nil
}
