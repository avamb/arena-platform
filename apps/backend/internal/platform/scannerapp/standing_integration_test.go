//go:build integration

// standing_integration_test.go — standing passes, controller names and
// replacing codes (migration 0268, spec 75) against a migrated database.
//
// Skips when DATABASE_URL is unset.
package scannerapp_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sessionchange"
)

// standingPass makes a standing pass of org with its code and a paired phone.
func standingPass(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, until *time.Time, now time.Time) (uuid.UUID, scannerapp.PairResult) {
	t.Helper()
	ctx := context.Background()
	id, err := scannerapp.CreatePass(ctx, pool, scannerapp.CreatePassParams{
		OrgID: org, ControllerName: " Olga ", Kind: scannerapp.PassKindStanding, ValidUntil: until, MaxDevices: 1,
	}, now)
	if err != nil {
		t.Fatalf("CreatePass: %v", err)
	}
	code, err := scannerapp.IssuePassCode(ctx, pool, org, id, nil, now)
	if err != nil {
		t.Fatalf("IssuePassCode: %v", err)
	}
	r, err := scannerapp.Pair(ctx, pool, pairParams(code.Code), now)
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	return id, r
}

func addDate(t *testing.T, pool *pgxpool.Pool, f orgFix, startIn time.Duration, status string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, pool, `INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, currency, currency_source, status)
	      VALUES ($1, $2, $3, now() + $4::interval, now() + $4::interval + interval '2 hours', 100, 'EUR', 'override', $5)`,
		id, f.event, f.venue, startIn, status)
	return id
}

func seenIDs(t *testing.T, pool *pgxpool.Pool, d scannerapp.Device, now time.Time) (list, socket []uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	rows, _, err := scannerapp.ListSessions(ctx, pool, d, now)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	for _, r := range rows {
		list = append(list, r.SessionID)
	}
	if socket, err = scannerapp.SocketSessions(ctx, pool, d, now); err != nil {
		t.Fatalf("SocketSessions: %v", err)
	}
	return list, socket
}

