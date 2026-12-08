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
