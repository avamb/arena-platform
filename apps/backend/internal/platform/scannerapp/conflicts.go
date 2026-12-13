package scannerapp

// conflicts.go — the list of double entries of a date (spec 69 section 5.4
// and 5.7, MA-18). An entry is a conflict when it is not the first entry of
// its ticket by time; the flag is kept by the scan path
// (SetScannerScanConflicts) and re-computed on every write of the ticket, so
// a late earlier entry turns the stored one into the conflict. Only a device
// of the organizer reads the list.

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// ConflictListLimit is how many conflicts one answer carries at most.
const ConflictListLimit = 200

// ConflictEntry is one entry of a ticket in a conflict.
type ConflictEntry struct {
	At             time.Time
	Gate           string
	ControllerName string
	DeviceID       *uuid.UUID
	DeviceLabel    *string
	// Source is arena_app for an entry of this app, else the source of the
	// scan event (arena_scanner, macs).
	Source      string
	Offline     bool
	TimeSuspect bool
}

// Conflict is a ticket that got in twice: the first entry and the later one.
type Conflict struct {
	ScanRecordID uuid.UUID
	TicketID     uuid.UUID
	TicketNumber int64
	HolderName   *string
	First        ConflictEntry
	Second       ConflictEntry
}

// ListConflicts lists the conflicts of a date of the device's organization,
// by the time of the later entry. The caller has checked that d is an
// organizer device and that the date is one it sees.
func ListConflicts(ctx context.Context, db gen.DBTX, d Device, sessionID uuid.UUID) ([]Conflict, bool, error) {
	rows, err := gen.New(db).ListScannerConflicts(ctx, d.OrgID, sessionID, ConflictListLimit+1)
	if err != nil {
		return nil, false, fmt.Errorf("scannerapp: list conflicts: %w", err)
	}
	hasMore := len(rows) > ConflictListLimit
	if hasMore {
		rows = rows[:ConflictListLimit]
	}
	out := make([]Conflict, 0, len(rows))
	for _, r := range rows {
		devID := r.DeviceID
		c := Conflict{
			ScanRecordID: r.ID, TicketID: r.TicketID, TicketNumber: r.TicketNumber, HolderName: r.HolderName,
			Second: ConflictEntry{
				At: r.At, Gate: r.Gate, ControllerName: r.ControllerName, DeviceID: &devID, DeviceLabel: r.DeviceLabel,
				Source: ScanSource, Offline: r.Offline, TimeSuspect: r.TimeSuspect,
			},
		}
		// The entry outside the app: the earlier of the stored legacy time
		// and the first admitted scan event, as the scan decision takes it.
		var legacyAt *time.Time
		fromEvent := r.LegacySeAt != nil && (r.LegacyAt == nil || !r.LegacyAt.Before(*r.LegacySeAt))
		switch {
		case fromEvent:
			legacyAt = r.LegacySeAt
		case r.LegacyAt != nil:
			legacyAt = r.LegacyAt
		}
		switch {
		case legacyAt != nil && (r.FirstAt == nil || !r.FirstAt.Before(*legacyAt)):
			c.First = ConflictEntry{At: *legacyAt, Source: "legacy"}
			if fromEvent {
				c.First.Gate, c.First.ControllerName, c.First.Source = deref(r.LegacyGate), deref(r.LegacyLabel), deref(r.LegacySource)
			}
		case r.FirstAt != nil:
			c.First = ConflictEntry{
				At: *r.FirstAt, Gate: deref(r.FirstGate), ControllerName: deref(r.FirstCtl),
				DeviceID: r.FirstDeviceID, DeviceLabel: r.FirstDevLabel, Source: ScanSource,
			}
			if r.FirstOffline != nil {
				c.First.Offline = *r.FirstOffline
			}
			if r.FirstSuspect != nil {
				c.First.TimeSuspect = *r.FirstSuspect
			}
		}
		out = append(out, c)
	}
	return out, hasMore, nil
}