func TestStandingPass_Scope_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	a, b := newCopyFix(t, pool), newCopyFix(t, pool)
	passID, r := standingPass(t, pool, a.org, nil, now)
	d := r.Device
	if d.ControllerName != "Olga" {
		t.Fatalf("controller name = %q, want the name of the pass", d.ControllerName)
	}

	soon := addDate(t, pool, a.orgFix, 2*time.Hour, "scheduled")
	draft := addDate(t, pool, a.orgFix, 2*time.Hour, "draft")
	old := addDate(t, pool, a.orgFix, -40*24*time.Hour, "completed")
	recent := addDate(t, pool, a.orgFix, -5*24*time.Hour, "completed")
	deleted := addDate(t, pool, a.orgFix, 3*time.Hour, "scheduled")
	mustExec(t, pool, `UPDATE sessions SET deleted_at = now() WHERE id = $1`, deleted)
	external := addDate(t, pool, a.orgFix, 3*time.Hour, "scheduled")
	mustExec(t, pool, `UPDATE sessions SET sales_mode = 'external', external_ticket_url = 'https://example.com/x', external_seller_name = 'Partner' WHERE id = $1`, external)

	list, socket := seenIDs(t, pool, d, now)
	org := a.organizerDev(t, now)
	orgList, orgSocket := seenIDs(t, pool, org, now)
	if !slices.Equal(list, orgList) || !slices.Equal(socket, orgSocket) {
		t.Fatalf("a standing phone sees %v / %v, an organizer phone %v / %v", list, socket, orgList, orgSocket)
	}
	for _, id := range []uuid.UUID{soon, recent, a.session, a.session2} {
		if !slices.Contains(list, id) || !slices.Contains(socket, id) {
			t.Errorf("date %s is missing: %v / %v", id, list, socket)
		}
	}
	for name, id := range map[string]uuid.UUID{"draft": draft, "old": old, "deleted": deleted, "external": external, "foreign": b.session} {
		if slices.Contains(list, id) || slices.Contains(socket, id) {
			t.Errorf("the %s date is in the lists", name)
		}
		if _, err := scannerapp.GetSession(ctx, pool, d, id, now); !errors.Is(err, scannerapp.ErrSessionNotFound) {
			t.Errorf("GetSession of the %s date: %v", name, err)
		}
		if _, err := scannerapp.CopyPage(ctx, pool, []byte("key"), d, id, "", 0, now, scannerapp.ScanSinks{}); !errors.Is(err, scannerapp.ErrSessionNotFound) {
			t.Errorf("copy of the %s date: %v", name, err)
		}
	}

	t.Run("me lists the same dates", func(t *testing.T) {
		me, err := scannerapp.DescribeAt(ctx, pool, d, now)
		if err != nil || me.Pass == nil {
			t.Fatalf("DescribeAt = %+v, %v", me, err)
		}
		var got []uuid.UUID
		for _, s := range me.Pass.Sessions {
			if !s.AllTiers || s.TierIDs == nil || len(s.TierIDs) != 0 || s.SectorKeys != nil {
				t.Errorf("date in me = %+v", s)
			}
			got = append(got, s.SessionID)
		}
		if !slices.Equal(got, list) || me.Pass.Kind != "standing" || me.Pass.ValidUntil != nil || me.Pass.State != scannerapp.PassStateActive {
			t.Fatalf("me = %+v", me.Pass)
		}
	})

	t.Run("scan", func(t *testing.T) {
		scan := func(session uuid.UUID, code string) scannerapp.ScanResult {
			t.Helper()
			res, err := scannerapp.RecordScans(ctx, pool, d, []scannerapp.ScanInput{{ScanID: uuid.New(), Kind: scannerapp.ScanEntry,
				SessionIDs: []uuid.UUID{session}, Code: code, ScannedAt: testNow(), ClockSynced: true}}, scannerapp.ScanSinks{}, nil)
			if err != nil {
				t.Fatalf("RecordScans: %v", err)
			}
			return res[0]
		}
		_, code := a.ticket(t, a.session, &a.tier, "")
		if r := scan(a.session, code); r.Verdict != scannerapp.VerdictAdmitted || !r.Marked {
			t.Errorf("own ticket: %+v", r)
		}
		_, foreign := b.ticket(t, b.session, &b.tier, "")
		if r := scan(b.session, foreign); r.Reason != scannerapp.ScanReasonNotFound || r.Ticket != nil {
			t.Errorf("ticket of another organization: %+v", r)
		}
		// A category that a restricted gate refuses is sent to the open one.
		other := a.addTier(t, a.session, "Balcony")
		_, gate := a.passDev(t, "Balcony gate", a.session, []uuid.UUID{other}, now)
		_, code2 := a.ticket(t, a.session, &a.tier, "")
		res, err := scannerapp.RecordScans(ctx, pool, gate, []scannerapp.ScanInput{{ScanID: uuid.New(), Kind: scannerapp.ScanEntry,
			SessionIDs: []uuid.UUID{a.session}, Code: code2, ScannedAt: testNow(), ClockSynced: true}}, scannerapp.ScanSinks{}, nil)
		if err != nil || res[0].Reason != scannerapp.ScanReasonWrongGate || !slices.Contains(res[0].AllowedGates, "Olga") {
			t.Errorf("wrong gate: %+v, %v", res, err)
		}
	})

	t.Run("copy opens 24 hours before the window of the date", func(t *testing.T) {
		late := addDate(t, pool, a.orgFix, 60*time.Hour, "scheduled")
		s, err := scannerapp.GetSession(ctx, pool, d, late, now)
		if err != nil {
			t.Fatal(err)
		}
		opens := s.StartAt.Add(-scannerapp.PassWindowBefore - scannerapp.CopyLead)
		get := func(at time.Time) (scannerapp.Copy, error) {
			return scannerapp.CopyPage(ctx, pool, []byte("key"), d, late, "", 0, at, scannerapp.ScanSinks{})
		}
		if _, err := get(opens.Add(-time.Minute)); !errors.Is(err, scannerapp.ErrSessionNotFound) {
			t.Fatalf("before it: %v", err)
		}
		c, err := get(opens.Add(time.Minute))
		if err != nil {
			t.Fatalf("after it: %v", err)
		}
		if !c.ValidUntil.Equal(c.ServerTime.Add(scannerapp.CopyValidity)) {
			t.Errorf("copy of an endless pass is valid until %v, answered at %v", c.ValidUntil, c.ServerTime)
		}
		until := opens.Add(2 * time.Hour)
		if _, err := scannerapp.UpdatePass(ctx, pool, scannerapp.UpdatePassParams{OrgID: a.org, PassID: passID, ValidUntil: &until, Now: now}); err != nil {
			t.Fatal(err)
		}
		if c, err = get(opens.Add(time.Minute)); err != nil || !c.ValidUntil.Equal(until) {
			t.Errorf("copy = %v, %v, want the end of the pass %v", c.ValidUntil, err, until)
		}
		if _, err := scannerapp.UpdatePass(ctx, pool, scannerapp.UpdatePassParams{OrgID: a.org, PassID: passID, ClearValidUntil: true, Now: now}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a move of a date does not shift the pass", func(t *testing.T) {
		until := now.Add(100 * 24 * time.Hour)
		if _, err := scannerapp.UpdatePass(ctx, pool, scannerapp.UpdatePassParams{OrgID: a.org, PassID: passID, ValidUntil: &until, Now: now}); err != nil {
			t.Fatal(err)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		was, err := sessionchange.Load(ctx, tx, soon, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET start_at = start_at + interval '7 days', end_at = end_at + interval '7 days' WHERE id = $1`, soon); err != nil {
			t.Fatal(err)
		}
		if _, err := sessionchange.Apply(ctx, tx, sessionchange.Input{SessionID: soon, Old: was.State}); err != nil {
			t.Fatal(err)
		}
		var from, to time.Time
		if err := tx.QueryRow(ctx, `SELECT valid_from, valid_until FROM scanner_passes WHERE id = $1`, passID).Scan(&from, &to); err != nil {
			t.Fatal(err)
		}
		if !from.Equal(now) || !to.Equal(until) {
			t.Fatalf("window = %v - %v, want %v - %v", from, to, now, until)
		}
	})

	t.Run("an expired and a turned-off pass", func(t *testing.T) {
		end := now.Add(time.Hour)
		id, exp := standingPass(t, pool, a.org, &end, now)
		at := end.Add(time.Minute)
		if got, err := scannerapp.Authenticate(ctx, pool, exp.AccessToken, end); err == nil && got.State != scannerapp.StateUploadOnly {
			t.Errorf("at the end: %+v", got)
		}
		if _, err := scannerapp.IssuePassCode(ctx, pool, a.org, id, nil, at); !errors.Is(err, scannerapp.ErrPassWindowEnded) {
			t.Errorf("new link after the end: %v", err)
		}
		got, err := scannerapp.DeviceByID(ctx, pool, exp.Device.ID, at)
		if err != nil || got.State != scannerapp.StateUploadOnly {
			t.Errorf("after the end: %+v, %v", got, err)
		}
		if _, err := scannerapp.DeviceByID(ctx, pool, exp.Device.ID, end.Add(scannerapp.PassUploadGrace)); !errors.Is(err, scannerapp.ErrAccessEnded) {
			t.Errorf("after the upload term: %v", err)
		}
		// An endless pass closes only when it is turned off.
		id2, r2 := standingPass(t, pool, a.org, nil, now)
		if got, err := scannerapp.DeviceByID(ctx, pool, r2.Device.ID, now.Add(5*365*24*time.Hour)); err != nil || got.State != scannerapp.StateActive {
			t.Errorf("an endless pass in five years: %+v, %v", got, err)
		}
		if _, err := scannerapp.DisablePass(ctx, pool, a.org, id2, nil, now); err != nil {
			t.Fatal(err)
		}
		if got, err := scannerapp.DeviceByID(ctx, pool, r2.Device.ID, now); err != nil || got.State != scannerapp.StateUploadOnly {
			t.Errorf("turned off: %+v, %v", got, err)
		}
	})
}

func TestStandingPass_Rules_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	a := newOrg(t, pool)
	dates := []scannerapp.CreatePassSession{{SessionID: a.session}}
	if _, err := scannerapp.CreatePass(ctx, pool, scannerapp.CreatePassParams{OrgID: a.org, Label: "x", Kind: scannerapp.PassKindStanding, MaxDevices: 1, Sessions: dates}, now); !errors.Is(err, scannerapp.ErrStandingScope) {
		t.Errorf("standing with dates: %v", err)
	}
	past := now.Add(-time.Hour)
	if _, err := scannerapp.CreatePass(ctx, pool, scannerapp.CreatePassParams{OrgID: a.org, Label: "x", Kind: scannerapp.PassKindStanding, MaxDevices: 1, ValidUntil: &past}, now); !errors.Is(err, scannerapp.ErrInvalidPass) {
		t.Errorf("standing that ended before it started: %v", err)
	}
	id, r := standingPass(t, pool, a.org, nil, now)
	upd := func(p scannerapp.UpdatePassParams) error {
		p.OrgID, p.PassID, p.Now = a.org, id, now
		_, err := scannerapp.UpdatePass(ctx, pool, p)
		return err
	}
	if err := upd(scannerapp.UpdatePassParams{Sessions: &dates}); !errors.Is(err, scannerapp.ErrStandingScope) {
		t.Errorf("dates on a standing pass: %v", err)
	}
	if err := upd(scannerapp.UpdatePassParams{ControllerName: ptr("  ")}); !errors.Is(err, scannerapp.ErrInvalidPass) {
		t.Errorf("blank name: %v", err)
	}
	if err := upd(scannerapp.UpdatePassParams{ControllerName: ptr("Boris")}); err != nil {
		t.Fatal(err)
	}
	p, err := scannerapp.GetPass(ctx, pool, a.org, id, now)
	if err != nil || p.Label != "Boris" || p.ControllerName == nil || *p.ControllerName != "Boris" || len(p.Devices) != 1 ||
		p.Devices[0].ControllerName != "Boris" || len(p.Sessions) != 0 {
		t.Fatalf("renamed pass = %+v, %v", p, err)
	}
	if d, err := scannerapp.DeviceByID(ctx, pool, r.Device.ID, now); err != nil || d.ControllerName != "Boris" {
		t.Errorf("renamed device = %+v, %v", d, err)
	}
	list, err := scannerapp.ListPasses(ctx, pool, a.org, &a.event, now)
	if err != nil || len(list) != 1 || list[0].ID != id {
		t.Errorf("passes of the event = %+v, %v", list, err)
	}
	std, _ := standardPass(t, pool, a, "Gate", now.Add(-time.Hour), now.Add(time.Hour), 1, now)
	if _, err := scannerapp.UpdatePass(ctx, pool, scannerapp.UpdatePassParams{OrgID: a.org, PassID: std, ClearValidUntil: true, Now: now}); !errors.Is(err, scannerapp.ErrInvalidWindow) {
		t.Errorf("a standard pass without an end: %v", err)
	}
}

func TestReplacingPassCode_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	a := newOrg(t, pool)
	passID, code := standardPass(t, pool, a, "Door", now.Add(-time.Hour), now.Add(5*time.Hour), 1, now)
	first, err := scannerapp.Pair(ctx, pool, pairParams(code), now)
	if err != nil {
		t.Fatal(err)
	}
	// An ordinary new link replaces nobody.
	plain, err := scannerapp.IssuePassCode(ctx, pool, a.org, passID, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scannerapp.Pair(ctx, pool, pairParams(plain.Code), now); !errors.Is(err, scannerapp.ErrPassFull) {
		t.Fatalf("ordinary link on a full pass: %v", err)
	}
	repl, err := scannerapp.IssueReplacingPassCode(ctx, pool, a.org, passID, nil, now)
	if err != nil || !repl.ReplaceDevice {
		t.Fatalf("IssueReplacingPassCode = %+v, %v", repl, err)
	}
	if _, err := scannerapp.Authenticate(ctx, pool, first.AccessToken, now); err != nil {
		t.Fatalf("the old phone before the new one is paired: %v", err)
	}

	// Two phones open the link at once: one takes the place, the other finds
	// the pass full; the winner is not thrown out by the second.
	var wg sync.WaitGroup
	results := make([]scannerapp.PairResult, 2)
	errs := make([]error, 2)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = scannerapp.Pair(ctx, pool, pairParams(repl.Code), now)
		}()
	}
	wg.Wait()
	win := 0
	if errs[0] != nil {
		win = 1
	}
	if errs[win] != nil || !errors.Is(errs[1-win], scannerapp.ErrPassFull) {
		t.Fatalf("errors = %v", errs)
	}
	if got := results[win].ReplacedDevices; len(got) != 1 || got[0] != first.Device.ID {
		t.Fatalf("replaced = %v, want %v", got, first.Device.ID)
	}
	if _, err := scannerapp.Authenticate(ctx, pool, first.AccessToken, now); !errors.Is(err, scannerapp.ErrRevoked) {
		t.Errorf("the replaced phone: %v", err)
	}
	if _, err := scannerapp.Authenticate(ctx, pool, results[win].AccessToken, now); err != nil {
		t.Errorf("the new phone: %v", err)
	}
	var reason string
	if err := pool.QueryRow(ctx, `SELECT revoke_reason FROM scanner_devices WHERE id = $1`, first.Device.ID).Scan(&reason); err != nil || reason != scannerapp.ReasonDeviceReplaced {
		t.Errorf("revoke reason = %q, %v", reason, err)
	}
}

// A permanent controller's phone may lie unused between two events; revoking
// still cuts it off at once.
func TestStandingPass_IdlePhoneKeepsItsConnection_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	f := newOrg(t, pool)
	idle := now.Add(60 * 24 * time.Hour)
	expired := func(t *testing.T, r scannerapp.PairResult, at time.Time) {
		t.Helper()
		var re *scannerapp.RevokedError
		if _, err := scannerapp.Refresh(ctx, pool, r.RefreshToken, at); !errors.As(err, &re) || re.Reason != scannerapp.ReasonRefreshExpired {
			t.Fatalf("Refresh = %v, want refresh_expired", err)
		}
	}

	pass, phone := standingPass(t, pool, f.org, nil, now)
	if !phone.RefreshExpiresAt.Equal(now.Add(scannerapp.StandingRefreshTokenTTL)) {
		t.Fatalf("paired until %v", phone.RefreshExpiresAt)
	}
	ov, err := scannerapp.ReadOverview(ctx, pool, f.org, nil, idle)
	if err != nil || len(ov.Standing) != 1 || ov.Standing[0].PhonesConnected != 1 {
		t.Fatalf("overview after 60 days = %+v, %v", ov.Standing, err)
	}
	next, err := scannerapp.Refresh(ctx, pool, phone.RefreshToken, idle)
	if err != nil {
		t.Fatalf("Refresh after 60 idle days: %v", err)
	}
	if !next.RefreshExpiresAt.Equal(idle.Add(scannerapp.StandingRefreshTokenTTL)) || !next.AccessExpiresAt.Equal(idle.Add(scannerapp.AccessTokenTTL)) {
		t.Fatalf("renewed = %+v", next)
	}
	if _, err := scannerapp.DisablePass(ctx, pool, f.org, pass, nil, idle); err != nil {
		t.Fatal(err)
	}
	if d, err := scannerapp.Authenticate(ctx, pool, next.AccessToken, idle); err == nil && d.State == scannerapp.StateActive {
		t.Fatal("a turned off pass still checks tickets")
	}

	_, late := standingPass(t, pool, f.org, nil, now)
	expired(t, late, now.Add(scannerapp.StandingRefreshTokenTTL))

	_, code := standardPass(t, pool, f, "Gate", now, idle.Add(24*time.Hour), 1, now)
	standard, err := scannerapp.Pair(ctx, pool, pairParams(code), now)
	if err != nil {
		t.Fatal(err)
	}
	if !standard.RefreshExpiresAt.Equal(now.Add(scannerapp.RefreshTokenTTL)) {
		t.Fatalf("standard phone until %v", standard.RefreshExpiresAt)
	}
	expired(t, standard, idle)
	expired(t, pairOrganizer(t, pool, f.org, organizer(t, pool, f.org), now), idle)
}
