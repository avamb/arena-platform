//go:build integration

package himports

// A source=arena bundle that names an existing session and leaves day and
// time out keeps the stored start and end; one that gives a start without an
// end keeps the length. The dry run answers the same.

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
)

type sessionTimes struct {
	Start, End, SalesEnd time.Time
	Doors                *time.Time
	Venue                uuid.UUID
	Changes, Letters     int
}

func readTimes(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) sessionTimes {
	t.Helper()
	var s sessionTimes
	if err := pool.QueryRow(context.Background(), `
		SELECT s.start_at, s.end_at, s.sales_end_at, s.doors_open_at, s.venue_id,
		       (SELECT count(*) FROM session_changes c WHERE c.session_id = s.id),
		       (SELECT count(*) FROM worker_jobs j WHERE j.job_type = 'session.change_email'
		           AND j.payload->>'change_id' IN (SELECT c.id::text FROM session_changes c WHERE c.session_id = s.id))
		FROM sessions s WHERE s.id = $1`, id).
		Scan(&s.Start, &s.End, &s.SalesEnd, &s.Doors, &s.Venue, &s.Changes, &s.Letters); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s sessionTimes) equal(o sessionTimes) bool {
	doors := (s.Doors == nil) == (o.Doors == nil) && (s.Doors == nil || s.Doors.Equal(*o.Doors))
	return s.Start.Equal(o.Start) && s.End.Equal(o.End) && s.SalesEnd.Equal(o.SalesEnd) && doors &&
		s.Venue == o.Venue && s.Changes == o.Changes && s.Letters == o.Letters
}

func dryDefault(r ImportDryRunResponse, name string) string {
	for _, d := range r.Defaults {
		if d.Name == name {
			return d.Value
		}
	}
	return ""
}

func TestEventBundle_ExistingSessionKeepsItsTimes(t *testing.T) {
	pool := import517Pool(t)
	ctx := context.Background()
	f := newBundle525Fixture(t, ctx, pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)

	create := f.payload()
	create.ActionEvent.EndTime = "23:00" // six hours after 17:00
	doors := "2026-04-26T14:30:00Z"
	create.ActionEvent.DoorsOpenTime = &doors
	rec, created := f.call(h, create)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	defer f.seedPaidTicket(ctx, t, created.SessionID, created.EventID)()
	if _, err := pool.Exec(ctx, `UPDATE organizations SET contact_email = 'org-keep@example.com' WHERE id = $1`, f.orgID); err != nil {
		t.Fatal(err)
	}
	before := readTimes(t, pool, created.SessionID)
	if before.End.Sub(before.Start) != 6*time.Hour {
		t.Fatalf("length = %s", before.End.Sub(before.Start))
	}

	keep := func() bil24compat.ImportSessionRequest {
		p := f.payload()
		p.ExternalRef = ""
		p.ActionEvent = bil24compat.ImportSessionActionEvent{ArenaSessionID: created.SessionID.String(), Currency: p.ActionEvent.Currency}
		p.Venue = bil24compat.ImportSessionVenue{}
		return p
	}
	report := dryRun(t, f, h, keep())
	if !report.Valid || dryDefault(report, "start_time") != "" || dryDefault(report, "session_end_time") != "" {
		t.Fatalf("dry run without times = valid %v errors %+v defaults %+v", report.Valid, report.Errors, report.Defaults)
	}
	if rec, _ = f.call(h, keep()); rec.Code != http.StatusOK {
		t.Fatalf("without times: %d %s", rec.Code, rec.Body.String())
	}
	if after := readTimes(t, pool, created.SessionID); !after.equal(before) {
		t.Fatalf("a bundle without times changed the session: %+v, was %+v", after, before)
	}

	// The stored start is the one that counts, not the one of the bundle that
	// created the session.
	if _, err := pool.Exec(ctx, `UPDATE sessions SET start_at = start_at + interval '5 days', end_at = end_at + interval '5 days' WHERE id = $1`, created.SessionID); err != nil {
		t.Fatal(err)
	}
	moved := readTimes(t, pool, created.SessionID)
	if rec, _ = f.call(h, keep()); rec.Code != http.StatusOK {
		t.Fatalf("after a move: %d %s", rec.Code, rec.Body.String())
	}
	if after := readTimes(t, pool, created.SessionID); !after.equal(moved) {
		t.Fatalf("a bundle without times moved the session: %+v, was %+v", after, moved)
	}

	// A new start without an end keeps the length.
	move := keep()
	move.ActionEvent.Day, move.ActionEvent.Time = "10.05.2026", "12:00"
	report = dryRun(t, f, h, move)
	end, err := time.Parse(time.RFC3339, dryDefault(report, "session_end_time"))
	if !report.Valid || err != nil {
		t.Fatalf("dry run of a move = valid %v errors %+v defaults %+v", report.Valid, report.Errors, report.Defaults)
	}
	if rec, _ = f.call(h, move); rec.Code != http.StatusOK {
		t.Fatalf("move: %d %s", rec.Code, rec.Body.String())
	}
	after := readTimes(t, pool, created.SessionID)
	if after.End.Sub(after.Start) != 6*time.Hour || !after.End.Equal(end) || after.Start.Equal(moved.Start) || after.Changes != 1 || after.Letters != 1 {
		t.Fatalf("after the move = %+v, the dry run announced the end %s", after, end)
	}

	// A half of the pair, an end without a start and a new session without a
	// day are refused, by the import and by the dry run.
	for name, c := range map[string]struct {
		edit func(*bil24compat.ImportSessionRequest)
		code string
	}{
		"time without day":  {func(p *bil24compat.ImportSessionRequest) { p.ActionEvent.Time = "12:00" }, "import.invalid_start_time"},
		"end without start": {func(p *bil24compat.ImportSessionRequest) { p.ActionEvent.EndTime = "23:00" }, "import.end_time_invalid"},
		"a new session": {func(p *bil24compat.ImportSessionRequest) {
			*p = f.payload()
			p.ExternalRef = "keep-new-" + uuid.NewString()[:8]
			p.ActionEvent.Day, p.ActionEvent.Time = "", ""
		}, "import.invalid_start_time"},
	} {
		p := keep()
		c.edit(&p)
		if rec, _ := f.call(h, p); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), c.code) {
			t.Errorf("%s: %d %s, want 422 %s", name, rec.Code, rec.Body.String(), c.code)
		}
		if r := dryRun(t, f, h, p); r.Valid || len(r.Errors) == 0 || r.Errors[0].Code != c.code {
			t.Errorf("%s, dry run: %+v", name, r.Errors)
		}
	}
	if last := readTimes(t, pool, created.SessionID); !last.equal(after) {
		t.Fatalf("a refused bundle changed the session: %+v", last)
	}
}

// A currency the import may not change (tickets are sold) is a warning, and the
// rest of the bundle is written.
func TestEventBundle_LockedCurrencyIsAWarning(t *testing.T) {
	pool := import517Pool(t)
	ctx := context.Background()
	f := newBundle525Fixture(t, ctx, pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)
	rec, created := f.call(h, f.payload())
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	defer f.seedPaidTicket(ctx, t, created.SessionID, created.EventID)()
	p := f.payload()
	p.ActionEvent.Currency = "CZK"
	if rec, _ = f.call(h, p); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), WarnCurrencyLocked) {
		t.Fatalf("locked currency: %d %s", rec.Code, rec.Body.String())
	}
}
