package eventbot

import "testing"

// A typed price: cents after either sign, thousands grouped by one sign, the
// currency before or after. -1 is a refusal.
func TestParsePriceMinor_Shapes(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int64{
		"1.200": 120000, "12.345": 1234500, "1,200,000": 120000000, "1.200.000": 120000000, "100,": 10000,
		"0": 0, "0.5": 50, ",50": 50, "0,50": 50,
		// three decimals or mixed groups are not a price
		"0.500": -1, "0,125": -1, ".500": -1, "00.500": -1, "0.5000": -1, "12.3456": -1, "1200.500": -1, "1.200,000": -1,
		"€100": 10000, "$100": 10000, "£ 1,200.50": 120050, "₪99,90": 9990, "20 €": 2000,
		"€": -1, "$-5": -1, "-$5": -1, "-0,50": -1,
		// the limit, no overflow
		"1000000000": 100_000_000_000, "1000000000,01": -1, "1000000001": -1, "92233720368547759": -1, "99999999999999999999": -1,
	} {
		got, ok := ParsePriceMinor(in)
		if ok != (want >= 0) || (ok && got != want) {
			t.Errorf("ParsePriceMinor(%q) = %d,%v want %d", in, got, ok, want)
		}
	}
}

// A typed count is whole; its thousands may be grouped. 0 is a refusal.
func TestParseCount_Shapes(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int{
		"80": 80, " 1 200 ": 1200, "1 200": 1200, "1\u00a0200": 1200, "1,200": 1200, "1,000,000": 1_000_000,
		"1.200": 1200, "10.000": 10000, "1.000.000": 1_000_000,
		"12.5": 0, "12,5": 0, "1.5": 0, "1.20": 0, "0.500": 0, "0,500": 0, "1200.500": 0, "1.200,300": 0,
		"1 2": 0, "0": 0, "-1": 0, "1000001": 0, "": 0,
	} {
		got, ok := ParseCount(in)
		if ok != (want > 0) || got != want {
			t.Errorf("ParseCount(%q) = %d,%v want %d", in, got, ok, want)
		}
	}
}

// Beside a date a dot is the date's: neither a date nor a fraction is a count.
func TestParseCategoryEnd_ADotIsNoCount(t *testing.T) {
	t.Parallel()
	for _, in := range []string{"1.200", "12.5", "0,500", "31.12", "31.02.2026", "31.12.2026 1.200", "31.12.2026 12.5", "31.12.2026 1.1.2027"} {
		if until, limit, ok := ParseCategoryEnd(in); ok || limit != 0 {
			t.Errorf("ParseCategoryEnd(%q) = %q,%d,%v want a refusal", in, until, limit, ok)
		}
	}
	if until, limit, ok := ParseCategoryEnd("31.12.2026 50"); !ok || until != "2026-12-31" || limit != 50 {
		t.Errorf("a date and a count = %q,%d,%v", until, limit, ok)
	}
}
