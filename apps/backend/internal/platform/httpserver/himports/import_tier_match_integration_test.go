//go:build integration

package himports

// Every entry of categoryList is a category of its own: a repeated name
// without an id is refused, entries with different ids stay different, and
// entries without a name get names nobody else has.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
)

func (f *bundle525Fixture) tiers(sessionID uuid.UUID) string {
	f.t.Helper()
	var out string
	if err := f.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(name || '=' || price_amount, ', ' ORDER BY sort_order, id), '')
	  FROM ticket_tiers WHERE session_id = $1 AND deleted_at IS NULL AND is_open`, sessionID).Scan(&out); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func TestEventBundleNames_ARepeatedNameIsRefused(t *testing.T) {
	pool := import517Pool(t)
	ctx := context.Background()
	f := newBundle525Fixture(t, ctx, pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)

	p := f.payload()
	p.CategoryList = []bil24compat.ImportSessionCategory{
		{CategoryPriceName: "Standard", Price: 25, Availability: 100},
		{CategoryPriceName: "VIP", Price: 60, Availability: 5},
		{CategoryPriceName: " standard ", Price: 10, Availability: 40},
	}
	refused := func(label string, p bil24compat.ImportSessionRequest, field string) {
		t.Helper()
		rec, _ := f.call(h, p)
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "import.duplicate_category") || !strings.Contains(rec.Body.String(), "categoryList[2]") {
			t.Errorf("%s: %d %s", label, rec.Code, rec.Body.String())
		}
		dry := dryRun(t, f, h, p)
		if dry.Valid || len(dry.Errors) != 1 || dry.Errors[0].Code != "import.duplicate_category" || dry.Errors[0].Field != field || dry.Errors[0].Status != http.StatusUnprocessableEntity {
			t.Errorf("%s: dry run errors = %+v", label, dry.Errors)
		}
	}
	refused("a new date", p, "/categoryList/2/categoryPriceName")
	var events int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE org_id = $1`, f.orgID).Scan(&events); err != nil || events != 0 {
		t.Fatalf("a refused bundle wrote %d events (%v)", events, err)
	}

	p.CategoryList = p.CategoryList[:2]
	made := f.send(h, p)
	// On a repeat, an entry that names a category by its id counts as well.
	p.CategoryList = append(p.CategoryList, bil24compat.ImportSessionCategory{CategoryPriceName: "STANDARD", Price: 10, Availability: 40})
	p.CategoryList[0].CategoryPriceID = made.CompatIDs.CategoryPriceIDs[0]
	refused("a repeat", p, "/categoryList/2/categoryPriceName")
	if got := f.tiers(made.SessionID); got != "Standard=2500, VIP=6000" {
		t.Errorf("a refused repeat left %s", got)
	}

	// The id is what an entry is: a renamed category frees its name for a new one.
	p.CategoryList[0].CategoryPriceName = "Early"
	f.send(h, p)
	if got := f.tiers(made.SessionID); got != "Early=2500, VIP=6000, STANDARD=1000" {
		t.Errorf("after the rename: %s", got)
	}
}

func TestEventBundleNames_IDsKeepEqualNamesApart(t *testing.T) {
	pool := import517Pool(t)
	ctx := context.Background()
	f := newBundle525Fixture(t, ctx, pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)
	made := f.send(h, f.payload())
	f.sql(`UPDATE ticket_tiers SET name = 'Standard' WHERE session_id = $1`, made.SessionID)

	// What a read gives back (arenaTierId) is accepted as it is.
	first, _ := f.readBundles(h, made.EventID)
	first.Bundles[0].CategoryList[1].Price = 15
	f.reimport(h, first)
	if got := f.tiers(made.SessionID); got != "Standard=2500, Standard=1500" {
		t.Errorf("by arenaTierId: %s", got)
	}
	p := f.payload()
	for i := range p.CategoryList {
		p.CategoryList[i].CategoryPriceName = "Standard"
		p.CategoryList[i].CategoryPriceID = made.CompatIDs.CategoryPriceIDs[i]
		p.CategoryList[i].Price = float64(30 - 10*i)
	}
	f.send(h, p)
	if got := f.tiers(made.SessionID); got != "Standard=3000, Standard=2000" {
		t.Errorf("by categoryPriceId: %s", got)
	}

	// One id sent twice is still accepted; the answer says what became of it.
	p.CategoryList[1].CategoryPriceID = p.CategoryList[0].CategoryPriceID
	if dry := dryRun(t, f, h, p); !dry.Valid || !warned(dry.Warnings, "import.category_repeated") {
		t.Errorf("dry run: valid %v, warnings %+v", dry.Valid, dry.Warnings)
	}
	if out := f.send(h, p); !warned(out.Warnings, "import.category_repeated") {
		t.Errorf("warnings = %+v", out.Warnings)
	}
}

