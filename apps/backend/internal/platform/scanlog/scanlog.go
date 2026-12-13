// Package scanlog is the scan log of a date as a CSV (spec 69 MA-1B): one line
// for every record of the door-control app (entries, exits, undos, manual
// marks and controller decisions; the questions that only checked a ticket
// are left out) and one for the first admission of each ticket recorded
// outside the app (MACS, the old scanner), by time in the venue's zone.
//
// The file never carries an e-mail or a phone. The holder's name is a column
// only when the caller is organizer-level AND the date is still inside the
// names window (the end of the date plus scannerapp.NamesEraseAfterEnd, the
// same cutoff as the offline copy); otherwise the column is absent, not
// empty. Header labels are localized through csvexport like the guest list;
// the values (kind, verdict, reason, source) stay as the API spells them.
package scanlog

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/csvexport"
)

// MaxRows is the longest log built; a date with more records is refused.
const MaxRows = 50_000

// ErrTooManyRows is returned when the date has more than MaxRows lines.
var ErrTooManyRows = errors.New("scanlog: too many rows")

// NamesEraseAfterEnd is how long after the end of the date a name may still
// be shown: the same two hours as the names of the offline copy
// (scannerapp.NamesEraseAfterEnd).
const NamesEraseAfterEnd = 2 * time.Hour

// NamesAllowed says whether the holder's name may be in the log of a date that
// ends at endAt, read at now by a caller who is organizer-level or not.
func NamesAllowed(organizerLevel bool, endAt, now time.Time) bool {
	return organizerLevel && now.Before(endAt.Add(NamesEraseAfterEnd))
}

// Columns are the columns of the log; ColGuest is added after them when the
// names are allowed.
var Columns = []csvexport.Column{
	csvexport.ColTime, csvexport.ColRecordKind, csvexport.ColVerdict, csvexport.ColReason,
	csvexport.ColTicket, csvexport.ColOrderNumber, csvexport.ColCategory,
	csvexport.ColSector, csvexport.ColRow, csvexport.ColSeat,
	csvexport.ColGate, csvexport.ColController, csvexport.ColDevice, csvexport.ColSource,
	csvexport.ColOffline, csvexport.ColConflict,
}

// Querier is the part of gen.Queries the log reads.
type Querier interface {
	ListScanLogRows(ctx context.Context, orgID, sessionID uuid.UUID, withNames bool, limit int32) ([]gen.ScanLogRow, error)
}

// Options says what to build.
type Options struct {
	OrgID     uuid.UUID
	SessionID uuid.UUID
	Locale    string
	// Loc is the venue's zone; nil is UTC.
	Loc *time.Location
	// WithNames adds the holder's name. The caller has applied NamesAllowed.
	WithNames bool
	// MaxRows lowers the cap; <= 0 means MaxRows.
	MaxRows int64
}

// File is a built log.
type File struct {
	Body []byte
	Rows int
}

// ContentType is the media type of the file.
const ContentType = "text/csv; charset=utf-8"

// timeLayout is the time column: the venue's clock with seconds, because two
// records of one gate are often a second apart.
const timeLayout = "2006-01-02 15:04:05"

// Build reads the log of a date of the organization and writes the CSV.
func Build(ctx context.Context, q Querier, o Options) (File, error) {
	limit := o.MaxRows
	if limit <= 0 || limit > MaxRows {
		limit = MaxRows
	}
	rows, err := q.ListScanLogRows(ctx, o.OrgID, o.SessionID, o.WithNames, int32(limit+1)) //nolint:gosec // bounded by MaxRows
	if err != nil {
		return File{}, err
	}
	if int64(len(rows)) > limit {
		return File{}, ErrTooManyRows
	}
	locale := o.Locale
	if locale == "" {
		locale = csvexport.DefaultLocale
	}
	cols := Columns
	if o.WithNames {
		cols = append(append([]csvexport.Column{}, Columns...), csvexport.ColGuest)
	}
	var buf bytes.Buffer
	w := csvexport.NewWriter(&buf)
	if err := w.WriteHeader(csvexport.Header(locale, cols...)); err != nil {
		return File{}, err
	}
	for _, r := range rows {
		if err := w.WriteRow(Cells(r, o.Loc, o.WithNames)...); err != nil {
			return File{}, err
		}
	}
	if err := w.Flush(); err != nil {
		return File{}, err
	}
	return File{Body: buf.Bytes(), Rows: len(rows)}, nil
}

// Cells renders one line in the order of Columns (and the name last).
func Cells(r gen.ScanLogRow, loc *time.Location, withNames bool) []csvexport.Cell {
	if loc == nil {
		loc = time.UTC
	}
	cells := []csvexport.Cell{
		// allow:timeformat: a spreadsheet time column in the venue's zone, not an API timestamp.
		csvexport.Text(r.At.In(loc).Format(timeLayout)),
		csvexport.Text(r.Kind),
		csvexport.Text(r.Verdict),
		csvexport.Text(r.Reason),
		numberText(r.TicketNumber),
		numberText(r.OrderNumber),
		csvexport.TextPtr(r.Category),
		csvexport.TextPtr(r.SeatSector),
		csvexport.TextPtr(r.SeatRow),
		csvexport.TextPtr(r.SeatNumber),
		csvexport.TextPtr(r.Gate),
		csvexport.TextPtr(r.ControllerName),
		csvexport.TextPtr(r.DeviceLabel),
		csvexport.Text(r.Source),
		csvexport.YesNo(r.Offline),
		csvexport.YesNo(r.Conflict),
	}
	if withNames {
		cells = append(cells, csvexport.TextPtr(r.HolderName))
	}
	return cells
}

// numberText is an identifier written as text, so a spreadsheet never turns a
// long number into a float.
func numberText(n *int64) csvexport.Cell {
	if n == nil {
		return csvexport.Cell{}
	}
	return csvexport.Text(strconv.FormatInt(*n, 10))
}

var unsafeName = regexp.MustCompile(`[^a-z0-9._-]+`)

// FileName is scan-log_<event slug or "session">_<date in the venue's zone>.csv.
func FileName(slug string, start time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	s := strings.ToLower(strings.TrimSpace(slug))
	s = strings.Trim(unsafeName.ReplaceAllString(s, "-"), "-.")
	if s == "" {
		s = "session"
	}
	if len(s) > 80 {
		s = s[:80]
	}
	// allow:timeformat: a calendar date in a file name, in the venue's zone.
	return "scan-log_" + s + "_" + start.In(loc).Format("2006-01-02") + ".csv"
}

// Location resolves a venue's zone; an unknown or empty one is UTC.
func Location(tz *string) *time.Location {
	if tz == nil || *tz == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(*tz)
	if err != nil {
		return time.UTC
	}
	return loc
}
