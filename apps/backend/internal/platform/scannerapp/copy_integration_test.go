//go:build integration

// copy_integration_test.go — the offline copy and its change journal
// (migration 0232, spec 69 MA-15) against a migrated database: the cursor
// never loses a row of transactions that commit out of order, every journal
// trigger writes its row (and the noise does not), the scope of a device on
// a date, paging, staleness, the download limit and the audit row; plus the
// MA-14 fix that a ticket without a category passes a pass of one category.
//
// Skips when DATABASE_URL is unset. Run with -p 1: the journal bound is the
// xmin of the whole cluster, so the tests poll instead of expecting a row at
// once.
package scannerapp_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// cpFix is an organization (see newOrg) with tickets, cleaned up before the
// organization.
type cpFix struct {
	orgFix
	pool    *pgxpool.Pool
	samples []uuid.UUID
}

func newCopyFix(t *testing.T, pool *pgxpool.Pool) *cpFix {
	t.Helper()
	f := &cpFix{orgFix: newOrg(t, pool), pool: pool}
	// These fixtures exercise live entry, except tests that override the schedule.
	mustExec(t, pool, "UPDATE sessions SET doors_open_at=now()-interval '1 hour' WHERE id IN ($1,$2)", f.session, f.session2)
	t.Cleanup(func() {
		ctx := context.Background()
		sessions := `(SELECT s.id FROM sessions s JOIN events e ON e.id = s.event_id WHERE e.org_id = $1)`
		for _, s := range []string{
			`DELETE FROM scanner_ticket_states WHERE org_id = $1`,
			`DELETE FROM scanner_scans WHERE org_id = $1`,
			`DELETE FROM scan_events WHERE org_id = $1`,
			`DELETE FROM scanner_devices WHERE org_id = $1`,
			`DELETE FROM session_sample_barcodes WHERE session_id IN ` + sessions,
			`DELETE FROM barcodes WHERE ticket_id IN (SELECT id FROM tickets WHERE session_id IN ` + sessions + `)`,
			`DELETE FROM tickets WHERE session_id IN ` + sessions,
			`DELETE FROM complimentary_issuances WHERE org_id = $1`,
			`DELETE FROM audit_events WHERE metadata->>'org_id' = $1::text`,
		} {
			if _, err := pool.Exec(ctx, s, f.org); err != nil {
				t.Logf("cleanup %q: %v", s, err)
			}
		}
		if _, err := pool.Exec(ctx, `DELETE FROM barcodes WHERE id = ANY($1)`, f.samples); err != nil {
			t.Logf("cleanup samples: %v", err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM scanner_copy_journal WHERE session_id IN `+sessions, f.org); err != nil {
			t.Logf("cleanup journal: %v", err)
		}
	})
	return f
}

// addTier adds a category to a date of the fixture.
func (f *cpFix) addTier(t *testing.T, session uuid.UUID, name string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.pool, `INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, currency) VALUES ($1, $2, $3, 'fixed', 'EUR')`, id, session, name)
	return id
}

// ticket makes an invitation ticket of the date (tier nil: without a
// category) with a platform barcode, and returns it with the code.
func (f *cpFix) ticket(t *testing.T, session uuid.UUID, tier *uuid.UUID, holder string) (uuid.UUID, string) {
	t.Helper()
	issuance, ticket := uuid.New(), uuid.New()
	mustExec(t, f.pool, `INSERT INTO complimentary_issuances (id, org_id, session_id, tier_id, qty, batch_id) VALUES ($1, $2, $3, $4, 1, $5)`,
		issuance, f.org, session, tier, "ma15-"+issuance.String())
	var h *string
	if holder != "" {
		h = &holder
	}
	mustExec(t, f.pool, `INSERT INTO tickets (id, session_id, tier_id, status, complimentary_issuance_id, issued_at, holder_name)
	           VALUES ($1, $2, $3, 'active', $4, now(), $5)`, ticket, session, tier, issuance, h)
	code := "MA15-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	mustExec(t, f.pool, `INSERT INTO barcodes (authority_id, external_ref, ticket_id, status) VALUES ($1, $2, $3, 'active')`,
		authority(t, f.pool, "platform"), code, ticket)
	return ticket, code
}

func authority(t *testing.T, pool *pgxpool.Pool, kind string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(), `SELECT id FROM barcode_authorities WHERE type = $1 ORDER BY created_at LIMIT 1`, kind).Scan(&id); err != nil {
		t.Fatalf("%s authority: %v", kind, err)
	}
	return id
}

// organizerDev makes an organizer device of the fixture.
func (f *cpFix) organizerDev(t *testing.T, now time.Time) scannerapp.Device {
	t.Helper()
	u := newUser(t, f.pool)
	addMember(t, f.pool, u, f.org, "organizer")
	d, _, err := scannerapp.CreateOrganizerDevice(context.Background(), f.pool, scannerapp.DeviceParams{
		OrgID: f.org, UserID: u, Label: "Office", Platform: scannerapp.PlatformIOS,
	}, now)
	if err != nil {
		t.Fatalf("CreateOrganizerDevice: %v", err)
	}
	return d
}

// passDev makes a standard pass (open now) of the date and a device of it.
// tiers nil: every category.
func (f *cpFix) passDev(t *testing.T, label string, session uuid.UUID, tiers []uuid.UUID, now time.Time) (uuid.UUID, scannerapp.Device) {
	t.Helper()
	ctx := context.Background()
	passID, err := scannerapp.CreatePass(ctx, f.pool, scannerapp.CreatePassParams{
		OrgID: f.org, Label: label, Kind: scannerapp.PassKindStandard,
		ValidFrom: ptr(now.Add(-time.Hour)), ValidUntil: ptr(now.Add(5 * time.Hour)), MaxDevices: 5,
		Sessions: []scannerapp.CreatePassSession{{SessionID: session, TierIDs: tiers}},
	}, now)
	if err != nil {
		t.Fatalf("CreatePass: %v", err)
	}
	d, _, err := scannerapp.CreatePassDevice(ctx, f.pool, scannerapp.DeviceParams{
		OrgID: f.org, PassID: passID, Label: label + " phone", Platform: scannerapp.PlatformAndroid,
	}, now)
	if err != nil {
		t.Fatalf("CreatePassDevice: %v", err)
	}
	return passID, d
}

// journalMark is the last journal id now; journalSince lists the tickets of
// the rows of a date written after a mark (uuid.Nil for a samples row), in
// order.
func journalMark(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(context.Background(), `SELECT COALESCE(max(id), 0) FROM scanner_copy_journal`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func journalSince(t *testing.T, pool *pgxpool.Pool, session uuid.UUID, mark int64) []uuid.UUID {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT COALESCE(ticket_id, '00000000-0000-0000-0000-000000000000'::uuid) FROM scanner_copy_journal
		  WHERE session_id = $1 AND id > $2 ORDER BY id`, session, mark)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// drain reads changes until has_more is false and returns the last cursor.
func drain(t *testing.T, pool *pgxpool.Pool, d scannerapp.Device, session uuid.UUID, cursor string, now time.Time) string {
	t.Helper()
	for i := 0; i < 100; i++ {
		cs, err := scannerapp.Changes(context.Background(), pool, copyKey, d, session, cursor, 0, now, nil)
		if err != nil {
			t.Fatalf("Changes: %v", err)
		}
		cursor = cs.Cursor
		if !cs.HasMore {
			return cursor
		}
	}
	t.Fatal("changes never ended")
	return ""
}

// changeWatch reads changes of one device on one date and collects what
// arrived.
type changeWatch struct {
	t       *testing.T
	pool    *pgxpool.Pool
	d       scannerapp.Device
	session uuid.UUID
	cursor  string
	// order lists every ticket record in the order it arrived.
	order   []uuid.UUID
	tickets map[uuid.UUID]scannerapp.CopyTicket
	removed map[uuid.UUID]bool
	samples []string
}

func newWatch(t *testing.T, pool *pgxpool.Pool, d scannerapp.Device, session uuid.UUID, cursor string) *changeWatch {
	return &changeWatch{t: t, pool: pool, d: d, session: session, cursor: cursor,
		tickets: map[uuid.UUID]scannerapp.CopyTicket{}, removed: map[uuid.UUID]bool{}}
}

func (w *changeWatch) read(now time.Time) scannerapp.ChangeSet {
	w.t.Helper()
	cs, err := scannerapp.Changes(context.Background(), w.pool, copyKey, w.d, w.session, w.cursor, 0, now, nil)
	if err != nil {
		w.t.Fatalf("Changes: %v", err)
	}
	w.cursor = cs.Cursor
	for _, r := range cs.Tickets {
		w.order = append(w.order, r.TicketID)
		w.tickets[r.TicketID] = r
		delete(w.removed, r.TicketID)
	}
	for _, id := range cs.RemovedTicketIDs {
		w.removed[id] = true
		delete(w.tickets, id)
	}
	if cs.Samples != nil {
		w.samples = cs.Samples
	}
	return cs
}

// until reads changes until ok holds or 20 seconds pass.
func (w *changeWatch) until(what string, ok func() bool) {
	w.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		w.read(testNow())
		if ok() {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("%s: never arrived (tickets %v, removed %v)", what, w.order, w.removed)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestCopyJournal_OutOfOrderCommits_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	f := newCopyFix(t, pool)
	d := f.organizerDev(t, now)
	t1, _ := f.ticket(t, f.session, &f.tier, "")
	t2, _ := f.ticket(t, f.session, &f.tier, "")
	cp, err := scannerapp.CopyPage(ctx, pool, copyKey, d, f.session, "", 0, now, scannerapp.ScanSinks{})
	if err != nil {
		t.Fatalf("CopyPage: %v", err)
	}
	cursor := drain(t, pool, d, f.session, cp.Cursor, now)

	// A takes its transaction id (and a journal id) first, B second; B
	// commits first.
	txA, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txA.Rollback(ctx) }()
	if _, err := txA.Exec(ctx, `UPDATE tickets SET vip = true WHERE id = $1`, t1); err != nil {
		t.Fatal(err)
	}
	txB, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := txB.Exec(ctx, `UPDATE tickets SET vip = true WHERE id = $1`, t2); err != nil {
		t.Fatal(err)
	}
	var idA, idB int64
	if err := txA.QueryRow(ctx, `SELECT max(id) FROM scanner_copy_journal WHERE ticket_id = $1`, t1).Scan(&idA); err != nil {
		t.Fatal(err)
	}
	if err := txB.QueryRow(ctx, `SELECT max(id) FROM scanner_copy_journal WHERE ticket_id = $1`, t2).Scan(&idB); err != nil {
		t.Fatal(err)
	}
	if idA >= idB {
		t.Fatalf("journal ids A %d, B %d: the test needs A first", idA, idB)
	}
	if err := txB.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// B is committed, A is open: the reader gives neither, and its cursor
	// does not move past A.
	w := newWatch(t, pool, d, f.session, cursor)
	for i := 0; i < 3; i++ {
		w.read(testNow())
	}
	if len(w.order) != 0 {
		t.Fatalf("while A is open the reader returned %v", w.order)
	}
	// The row of B waits behind the open A: a reader two minutes later warns.
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	if _, err := scannerapp.Changes(ctx, pool, copyKey, d, f.session, w.cursor, 0, testNow().Add(2*time.Minute), logger); err != nil {
		t.Fatalf("Changes later: %v", err)
	}
	if !strings.Contains(logs.String(), "held back") || !strings.Contains(logs.String(), f.session.String()) {
		t.Fatalf("no lag warning: %q", logs.String())
	}
	if strings.Contains(logs.String(), t2.String()) {
		t.Fatalf("the lag warning names a ticket: %q", logs.String())
	}

	if err := txA.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	w.until("both tickets", func() bool { return w.tickets[t1].VIP && w.tickets[t2].VIP })
	first := map[uuid.UUID]int{}
	for i, id := range w.order {
		if _, ok := first[id]; !ok {
			first[id] = i
		}
	}
	if first[t1] > first[t2] {
		t.Fatalf("A's ticket came after B's: %v", w.order)
	}
	// Nothing comes twice from the new cursor.
	again := newWatch(t, pool, d, f.session, w.cursor)
	again.read(testNow())
	if again.tickets[t1].VIP || again.tickets[t2].VIP {
		t.Fatalf("the rows came again after the cursor passed them: %v", again.order)
	}
}

func TestCopyJournal_Triggers_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	f := newCopyFix(t, pool)
	ticket, code := f.ticket(t, f.session, &f.tier, "Guest")

	// step runs sql and checks the rows written for the date.
	step := func(t *testing.T, session uuid.UUID, want []uuid.UUID, sql string, args ...any) {
		t.Helper()
		mark := journalMark(t, pool)
		mustExec(t, pool, sql, args...)
		got := journalSince(t, pool, session, mark)
		if len(got) != len(want) {
			t.Fatalf("rows %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("rows %v, want %v", got, want)
			}
		}
	}
	one := []uuid.UUID{ticket}

	t.Run("sale", func(t *testing.T) {
		mark := journalMark(t, pool)
		sold, _ := f.ticket(t, f.session, &f.tier, "")
		// The ticket insert and its barcode are two transactions here, so
		// two rows (in one transaction they would be one).
		got := journalSince(t, pool, f.session, mark)
		if len(got) != 2 || got[0] != sold || got[1] != sold {
			t.Fatalf("rows %v, want two rows of %s", got, sold)
		}
	})
	t.Run("refund and cancel", func(t *testing.T) {
		other, _ := f.ticket(t, f.session, &f.tier, "")
		step(t, f.session, []uuid.UUID{other}, `UPDATE tickets SET status = 'cancelled', cancelled_at = now() WHERE id = $1`, other)
	})
	t.Run("vip", func(t *testing.T) {
		step(t, f.session, one, `UPDATE tickets SET vip = true WHERE id = $1`, ticket)
	})
	t.Run("name", func(t *testing.T) {
		step(t, f.session, one, `UPDATE tickets SET holder_name = 'Other guest' WHERE id = $1`, ticket)
	})
	t.Run("seat and category", func(t *testing.T) {
		tier2 := f.addTier(t, f.session, "Balcony")
		step(t, f.session, one, `UPDATE tickets SET seat_row = '7', tier_id = $2 WHERE id = $1`, ticket, tier2)
		step(t, f.session, one, `UPDATE tickets SET tier_id = $2 WHERE id = $1`, ticket, f.tier)
	})
	t.Run("entry through used_at", func(t *testing.T) {
		step(t, f.session, one, `UPDATE tickets SET used_at = now() WHERE id = $1`, ticket)
		step(t, f.session, one, `UPDATE tickets SET used_at = NULL WHERE id = $1`, ticket)
	})
	t.Run("a change the copy does not show writes nothing", func(t *testing.T) {
		step(t, f.session, nil, `UPDATE tickets SET updated_at = now() + interval '1 second', review_hold = review_hold WHERE id = $1`, ticket)
	})
	t.Run("one row per ticket and transaction", func(t *testing.T) {
		mark := journalMark(t, pool)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for _, s := range []string{
			`UPDATE tickets SET vip = false WHERE id = $1`,
			`UPDATE tickets SET holder_name = 'Third guest' WHERE id = $1`,
			`UPDATE barcodes SET status = 'revoked' WHERE ticket_id = $1`,
		} {
			if _, err := tx.Exec(ctx, s, ticket); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.Exec(ctx, `SAVEPOINT sp`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE barcodes SET status = 'active' WHERE ticket_id = $1`, ticket); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT sp`); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if got := journalSince(t, pool, f.session, mark); len(got) != 1 || got[0] != ticket {
			t.Fatalf("rows %v, want one row of %s", got, ticket)
		}
	})
	t.Run("reissue: the old code revoked, a new one", func(t *testing.T) {
		step(t, f.session, one, `UPDATE barcodes SET status = 'revoked' WHERE external_ref = $1`, code)
		step(t, f.session, one, `INSERT INTO barcodes (authority_id, external_ref, ticket_id, status) VALUES ($1, $2, $3, 'active')`,
			authority(t, pool, "platform"), "MA15-NEW-"+ticket.String()[:8], ticket)
		step(t, f.session, one, `UPDATE barcodes SET status = 'active' WHERE external_ref = $1`, code)
	})
	t.Run("a barcode marked scanned writes nothing", func(t *testing.T) {
		step(t, f.session, nil, `UPDATE barcodes SET status = 'scanned', scanned_at = now() WHERE external_ref = $1`, code)
		step(t, f.session, nil, `UPDATE barcodes SET scanned_at = now() + interval '1 minute' WHERE external_ref = $1`, code)
		step(t, f.session, nil, `UPDATE barcodes SET updated_at = now() WHERE external_ref = $1`, code)
		step(t, f.session, one, `DELETE FROM barcodes WHERE external_ref = $1`, "MA15-NEW-"+ticket.String()[:8])
	})
	t.Run("credential", func(t *testing.T) {
		step(t, f.session, one, `INSERT INTO ticket_credentials (ticket_id, type, payload) VALUES ($1, 'static_qr', $2)`, ticket, "qr-"+ticket.String())
		step(t, f.session, one, `UPDATE ticket_credentials SET revoked_at = now() WHERE ticket_id = $1`, ticket)
		step(t, f.session, one, `DELETE FROM ticket_credentials WHERE ticket_id = $1`, ticket)
	})
	t.Run("scan event of the old scanner and MACS", func(t *testing.T) {
		step(t, f.session, one, `INSERT INTO scan_events (org_id, session_id, ticket_id, credential_code, scanned_at, result)
		      VALUES ($1, $2, $3, $4, now(), 'admitted')`, f.org, f.session, ticket, code+"-a")
		step(t, f.session, nil, `INSERT INTO scan_events (org_id, session_id, ticket_id, credential_code, scanned_at, result)
		      VALUES ($1, $2, $3, $4, now(), 'denied')`, f.org, f.session, ticket, code+"-d")
		step(t, f.session, nil, `INSERT INTO scan_events (org_id, session_id, credential_code, scanned_at, result)
		      VALUES ($1, $2, $3, now(), 'admitted')`, f.org, f.session, code+"-x")
	})
	t.Run("state of the app", func(t *testing.T) {
		step(t, f.session, nil, `INSERT INTO scanner_ticket_states (ticket_id, org_id, session_id, updated_at) VALUES ($1, $2, $3, now())`,
			ticket, f.org, f.session)
		step(t, f.session, one, `UPDATE scanner_ticket_states SET inside = true, first_entry_at = now() WHERE ticket_id = $1`, ticket)
		step(t, f.session, nil, `UPDATE scanner_ticket_states SET updated_at = now() + interval '1 second' WHERE ticket_id = $1`, ticket)
	})
	t.Run("samples of the date", func(t *testing.T) {
		var sample uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO barcodes (authority_id, external_ref, status) VALUES ($1, $2, 'active') RETURNING id`,
			authority(t, pool, "sample"), "MA15-SAMPLE-"+f.session.String()[:8]).Scan(&sample); err != nil {
			t.Fatal(err)
		}
		f.samples = append(f.samples, sample)
		step(t, f.session, []uuid.UUID{uuid.Nil}, `INSERT INTO session_sample_barcodes (session_id, barcode_id, ean13) VALUES ($1, $2, '2000000000017')`,
			f.session, sample)
		step(t, f.session, []uuid.UUID{uuid.Nil}, `DELETE FROM session_sample_barcodes WHERE session_id = $1`, f.session)
	})
	t.Run("move to another date writes both dates", func(t *testing.T) {
		mark := journalMark(t, pool)
		mustExec(t, pool, `UPDATE tickets SET session_id = $2, tier_id = $3 WHERE id = $1`, ticket, f.session2, f.tier2)
		if got := journalSince(t, pool, f.session, mark); len(got) != 1 || got[0] != ticket {
			t.Fatalf("rows of the old date %v", got)
		}
		if got := journalSince(t, pool, f.session2, mark); len(got) != 1 || got[0] != ticket {
			t.Fatalf("rows of the new date %v", got)
		}
		// The state row still names the old date: its change is written into
		// the date the ticket is in now.
		step(t, f.session2, one, `UPDATE scanner_ticket_states SET inside = false WHERE ticket_id = $1`, ticket)
	})
	t.Run("delete", func(t *testing.T) {
		gone, _ := f.ticket(t, f.session, nil, "")
		mustExec(t, pool, `DELETE FROM barcodes WHERE ticket_id = $1`, gone)
		step(t, f.session, []uuid.UUID{gone}, `DELETE FROM tickets WHERE id = $1`, gone)
	})
}

func TestCopy_ScopePagesAndChanges_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	f := newCopyFix(t, pool)
	other := newCopyFix(t, pool)
	tier2 := f.addTier(t, f.session, "Balcony")

	t1, c1 := f.ticket(t, f.session, &f.tier, "Anna Guest")
	t2, _ := f.ticket(t, f.session, &tier2, "Boris Guest")
	t3, c3 := f.ticket(t, f.session, nil, "")
	t4, _ := f.ticket(t, f.session2, &f.tier2, "")
	t5, c5 := other.ticket(t, other.session, &other.tier, "")
	mustExec(t, pool, `INSERT INTO ticket_credentials (ticket_id, type, payload, human_code) VALUES ($1, 'static_qr', $2, 'K7M2Q9TX')`,
		t1, "qr-"+t1.String())
	var sample uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO barcodes (authority_id, external_ref, status) VALUES ($1, $2, 'active') RETURNING id`,
		authority(t, pool, "sample"), "MA15-S-"+f.session.String()[:8]).Scan(&sample); err != nil {
		t.Fatal(err)
	}
	f.samples = append(f.samples, sample)
	mustExec(t, pool, `INSERT INTO session_sample_barcodes (session_id, barcode_id, ean13) VALUES ($1, $2, '2000000000017')`, f.session, sample)

	passID, pass := f.passDev(t, "North", f.session, []uuid.UUID{f.tier}, now)
	org := f.organizerDev(t, now)
	sinks := scannerapp.ScanSinks{Audit: audit.NewPGWriter(pool), RequestID: "req-ma15"}

	ids := func(c scannerapp.Copy) map[uuid.UUID]scannerapp.CopyTicket {
		out := map[uuid.UUID]scannerapp.CopyTicket{}
		for _, r := range c.Tickets {
			out[r.TicketID] = r
		}
		return out
	}

	t.Run("pass of one category", func(t *testing.T) {
		cp, err := scannerapp.CopyPage(ctx, pool, copyKey, pass, f.session, "", 0, now, sinks)
		if err != nil {
			t.Fatalf("CopyPage: %v", err)
		}
		got := ids(cp)
		if len(got) != 2 || got[t1].TicketID != t1 || got[t3].TicketID != t3 {
			t.Fatalf("tickets %v, want %s and %s", got, t1, t3)
		}
		for _, id := range []uuid.UUID{t2, t4, t5} {
			if _, ok := got[id]; ok {
				t.Fatalf("the copy of the pass holds %s", id)
			}
		}
		if cp.NamesIncluded || got[t1].HolderName != nil {
			t.Fatal("names without the right")
		}
		if len(cp.Categories) != 1 || cp.Categories[0].TierID != f.tier {
			t.Fatalf("categories %+v", cp.Categories)
		}
		if len(cp.Samples) != 1 || cp.Samples[0] != "MA15-S-"+f.session.String()[:8] {
			t.Fatalf("samples %v", cp.Samples)
		}
		if cp.NextPageToken != nil || cp.Cursor == "" {
			t.Fatalf("next %v cursor %q", cp.NextPageToken, cp.Cursor)
		}
		if !cp.ValidUntil.Equal(now.Add(5*time.Hour)) || !cp.NamesEraseAt.After(now) {
			t.Fatalf("valid_until %s names_erase_at %s", cp.ValidUntil, cp.NamesEraseAt)
		}
		codes := got[t1].Codes
		if len(codes) < 3 || codes[0].Code != c1 || codes[0].Source != scannerapp.CodeSourceBarcode ||
			codes[1].Source != scannerapp.CodeSourceQR || codes[2].Code != "K7M2Q9TX" || codes[2].Source != scannerapp.CodeSourceHuman {
			t.Fatalf("codes of t1 %+v", codes)
		}
		if len(codes) != 3 {
			t.Fatalf("unexpected codes: %+v", codes)
		}
		if got[t3].TierID != nil || got[t3].Codes[0].Code != c3 {
			t.Fatalf("ticket without a category %+v", got[t3])
		}
		for _, r := range cp.Tickets {
			for _, c := range r.Codes {
				if c.Code == c5 {
					t.Fatal("a code of another organization is in the copy")
				}
			}
		}
		var n int
		var md string
		if err := pool.QueryRow(ctx, `SELECT count(*), COALESCE(max(metadata::text), '') FROM audit_events
		      WHERE action = $1 AND resource_type = 'session' AND resource_id = $2 AND actor_id = $3 AND request_id = 'req-ma15'`,
			scannerapp.AuditActionCopyDownloaded, f.session.String(), pass.ID).Scan(&n, &md); err != nil {
			t.Fatal(err)
		}
		if n != 1 || !strings.Contains(md, `"tickets_total": 2`) || !strings.Contains(md, passID.String()) ||
			!strings.Contains(md, `"names_included": false`) {
			t.Fatalf("audit rows %d, metadata %s", n, md)
		}
	})
	t.Run("organizer sees the whole date with names", func(t *testing.T) {
		cp, err := scannerapp.CopyPage(ctx, pool, copyKey, org, f.session, "", 0, now, scannerapp.ScanSinks{})
		if err != nil {
			t.Fatalf("CopyPage: %v", err)
		}
		got := ids(cp)
		if len(got) != 3 || !cp.NamesIncluded || got[t1].HolderName == nil || *got[t1].HolderName != "Anna Guest" || got[t3].HolderName != nil {
			t.Fatalf("tickets %+v names %v", got, cp.NamesIncluded)
		}
		if len(cp.Categories) != 2 || !cp.ValidUntil.Equal(now.Add(12*time.Hour)) {
			t.Fatalf("categories %+v valid_until %s", cp.Categories, cp.ValidUntil)
		}
		// Names end at names_erase_at.
		later := cp.NamesEraseAt
		cp2, err := scannerapp.CopyPage(ctx, pool, copyKey, org, f.session, "", 0, later, scannerapp.ScanSinks{})
		if err != nil {
			t.Fatalf("CopyPage after names_erase_at: %v", err)
		}
		if cp2.NamesIncluded || ids(cp2)[t1].HolderName != nil {
			t.Fatal("names after names_erase_at")
		}
	})
	t.Run("pages", func(t *testing.T) {
		seen := map[uuid.UUID]bool{}
		token, cursor := "", ""
		for page := 0; ; page++ {
			cp, err := scannerapp.CopyPage(ctx, pool, copyKey, org, f.session, token, 1, now, scannerapp.ScanSinks{})
			if err != nil {
				t.Fatalf("page %d: %v", page, err)
			}
			if page == 0 {
				cursor = cp.Cursor
				if len(cp.Samples) != 1 {
					t.Fatalf("samples of the first page %v", cp.Samples)
				}
			} else if cp.Cursor != cursor || cp.Samples == nil || len(cp.Samples) != 0 {
				t.Fatalf("page %d: cursor %q (want %q), samples %v", page, cp.Cursor, cursor, cp.Samples)
			}
			if len(cp.Tickets) != 1 && cp.NextPageToken != nil {
				t.Fatalf("page %d has %d tickets", page, len(cp.Tickets))
			}
			for _, r := range cp.Tickets {
				if seen[r.TicketID] {
					t.Fatalf("ticket %s twice", r.TicketID)
				}
				seen[r.TicketID] = true
			}
			if cp.NextPageToken == nil {
				break
			}
			token = *cp.NextPageToken
			if page > 5 {
				t.Fatal("too many pages")
			}
		}
		if len(seen) != 3 {
			t.Fatalf("pages gave %d tickets", len(seen))
		}
		// A page token of another device, or of another date, is invalid.
		first, err := scannerapp.CopyPage(ctx, pool, copyKey, org, f.session, "", 1, now, scannerapp.ScanSinks{})
		if err != nil || first.NextPageToken == nil {
			t.Fatalf("first page: %v", err)
		}
		if _, err := scannerapp.CopyPage(ctx, pool, copyKey, pass, f.session, *first.NextPageToken, 1, now, scannerapp.ScanSinks{}); !errors.Is(err, scannerapp.ErrInvalidCursor) {
			t.Fatalf("token of another device: %v", err)
		}
		if _, err := scannerapp.CopyPage(ctx, pool, copyKey, org, f.session2, *first.NextPageToken, 1, now, scannerapp.ScanSinks{}); !errors.Is(err, scannerapp.ErrInvalidCursor) {
			t.Fatalf("token of another date: %v", err)
		}
		if _, err := scannerapp.CopyPage(ctx, pool, copyKey, org, f.session, "garbage", 1, now, scannerapp.ScanSinks{}); !errors.Is(err, scannerapp.ErrInvalidCursor) {
			t.Fatalf("garbage token: %v", err)
		}
		if _, err := scannerapp.CopyPage(ctx, pool, copyKey, org, f.session, *first.NextPageToken, 1, now.Add(time.Hour+time.Second), scannerapp.ScanSinks{}); !errors.Is(err, scannerapp.ErrCopyStale) {
			t.Fatalf("token of a download older than an hour: %v", err)
		}
	})
	t.Run("dates the device does not see", func(t *testing.T) {
		if _, err := scannerapp.CopyPage(ctx, pool, copyKey, pass, f.session2, "", 0, now, scannerapp.ScanSinks{}); !errors.Is(err, scannerapp.ErrSessionNotFound) {
			t.Fatalf("date not of the pass: %v", err)
		}
		if _, err := scannerapp.CopyPage(ctx, pool, copyKey, org, other.session, "", 0, now, scannerapp.ScanSinks{}); !errors.Is(err, scannerapp.ErrSessionNotFound) {
			t.Fatalf("date of another organization: %v", err)
		}
	})
	t.Run("changes arrive by the cursor", func(t *testing.T) {
		cp, err := scannerapp.CopyPage(ctx, pool, copyKey, pass, f.session, "", 0, now, scannerapp.ScanSinks{})
		if err != nil {
			t.Fatal(err)
		}
		w := newWatch(t, pool, pass, f.session, cp.Cursor)
		// Sale of a ticket of the pass's category.
		sold, _ := f.ticket(t, f.session, &f.tier, "")
		w.until("sale", func() bool { _, ok := w.tickets[sold]; return ok })
		// A ticket of another category never arrives.
		foreign, _ := f.ticket(t, f.session, &tier2, "")
		// Refund-like cancel.
		mustExec(t, pool, `UPDATE tickets SET status = 'cancelled', cancelled_at = now() WHERE id = $1`, sold)
		w.until("cancel", func() bool { return w.tickets[sold].State == scannerapp.CopyStateCancelled })
		// The ticket moves to a category the pass does not take: removed.
		mustExec(t, pool, `UPDATE tickets SET tier_id = $2 WHERE id = $1`, t1, tier2)
		w.until("removal", func() bool { return w.removed[t1] })
		mustExec(t, pool, `UPDATE tickets SET tier_id = $2 WHERE id = $1`, t1, f.tier)
		w.until("return", func() bool { _, ok := w.tickets[t1]; return ok })
		// An entry on another device through the scan path.
		_, gate := f.passDev(t, "South", f.session, nil, now)
		res, err := scannerapp.RecordScans(ctx, pool, gate, []scannerapp.ScanInput{{
			ScanID: uuid.New(), Kind: scannerapp.ScanEntry, SessionIDs: []uuid.UUID{f.session},
			Code: c3, ScannedAt: testNow(), ClockSynced: true,
		}}, scannerapp.ScanSinks{}, nil)
		if err != nil || len(res) != 1 || res[0].Verdict != scannerapp.VerdictAdmitted {
			t.Fatalf("entry on another device: %+v, %v", res, err)
		}
		w.until("entry", func() bool {
			r := w.tickets[t3]
			return r.EnteredAt != nil && r.Inside && r.FirstEntry != nil && r.FirstEntry.Gate == "South"
		})
		// Samples change.
		mustExec(t, pool, `DELETE FROM session_sample_barcodes WHERE session_id = $1`, f.session)
		w.until("samples", func() bool { return w.samples != nil && len(w.samples) == 0 })
		// A ticket of another category is told as removed (the device never
		// had it, which is harmless), never as a record.
		if _, ok := w.tickets[foreign]; ok || !w.removed[foreign] {
			t.Fatalf("ticket of another category: record %v, removed %v", ok, w.removed[foreign])
		}
	})
	t.Run("stale and invalid cursors", func(t *testing.T) {
		cp, err := scannerapp.CopyPage(ctx, pool, copyKey, pass, f.session, "", 0, now, scannerapp.ScanSinks{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := scannerapp.Changes(ctx, pool, copyKey, pass, f.session, "nope", 0, now, nil); !errors.Is(err, scannerapp.ErrInvalidCursor) {
			t.Fatalf("garbage cursor: %v", err)
		}
		if _, err := scannerapp.Changes(ctx, pool, copyKey, pass, f.session, "", 0, now, nil); !errors.Is(err, scannerapp.ErrInvalidCursor) {
			t.Fatalf("empty cursor: %v", err)
		}
		if _, err := scannerapp.Changes(ctx, pool, copyKey, pass, f.session, cp.Cursor, 0, now.Add(24*time.Hour+time.Minute), nil); !errors.Is(err, scannerapp.ErrCopyStale) {
			t.Fatalf("cursor older than a day: %v", err)
		}
		if _, err := scannerapp.Changes(ctx, pool, copyKey, org, f.session, cp.Cursor, 0, now, nil); !errors.Is(err, scannerapp.ErrInvalidCursor) {
			t.Fatalf("cursor of another device: %v", err)
		}
		if _, err := scannerapp.Changes(ctx, pool, scannerapp.CursorKey([]byte("another secret")), pass, f.session, cp.Cursor, 0, now, nil); !errors.Is(err, scannerapp.ErrInvalidCursor) {
			t.Fatalf("cursor signed with another key: %v", err)
		}
		// The pass gets a second category: the scope changed.
		mustExec(t, pool, `INSERT INTO scanner_pass_tiers (pass_id, session_id, tier_id) VALUES ($1, $2, $3)`, passID, f.session, tier2)
		if _, err := scannerapp.Changes(ctx, pool, copyKey, pass, f.session, cp.Cursor, 0, now, nil); !errors.Is(err, scannerapp.ErrCopyStale) {
			t.Fatalf("after a category was added: %v", err)
		}
		cp2, err := scannerapp.CopyPage(ctx, pool, copyKey, pass, f.session, "", 1, now, scannerapp.ScanSinks{})
		if err != nil {
			t.Fatal(err)
		}
		if len(cp2.Categories) != 2 {
			t.Fatalf("categories after the change %+v", cp2.Categories)
		}
		// Names turned on: stale again, the page token too.
		mustExec(t, pool, `UPDATE scanner_passes SET show_guest_names = true WHERE id = $1`, passID)
		if _, err := scannerapp.Changes(ctx, pool, copyKey, pass, f.session, cp2.Cursor, 0, now, nil); !errors.Is(err, scannerapp.ErrCopyStale) {
			t.Fatalf("after names were turned on: %v", err)
		}
		if cp2.NextPageToken == nil {
			t.Fatal("no second page")
		}
		if _, err := scannerapp.CopyPage(ctx, pool, copyKey, pass, f.session, *cp2.NextPageToken, 1, now, scannerapp.ScanSinks{}); !errors.Is(err, scannerapp.ErrCopyStale) {
			t.Fatalf("page token after names were turned on: %v", err)
		}
		cp3, err := scannerapp.CopyPage(ctx, pool, copyKey, pass, f.session, "", 0, now, scannerapp.ScanSinks{})
		if err != nil || !cp3.NamesIncluded {
			t.Fatalf("copy with names: %v, %v", cp3.NamesIncluded, err)
		}
	})
	t.Run("download limit", func(t *testing.T) {
		c := newCopyFix(t, pool)
		d := c.organizerDev(t, now)
		var err error
		for i := 0; i < scannerapp.CopyDownloadsPerWindow; i++ {
			if _, err = scannerapp.CopyPage(ctx, pool, copyKey, d, c.session, "", 0, now.Add(time.Duration(i)*time.Minute), scannerapp.ScanSinks{}); err != nil {
				t.Fatalf("download %d: %v", i+1, err)
			}
		}
		at := now.Add(30 * time.Minute)
		_, err = scannerapp.CopyPage(ctx, pool, copyKey, d, c.session, "", 0, at, scannerapp.ScanSinks{})
		var tm *scannerapp.TooManyDownloadsError
		if !errors.As(err, &tm) || !errors.Is(err, scannerapp.ErrTooManyDownloads) {
			t.Fatalf("download 11: %v", err)
		}
		if tm.RetryAfter != 30*time.Minute {
			t.Fatalf("retry after %s, want 30m", tm.RetryAfter)
		}
		// Another date of the same device is not limited; the first download
		// leaves the window after an hour.
		if _, err := scannerapp.CopyPage(ctx, pool, copyKey, d, c.session2, "", 0, at, scannerapp.ScanSinks{}); err != nil {
			t.Fatalf("another date: %v", err)
		}
		if _, err := scannerapp.CopyPage(ctx, pool, copyKey, d, c.session, "", 0, now.Add(time.Hour+time.Second), scannerapp.ScanSinks{}); err != nil {
			t.Fatalf("after the first left the window: %v", err)
		}
	})
}

func TestScan_TicketWithoutCategoryPassesAPassOfOneCategory_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	f := newCopyFix(t, pool)
	tier2 := f.addTier(t, f.session, "Balcony")
	_, plain := f.ticket(t, f.session, nil, "")
	balconyID, balcony := f.ticket(t, f.session, &tier2, "")
	_, d := f.passDev(t, "Parterre only", f.session, []uuid.UUID{f.tier}, now)
	res, err := scannerapp.RecordScans(ctx, pool, d, []scannerapp.ScanInput{
		{ScanID: uuid.New(), Kind: scannerapp.ScanEntry, SessionIDs: []uuid.UUID{f.session}, Code: plain, ScannedAt: testNow(), ClockSynced: true},
		{ScanID: uuid.New(), Kind: scannerapp.ScanEntry, SessionIDs: []uuid.UUID{f.session}, Code: balcony, ScannedAt: testNow(), ClockSynced: true},
	}, scannerapp.ScanSinks{}, nil)
	if err != nil {
		t.Fatalf("RecordScans: %v", err)
	}
	if res[0].Verdict != scannerapp.VerdictAdmitted {
		t.Fatalf("ticket without a category: %+v", res[0])
	}
	if res[1].Verdict != scannerapp.VerdictRefused || res[1].Reason != scannerapp.ScanReasonWrongGate {
		t.Fatalf("ticket of another category: %+v", res[1])
	}
	q := gen.New(pool)
	history, err := q.ListTicketScans(ctx, f.org, []uuid.UUID{balconyID}, 1)
	if err != nil || len(history) != 1 || history[0].Result != "denied" || history[0].Source != "arena_scanner" {
		t.Errorf("ticket history: %+v, %v", history, err)
	}
	other, err := q.ListTicketScans(ctx, uuid.New(), []uuid.UUID{balconyID}, 1)
	if err != nil || len(other) != 0 {
		t.Fatalf("unexpected result outside organization: %v", err)
	}
	page, err := q.ListSessionTicketsForEntry(ctx, f.session, f.org, nil, 10, 0)
	if err != nil || len(page) != 2 {
		t.Fatalf("session page: %d tickets, %v", len(page), err)
	}
	for _, ticket := range page {
		if ticket.LastResult == nil || ticket.LastSource == nil || *ticket.LastSource != "arena_scanner" {
			t.Error("session page is missing the latest scan")
		}
	}
}

func TestPurgeCopyJournal_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	f := newCopyFix(t, pool)
	d := f.organizerDev(t, now)
	ticket, _ := f.ticket(t, f.session, nil, "")
	if _, err := scannerapp.CopyPage(ctx, pool, copyKey, d, f.session, "", 0, now, scannerapp.ScanSinks{}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, pool, `UPDATE scanner_copy_journal SET created_at = now() - interval '8 days' WHERE ticket_id = $1`, ticket)
	mustExec(t, pool, `UPDATE scanner_copy_downloads SET started_at = now() - interval '31 days' WHERE device_id = $1`, d.ID)
	mustExec(t, pool, `UPDATE tickets SET vip = true WHERE id = $1`, ticket)
	n, err := scannerapp.PurgeCopyJournal(ctx, pool, now)
	if err != nil {
		t.Fatalf("PurgeCopyJournal: %v", err)
	}
	if n < 3 {
		t.Fatalf("purged %d rows, want at least 3", n)
	}
	var journal, downloads int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM scanner_copy_journal WHERE ticket_id = $1),
	        (SELECT count(*) FROM scanner_copy_downloads WHERE device_id = $2)`, ticket, d.ID).Scan(&journal, &downloads); err != nil {
		t.Fatal(err)
	}
	if journal != 1 || downloads != 0 {
		t.Fatalf("left %d journal rows (want the fresh one) and %d downloads", journal, downloads)
	}
}

// copyKey signs the page tokens and cursors of these tests.
var copyKey = scannerapp.CursorKey([]byte("integration-test-secret"))

// forgeCursorXid returns the cursor of d on session with its transaction id
// replaced, signed again with copyKey.
func forgeCursorXid(t *testing.T, d scannerapp.Device, session uuid.UUID, cursor string, xid int64) string {
	t.Helper()
	out, err := scannerapp.ResignCursorXidForTest(copyKey, d, session, cursor, xid)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCopy_XidFromAnotherLifeIsStale_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	f := newCopyFix(t, pool)
	d := f.organizerDev(t, now)
	f.ticket(t, f.session, &f.tier, "")
	f.ticket(t, f.session, &f.tier, "")
	cp, err := scannerapp.CopyPage(ctx, pool, copyKey, d, f.session, "", 1, now, scannerapp.ScanSinks{})
	if err != nil || cp.NextPageToken == nil {
		t.Fatalf("CopyPage: %v", err)
	}
	// A cursor of a database restored from a dump: its xid is ahead of the server.
	forged := forgeCursorXid(t, d, f.session, cp.Cursor, 900000000000)
	if _, err := scannerapp.Changes(ctx, pool, copyKey, d, f.session, forged, 0, now, nil); !errors.Is(err, scannerapp.ErrCopyStale) {
		t.Fatalf("cursor with a future xid: %v", err)
	}
	if _, err := scannerapp.Changes(ctx, pool, copyKey, d, f.session, cp.Cursor, 0, now, nil); err != nil {
		t.Fatalf("the honest cursor: %v", err)
	}
	// The same for the horizon of the download behind a page token.
	mustExec(t, pool, `UPDATE scanner_copy_downloads SET horizon = '900000000000'::xid8 WHERE device_id = $1`, d.ID)
	if _, err := scannerapp.CopyPage(ctx, pool, copyKey, d, f.session, *cp.NextPageToken, 1, now, scannerapp.ScanSinks{}); !errors.Is(err, scannerapp.ErrCopyStale) {
		t.Fatalf("page token with a future horizon: %v", err)
	}
	t.Cleanup(func() { mustExec(t, pool, `DELETE FROM scanner_copy_downloads WHERE device_id = $1`, d.ID) })
}

func TestCopy_ParallelFirstPagesKeepTheLimit_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	f := newCopyFix(t, pool)
	d := f.organizerDev(t, now)
	f.ticket(t, f.session, &f.tier, "")
	t.Cleanup(func() { mustExec(t, pool, `DELETE FROM scanner_copy_downloads WHERE device_id = $1`, d.ID) })
	const n = 12
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = scannerapp.CopyPage(ctx, pool, copyKey, d, f.session, "", 0, now, scannerapp.ScanSinks{})
		}()
	}
	wg.Wait()
	ok, refused := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, scannerapp.ErrTooManyDownloads):
			refused++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != scannerapp.CopyDownloadsPerWindow || refused != n-ok {
		t.Fatalf("%d first pages succeeded and %d were refused, want %d and %d", ok, refused, scannerapp.CopyDownloadsPerWindow, n-scannerapp.CopyDownloadsPerWindow)
	}
}

func TestCopyJournal_TransactionOpenDuringTheDownload_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	f := newCopyFix(t, pool)
	d := f.organizerDev(t, now)
	var ids []uuid.UUID
	for i := 0; i < 3; i++ {
		id, _ := f.ticket(t, f.session, &f.tier, "")
		ids = append(ids, id)
	}
	t.Cleanup(func() { mustExec(t, pool, `DELETE FROM scanner_copy_downloads WHERE device_id = $1`, d.ID) })
	// The transaction starts before the first page and ends after the last one.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE tickets SET vip = true WHERE id = $1`, ids[2]); err != nil {
		t.Fatal(err)
	}
	cp, err := scannerapp.CopyPage(ctx, pool, copyKey, d, f.session, "", 1, now, scannerapp.ScanSinks{})
	if err != nil {
		t.Fatalf("CopyPage: %v", err)
	}
	seen := len(cp.Tickets)
	for cp.NextPageToken != nil {
		next, err := scannerapp.CopyPage(ctx, pool, copyKey, d, f.session, *cp.NextPageToken, 1, now, scannerapp.ScanSinks{})
		if err != nil {
			t.Fatalf("next page: %v", err)
		}
		seen += len(next.Tickets)
		cp.NextPageToken = next.NextPageToken
	}
	if seen != 3 {
		t.Fatalf("the pages gave %d tickets, want 3", seen)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// The change committed after the pages is read through the cursor (H, 0).
	w := newWatch(t, pool, d, f.session, cp.Cursor)
	w.until("the change of the open transaction", func() bool { return w.tickets[ids[2]].VIP })
}

func TestCopyJournal_SavepointRollback_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	f := newCopyFix(t, pool)
	ticket, _ := f.ticket(t, f.session, &f.tier, "")
	mark := journalMark(t, pool)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows := func() int {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM scanner_copy_journal WHERE ticket_id = $1 AND id > $2`, ticket, mark).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, ticket); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	if _, err := tx.Exec(ctx, `SAVEPOINT sp`); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE tickets SET vip = true WHERE id = $1`)
	if rows() != 1 {
		t.Fatalf("rows after the change: %d, want 1", rows())
	}
	if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp`); err != nil {
		t.Fatal(err)
	}
	if rows() != 0 {
		t.Fatalf("rows after ROLLBACK TO SAVEPOINT: %d, want 0", rows())
	}
	exec(`UPDATE tickets SET vip = true WHERE id = $1`)
	if rows() != 1 {
		t.Fatalf("rows after a change following the rollback: %d, want 1", rows())
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := journalSince(t, pool, f.session, mark); len(got) != 1 || got[0] != ticket {
		t.Fatalf("committed rows %v, want one row of %s", got, ticket)
	}
}

func TestCopySelection_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	f := newCopyFix(t, pool)
	d := f.organizerDev(t, now)
	id, _ := f.ticket(t, f.session, nil, "")
	var num int64
	if err := pool.QueryRow(ctx, "SELECT system_ticket_id FROM tickets WHERE id=$1", id).Scan(&num); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		got, err := gen.New(pool).ResolveScannerCodeBySystemID(ctx, []int64{num}, f.org)
		if want && (err != nil || got != id) || !want && !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("selection %v: %v", want, err)
		}
		cp, err := scannerapp.CopyPage(ctx, pool, copyKey, d, f.session, "", 0, now, scannerapp.ScanSinks{})
		if err != nil {
			t.Fatal(err)
		}
		if len(cp.Tickets) != 1 {
			t.Fatal("unexpected ticket count")
		}
		found := false
		for _, c := range cp.Tickets[0].Codes {
			if c.Source == scannerapp.CodeSourceNumber {
				found = true
			}
		}
		if found != want {
			t.Errorf("copy selection %v, want %v", found, want)
		}
	}
	check(false)
	mustExec(t, pool, "UPDATE barcodes SET status='revoked' WHERE ticket_id=$1", id)
	check(false)
	mustExec(t, pool, "DELETE FROM barcodes WHERE ticket_id=$1", id)
	check(true)
}

func TestDefaultOpening_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	f := newCopyFix(t, pool)
	d := f.organizerDev(t, now)
	id, _ := f.ticket(t, f.session, nil, "")
	mustExec(t, pool, "UPDATE sessions SET start_at=$1, end_at=$2, doors_open_at=NULL WHERE id=$3", now.Add(2*time.Hour), now.Add(3*time.Hour), f.session)
	mark := func() scannerapp.ScanInput {
		return scannerapp.ScanInput{ScanID: uuid.New(), Kind: scannerapp.ScanManual, SessionIDs: []uuid.UUID{f.session}, TicketID: &id, ScannedAt: now, ClockSynced: true}
	}
	res, err := scannerapp.RecordScans(ctx, pool, d, []scannerapp.ScanInput{mark()}, scannerapp.ScanSinks{}, nil)
	if err != nil || len(res) != 1 || res[0].Reason != scannerapp.ScanReasonDoorsNotOpen || res[0].Marked {
		t.Fatalf("default opening: %+v %v", res, err)
	}
	mustExec(t, pool, "UPDATE sessions SET doors_open_at=$1 WHERE id=$2", now.Add(-time.Minute), f.session)
	res, err = scannerapp.RecordScans(ctx, pool, d, []scannerapp.ScanInput{mark()}, scannerapp.ScanSinks{}, nil)
	if err != nil || len(res) != 1 || !res[0].Marked {
		t.Fatalf("edited opening: %+v %v", res, err)
	}
}

func TestSessionBoundaries_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	now := testNow()
	f := newCopyFix(t, pool)
	_, code := f.ticket(t, f.session, nil, "Guest")
	d := f.organizerDev(t, now)
	pass, pd := f.passDev(t, "Shift", f.session, nil, now)
	mustExec(t, pool, "UPDATE scanner_passes SET valid_from=$1, valid_until=$2 WHERE id=$3", now.Add(25*time.Hour), now.Add(32*time.Hour), pass)
	if _, err := scannerapp.CopyPage(ctx, pool, copyKey, pd, f.session, "", 0, now, scannerapp.ScanSinks{}); !errors.Is(err, scannerapp.ErrSessionNotFound) {
		t.Errorf("early copy: %v", err)
	}
	mustExec(t, pool, "UPDATE sessions SET start_at=$1, end_at=$2 WHERE id=$3", now.Add(time.Hour), now.Add(10*time.Hour), f.session)
	_, until, err := scannerapp.DefaultPassWindow(ctx, pool, f.org, []uuid.UUID{f.session})
	if err != nil || !until.Equal(now.Add(12*time.Hour).Truncate(time.Microsecond)) {
		t.Errorf("end %v: %v", until, err)
	}
	mustExec(t, pool, "UPDATE sessions SET start_at=$1, end_at=$2 WHERE id=$3", now.Add(-4*time.Hour), now.Add(-3*time.Hour), f.session)
	answers, err := scannerapp.RecordScans(ctx, pool, d, []scannerapp.ScanInput{{ScanID: uuid.New(), Kind: scannerapp.ScanCheck, SessionIDs: []uuid.UUID{f.session}, Code: code, ScannedAt: now, ClockSynced: true}}, scannerapp.ScanSinks{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if answers[0].Ticket == nil || answers[0].Ticket.HolderName != nil {
		t.Error("name retention boundary")
	}
	mustExec(t, pool, "UPDATE sessions SET status='cancelled' WHERE id=$1", f.session)
	res, err := scannerapp.RecordScans(ctx, pool, d, []scannerapp.ScanInput{{ScanID: uuid.New(), Kind: scannerapp.ScanEntry, SessionIDs: []uuid.UUID{f.session}, Code: code, ScannedAt: now, ClockSynced: true}}, scannerapp.ScanSinks{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Verdict != scannerapp.VerdictRefused || res[0].Reason != scannerapp.ScanReasonCancelled {
		t.Errorf("session result %v %v", res[0].Verdict, res[0].Reason)
	}
}

func TestSessionDisplayValue_LiveDB(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	f := newCopyFix(t, pool)
	id, code := f.ticket(t, f.session, nil, "")
	check := func(expected *string) {
		t.Helper()
		rows, err := gen.New(pool).ListGuestListRows(ctx, f.session, f.org, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatal("expected one row")
		}
		value := rows[0].Barcode
		if (value == nil) != (expected == nil) || value != nil && *value != *expected {
			t.Errorf("unexpected display value")
		}
	}
	check(&code)
	mustExec(t, pool, "UPDATE barcodes SET status='revoked' WHERE ticket_id=$1", id)
	empty := ""
	check(&empty)
	mustExec(t, pool, "DELETE FROM barcodes WHERE ticket_id=$1", id)
	check(nil)
}
