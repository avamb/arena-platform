package scannerapp

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

var foldT0 = time.Date(2026, 11, 29, 19, 0, 0, 0, time.UTC)

func foldAt(min int) time.Time { return foldT0.Add(time.Duration(min) * time.Minute) }

func foldAtP(min int) *time.Time { v := foldAt(min); return &v }

// foldID makes a readable fixed id: foldID(1) < foldID(2) byte-wise.
func foldID(n byte) uuid.UUID { return uuid.UUID{15: n} }

func TestFold(t *testing.T) {
	a, b, c, d := foldID(1), foldID(2), foldID(3), foldID(4)
	entry := func(id uuid.UUID, min int) FoldRecord { return FoldRecord{ID: id, At: foldAt(min), Entry: true} }
	exit := func(id uuid.UUID, min int) FoldRecord { return FoldRecord{ID: id, At: foldAt(min), Exit: true} }
	cases := []struct {
		name        string
		recs        []FoldRecord
		legacy      *time.Time
		inside      bool
		firstAt     *time.Time
		firstID     uuid.UUID
		firstLegacy bool
		appFirstID  uuid.UUID
		appFirstAt  *time.Time
		conflicts   []uuid.UUID
	}{
		{name: "nothing"},
		{name: "one entry", recs: []FoldRecord{entry(a, 0)}, inside: true,
			firstAt: foldAtP(0), firstID: a, appFirstID: a, appFirstAt: foldAtP(0)},
		{name: "double pass, the later one is the conflict", recs: []FoldRecord{entry(b, 5), entry(a, 0)}, inside: true,
			firstAt: foldAtP(0), firstID: a, appFirstID: a, appFirstAt: foldAtP(0), conflicts: []uuid.UUID{b}},
		{name: "facts out of order: earliest effective time is first", recs: []FoldRecord{entry(a, 10), entry(b, 3)}, inside: true,
			firstAt: foldAtP(3), firstID: b, appFirstID: b, appFirstAt: foldAtP(3), conflicts: []uuid.UUID{a}},
		{name: "same time: the smaller id is first", recs: []FoldRecord{entry(b, 0), entry(a, 0)}, inside: true,
			firstAt: foldAtP(0), firstID: a, appFirstID: a, appFirstAt: foldAtP(0), conflicts: []uuid.UUID{b}},
		{name: "entry exit entry: no conflict", recs: []FoldRecord{entry(a, 0), exit(b, 10), entry(c, 20)}, inside: true,
			firstAt: foldAtP(0), firstID: a, appFirstID: a, appFirstAt: foldAtP(0)},
		{name: "entry then exit: outside", recs: []FoldRecord{entry(a, 0), exit(b, 10)},
			firstAt: foldAtP(0), firstID: a, appFirstID: a, appFirstAt: foldAtP(0)},
		{name: "exit before any entry changes nothing", recs: []FoldRecord{exit(a, 0), entry(b, 5)}, inside: true,
			firstAt: foldAtP(5), firstID: b, appFirstID: b, appFirstAt: foldAtP(5)},
		{name: "legacy entry only", legacy: foldAtP(0), inside: true, firstAt: foldAtP(0), firstLegacy: true},
		{name: "legacy first: the app entry is a conflict", recs: []FoldRecord{entry(a, 5)}, legacy: foldAtP(0), inside: true,
			firstAt: foldAtP(0), firstLegacy: true, conflicts: []uuid.UUID{a}},
		{name: "app first: the legacy entry is no conflict and the app is first", recs: []FoldRecord{entry(a, 0)}, legacy: foldAtP(5), inside: true,
			firstAt: foldAtP(0), firstID: a, appFirstID: a, appFirstAt: foldAtP(0)},
		{name: "legacy at the same time goes first", recs: []FoldRecord{entry(a, 0)}, legacy: foldAtP(0), inside: true,
			firstAt: foldAtP(0), firstLegacy: true, conflicts: []uuid.UUID{a}},
		{name: "legacy, exit, app re-entry", recs: []FoldRecord{exit(a, 10), entry(b, 20)}, legacy: foldAtP(0), inside: true,
			firstAt: foldAtP(0), firstLegacy: true, appFirstID: b, appFirstAt: foldAtP(20)},
		{name: "three entries, two conflicts", recs: []FoldRecord{entry(a, 0), entry(b, 1), entry(c, 2), exit(d, 3)},
			firstAt: foldAtP(0), firstID: a, appFirstID: a, appFirstAt: foldAtP(0), conflicts: []uuid.UUID{b, c}},
	}
	eqTime := func(x, y *time.Time) bool {
		if x == nil || y == nil {
			return x == nil && y == nil
		}
		return x.Equal(*y)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := Fold(tc.recs, tc.legacy)
			if st.Inside != tc.inside {
				t.Errorf("Inside = %v, want %v", st.Inside, tc.inside)
			}
			if !eqTime(st.FirstAt, tc.firstAt) || st.FirstID != tc.firstID || st.FirstLegacy != tc.firstLegacy {
				t.Errorf("first = %v %v legacy=%v, want %v %v legacy=%v", st.FirstAt, st.FirstID, st.FirstLegacy, tc.firstAt, tc.firstID, tc.firstLegacy)
			}
			if !eqTime(st.AppFirstAt, tc.appFirstAt) || st.AppFirstID != tc.appFirstID {
				t.Errorf("app first = %v %v, want %v %v", st.AppFirstAt, st.AppFirstID, tc.appFirstAt, tc.appFirstID)
			}
			got := st.ConflictIDs()
			if len(got) != len(tc.conflicts) {
				t.Fatalf("conflicts = %v, want %v", got, tc.conflicts)
			}
			for i := range got {
				if got[i] != tc.conflicts[i] {
					t.Errorf("conflicts = %v, want %v", got, tc.conflicts)
				}
			}
		})
	}
}

