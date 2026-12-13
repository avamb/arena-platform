package scannerapp

// fold.go — the state of one ticket is folded from its app records in time
// order (spec 69 section 5.7, MA-14). The fold is a pure function; the scan
// path runs it under the ticket lock after every write and projects the
// result into tickets.used_at.

import (
	"bytes"
	"sort"
	"time"

	"github.com/google/uuid"
)

// FoldRecord is one app record of a ticket as the fold reads it. Records
// that an admitted undo names are left out by the caller.
type FoldRecord struct {
	ID uuid.UUID
	// At is effective_at, the time the record is ordered by.
	At time.Time
	// Entry: the record is a fact of entry (counts_as_entry).
	Entry bool
	// Exit: the record is an admitted exit.
	Exit bool
}

// FoldState is the state of a ticket after its records.
type FoldState struct {
	// Inside: the person is inside after the last record. Without the exit
	// mode there are no exit records, so Inside means "entered once".
	Inside bool
	// FirstAt is the first entry of the ticket at all: the legacy entry
	// (FirstLegacy, FirstID uuid.Nil) or an app record. Nil: never entered.
	FirstAt     *time.Time
	FirstID     uuid.UUID
	FirstLegacy bool
	// AppFirstID and AppFirstAt are the earliest app entry that is not a
	// conflict (uuid.Nil and nil when there is none).
	AppFirstID uuid.UUID
	AppFirstAt *time.Time
	// Conflicts are the app entries made while the person was already
	// inside: a double pass.
	Conflicts map[uuid.UUID]bool
}

// ConflictIDs returns the conflicting records in a stable order.
func (s FoldState) ConflictIDs() []uuid.UUID {
	out := make([]uuid.UUID, 0, len(s.Conflicts))
	for id := range s.Conflicts {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i][:], out[j][:]) < 0 })
	return out
}

// Fold folds the records of one ticket. legacyEntryAt is the entry recorded
// outside the app (the old scanner, MACS, an imported used_at); it is a
// virtual entry at that time that no undo can take back, and it goes before
// an app record of the same time. The records are sorted by (At, ID) here,
// whatever their order in recs.
//
// An entry when the person is not inside makes them inside and, the first
// time, is the first entry; an entry when they are inside is a conflict. An
// exit makes them not inside.
func Fold(recs []FoldRecord, legacyEntryAt *time.Time) FoldState {
	sorted := append([]FoldRecord(nil), recs...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].At.Equal(sorted[j].At) {
			return sorted[i].At.Before(sorted[j].At)
		}
		return bytes.Compare(sorted[i].ID[:], sorted[j].ID[:]) < 0
	})
	st := FoldState{Conflicts: map[uuid.UUID]bool{}}
	legacyDone := legacyEntryAt == nil
	enterLegacy := func() {
		legacyDone = true
		if st.Inside {
			return
		}
		st.Inside = true
		if st.FirstAt == nil {
			at := *legacyEntryAt
			st.FirstAt, st.FirstLegacy = &at, true
		}
	}
	for _, r := range sorted {
		if !legacyDone && !legacyEntryAt.After(r.At) {
			enterLegacy()
		}
		switch {
		case r.Entry:
			if st.Inside {
				st.Conflicts[r.ID] = true
				continue
			}
			st.Inside = true
			at := r.At
			if st.FirstAt == nil {
				st.FirstAt, st.FirstID = &at, r.ID
			}
			if st.AppFirstAt == nil {
				st.AppFirstAt, st.AppFirstID = &at, r.ID
			}
		case r.Exit:
			st.Inside = false
		}
	}
	if !legacyDone {
		enterLegacy()
	}
	return st
}

// ProjectUsedAt is tickets.used_at for a folded state: the earlier of the
// legacy entry and the first app entry; nil when neither exists.
func ProjectUsedAt(legacyEntryAt *time.Time, st FoldState) *time.Time {
	return earliest(legacyEntryAt, st.AppFirstAt)
}

// earliest returns the earlier non-nil time (a copy), nil when both are nil.
func earliest(a, b *time.Time) *time.Time {
	switch {
	case a == nil && b == nil:
		return nil
	case a == nil:
		v := *b
		return &v
	case b == nil || !b.Before(*a):
		v := *a
		return &v
	default:
		v := *b
		return &v
	}
}
