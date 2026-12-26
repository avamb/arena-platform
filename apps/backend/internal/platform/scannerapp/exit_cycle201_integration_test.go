//go:build integration

package scannerapp_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sessionchange"
)

func TestExitCycle201_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	f := newCopyFix(t, pool)
	_, d := f.passDev(t, "Exit test", f.session, nil, testNow())
	ticket, code := f.ticket(t, f.session, &f.tier, "")
	scan := func(kind, want string, mark, inside bool) {
		t.Helper()
		res, err := scannerapp.RecordScans(ctx, pool, d, []scannerapp.ScanInput{{ScanID: uuid.New(), Kind: kind, SessionIDs: []uuid.UUID{f.session}, Code: code, ScannedAt: testNow(), ClockSynced: true}}, scannerapp.ScanSinks{}, nil)
		if err != nil || len(res) != 1 {
			t.Fatalf("%s: %v", kind, err)
		}
		r := res[0]
		var actual bool
		if err = pool.QueryRow(ctx, "SELECT inside FROM scanner_ticket_states WHERE ticket_id=$1", ticket).Scan(&actual); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %s %s marked=%t inside=%t", kind, r.Verdict, r.Reason, r.Marked, actual)
		if r.Reason != want || r.Marked != mark || (r.Verdict == scannerapp.VerdictAdmitted) != mark || actual != inside || r.Conflict {
			t.Errorf("unexpected result for %s", kind)
		}
	}
	mustExec(t, pool, "UPDATE ticket_tiers SET is_addon=true, admits=false WHERE id=$1", f.tier)
	scan(scannerapp.ScanEntry, "not_admission_ticket", false, false)
	mustExec(t, pool, "UPDATE ticket_tiers SET admits=true WHERE id=$1", f.tier)
	scan(scannerapp.ScanEntry, "", true, true)
	scan(scannerapp.ScanExit, "exit_disabled", false, true)
	mustExec(t, pool, "UPDATE sessions SET scan_exit_enabled=true WHERE id=$1", f.session)
	scan(scannerapp.ScanExit, "", true, false)
	scan(scannerapp.ScanExit, "not_inside", false, false)
	scan(scannerapp.ScanEntry, "", true, true)
	scan(scannerapp.ScanEntry, "already_used", false, true)
}

func TestScannerMove201_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	f := newCopyFix(t, pool)
	now := testNow()
	id, _ := f.passDev(t, "active", f.session, nil, now)
	revoked, _ := f.passDev(t, "revoked", f.session, nil, now)
	mustExec(t, pool, "UPDATE scanner_passes SET revoked_at=now() WHERE id=$1", revoked)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for _, days := range []int{7, -7} {
		old, err := sessionchange.Load(ctx, tx, f.session, true)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, `UPDATE sessions SET start_at=start_at+$2*interval '1 day',end_at=end_at+$2*interval '1 day' WHERE id=$1`, f.session, days)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = sessionchange.Apply(ctx, tx, sessionchange.Input{SessionID: f.session, Old: old.State}); err != nil {
			t.Fatal(err)
		}
		for _, pass := range []uuid.UUID{id, revoked} {
			var from, until time.Time
			if err = tx.QueryRow(ctx, "SELECT valid_from,valid_until FROM scanner_passes WHERE id=$1", pass).Scan(&from, &until); err != nil {
				t.Fatal(err)
			}
			delta := time.Duration(0)
			if days > 0 && pass == id {
				delta = 7 * 24 * time.Hour
			}
			if !from.Equal(now.Add(delta-time.Hour)) || !until.Equal(now.Add(delta+5*time.Hour)) {
				t.Fatalf("wrong pass window %s %s", from, until)
			}
		}
	}
}
