package eventbot

// seat_close_logic.go — the pure part of the "Closed seats" screens
// (seat_close.go): reading typed seat numbers, grouping the date's seats by
// section and row, counting them and working out which seats a close or an
// open touches. Nothing here calls arena-api.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// skMaxPick is the most seat numbers one typed answer may name.
const skMaxPick = 500

// skMaxSeatNumber is the highest seat number a typed answer may name.
const skMaxSeatNumber = 99999

// The seat statuses the screens act on; any other status (held, sold) is
// taken and never touched.
const (
	skStatusAvailable   = "available"
	skStatusUnavailable = "unavailable"
)

// The two actions of the screens.
const (
	skActClose = "c"
	skActOpen  = "o"
)

var (
	errSkEmpty   = errors.New("no seat numbers")
	errSkBad     = errors.New("not a list of seat numbers")
	errSkTooMany = errors.New("too many seat numbers")
)

// skParseNumbers reads a typed list of seat numbers: "12", "5-8",
// "1, 3, 9-11". Commas, semicolons and spaces separate the items; a range
// takes "-", "–" or "—" and may be written backwards ("8-5" is 5 to 8). The
// answer is sorted with duplicates removed.
func skParseNumbers(text string) ([]int, error) {
	s := strings.NewReplacer("–", "-", "—", "-", "−", "-").Replace(text)
	s = strings.Join(strings.Fields(s), " ")
	// "5 - 8" is one range.
	s = strings.ReplaceAll(strings.ReplaceAll(s, " -", "-"), "- ", "-")
	items := strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == ' ' })
	if len(items) == 0 {
		return nil, errSkEmpty
	}
	seen := map[int]bool{}
	for _, it := range items {
		lo, hi, isRange := strings.Cut(it, "-")
		a, err := skNumber(lo)
		if err != nil {
			return nil, err
		}
		z := a
		if isRange {
			if z, err = skNumber(hi); err != nil {
				return nil, err
			}
		}
		if a > z {
			a, z = z, a
		}
		if z-a+1 > skMaxPick {
			return nil, errSkTooMany
		}
		for n := a; n <= z; n++ {
			seen[n] = true
		}
		if len(seen) > skMaxPick {
			return nil, errSkTooMany
		}
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out, nil
}

func skNumber(s string) (int, error) {
	if s == "" || len(s) > 5 {
		return 0, errSkBad
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errSkBad
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > skMaxSeatNumber {
		return 0, errSkBad
	}
	return n, nil
}

// skRanges writes sorted numbers as ranges: 3, 4, 5, 12 is "3–5, 12".
func skRanges(nums []int) string {
	nums = append([]int(nil), nums...)
	sort.Ints(nums)
	var parts []string
	for i := 0; i < len(nums); {
		j := i
		for j+1 < len(nums) && nums[j+1] <= nums[j]+1 {
			j++
		}
		if nums[j] == nums[i] {
			parts = append(parts, strconv.Itoa(nums[i]))
		} else {
			parts = append(parts, strconv.Itoa(nums[i])+"–"+strconv.Itoa(nums[j]))
		}
		i = j + 1
	}
	return strings.Join(parts, ", ")
}

// skSeatList writes seat numbers for a person: the numeric ones as ranges,
// the others ("12A") after them in natural order.
func skSeatList(numbers []string) string {
	var nums []int
	var other []string
	for _, s := range numbers {
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			nums = append(nums, n)
		} else {
			other = append(other, s)
		}
	}
	sort.Slice(other, func(i, j int) bool { return naturalLess(other[i], other[j]) })
	out := skRanges(nums)
	if len(other) > 0 {
		if out != "" {
			out += ", "
		}
		out += strings.Join(other, ", ")
	}
	return out
}

// naturalLess orders names the way people read them: "2" before "10",
// "Row 9" before "Row 10".
func naturalLess(a, b string) bool {
	for a != "" && b != "" {
		ca, ra := skChunk(a)
		cb, rb := skChunk(b)
		da, db := skIsDigit(ca[0]), skIsDigit(cb[0])
		switch {
		case da && db:
			na, nb := strings.TrimLeft(ca, "0"), strings.TrimLeft(cb, "0")
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
		case da != db:
			return da
		default:
			la, lb := strings.ToLower(ca), strings.ToLower(cb)
			if la != lb {
				return la < lb
			}
		}
		a, b = ra, rb
	}
	return len(a) < len(b)
}

func skIsDigit(c byte) bool { return c >= '0' && c <= '9' }

// skChunk cuts the leading run of digits or of non-digits off s.
func skChunk(s string) (chunk, rest string) {
	d := skIsDigit(s[0])
	i := 1
	for i < len(s) && skIsDigit(s[i]) == d {
		i++
	}
	return s[:i], s[i:]
}

// skCounts counts seats by what the screens may do with them.
type skCounts struct {
	Free, Closed, Taken int
}

func (c skCounts) total() int { return c.Free + c.Closed + c.Taken }

func (c *skCounts) add(status string) {
	switch status {
	case skStatusAvailable:
		c.Free++
	case skStatusUnavailable:
		c.Closed++
	default:
		c.Taken++
	}
}

// skRow is one row of a section with its seats in natural order.
type skRow struct {
	Name  string
	Seats []openapi.AdminSeatRow
	skCounts
}