func TestEventBundleNames_EntriesWithoutANameAreNumbered(t *testing.T) {
	pool := import517Pool(t)
	f := newBundle525Fixture(t, context.Background(), pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)
	p := f.payload()
	p.CategoryList = []bil24compat.ImportSessionCategory{
		{CategoryPriceName: "Category 2", Price: 10, Availability: 10},
		{Price: 20, Availability: 10},
		{CategoryPriceName: "  ", Price: 30, Availability: 10},
	}
	names := map[string]any{}
	for _, d := range dryRun(t, f, h, p).Defaults {
		if d.Name == "category_name" {
			names[d.Field] = d.Value
		}
	}
	if got := fmt.Sprint(names); got != "map[/categoryList/1/categoryPriceName:Category 3 /categoryList/2/categoryPriceName:Category 4]" {
		t.Errorf("dry run names = %s", got)
	}
	const want = "Category 2=1000, Category 3=2000, Category 4=3000"
	made := f.send(h, p)
	if got := f.tiers(made.SessionID); got != want {
		t.Errorf("categories = %s, want %s", got, want)
	}
	f.send(h, p) // the same names again: the same categories
	if got := f.tiers(made.SessionID); got != want {
		t.Errorf("after a repeat = %s, want %s", got, want)
	}
}

// Two categories of a seating plan may have one name: planCategoryIndex says
// which is which, on the first import and on a repeat.
func TestEventBundleNames_PlanCategoriesOfOneName(t *testing.T) {
	pool := import517Pool(t)
	ctx := context.Background()
	sf := newSeatedFixture(t, ctx, pool)
	defer sf.cleanup()
	h := newBundle525Handler(t, pool)
	raw, _ := json.Marshal(map[string]string{"1": "Hall", "2": "Hall"})
	sf.sql(`UPDATE seating_plans SET category_name_overrides = $2 WHERE owner_org_id = $1`, sf.orgID, raw)
	p := sf.seatedPayload()
	for i := range p.CategoryList {
		idx := i + 1
		p.CategoryList[i].PlanCategoryIndex = &idx
		if i < 2 {
			p.CategoryList[i].CategoryPriceName = "Hall"
		}
	}
	const want = "Hall=4000, Hall=2500, Fans=1500"
	made := sf.send(h, p)
	if got := sf.tiers(made.SessionID); got != want {
		t.Fatalf("categories = %s, want %s", got, want)
	}
	before := sessionSeatSnapshot(ctx, t, pool, made.SessionID)
	sf.send(h, p)
	if got := sf.tiers(made.SessionID); got != want {
		t.Errorf("after a repeat = %s, want %s", got, want)
	}
	if after := sessionSeatSnapshot(ctx, t, pool, made.SessionID); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("a repeat moved the places:\n%v\n%v", before, after)
	}
}

func TestBil24SessionNames_IDsKeepEqualNamesApart(t *testing.T) {
	pool := import517Pool(t)
	ctx := context.Background()
	f := newImport517Fixture(t, ctx, pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)
	p := f.payload()
	p.CategoryList[1].CategoryPriceName = p.CategoryList[0].CategoryPriceName
	rec, out := f.call(h, p)
	if rec.Code != http.StatusOK || len(out.TierIDs) != 2 {
		t.Fatalf("equal names: %d %s", rec.Code, rec.Body.String())
	}
	p.CategoryList[1].CategoryPriceID = p.CategoryList[0].CategoryPriceID
	rec, out = f.call(h, p)
	if rec.Code != http.StatusOK || !warned(out.Warnings, "import.category_repeated") {
		t.Fatalf("one id twice: %d %s", rec.Code, rec.Body.String())
	}
}