func TestFold_DoesNotReorderInput(t *testing.T) {
	recs := []FoldRecord{{ID: foldID(2), At: foldAt(5), Entry: true}, {ID: foldID(1), At: foldAt(0), Entry: true}}
	Fold(recs, nil)
	if recs[0].ID != foldID(2) {
		t.Fatal("Fold sorted the caller's slice")
	}
}

func TestProjectUsedAt(t *testing.T) {
	cases := []struct {
		name     string
		legacy   *time.Time
		appFirst *time.Time
		want     *time.Time
	}{
		{name: "neither", want: nil},
		{name: "legacy only", legacy: foldAtP(0), want: foldAtP(0)},
		{name: "app only", appFirst: foldAtP(3), want: foldAtP(3)},
		{name: "legacy earlier", legacy: foldAtP(0), appFirst: foldAtP(3), want: foldAtP(0)},
		{name: "app earlier", legacy: foldAtP(9), appFirst: foldAtP(3), want: foldAtP(3)},
		{name: "equal", legacy: foldAtP(3), appFirst: foldAtP(3), want: foldAtP(3)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ProjectUsedAt(tc.legacy, FoldState{AppFirstAt: tc.appFirst})
			switch {
			case got == nil && tc.want == nil:
			case got == nil || tc.want == nil || !got.Equal(*tc.want):
				t.Fatalf("ProjectUsedAt = %v, want %v", got, tc.want)
			}
			if got != nil && (got == tc.legacy || got == tc.appFirst) {
				t.Fatal("ProjectUsedAt returned an input pointer, not a copy")
			}
		})
	}
}

// After an undo of the only app entry, the projection falls back to the
// legacy entry, or to nil: the ticket can be used again.
func TestProjectUsedAt_AfterUndo(t *testing.T) {
	st := Fold(nil, nil)
	if got := ProjectUsedAt(nil, st); got != nil {
		t.Fatalf("used_at after undo = %v, want nil", got)
	}
	st = Fold(nil, foldAtP(-30))
	if got := ProjectUsedAt(foldAtP(-30), st); got == nil || !got.Equal(foldAt(-30)) {
		t.Fatalf("used_at after undo with a legacy entry = %v, want the legacy time", got)
	}
}

func TestLegacyEntry(t *testing.T) {
	cases := []struct {
		name                          string
		hasState, inactive            bool
		stored, appFirst, used, event *time.Time
		wantAt, wantAbsorb            *time.Time
	}{
		{name: "no state, nothing"},
		{name: "no state: used_at is legacy", used: foldAtP(5), wantAt: foldAtP(5)},
		{name: "no state: scan event earlier", used: foldAtP(5), event: foldAtP(2), wantAt: foldAtP(2)},
		{name: "state: stored value", hasState: true, stored: foldAtP(1), used: foldAtP(1), wantAt: foldAtP(1)},
		{name: "state: used_at is the app projection, no absorb", hasState: true, appFirst: foldAtP(3), used: foldAtP(3)},
		{name: "state: used_at empty after undo", hasState: true},
		{name: "state: old path stamped used_at after an undo", hasState: true, used: foldAtP(7),
			wantAt: foldAtP(7), wantAbsorb: foldAtP(7)},
		{name: "state: old path stamped used_at with its scan event", hasState: true, used: foldAtP(7), event: foldAtP(7),
			wantAt: foldAtP(7)},
		{name: "state: used_at earlier than the app projection", hasState: true, appFirst: foldAtP(3), used: foldAtP(1),
			wantAt: foldAtP(1), wantAbsorb: foldAtP(1)},
		{name: "state: used_at later than the projection is ignored", hasState: true, appFirst: foldAtP(3), used: foldAtP(9)},
		{name: "state: scan event with app entry", hasState: true, appFirst: foldAtP(3), used: foldAtP(2), event: foldAtP(2),
			wantAt: foldAtP(2)},
		{name: "inactive: a stale projection after an undo is not absorbed", hasState: true, inactive: true, used: foldAtP(7)},
		{name: "inactive: the stored legacy entry stays", hasState: true, inactive: true, stored: foldAtP(1), used: foldAtP(1),
			wantAt: foldAtP(1)},
		{name: "inactive without state: used_at is legacy", inactive: true, used: foldAtP(5), wantAt: foldAtP(5)},
	}
	eq := func(x, y *time.Time) bool {
		if x == nil || y == nil {
			return x == nil && y == nil
		}
		return x.Equal(*y)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			at, absorb := legacyEntry(tc.hasState, !tc.inactive, tc.stored, tc.appFirst, tc.used, tc.event)
			if !eq(at, tc.wantAt) || !eq(absorb, tc.wantAbsorb) {
				t.Fatalf("legacyEntry = %v, %v; want %v, %v", at, absorb, tc.wantAt, tc.wantAbsorb)
			}
		})
	}
}
