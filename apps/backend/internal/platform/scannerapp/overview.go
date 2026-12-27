package scannerapp

// overview.go — who checks tickets on the next dates of an organization
// (spec 75 section 4).

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

const (
	// OverviewPast: the overview starts with the dates that began at most
	// this long ago.
	OverviewPast = 6 * time.Hour
	// OverviewLimit is how many dates the overview returns at most.
	OverviewLimit = 50
	// PhoneSeenWithin: a connected phone not seen for longer may be lost or
	// replaced, so the reminders do not rely on it.
	PhoneSeenWithin = 30 * 24 * time.Hour
)

// Overview is the next dates of an organization with their controllers.
type Overview struct {
	Sessions []OverviewSession
	// Standing are the open standing passes, listed once; never nil.
	Standing []Controller
}

// OverviewSession is one date of the overview.
type OverviewSession struct {
	SessionID   uuid.UUID
	EventID     uuid.UUID
	EventName   string
	StartAt     time.Time
	Timezone    *string
	VenueName   *string
	DoorsOpenAt *time.Time
	// TicketsTotal is Counters.TicketsTotal of the date.
	TicketsTotal int64
	// PhonesConnected are the phones that can check tickets on the date: of
	// its Controllers, of the standing passes still open when it starts and
	// the personal phones of the organizers.
	PhonesConnected int64
	// PhonesRecent are the PhonesConnected seen within PhoneSeenWithin (a
	// phone never seen counts from its pairing). For the reminders; the API
	// does not return it.
	PhonesRecent int64
	// Controllers are the open passes of the date, standing ones left out;
	// never nil.
	Controllers []Controller
}

// Controller is an open pass as the overview shows it.
type Controller struct {
	PassID uuid.UUID
	// Name is the name of the controller, else the label of the pass.
	Name       string
	Kind       string // PassKindStandard | PassKindDemo | PassKindStanding
	State      string // PassStateActive
	ValidUntil *time.Time
	// AllTiers is false for a pass limited to some categories or sectors of
	// the date.
	AllTiers bool
	// PhonesConnected are the phones of the pass that are not revoked and
	// whose refresh token has not expired.
	PhonesConnected int64
	MaxDevices      int
	LastSeenAt      *time.Time
	CreatedAt       time.Time
}

// ReadOverview reads the dates of orgID (of one event when eventID is set)
// from now minus OverviewPast on, at most OverviewLimit, by start, with the
// controllers of each. Cancelled, draft, deleted and partner dates are left
// out.
func ReadOverview(ctx context.Context, db gen.DBTX, orgID uuid.UUID, eventID *uuid.UUID, now time.Time) (Overview, error) {
	q := gen.New(db)
	seenSince := now.Add(-PhoneSeenWithin)
	out := Overview{Sessions: []OverviewSession{}, Standing: []Controller{}}
	dates, err := q.ListScannerOverviewSessions(ctx, orgID, eventID, now.Add(-OverviewPast), OverviewLimit)
	if err != nil {
		return Overview{}, fmt.Errorf("scannerapp: read overview dates: %w", err)
	}
	standing, err := q.ListStandingScannerControllers(ctx, orgID, now, seenSince)
	if err != nil {
		return Overview{}, fmt.Errorf("scannerapp: read standing controllers: %w", err)
	}
	for _, r := range standing {
		out.Standing = append(out.Standing, controllerOf(r))
	}
	if len(dates) == 0 {
		return out, nil
	}
	ids := make([]uuid.UUID, 0, len(dates))
	at := make(map[uuid.UUID]int, len(dates))
	for i, d := range dates {
		ids = append(ids, d.SessionID)
		at[d.SessionID] = i
	}
	counters, err := SessionCounters(ctx, db, ids)
	if err != nil {
		return Overview{}, err
	}
	personal, personalRecent, err := q.CountScannerOrganizerPhones(ctx, orgID, now, seenSince)
	if err != nil {
		return Overview{}, fmt.Errorf("scannerapp: count personal phones: %w", err)
	}
	for _, d := range dates {
		s := OverviewSession{
			SessionID: d.SessionID, EventID: d.EventID, EventName: d.EventName, StartAt: d.StartAt,
			Timezone: d.VenueTimezone, VenueName: d.VenueName, DoorsOpenAt: d.DoorsOpenAt,
			TicketsTotal: counters[d.SessionID].TicketsTotal, PhonesConnected: personal, PhonesRecent: personalRecent, Controllers: []Controller{},
		}
		for _, r := range standing {
			// A pass that ends before the date starts does not serve it.
			if r.ValidUntil == nil || r.ValidUntil.After(d.StartAt) {
				s.PhonesConnected += r.Phones
				s.PhonesRecent += r.RecentPhones
			}
		}
		out.Sessions = append(out.Sessions, s)
	}
	rows, err := q.ListScannerControllersOfSessions(ctx, orgID, ids, now, seenSince)
	if err != nil {
		return Overview{}, fmt.Errorf("scannerapp: read controllers: %w", err)
	}
	for _, r := range rows {
		i, ok := at[r.SessionID]
		if !ok {
			continue
		}
		out.Sessions[i].Controllers = append(out.Sessions[i].Controllers, controllerOf(r))
		out.Sessions[i].PhonesConnected += r.Phones
		out.Sessions[i].PhonesRecent += r.RecentPhones
	}
	return out, nil
}

func controllerOf(r gen.ScannerControllerRow) Controller {
	return Controller{
		PassID: r.PassID, Name: r.Name, Kind: r.Kind, State: PassStateActive, ValidUntil: r.ValidUntil,
		AllTiers: r.AllTiers, PhonesConnected: r.Phones, MaxDevices: int(r.MaxDevices),
		LastSeenAt: r.LastSeenAt, CreatedAt: r.CreatedAt,
	}
}
