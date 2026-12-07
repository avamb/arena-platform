package eventbot

import (
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// spFixtureDates: the first date sells Standing and VIP (two categories of
// that name), the second Standing only.
func spFixtureDates() (dates []spDate, vipA, vipB, standA, standB uuid.UUID) {
	vipA, vipB, standA, standB = uuid.New(), uuid.New(), uuid.New(), uuid.New()
	planA, planB := uuid.New(), uuid.New()
	dates = []spDate{
		{
			ID: uuid.New(), Label: "1 May", PlanID: &planA,
			Tiers:   []spItem{{Name: "Standing", Ref: standA.String()}, {Name: "VIP", Ref: vipA.String()}, {Name: "VIP", Ref: vipB.String()}},
			Sectors: []spItem{{Name: "Parter", Ref: "p"}, {Name: "Balcony", Ref: "left"}, {Name: "Balcony", Ref: "right"}},
		},
		{
			ID: uuid.New(), Label: "2 May", PlanID: &planB,
			Tiers:   []spItem{{Name: "Standing", Ref: standB.String()}},
			Sectors: []spItem{{Name: "Parter", Ref: ""}},
		},
	}
	return dates, vipA, vipB, standA, standB
}

func TestScannerEntranceNames(t *testing.T) {
	dates, _, _, _, _ := spFixtureDates()
	if got := spNames(dates, false); !reflect.DeepEqual(got, []string{"Standing", "VIP"}) {
		t.Errorf("category names = %q", got)
	}
	if got := spNames(dates, true); !reflect.DeepEqual(got, []string{"Parter", "Balcony"}) {
		t.Errorf("section names = %q", got)
	}
	if !spSectorChoice(true, dates) || spSectorChoice(false, dates) {
		t.Error("sectors are offered only when the server allows them")
	}
	if spSectorChoice(true, []spDate{dates[0], {ID: uuid.New()}}) {
		t.Error("a date without a plan takes sectors away")
	}
	if spSectorChoice(true, dates[1:]) {
		t.Error("one section name is no choice")
	}
	if !spHasChoice(dates, false) || spHasChoice(dates[1:], false) {
		t.Error("one category name is no choice")
	}
}

func TestScannerEntranceBody(t *testing.T) {
	dates, vipA, vipB, standA, standB := spFixtureDates()

	body, bad := spPassDatesBody(dates, spLimit{})
	if bad != -1 || len(body) != 2 || body[0].TierIDs != nil || body[1].SectorKeys != nil {
		t.Fatalf("no marks = every category: %+v %d", body, bad)
	}

	body, bad = spPassDatesBody(dates, spLimit{Names: []string{"Standing"}})
	if bad != -1 || !reflect.DeepEqual(body[0].TierIDs, []uuid.UUID{standA}) || !reflect.DeepEqual(body[1].TierIDs, []uuid.UUID{standB}) {
		t.Fatalf("a name maps to the ids of each date: %+v %d", body, bad)
	}

	// The second date has no VIP: no body at all, never an empty list for it.
	body, bad = spPassDatesBody(dates, spLimit{Names: []string{"VIP"}})
	if bad != 1 || body != nil {
		t.Fatalf("a date without a marked name must refuse the choice: %+v %d", body, bad)
	}

	body, bad = spPassDatesBody(dates, spLimit{Names: []string{"VIP", "Standing"}})
	if bad != -1 || !reflect.DeepEqual(body[0].TierIDs, []uuid.UUID{standA, vipA, vipB}) || len(body[1].TierIDs) != 1 {
		t.Fatalf("two names: %+v %d", body, bad)
	}

	body, bad = spPassDatesBody(dates, spLimit{Sectors: true, Names: []string{"Parter"}})
	if bad != -1 || !reflect.DeepEqual(body[0].SectorKeys, []string{"p"}) || !reflect.DeepEqual(body[1].SectorKeys, []string{""}) ||
		body[0].PlanVersionID == nil || *body[1].PlanVersionID != *dates[1].PlanID || body[0].TierIDs != nil {
		t.Fatalf("sector body (an empty key is a real key): %+v %d", body, bad)
	}
	if body, bad = spPassDatesBody(dates, spLimit{Sectors: true, Names: []string{"Balcony"}}); bad != 1 || body != nil {
		t.Fatalf("a date without a marked section: %+v %d", body, bad)
	}
	if body, bad = spPassDatesBody(dates, spLimit{Names: []string{"gone"}}); bad != 0 || body != nil {
		t.Fatalf("a name no date has: %+v %d", body, bad)
	}
}

func TestScannerEntranceToggle(t *testing.T) {
	dates, _, _, _, _ := spFixtureDates()
	l := spToggle(dates, spLimit{}, "1")
	l = spToggle(dates, l, "0")
	if !reflect.DeepEqual(l.Names, []string{"Standing", "VIP"}) {
		t.Fatalf("marks keep the order of the screen: %q", l.Names)
	}
	if l = spToggle(dates, l, "0"); !reflect.DeepEqual(l.Names, []string{"VIP"}) {
		t.Fatalf("a second press unmarks: %q", l.Names)
	}
	for _, arg := range []string{"-1", "2", "x", ""} {
		if got := spToggle(dates, l, arg); !reflect.DeepEqual(got, l) {
			t.Errorf("press %q changed the marks: %q", arg, got.Names)
		}
	}
}

func TestScannerEntranceStored(t *testing.T) {
	dates, vipA, vipB, standA, standB := spFixtureDates()
	tiers := func(i int, ids ...uuid.UUID) openapi.ScannerAppPassSession {
		return openapi.ScannerAppPassSession{SessionId: dates[i].ID, TierIds: ids}
	}
	all := func(i int) openapi.ScannerAppPassSession {
		return openapi.ScannerAppPassSession{SessionId: dates[i].ID, AllTiers: true}
	}
	sector := func(i int, keys ...string) openapi.ScannerAppPassSession {
		return openapi.ScannerAppPassSession{SessionId: dates[i].ID, AllTiers: true, PlanVersionId: dates[i].PlanID, SectorKeys: &keys}
	}
	other := uuid.New()
	stale := sector(0, "p")
	stale.PlanVersionId = &other
	cases := []struct {
		name                    string
		stored                  []openapi.ScannerAppPassSession
		sectorsOK               bool
		marks                   []string
		mustPick, mixed, hidden bool
	}{
		{"no limit", []openapi.ScannerAppPassSession{all(0), all(1)}, true, nil, false, false, false},
		{"one choice over both dates", []openapi.ScannerAppPassSession{tiers(0, standA, vipA, vipB), tiers(1, standB)}, false, []string{"Standing", "VIP"}, false, false, false},
		{"one date open", []openapi.ScannerAppPassSession{tiers(0, standA), all(1)}, false, []string{"Standing"}, false, true, false},
		{"half of a name", []openapi.ScannerAppPassSession{tiers(0, vipA), tiers(1, standB)}, false, []string{"Standing", "VIP"}, false, true, false},
		{"the categories are gone", []openapi.ScannerAppPassSession{tiers(0), tiers(1)}, false, nil, true, false, false},
		{"open and shut", []openapi.ScannerAppPassSession{all(0), tiers(1)}, false, nil, true, true, false},
		{"sectors", []openapi.ScannerAppPassSession{sector(0, "p"), sector(1, "")}, true, []string{"Parter"}, false, false, false},
		{"sectors off", []openapi.ScannerAppPassSession{sector(0, "p"), sector(1, "")}, false, nil, true, true, true},
		{"another plan since", []openapi.ScannerAppPassSession{stale, sector(1, "")}, true, []string{"Parter"}, false, false, true},
	}
	for _, c := range cases {
		l, mustPick, mixed, hidden := spStored(dates, c.stored, c.sectorsOK)
		if !reflect.DeepEqual(l.Names, c.marks) || mustPick != c.mustPick || mixed != c.mixed || hidden != c.hidden {
			t.Errorf("%s: marks %q mustPick %v mixed %v hidden %v", c.name, l.Names, mustPick, mixed, hidden)
		}
	}
}

func TestScannerEntranceCovered(t *testing.T) {
	dates, _, _, _, _ := spFixtureDates()
	now := time.Now()
	pass := func(session uuid.UUID, revoked, until *time.Time) ScannerPass {
		return ScannerPass{ScannerPass: openapi.ScannerPass{
			RevokedAt: revoked, ValidUntil: until,
			Sessions: []openapi.ScannerAppPassSession{{SessionId: session}},
		}}
	}
	past := now.Add(-time.Hour)
	if !spCovered([]ScannerPass{pass(dates[1].ID, nil, nil)}, dates, now) {
		t.Error("a pass that is on covers the date")
	}
	if spCovered([]ScannerPass{pass(dates[0].ID, &past, nil), pass(dates[0].ID, nil, &past), pass(uuid.New(), nil, nil)}, dates, now) {
		t.Error("an off, a closed and another date's pass cover nothing")
	}
}
