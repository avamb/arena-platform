package seating

import "testing"

func TestValidateForPlanType_RejectsNonHexCategoryColor(t *testing.T) {
	t.Parallel()

	bad := []string{`red`, `"><b>`, `#12345`, `#12345678`, `javascript:1`, `#gggggg`}
	for _, c := range bad {
		g := Canonicalize(Geometry{
			Canvas:     Canvas{Width: 10, Height: 10},
			Categories: []Category{{Index: 1, Name: "A", Color: c}},
			Sections: []Section{{Key: "a", Name: "A", Rows: []Row{
				{Key: "r", Name: "1", Seats: []Seat{{Key: "a|r|1", Number: "1", CategoryIndex: 1}}},
			}}},
		})
		errs := ValidateForPlanType(g, "assigned_seats")
		if !errs.HasCode(ErrCategoryColorInvalid) {
			t.Errorf("color %q: want %s, got %v", c, ErrCategoryColorInvalid, errs)
		}
	}
}

func TestImportSBTSVG_KeywordColorBecomesEmpty(t *testing.T) {
	t.Parallel()
	svg := sbtDoc(`viewBox="0 0 100 100"`,
		sbtMetadata(`<sbt:document sbt:version="1.1"/>`+
			`<sbt:categories sbt:currency="CZK" sbt:sold="0">`+
			`<sbt:category sbt:class="cat1" sbt:color="red" sbt:id="1" sbt:index="1" sbt:name="First" sbt:price="300" sbt:used="1"/>`+
			`</sbt:categories>`),
		sbtSector("Balcony", "1",
			`<circle sbt:id="2874571138" sbt:state="0" sbt:cat="1" sbt:seat="1" cx="1" cy="2" r="3"/>`))
	plan, _, errs := ImportSBTSVG([]byte(svg))
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if got := plan.Geometry.Categories[0].Color; got != "" {
		t.Errorf("color = %q, want empty", got)
	}
	if e := ValidateForPlanType(plan.Geometry, "assigned_seats"); e.HasCode(ErrCategoryColorInvalid) {
		t.Errorf("imported plan refused: %v", e)
	}
}

func TestImportSVG_KeywordColorBecomesEmpty(t *testing.T) {
	t.Parallel()
	svg := wrapSVG(`viewBox="0 0 100 100"`,
		`<g id="PriceCategory"><circle inkscape:label="#First" cx="1" cy="1" r="1" style="fill:red"/></g>`+
			rowGroupOpen("Parter", "1")+
			`<circle cx="1" cy="1" r="1" style="fill:red"><title>1</title></circle>`+
			rowGroupClose())
	g, _, errs := ImportSVG([]byte(svg))
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if len(g.Categories) == 0 {
		t.Fatal("no categories")
	}
	for _, c := range g.Categories {
		if c.Color != "" {
			t.Errorf("color = %q, want empty", c.Color)
		}
	}
	if e := ValidateForPlanType(g, "assigned_seats"); e.HasCode(ErrCategoryColorInvalid) {
		t.Errorf("imported plan refused: %v", e)
	}
}

func TestValidateForPlanType_AcceptsHexAndEmptyCategoryColor(t *testing.T) {
	t.Parallel()

	for _, c := range []string{``, `#abc`, `#ABCDEF`, `#e53935`} {
		g := Canonicalize(Geometry{
			Canvas:     Canvas{Width: 10, Height: 10},
			Categories: []Category{{Index: 1, Name: "A", Color: c}},
			Sections: []Section{{Key: "a", Name: "A", Rows: []Row{
				{Key: "r", Name: "1", Seats: []Seat{{Key: "a|r|1", Number: "1", CategoryIndex: 1}}},
			}}},
		})
		if errs := ValidateForPlanType(g, "assigned_seats"); errs.HasCode(ErrCategoryColorInvalid) {
			t.Errorf("color %q refused: %v", c, errs)
		}
	}
}