// closedNumbers lists the numbers of the row's closed seats.
func (r skRow) closedNumbers() []string {
	var out []string
	for _, s := range r.Seats {
		if string(s.Status) == skStatusUnavailable {
			out = append(out, s.SeatNumber)
		}
	}
	return out
}

// numbers lists the numbers of every seat of the row.
func (r skRow) numbers() []string {
	out := make([]string, 0, len(r.Seats))
	for _, s := range r.Seats {
		out = append(out, s.SeatNumber)
	}
	return out
}

// skSection is one section of the hall with its rows in natural order.
type skSection struct {
	Name string
	Rows []skRow
	skCounts
}

// skGroup groups the seats of a date (kind seat only; standing places are
// never touched here) by section and row, both in natural order.
func skGroup(seats []openapi.AdminSeatRow) []skSection {
	type rowKey struct{ sec, row string }
	secIdx := map[string]int{}
	rowIdx := map[rowKey]int{}
	var secs []skSection
	for _, s := range seats {
		if string(s.Kind) != "seat" {
			continue
		}
		si, ok := secIdx[s.SectorName]
		if !ok {
			si = len(secs)
			secIdx[s.SectorName] = si
			secs = append(secs, skSection{Name: s.SectorName})
		}
		k := rowKey{s.SectorName, s.RowName}
		ri, ok := rowIdx[k]
		if !ok {
			ri = len(secs[si].Rows)
			rowIdx[k] = ri
			secs[si].Rows = append(secs[si].Rows, skRow{Name: s.RowName})
		}
		r := &secs[si].Rows[ri]
		r.Seats = append(r.Seats, s)
		r.add(string(s.Status))
		secs[si].add(string(s.Status))
	}
	for i := range secs {
		rows := secs[i].Rows
		for j := range rows {
			seatsOf := rows[j].Seats
			sort.SliceStable(seatsOf, func(a, b int) bool { return naturalLess(seatsOf[a].SeatNumber, seatsOf[b].SeatNumber) })
		}
		sort.SliceStable(rows, func(a, b int) bool { return naturalLess(rows[a].Name, rows[b].Name) })
	}
	sort.SliceStable(secs, func(a, b int) bool { return naturalLess(secs[a].Name, secs[b].Name) })
	return secs
}

// skTotals sums the counts of every section.
func skTotals(secs []skSection) skCounts {
	var c skCounts
	for _, s := range secs {
		c.Free += s.Free
		c.Closed += s.Closed
		c.Taken += s.Taken
	}
	return c
}

// skPlan is what a close or an open of some seats of a row would do.
type skPlan struct {
	// Keys are the seats that change.
	Keys []string
	// Already are the seats already in the asked state, Taken the held and
	// sold ones the action never touches.
	Already, Taken int
	// Missing are typed numbers the row has no seat for.
	Missing []int
}

// skMakePlan works out a close (skActClose: available seats become
// unavailable) or an open (skActOpen: unavailable seats become available) of
// the row's seats. pick nil means the whole row, else the typed numbers.
func skMakePlan(seats []openapi.AdminSeatRow, act string, pick []int) skPlan {
	want := map[int]bool{}
	for _, n := range pick {
		want[n] = true
	}
	found := map[int]bool{}
	from, to := skStatusAvailable, skStatusUnavailable
	if act == skActOpen {
		from, to = skStatusUnavailable, skStatusAvailable
	}
	var p skPlan
	for _, s := range seats {
		if string(s.Kind) != "seat" {
			continue
		}
		if pick != nil {
			n, err := strconv.Atoi(strings.TrimSpace(s.SeatNumber))
			if err != nil || !want[n] {
				continue
			}
			found[n] = true
		}
		switch string(s.Status) {
		case from:
			p.Keys = append(p.Keys, s.SeatKey)
		case to:
			p.Already++
		default:
			p.Taken++
		}
	}
	for _, n := range pick {
		if !found[n] {
			p.Missing = append(p.Missing, n)
		}
	}
	return p
}

// skSeatedSessions are the dates of an event whose seats can be closed: the
// same test as the dialog's own entry (isSeatedSession: a plan and not general
// admission, so a GA date with a zone plan is not one) and not cancelled, by
// start time.
func skSeatedSessions(sessions []openapi.SessionItem) []openapi.SessionItem {
	var out []openapi.SessionItem
	for _, s := range sessions {
		if isSeatedSession(s) && string(s.Status) != "cancelled" {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartAt.Before(out[j].StartAt) })
	return out
}

// skKeysHash names a set of seat keys: the same keys in any order give the
// same name, any other set (even of the same size) another one. "" is the
// empty set.
func skKeysHash(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	sorted := append([]string(nil), keys...)
	sort.Strings(sorted)
	h := sha256.New()
	for _, k := range sorted {
		h.Write([]byte(k))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// skBatchRequest is the seat batch of a plan.
func skBatchRequest(act string, keys []string) openapi.SeatBatchRequest {
	kind, status := "close", skStatusUnavailable
	if act == skActOpen {
		kind, status = "open", skStatusAvailable
	}
	req := openapi.SeatBatchRequest{Kind: kind, Changes: make([]openapi.SeatBatchChangeRequest, 0, len(keys))}
	for _, k := range keys {
		st := status
		req.Changes = append(req.Changes, openapi.SeatBatchChangeRequest{SeatKey: k, Status: &st})
	}
	return req
}
