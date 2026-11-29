package eventbot

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
)

func TestSeatClose_ParseNumbers(t *testing.T) {
	t.Parallel()
	ok := []struct {
		in   string
		want []int
	}{
		{"12", []int{12}},
		{"5-8", []int{5, 6, 7, 8}},
		{"1, 3, 9-11", []int{1, 3, 9, 10, 11}},
		{"8-5", []int{5, 6, 7, 8}},            // a range written backwards
		{"3,3, 2-4", []int{2, 3, 4}},          // duplicates go
		{" 5 - 7 ", []int{5, 6, 7}},           // spaces around the dash
		{"5–6; 9—9", []int{5, 6, 9}},          // en and em dashes, a semicolon
		{"1 2  4", []int{1, 2, 4}},            // spaces only
		{"99999", []int{skMaxSeatNumber}},     // the highest number
		{"1-500", seq(1, skMaxPick)},          // exactly the limit
		{"0007", []int{7}},                    // leading zeros
		{"7,", []int{7}},                      // a trailing comma
		{"2-2", []int{2}},                     // a range of one
		{"10, 1", []int{1, 10}},               // sorted
		{"3-4,4-5", []int{3, 4, 5}},           // overlapping ranges
		{"1-250, 251-500", seq(1, skMaxPick)}, // the limit across items
	}
	for _, c := range ok {
		got, err := skParseNumbers(c.in)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("skParseNumbers(%q) = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
	bad := []struct {
		in   string
		want error
	}{
		{"", errSkEmpty},
		{"  , ;", errSkEmpty},
		{"abc", errSkBad},
		{"12A", errSkBad},
		{"0", errSkBad},
		{"100000", errSkBad},
		{"1-", errSkBad},
		{"-3", errSkBad},
		{"1-2-3", errSkBad},
		{"5.5", errSkBad},
		{"1-501", errSkTooMany},
		{"1-300, 400-700", errSkTooMany},
		{"1-99999", errSkTooMany},
	}
	for _, c := range bad {
		got, err := skParseNumbers(c.in)
		if !errors.Is(err, c.want) {
			t.Errorf("skParseNumbers(%q) = %v, %v; want error %v", c.in, got, err, c.want)
		}
	}
}

func seq(a, z int) []int {
	out := make([]int, 0, z-a+1)
	for n := a; n <= z; n++ {
		out = append(out, n)
	}
	return out
}

func TestSeatClose_Ranges(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   []int
		want string
	}{
		{nil, ""},
		{[]int{7}, "7"},
		{[]int{3, 4, 5, 12}, "3–5, 12"},
		{[]int{12, 5, 4, 3}, "3–5, 12"},
		{[]int{1, 1, 2}, "1–2"},
		{[]int{1, 3, 5}, "1, 3, 5"},
		{[]int{1, 2, 4, 5, 7}, "1–2, 4–5, 7"},
	}
	for _, c := range cases {
		if got := skRanges(c.in); got != c.want {
			t.Errorf("skRanges(%v) = %q; want %q", c.in, got, c.want)
		}
	}
	if got := skSeatList([]string{"12", "3", "4", "12B", "12A", "5"}); got != "3–5, 12, 12A, 12B" {
		t.Errorf("skSeatList = %q", got)
	}
}

func TestSeatClose_NaturalLess(t *testing.T) {
	t.Parallel()
	in := []string{"10", "2", "Row 10", "1", "Row 9", "", "02", "a", "B"}
	want := []string{"", "1", "2", "02", "10", "a", "B", "Row 9", "Row 10"}
	got := append([]string(nil), in...)
	sortStrings(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("natural order = %q; want %q", got, want)
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && naturalLess(s[j], s[j-1]); j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func adminSeat(sec, row, num, status string) openapi.AdminSeatRow {
	return openapi.AdminSeatRow{
		Id: uuid.New(), Kind: "seat", SectorName: sec, RowName: row, SeatNumber: num,
		SeatKey: sec + "|" + row + "|" + num, Status: openapi.AdminSeatRowStatus(status),
	}
}

func TestSeatClose_Group(t *testing.T) {
	t.Parallel()
	ga := adminSeat("Танцпол", "", "1", "available")
	ga.Kind = "ga_unit"
	seats := []openapi.AdminSeatRow{
		adminSeat("Партер", "10", "2", "available"),
		adminSeat("Партер", "2", "10", "unavailable"),
		adminSeat("Партер", "2", "2", "sold"),
		adminSeat("Партер", "2", "1", "held"),
		adminSeat("Балкон", "1", "1", "available"),
		ga,
	}
	secs := skGroup(seats)
	if len(secs) != 2 || secs[0].Name != "Балкон" || secs[1].Name != "Партер" {
		t.Fatalf("sections = %+v", secs)
	}
	p := secs[1]
	if len(p.Rows) != 2 || p.Rows[0].Name != "2" || p.Rows[1].Name != "10" {
		t.Fatalf("rows of Партер = %+v", p.Rows)
	}
	var nums []string
	for _, s := range p.Rows[0].Seats {
		nums = append(nums, s.SeatNumber)
	}
	if !reflect.DeepEqual(nums, []string{"1", "2", "10"}) {
		t.Errorf("seats of row 2 = %v", nums)
	}
	if c := p.Rows[0].skCounts; c != (skCounts{Free: 0, Closed: 1, Taken: 2}) {
		t.Errorf("row 2 counts = %+v", c)
	}
	if c := p.skCounts; c != (skCounts{Free: 1, Closed: 1, Taken: 2}) {
		t.Errorf("Партер counts = %+v", c)
	}
	tot := skTotals(secs)
	if tot != (skCounts{Free: 2, Closed: 1, Taken: 2}) || tot.total() != 5 {
		t.Errorf("totals = %+v (standing places must not count)", tot)
	}
	if got := p.Rows[0].closedNumbers(); !reflect.DeepEqual(got, []string{"10"}) {
		t.Errorf("closed numbers = %v", got)
	}
	if len(skGroup(nil)) != 0 || len(skGroup([]openapi.AdminSeatRow{ga})) != 0 {
		t.Errorf("a hall of standing places only has no sections")
	}
}

func TestSeatClose_Plan(t *testing.T) {
	t.Parallel()
	ga := adminSeat("S", "5", "4", "available")
	ga.Kind = "ga_unit"
	row := []openapi.AdminSeatRow{
		adminSeat("S", "5", "1", "available"),
		adminSeat("S", "5", "2", "available"),
		adminSeat("S", "5", "3", "unavailable"),
		adminSeat("S", "5", "5", "held"),
		adminSeat("S", "5", "6", "sold"),
		adminSeat("S", "5", "7A", "available"),
		ga,
	}
	// The whole row: close takes every available seat, the 7A one too.
	p := skMakePlan(row, skActClose, nil)
	if !reflect.DeepEqual(p.Keys, []string{"S|5|1", "S|5|2", "S|5|7A"}) || p.Already != 1 || p.Taken != 2 || len(p.Missing) != 0 {
		t.Errorf("close whole row = %+v", p)
	}
	p = skMakePlan(row, skActOpen, nil)
	if !reflect.DeepEqual(p.Keys, []string{"S|5|3"}) || p.Already != 3 || p.Taken != 2 {
		t.Errorf("open whole row = %+v", p)
	}
	// Typed numbers: 4 is a standing place and 9 does not exist.
	p = skMakePlan(row, skActClose, []int{2, 3, 4, 5, 6, 9})
	if !reflect.DeepEqual(p.Keys, []string{"S|5|2"}) || p.Already != 1 || p.Taken != 2 || !reflect.DeepEqual(p.Missing, []int{4, 9}) {
		t.Errorf("close picked = %+v", p)
	}
	p = skMakePlan(row, skActOpen, []int{3})
	if !reflect.DeepEqual(p.Keys, []string{"S|5|3"}) || p.Already != 0 || p.Taken != 0 {
		t.Errorf("open picked = %+v", p)
	}
	// Nothing to do: held and sold are never in the changes.
	p = skMakePlan(row, skActClose, []int{5, 6})
	if len(p.Keys) != 0 || p.Taken != 2 {
		t.Errorf("close taken = %+v", p)
	}
	if p := skMakePlan(row, skActClose, []int{}); len(p.Keys) != 0 {
		t.Errorf("an empty pick is not the whole row: %+v", p)
	}

	req := skBatchRequest(skActClose, []string{"a", "b"})
	if req.Kind != "close" || len(req.Changes) != 2 || *req.Changes[0].Status != "unavailable" || req.Changes[1].SeatKey != "b" || req.Changes[0].TierId != nil {
		t.Errorf("close batch = %+v", req)
	}
	req = skBatchRequest(skActOpen, []string{"a"})
	if req.Kind != "open" || *req.Changes[0].Status != "available" || req.NewTiers != nil {
		t.Errorf("open batch = %+v", req)
	}
}

func TestSeatClose_DialogPlans(t *testing.T) {
	t.Parallel()
	row := skRow{Seats: []openapi.AdminSeatRow{
		adminSeat("S", "1", "1", "available"), adminSeat("S", "1", "2", "unavailable"),
	}}
	st := seatCloseDialog{Whole: true, Act: skActOpen}
	plans := st.skPlans(row)
	if len(plans) != 1 || len(plans[skActOpen].Keys) != 1 {
		t.Errorf("whole open = %+v", plans)
	}
	st = seatCloseDialog{Pick: []int{1, 2}}
	plans = st.skPlans(row)
	if len(plans) != 2 || len(plans[skActClose].Keys) != 1 || len(plans[skActOpen].Keys) != 1 {
		t.Errorf("picked = %+v", plans)
	}
}

func TestSeatClose_CallbackDataFits(t *testing.T) {
	t.Parallel()
	data := []string{
		"sk:rv:" + uuid.New().String(), "sk:r:" + strconv.Itoa(99999), "sk:p:" + strconv.Itoa(99999),
		"sk:s:" + strconv.Itoa(99999), "sk:go:" + skActClose, "sk:go:" + skActOpen, "sk:w:" + skActClose,
		"sk:w:" + skActOpen, "sk:n", "sk:rw", "sk:st", "sk:cl", "sk:op", "sk:sec", "sk:back", "sk:home", "ses:sk",
	}
	for _, d := range data {
		if len(d) > 64 {
			t.Errorf("callback %q is %d bytes, over 64", d, len(d))
		}
	}
	kb := skKeyboard([][]Button{{{Label: "x", Data: "rv:" + uuid.New().String()}}})
	if cd := kb.InlineKeyboard[0][0].CallbackData; !strings.HasPrefix(cd, "sk:rv:") || len(cd) > 64 {
		t.Errorf("keyboard callback = %q", cd)
	}
	for _, d := range data[:len(data)-1] {
		if !dialogOwners[seatCloseDialogKind].owns(d) {
			t.Errorf("press %q does not belong to the seat close dialog", d)
		}
	}
	if dialogOwners[seatCloseDialogKind].owns("sl:go") || dialogTexts[seatCloseDialogKind] == nil {
		t.Errorf("seat close dialog routing is wrong")
	}
}

func TestSeatClose_Rights(t *testing.T) {
	t.Parallel()
	cases := []struct {
		id   *Identity
		want bool
	}{
		{&Identity{Current: &Membership{Role: membershipRoleOwner}}, true},
		{&Identity{Current: &Membership{Role: membershipRoleManager}}, true},
		{&Identity{Current: &Membership{Role: "agent"}}, false},
		{&Identity{Current: &Membership{Role: "agent"}, Superadmin: true}, true},
		{&Identity{}, false},
		{nil, false},
	}
	for i, c := range cases {
		if got := canSeatLayout(c.id); got != c.want {
			t.Errorf("case %d: canSeatLayout = %v; want %v", i, got, c.want)
		}
	}
}

func TestSeatClose_KeysInEveryCatalog(t *testing.T) {
	t.Parallel()
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatalf("i18n.NewBundle: %v", err)
	}
	texts := NewTexts(bundle)
	inMessages := map[string]bool{}
	for _, k := range MessageKeys {
		inMessages[k] = true
	}
	seen := map[string]bool{}
	for _, k := range seatCloseKeys {
		if !strings.HasPrefix(k, "bot.sk.") || seen[k] || !inMessages[k] {
			t.Errorf("key %q: wrong prefix, repeated or not in MessageKeys", k)
		}
		seen[k] = true
		for _, loc := range []string{"en", "ru", "es", "uk"} {
			if got := texts.T(loc, k, map[string]any{}); got == k || got == "" {
				t.Errorf("%s: %q has no text", loc, k)
			}
		}
	}
	if texts.T("ru", "bot.sk.btn", nil) == texts.T("en", "bot.sk.btn", nil) {
		t.Errorf("ru should differ from en for bot.sk.btn")
	}
}
