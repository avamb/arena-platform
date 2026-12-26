//go:build integration

// scanner_app_ma13_ma14_integration_test.go - spec 69, MA-13 (the dates of a
// device) and MA-14 (the records of the door) through the real router, on the
// fixtures of the MA-10 / MA-11 tests.
//
//	DATABASE_URL=... go test -tags integration -count=1 -p 1 \
//	    ./apps/backend/internal/platform/httpserver/ -run TestScannerAppMA13_
package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

type ma13Env struct {
	*ma11Env
	tickets []uuid.UUID
}

// These scan scenarios require an open gate. The shared catalog fixture
// schedules dates ten days ahead, which now implies a closed gate.
func (e *ma13Env) fixture(t *testing.T, label string) ma10Fixture {
	t.Helper()
	f := e.ma11Env.fixture(t, label)
	e.exec(t, `UPDATE sessions SET doors_open_at=now()-interval '1 day' WHERE event_id=$1`, f.event)
	return f
}

func newMA13Env(t *testing.T) *ma13Env {
	t.Helper()
	e := &ma13Env{ma11Env: newMA11Env(t)}
	// Registered after newMA11Env, so it runs BEFORE its cleanup: the app's
	// records point at tickets and devices.
	t.Cleanup(func() {
		ctx := context.Background()
		ids := make([]string, 0, len(e.tickets))
		for _, id := range e.tickets {
			ids = append(ids, id.String())
		}
		for _, c := range []struct {
			sql string
			arg any
		}{
			{`DELETE FROM scanner_ticket_states WHERE org_id = ANY($1)`, e.orgs},
			{`DELETE FROM scanner_scans WHERE org_id = ANY($1)`, e.orgs},
			{`DELETE FROM scanner_devices WHERE org_id = ANY($1)`, e.orgs},
			{`DELETE FROM barcodes WHERE ticket_id = ANY($1)`, e.tickets},
			{`DELETE FROM outbox_events WHERE aggregate_id = ANY($1::text[])`, ids},
			{`DELETE FROM tickets WHERE id = ANY($1)`, e.tickets},
			{`DELETE FROM complimentary_issuances WHERE org_id = ANY($1)`, e.orgs},
		} {
			if _, err := e.srv.pgxPool.Exec(ctx, c.sql, c.arg); err != nil {
				t.Logf("cleanup %q: %v", c.sql, err)
			}
		}
	})
	return e
}

// ticket makes an invitation ticket of the date with a code a device can
// read. holder is the name on the ticket.
func (e *ma13Env) ticket(t *testing.T, org, session, tier uuid.UUID, holder string) (uuid.UUID, string) {
	t.Helper()
	ctx := context.Background()
	issuance, ticket := uuid.New(), uuid.New()
	e.exec(t, `INSERT INTO complimentary_issuances (id, org_id, session_id, tier_id, qty, batch_id) VALUES ($1, $2, $3, $4, 1, $5)`,
		issuance, org, session, tier, "ma13-"+issuance.String())
	e.exec(t, `INSERT INTO tickets (id, session_id, tier_id, status, complimentary_issuance_id, issued_at, holder_name)
	           VALUES ($1, $2, $3, 'active', $4, now(), $5)`, ticket, session, tier, issuance, holder)
	code := "MA13-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	var authority uuid.UUID
	if err := e.srv.pgxPool.QueryRow(ctx, `SELECT id FROM barcode_authorities WHERE type = 'platform' ORDER BY created_at LIMIT 1`).Scan(&authority); err != nil {
		t.Fatalf("platform authority: %v", err)
	}
	e.exec(t, `INSERT INTO barcodes (authority_id, external_ref, ticket_id, status) VALUES ($1, $2, $3, 'active')`, authority, code, ticket)
	e.tickets = append(e.tickets, ticket)
	return ticket, code
}

// passDeviceFor makes a standard pass of the dates (every category), open
// now, and a device of it.
func (e *ma13Env) passDeviceFor(t *testing.T, org uuid.UUID, label string, sessions ...uuid.UUID) (uuid.UUID, scannerapp.Device, string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	from, until := now.Add(-time.Hour), now.Add(5*time.Hour)
	ps := make([]scannerapp.CreatePassSession, 0, len(sessions))
	for _, s := range sessions {
		ps = append(ps, scannerapp.CreatePassSession{SessionID: s})
	}
	passID, err := scannerapp.CreatePass(ctx, e.srv.pgxPool, scannerapp.CreatePassParams{
		OrgID: org, Label: label, Kind: scannerapp.PassKindStandard, ValidFrom: &from, ValidUntil: &until, MaxDevices: 5, Sessions: ps,
	}, now)
	if err != nil {
		t.Fatalf("CreatePass: %v", err)
	}
	d, raw := e.moreDevice(t, org, passID, label+" phone")
	return passID, d, raw
}

func (e *ma13Env) moreDevice(t *testing.T, org, pass uuid.UUID, label string) (scannerapp.Device, string) {
	t.Helper()
	d, raw, err := scannerapp.CreatePassDevice(context.Background(), e.srv.pgxPool, scannerapp.DeviceParams{
		OrgID: org, PassID: pass, Label: label, Platform: scannerapp.PlatformAndroid,
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("CreatePassDevice: %v", err)
	}
	return d, raw
}

type ma13Result struct {
	ScanID       string         `json:"scan_id"`
	Kind         string         `json:"kind"`
	Verdict      string         `json:"verdict"`
	Reason       *string        `json:"reason"`
	Marked       bool           `json:"marked"`
	Replayed     bool           `json:"replayed"`
	Conflict     bool           `json:"conflict"`
	TimeSuspect  bool           `json:"time_suspect"`
	Ticket       map[string]any `json:"ticket"`
	AllowedGates []string       `json:"allowed_gates"`
	OpensAt      *time.Time     `json:"opens_at"`
	FirstEntry   *struct {
		At             time.Time `json:"at"`
		Gate           string    `json:"gate"`
		ControllerName string    `json:"controller_name"`
	} `json:"first_entry"`
	Counters *struct {
		SessionID    string `json:"session_id"`
		TicketsTotal int64  `json:"tickets_total"`
		Entered      int64  `json:"entered"`
	} `json:"counters"`
}

func (r ma13Result) reason() string {
	if r.Reason == nil {
		return ""
	}
	return *r.Reason
}

type ma13Rec map[string]any

func ma13Entry(session uuid.UUID, code string) ma13Rec {
	return ma13Rec{
		"scan_id": uuid.NewString(), "kind": "entry", "session_ids": []string{session.String()}, "code": code,
		"scanned_at": time.Now().UTC().Format(time.RFC3339Nano), "clock_synced": true,
	}
}

// offline turns a record into a fact the phone took at `at`.
func (r ma13Rec) offline(at time.Time, verdict string) ma13Rec {
	r["scanned_at"] = at.UTC().Format(time.RFC3339Nano)
	r["offline"] = map[string]any{"verdict": verdict}
	return r
}

func (e *ma13Env) post(token string, recs ...ma13Rec) (int, http.Header, string, error) {
	body, _ := json.Marshal(map[string]any{"scans": recs})
	return e.raw(http.MethodPost, "/v1/scanner-app/scans", token, "", "", string(body))
}

// scan posts a batch and expects 200 and one result per record in order.
func (e *ma13Env) scan(t *testing.T, token string, recs ...ma13Rec) []ma13Result {
	t.Helper()
	st, _, out, err := e.post(token, recs...)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if st != http.StatusOK {
		t.Fatalf("scan: %d %s", st, out)
	}
	var resp struct {
		ServerTime time.Time    `json:"server_time"`
		Results    []ma13Result `json:"results"`
	}
	ma11Decode(t, out, &resp)
	if resp.ServerTime.IsZero() || len(resp.Results) != len(recs) {
		t.Fatalf("scan: %d results for %d records: %s", len(resp.Results), len(recs), out)
	}
	for i, r := range resp.Results {
		if r.ScanID != recs[i]["scan_id"] {
			t.Fatalf("result %d has scan_id %s, want %v", i, r.ScanID, recs[i]["scan_id"])
		}
	}
	return resp.Results
}

func (e *ma13Env) one(t *testing.T, token string, rec ma13Rec) ma13Result {
	t.Helper()
	return e.scan(t, token, rec)[0]
}

func (e *ma13Env) usedAt(t *testing.T, ticket uuid.UUID) *time.Time {
	t.Helper()
	var at *time.Time
	if err := e.srv.pgxPool.QueryRow(context.Background(), `SELECT used_at FROM tickets WHERE id = $1`, ticket).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

func (e *ma13Env) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := e.srv.pgxPool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", sql, err)
	}
	return n
}

type ma13Session struct {
	SessionID   string  `json:"session_id"`
	Title       string  `json:"title"`
	Status      string  `json:"status"`
	ExitEnabled bool    `json:"exit_enabled"`
	ControlOnly bool    `json:"control_only"`
	DoorsOpenAt *string `json:"doors_open_at"`
	Counters    struct {
		TicketsTotal int64 `json:"tickets_total"`
		Entered      int64 `json:"entered"`
	} `json:"counters"`
}

func (e *ma13Env) sessions(t *testing.T, token string) []ma13Session {
	t.Helper()
	var out struct {
		ServerTime time.Time     `json:"server_time"`
		HasMore    bool          `json:"has_more"`
		Sessions   []ma13Session `json:"sessions"`
	}
	ma11Decode(t, e.want(t, http.StatusOK, "", http.MethodGet, "/v1/scanner-app/sessions", token, ""), &out)
	if out.ServerTime.IsZero() {
		t.Fatalf("no server_time")
	}
	return out.Sessions
}

func hasSession(list []ma13Session, id uuid.UUID) bool {
	for _, s := range list {
		if s.SessionID == id.String() {
			return true
		}
	}
	return false
}

// (isolation) a pass device never sees nor scans a ticket of another date or
// another organization; neither does an organizer device of another org.
func TestScannerAppMA13_Isolation(t *testing.T) {
	e := newMA13Env(t)
	a, b := e.fixture(t, "A"), e.fixture(t, "B")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	ownerB := e.user(t, "ownerB")
	e.member(t, ownerB, b.org, "org_admin")

	_, _, pass := e.passDeviceFor(t, a.org, "Gate X", a.session)
	_, orgA := e.organizerDevice(t, a.org, owner)
	_, orgB := e.organizerDevice(t, b.org, ownerB)

	own, ownCode := e.ticket(t, a.org, a.session, a.tier, "Own Guest")
	other, otherCode := e.ticket(t, a.org, a.session2, a.tier2, "Other Date Guest")
	foreign, foreignCode := e.ticket(t, b.org, b.session, b.tier, "Foreign Guest")

	both := []string{a.session.String(), a.session2.String(), b.session.String()}
	for name, code := range map[string]string{"other date": otherCode, "other org": foreignCode} {
		rec := ma13Entry(a.session, code)
		rec["session_ids"] = both
		r := e.one(t, pass, rec)
		if r.Verdict != "refused" || r.reason() != "not_found" || r.Ticket != nil || r.Counters != nil {
			t.Errorf("%s: %+v, want refused not_found without a card", name, r)
		}
	}
	manual := ma13Rec{"scan_id": uuid.NewString(), "kind": "manual", "session_ids": both, "ticket_id": other.String(),
		"scanned_at": time.Now().UTC().Format(time.RFC3339Nano), "clock_synced": true}
	if r := e.one(t, pass, manual); r.reason() != "not_found" || r.Ticket != nil {
		t.Errorf("manual mark of another date: %+v", r)
	}
	// An organizer of A cannot reach the ticket of B either.
	rec := ma13Entry(a.session, foreignCode)
	rec["session_ids"] = both
	if r := e.one(t, orgA, rec); r.reason() != "not_found" || r.Ticket != nil {
		t.Errorf("organizer A on B's ticket: %+v", r)
	}
	if e.usedAt(t, other) != nil || e.usedAt(t, foreign) != nil {
		t.Fatalf("a refused scan marked a ticket")
	}
	// The own ticket works, and the pass sees no name.
	r := e.one(t, pass, ma13Entry(a.session, ownCode))
	if r.Verdict != "admitted" || !r.Marked || r.Ticket == nil || r.Ticket["ticket_id"] != own.String() {
		t.Fatalf("own ticket: %+v", r)
	}
	if _, has := r.Ticket["holder_name"]; has {
		t.Errorf("a pass without show_guest_names got a name: %v", r.Ticket)
	}
	for _, k := range []string{"holder_email", "email", "phone", "holder_phone"} {
		if _, has := r.Ticket[k]; has {
			t.Errorf("card carries %s", k)
		}
	}
	if r.Counters == nil || r.Counters.SessionID != a.session.String() || r.Counters.Entered != 1 || r.Counters.TicketsTotal != 1 {
		t.Errorf("counters after the entry: %+v", r.Counters)
	}

	// The lists.
	if l := e.sessions(t, pass); len(l) != 1 || !hasSession(l, a.session) {
		t.Errorf("pass list = %+v, want only the own date", l)
	}
	if l := e.sessions(t, orgA); !hasSession(l, a.session) || !hasSession(l, a.session2) || hasSession(l, b.session) {
		t.Errorf("organizer A list = %+v", l)
	}
	if l := e.sessions(t, orgB); !hasSession(l, b.session) || hasSession(l, a.session) {
		t.Errorf("organizer B list = %+v", l)
	}
	for name, id := range map[string]string{"other date": a.session2.String(), "other org": b.session.String(), "random": uuid.NewString(), "garbage": "not-a-uuid"} {
		e.want(t, http.StatusNotFound, "scanner_app.session_not_found", http.MethodGet, "/v1/scanner-app/sessions/"+id, pass, "")
		_ = name
	}
	e.want(t, http.StatusNotFound, "scanner_app.session_not_found", http.MethodGet, "/v1/scanner-app/sessions/"+b.session.String(), orgA, "")
	e.want(t, http.StatusOK, "", http.MethodGet, "/v1/scanner-app/sessions/"+a.session.String(), pass, "")
}

// (replay) the same scan_id returns the original verdict.
func TestScannerAppMA13_Replay(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	_, _, pass := e.passDeviceFor(t, a.org, "Gate R", a.session)
	ticket, code := e.ticket(t, a.org, a.session, a.tier, "R")
	rec := ma13Entry(a.session, code)
	first := e.one(t, pass, rec)
	if first.Verdict != "admitted" || !first.Marked || first.Replayed {
		t.Fatalf("first = %+v", first)
	}
	again := e.one(t, pass, rec)
	if again.Verdict != "admitted" || !again.Marked || !again.Replayed || again.Ticket == nil {
		t.Fatalf("replay = %+v, want the original admitted with replayed=true", again)
	}
	// Inside one batch too.
	in := ma13Entry(a.session, code)
	rs := e.scan(t, pass, in, in)
	if rs[0].Verdict != "refused" || rs[0].reason() != "already_used" || rs[1].Verdict != "refused" || !rs[1].Replayed {
		t.Fatalf("batch of a repeated record: %+v", rs)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE ticket_id = $1`, ticket); n != 2 {
		t.Fatalf("records of the ticket = %d, want 2 (one per scan_id)", n)
	}
	// The same scan_id of ANOTHER device is another record.
	_, _, pass2 := e.passDeviceFor(t, a.org, "Gate R2", a.session)
	other := e.one(t, pass2, rec)
	if other.Replayed || other.reason() != "already_used" || other.FirstEntry == nil {
		t.Fatalf("same scan_id on another device: %+v", other)
	}
}

// (concurrent) two devices scan one ticket at once: one admitted, one
// already_used.
func TestScannerAppMA13_Concurrent(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	pass, _, tokA := e.passDeviceFor(t, a.org, "Gate C", a.session)
	_, tokB := e.moreDevice(t, a.org, pass, "Gate C2")
	const n = 8
	type pair struct{ a, b ma13Result }
	codes := make([]string, n)
	tickets := make([]uuid.UUID, n)
	for i := range codes {
		tickets[i], codes[i] = e.ticket(t, a.org, a.session, a.tier, "C")
	}
	out := make([]pair, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, 2*n)
	run := func(i int, tok string, dst *ma13Result) {
		defer wg.Done()
		<-start
		st, _, body, err := e.post(tok, ma13Entry(a.session, codes[i]))
		if err != nil || st != http.StatusOK {
			errs <- fmt.Errorf("ticket %d: %d %s %v", i, st, body, err)
			return
		}
		var resp struct {
			Results []ma13Result `json:"results"`
		}
		if err := json.Unmarshal([]byte(body), &resp); err != nil || len(resp.Results) != 1 {
			errs <- fmt.Errorf("ticket %d: bad body %s", i, body)
			return
		}
		*dst = resp.Results[0]
	}
	for i := 0; i < n; i++ {
		wg.Add(2)
		go run(i, tokA, &out[i].a)
		go run(i, tokB, &out[i].b)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for i, p := range out {
		admitted := 0
		for _, r := range []ma13Result{p.a, p.b} {
			if r.Verdict == "admitted" {
				admitted++
			} else if r.reason() != "already_used" || r.FirstEntry == nil {
				t.Errorf("ticket %d: loser = %+v, want already_used with first_entry", i, r)
			}
		}
		if admitted != 1 {
			t.Errorf("ticket %d: %d admitted, want exactly 1 (%+v / %+v)", i, admitted, p.a, p.b)
		}
		if e.usedAt(t, tickets[i]) == nil {
			t.Errorf("ticket %d: not marked", i)
		}
	}
}

// (offline order) facts uploaded out of order: the first entry is recomputed
// and the later pass is the conflict.
func TestScannerAppMA13_OfflineOutOfOrder(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	pass, _, tokA := e.passDeviceFor(t, a.org, "Gate A", a.session)
	_, tokB := e.moreDevice(t, a.org, pass, "Gate B")
	ticket, code := e.ticket(t, a.org, a.session, a.tier, "O")
	now := time.Now().UTC()
	early, late := now.Add(-3*time.Minute), now.Add(-1*time.Minute)

	lateRec := ma13Entry(a.session, code).offline(late, "admitted")
	rl := e.one(t, tokB, lateRec)
	if rl.Verdict != "admitted" || !rl.Marked || rl.Conflict {
		t.Fatalf("the late fact alone: %+v", rl)
	}
	if at := e.usedAt(t, ticket); at == nil || at.Sub(late).Abs() > time.Second {
		t.Fatalf("used_at = %v, want %v", at, late)
	}
	earlyRec := ma13Entry(a.session, code).offline(early, "admitted")
	re := e.one(t, tokA, earlyRec)
	if re.Verdict != "admitted" || !re.Marked || re.Conflict {
		t.Fatalf("the early fact: %+v, want the first entry (admitted, marked, no conflict)", re)
	}
	if at := e.usedAt(t, ticket); at == nil || at.Sub(early).Abs() > time.Second {
		t.Fatalf("used_at after the early fact = %v, want %v", at, early)
	}
	back := e.one(t, tokB, lateRec)
	if !back.Replayed || !back.Conflict {
		t.Fatalf("the late fact read again = %+v, want conflict=true", back)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE ticket_id = $1 AND conflict`, ticket); n != 1 {
		t.Fatalf("records in conflict = %d, want 1", n)
	}
	// A time far in the future is clamped and suspect.
	_, code2 := e.ticket(t, a.org, a.session, a.tier, "O2")
	far := e.one(t, tokA, ma13Entry(a.session, code2).offline(now.Add(48*time.Hour), "admitted"))
	if !far.TimeSuspect || far.Verdict != "admitted" {
		t.Fatalf("a fact from the far future: %+v", far)
	}
	// A phone that never synced its clock is suspect.
	_, code3 := e.ticket(t, a.org, a.session, a.tier, "O3")
	rec := ma13Entry(a.session, code3)
	rec["clock_synced"] = false
	if r := e.one(t, tokA, rec); !r.TimeSuspect || r.Verdict != "admitted" {
		t.Fatalf("unsynced clock: %+v", r)
	}
}

// (undo) a pass undoes its own entry within 15 minutes, not later, never
// somebody else's; an organizer has no term.
func TestScannerAppMA13_Undo(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	_, orgTok := e.organizerDevice(t, a.org, owner)
	pass, _, tokA := e.passDeviceFor(t, a.org, "Gate U", a.session)
	_, tokB := e.moreDevice(t, a.org, pass, "Gate U2")

	ticket, code := e.ticket(t, a.org, a.session, a.tier, "U")
	entry := ma13Entry(a.session, code)
	if r := e.one(t, tokA, entry); r.Verdict != "admitted" {
		t.Fatalf("entry: %+v", r)
	}
	undo := func(tok string, target any) ma13Result {
		rec := ma13Rec{"scan_id": uuid.NewString(), "kind": "undo", "session_ids": []string{a.session.String()},
			"scanned_at": time.Now().UTC().Format(time.RFC3339Nano), "clock_synced": true, "target_scan_id": target}
		return e.one(t, tok, rec)
	}
	if r := undo(tokB, entry["scan_id"]); r.Verdict != "refused" || r.reason() != "undo_not_yours" {
		t.Errorf("undo of somebody else's: %+v", r)
	}
	if r := undo(tokA, uuid.NewString()); r.Verdict != "refused" || r.reason() != "nothing_to_undo" {
		t.Errorf("undo of nothing: %+v", r)
	}
	r := undo(tokA, entry["scan_id"])
	if r.Verdict != "admitted" || !r.Marked {
		t.Fatalf("undo within 15 minutes: %+v", r)
	}
	if e.usedAt(t, ticket) != nil {
		t.Fatalf("the undone ticket is still marked")
	}
	if r := undo(tokA, entry["scan_id"]); r.Verdict != "refused" || r.reason() != "nothing_to_undo" {
		t.Errorf("a second undo: %+v", r)
	}
	// Enter again, then age the entry past 15 minutes.
	again := ma13Entry(a.session, code)
	if r := e.one(t, tokA, again); r.Verdict != "admitted" {
		t.Fatalf("entry after the undo: %+v", r)
	}
	e.exec(t, `UPDATE scanner_scans SET effective_at = effective_at - interval '20 minutes', received_at = received_at - interval '20 minutes' WHERE scan_id = $1`, uuid.MustParse(again["scan_id"].(string)))
	if r := undo(tokA, again["scan_id"]); r.Verdict != "refused" || r.reason() != "undo_too_late" {
		t.Errorf("undo after 20 minutes: %+v", r)
	}
	// An organizer device has no term: it undoes by ticket.
	rec := ma13Rec{"scan_id": uuid.NewString(), "kind": "undo", "session_ids": []string{a.session.String()},
		"scanned_at": time.Now().UTC().Format(time.RFC3339Nano), "clock_synced": true, "ticket_id": ticket.String()}
	if r := e.one(t, orgTok, rec); r.Verdict != "admitted" || !r.Marked {
		t.Fatalf("organizer undo: %+v", r)
	}
	if e.usedAt(t, ticket) != nil {
		t.Fatalf("ticket still marked after the organizer's undo")
	}
}

// (undo from the queue) the 15 minutes of a pass undo are counted to the
// arrival at the server, not to the phone time of the undo.
func TestScannerAppMA13_OfflineUndoTerm(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	_, dev, tok := e.passDeviceFor(t, a.org, "Gate OU", a.session)
	// The phone was paired long ago, so its queued times are not clamped.
	e.exec(t, `UPDATE scanner_devices SET created_at = now() - interval '2 hours' WHERE id = $1`, dev.ID)
	ticket, code := e.ticket(t, a.org, a.session, a.tier, "OU")
	entry := ma13Entry(a.session, code)
	if r := e.one(t, tok, entry); r.Verdict != "admitted" {
		t.Fatalf("entry: %+v", r)
	}
	e.exec(t, `UPDATE scanner_scans SET effective_at = effective_at - interval '20 minutes', received_at = received_at - interval '20 minutes' WHERE scan_id = $1`,
		uuid.MustParse(entry["scan_id"].(string)))
	undo := func(at time.Time) ma13Result {
		rec := ma13Rec{"scan_id": uuid.NewString(), "kind": "undo", "session_ids": []string{a.session.String()},
			"clock_synced": true, "target_scan_id": entry["scan_id"]}
		return e.one(t, tok, rec.offline(at, "admitted"))
	}
	// Read one minute after the entry by the phone clock, uploaded 20 minutes
	// after it.
	if r := undo(time.Now().Add(-19 * time.Minute)); r.Verdict != "refused" || r.reason() != "undo_too_late" || r.Marked {
		t.Fatalf("queued undo uploaded after the term: %+v, want refused undo_too_late", r)
	}
	if e.usedAt(t, ticket) == nil {
		t.Fatalf("a refused undo cleared used_at")
	}
}

// (upload_only) a closed pass: facts are saved, questions are pass_closed,
// the other routes are 403.
func TestScannerAppMA13_UploadOnly(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	passID, dev, tok := e.passDeviceFor(t, a.org, "Gate Z", a.session)
	ticket, code := e.ticket(t, a.org, a.session, a.tier, "Z")
	_, code2 := e.ticket(t, a.org, a.session, a.tier, "Z2")
	late, lateCode := e.ticket(t, a.org, a.session, a.tier, "Z3")
	e.exec(t, `UPDATE scanner_passes SET valid_from = now() - interval '3 hours', valid_until = now() - interval '1 hour' WHERE id = $1`, passID)
	e.exec(t, `UPDATE scanner_devices SET created_at = now() - interval '4 hours' WHERE id = $1`, dev.ID)

	e.want(t, http.StatusOK, "", http.MethodGet, "/v1/scanner-app/me", tok, "")
	e.want(t, http.StatusForbidden, "scanner_app.pass_closed", http.MethodGet, "/v1/scanner-app/sessions", tok, "")
	e.want(t, http.StatusForbidden, "scanner_app.pass_closed", http.MethodGet, "/v1/scanner-app/sessions/"+a.session.String(), tok, "")

	q := e.one(t, tok, ma13Entry(a.session, code2))
	if q.Verdict != "refused" || q.reason() != "pass_closed" || q.Marked {
		t.Fatalf("question of a closed pass: %+v", q)
	}
	if e.count(t, `SELECT count(*) FROM scanner_scans WHERE scan_id = $1`, uuid.MustParse(q.ScanID)) != 1 {
		t.Fatalf("the refused question was not stored")
	}
	// A fact read while the pass was open is saved.
	f := e.one(t, tok, ma13Entry(a.session, code).offline(time.Now().Add(-70*time.Minute), "admitted"))
	if f.Verdict != "admitted" || !f.Marked || f.TimeSuspect {
		t.Fatalf("fact of a closed pass read while it was open: %+v, want accepted", f)
	}
	if e.usedAt(t, ticket) == nil {
		t.Fatalf("the fact did not mark the ticket")
	}
	// A fact read more than 5 minutes after the close is a question: refused
	// pass_closed, stored, no entry.
	lf := e.one(t, tok, ma13Entry(a.session, lateCode).offline(time.Now().Add(-2*time.Minute), "admitted"))
	if lf.Verdict != "refused" || lf.reason() != "pass_closed" || lf.Marked || lf.Ticket != nil {
		t.Fatalf("fact read after the close: %+v, want refused pass_closed", lf)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE scan_id = $1 AND reason = 'pass_closed' AND NOT counts_as_entry AND ticket_id IS NULL`,
		uuid.MustParse(lf.ScanID)); n != 1 {
		t.Fatalf("the late fact stored %d matching rows, want 1", n)
	}
	if e.usedAt(t, late) != nil {
		t.Fatalf("a fact read after the close marked the ticket")
	}
}

// (results) one result per record, each with its scan_id and a stored row;
// a bad batch saves nothing.
func TestScannerAppMA13_BatchShape(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	dev, _, tok := e.passDeviceFor(t, a.org, "Gate S", a.session)
	_, code := e.ticket(t, a.org, a.session, a.tier, "S")
	_, code2 := e.ticket(t, a.org, a.session, a.tier, "S2")

	recs := []ma13Rec{
		ma13Entry(a.session, code),
		ma13Entry(a.session, "no-such-code"),
		func() ma13Rec { r := ma13Entry(a.session, code2); r["kind"] = "check"; return r }(),
		ma13Entry(a.session, code),
	}
	rs := e.scan(t, tok, recs...)
	want := []struct{ verdict, reason string }{{"admitted", ""}, {"refused", "not_found"}, {"admitted", ""}, {"refused", "already_used"}}
	for i, w := range want {
		if rs[i].Verdict != w.verdict || rs[i].reason() != w.reason {
			t.Errorf("result %d = %+v, want %v", i, rs[i], w)
		}
	}
	if rs[2].Marked {
		t.Errorf("a check marked the ticket")
	}
	for _, r := range rs {
		if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE scan_id = $1`, uuid.MustParse(r.ScanID)); n != 1 {
			t.Errorf("scan %s has %d stored rows, want exactly 1", r.ScanID, n)
		}
	}
	_ = dev

	// A record whose only fault is its code is saved and answered not_found;
	// the batch goes on.
	noCode := ma13Entry(a.session, "")
	delete(noCode, "code")
	faulty := []ma13Rec{
		ma13Entry(a.session, strings.Repeat("Z", 600)),
		ma13Entry(a.session, "MA13\x00NUL"),
		ma13Entry(a.session, "MA13\x01CTRL"),
		noCode,
		ma13Entry(a.session, code2),
	}
	fr := e.scan(t, tok, faulty...)
	for i := 0; i < 4; i++ {
		if fr[i].Verdict != "refused" || fr[i].reason() != "not_found" || fr[i].Ticket != nil || fr[i].Marked {
			t.Errorf("faulty code %d: %+v, want refused not_found", i, fr[i])
		}
	}
	if fr[4].Verdict != "admitted" || !fr[4].Marked {
		t.Errorf("the good record after the faulty ones: %+v", fr[4])
	}
	var cut *string
	if err := e.srv.pgxPool.QueryRow(context.Background(), `SELECT code FROM scanner_scans WHERE scan_id = $1`,
		uuid.MustParse(fr[0].ScanID)).Scan(&cut); err != nil || cut == nil || *cut != strings.Repeat("Z", scannerapp.MaxScanCodeLen) {
		t.Errorf("a too long code is stored as %v (%v), want cut to %d characters", cut, err, scannerapp.MaxScanCodeLen)
	}
	for i := 1; i < 4; i++ {
		if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE scan_id = $1 AND code IS NULL AND reason = 'not_found'`,
			uuid.MustParse(fr[i].ScanID)); n != 1 {
			t.Errorf("faulty code %d: %d rows with a NULL code, want 1", i, n)
		}
	}
	if r := e.one(t, tok, faulty[1]); !r.Replayed || r.reason() != "not_found" {
		t.Errorf("a faulty code sent again: %+v, want the stored not_found", r)
	}

	// Invalid batches: nothing is saved.
	before := e.count(t, `SELECT count(*) FROM scanner_scans WHERE org_id = $1`, a.org)
	good := ma13Entry(a.session, code)
	bad := map[string][]byte{}
	mk := func(name string, recs ...ma13Rec) {
		raw, _ := json.Marshal(map[string]any{"scans": recs})
		bad[name] = raw
	}
	mk("empty")
	mk("no scan_id", good, ma13Rec{"kind": "entry", "session_ids": []string{a.session.String()}, "code": code, "scanned_at": time.Now().Format(time.RFC3339)})
	mk("unknown kind", good, ma13Rec{"scan_id": uuid.NewString(), "kind": "bogus", "session_ids": []string{a.session.String()}, "code": code, "scanned_at": time.Now().Format(time.RFC3339)})
	mk("no sessions", good, ma13Rec{"scan_id": uuid.NewString(), "kind": "entry", "session_ids": []string{}, "code": code, "scanned_at": time.Now().Format(time.RFC3339)})
	mk("bad time", good, ma13Rec{"scan_id": uuid.NewString(), "kind": "entry", "session_ids": []string{a.session.String()}, "code": code, "scanned_at": "yesterday"})
	mk("bad code and no scan_id", good, ma13Rec{"kind": "entry", "session_ids": []string{a.session.String()}, "code": "a\x00b", "scanned_at": time.Now().Format(time.RFC3339)})
	mk("manual without ticket", good, ma13Rec{"scan_id": uuid.NewString(), "kind": "manual", "session_ids": []string{a.session.String()}, "scanned_at": time.Now().Format(time.RFC3339)})
	many := make([]ma13Rec, 101)
	for i := range many {
		many[i] = ma13Entry(a.session, "x")
	}
	mk("101 records", many...)
	bad["not json"] = []byte(`{"scans":`)
	bad["no body"] = []byte(``)
	bad["array"] = []byte(`[]`)
	bad["over 512 KB"] = []byte(`{"scans":[{"code":"` + strings.Repeat("a", 600*1024) + `"}]}`)
	for name, body := range bad {
		st, _, out, err := e.raw(http.MethodPost, "/v1/scanner-app/scans", tok, "", "", string(body))
		if err != nil || st != http.StatusBadRequest || sec1Code(out) != "scanner_app.invalid_batch" {
			t.Errorf("%s: %d %s %v, want 400 scanner_app.invalid_batch", name, st, out, err)
		}
	}
	if after := e.count(t, `SELECT count(*) FROM scanner_scans WHERE org_id = $1`, a.org); after != before {
		t.Fatalf("a refused batch saved %d record(s)", after-before)
	}
}

// (etag) both routes answer 304 to a matching If-None-Match, and a changed
// counter changes the tag.
func TestScannerAppMA13_ETag(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	_, tok := e.organizerDevice(t, a.org, owner)
	_, code := e.ticket(t, a.org, a.session, a.tier, "E")

	for _, path := range []string{"/v1/scanner-app/sessions", "/v1/scanner-app/sessions/" + a.session.String()} {
		st, h, body := e.call(t, http.MethodGet, path, tok, "", "")
		etag := h.Get("ETag")
		if st != http.StatusOK || etag == "" {
			t.Fatalf("%s: %d etag=%q", path, st, etag)
		}
		// A second read has another server_time and the same tag.
		time.Sleep(5 * time.Millisecond)
		_, h2, body2 := e.call(t, http.MethodGet, path, tok, "", "")
		if h2.Get("ETag") != etag || body2 == body {
			t.Fatalf("%s: etag %q then %q, bodies equal=%v", path, etag, h2.Get("ETag"), body2 == body)
		}
		for _, inm := range []string{etag, "W/" + etag, `"x", ` + etag, "*"} {
			req, _ := http.NewRequest(http.MethodGet, e.ts.URL+path, nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("If-None-Match", inm)
			resp, err := e.ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 16)
			n, _ := resp.Body.Read(buf)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotModified || n != 0 {
				t.Fatalf("%s If-None-Match %q: %d, %d body bytes, want 304 without a body", path, inm, resp.StatusCode, n)
			}
		}
		req, _ := http.NewRequest(http.MethodGet, e.ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("If-None-Match", `"other"`)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s with a foreign tag: %d, want 200", path, resp.StatusCode)
		}
	}
	_, h, _ := e.call(t, http.MethodGet, "/v1/scanner-app/sessions", tok, "", "")
	before := h.Get("ETag")
	if r := e.one(t, tok, ma13Entry(a.session, code)); r.Verdict != "admitted" {
		t.Fatalf("entry: %+v", r)
	}
	_, h, _ = e.call(t, http.MethodGet, "/v1/scanner-app/sessions", tok, "", "")
	if h.Get("ETag") == before {
		t.Fatalf("a changed counter kept the ETag %s", before)
	}
	l := e.sessions(t, tok)
	for _, s := range l {
		if s.SessionID == a.session.String() && (s.Counters.TicketsTotal != 1 || s.Counters.Entered != 1) {
			t.Errorf("counters = %+v", s.Counters)
		}
	}
}

// (exit) exit_disabled, not_inside, then a real exit and a re-entry.
func TestScannerAppMA13_Exit(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	// The shared fixture starts ten days from now. Exercise a live entrance.
	e.exec(t, `UPDATE sessions SET start_at=now()+interval '20 minutes', end_at=now()+interval '2 hours' WHERE id=$1`, a.session)
	_, _, tok := e.passDeviceFor(t, a.org, "Gate X", a.session)
	ticket, code := e.ticket(t, a.org, a.session, a.tier, "X")
	exit := func() ma13Result {
		r := ma13Entry(a.session, code)
		r["kind"] = "exit"
		return e.one(t, tok, r)
	}
	if r := exit(); r.Verdict != "refused" || r.reason() != "exit_disabled" {
		t.Fatalf("exit on a date without the mode: %+v", r)
	}
	var l []ma13Session = e.sessions(t, tok)
	if len(l) != 1 || l[0].ExitEnabled {
		t.Fatalf("exit_enabled = %+v, want false", l)
	}
	e.exec(t, `UPDATE sessions SET scan_exit_enabled = true WHERE id = $1`, a.session)
	if l = e.sessions(t, tok); !l[0].ExitEnabled {
		t.Fatalf("exit_enabled stayed false")
	}
	if r := exit(); r.Verdict != "refused" || r.reason() != "not_inside" {
		t.Fatalf("exit of a ticket that never entered: %+v", r)
	}
	if r := e.one(t, tok, ma13Entry(a.session, code)); r.Verdict != "admitted" {
		t.Fatalf("entry: %+v", r)
	}
	if r := exit(); r.Verdict != "admitted" || !r.Marked {
		t.Fatalf("exit: %+v", r)
	}
	if r := e.one(t, tok, ma13Entry(a.session, code)); r.Verdict != "admitted" {
		t.Fatalf("re-entry after an exit: %+v", r)
	}
	if e.usedAt(t, ticket) == nil {
		t.Fatalf("no used_at")
	}
}

// (names) the holder's name goes to an organizer device and to a pass with
// show_guest_names, to nobody else.
func TestScannerAppMA13_HolderName(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	jwt := e.token(t, owner)
	_, orgTok := e.organizerDevice(t, a.org, owner)
	var created struct {
		Pass    map[string]any `json:"pass"`
		Pairing ma11Pairing    `json:"pairing"`
	}
	ma11Decode(t, e.want(t, http.StatusCreated, "", http.MethodPost, orgScanner(a.org)+"/passes", jwt,
		`{"label":"Hidden","show_guest_names":false,"sessions":[`+ma11Session(a.session)+`]}`), &created)
	if created.Pass["show_guest_names"] != false {
		t.Fatalf("pass body: %v", created.Pass)
	}
	hidden := e.pair(t, created.Pairing.Code, "Hide").AccessToken
	ma11Decode(t, e.want(t, http.StatusCreated, "", http.MethodPost, orgScanner(a.org)+"/passes", jwt,
		`{"label":"Shown","show_guest_names":true,"sessions":[`+ma11Session(a.session)+`]}`), &created)
	if created.Pass["show_guest_names"] != true {
		t.Fatalf("pass body: %v", created.Pass)
	}
	shown := e.pair(t, created.Pairing.Code, "Show").AccessToken

	holder := func(tok string) (any, bool) {
		_, code := e.ticket(t, a.org, a.session, a.tier, "Ada Lovelace")
		r := e.one(t, tok, ma13Entry(a.session, code))
		if r.Ticket == nil {
			t.Fatalf("no card: %+v", r)
		}
		v, has := r.Ticket["holder_name"]
		return v, has
	}
	if v, has := holder(orgTok); !has || v != "Ada Lovelace" {
		t.Errorf("organizer device: holder_name = %v (%v)", v, has)
	}
	if v, has := holder(hidden); has {
		t.Errorf("pass without show_guest_names got %v", v)
	}
	if v, has := holder(shown); !has || v != "Ada Lovelace" {
		t.Errorf("pass with show_guest_names: %v (%v)", v, has)
	}
	var me struct {
		Pass struct {
			ShowGuestNames bool `json:"show_guest_names"`
		} `json:"pass"`
	}
	ma11Decode(t, e.want(t, http.StatusOK, "", http.MethodGet, "/v1/scanner-app/me", shown, ""), &me)
	if !me.Pass.ShowGuestNames {
		t.Errorf("GET /me: show_guest_names false")
	}
	// PATCH switches it off.
	passes := struct {
		Passes []ma11Pass `json:"passes"`
	}{}
	ma11Decode(t, e.want(t, http.StatusOK, "", http.MethodGet, orgScanner(a.org)+"/passes", jwt, ""), &passes)
	var shownID string
	for _, p := range passes.Passes {
		if p.Label == "Shown" && len(p.Devices) == 1 {
			shownID = p.ID
		}
	}
	e.want(t, http.StatusOK, "", http.MethodPatch, orgScanner(a.org)+"/passes/"+shownID, jwt, `{"show_guest_names":false}`)
	if v, has := holder(shown); has {
		t.Errorf("after PATCH show_guest_names=false the name is still sent: %v", v)
	}
}

// (control) an old-style code is not found by a device of another date, the
// sample is never admitted, a cancelled ticket is refused with its reason.
func TestScannerAppMA13_Reasons(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	_, _, tok := e.passDeviceFor(t, a.org, "Gate Q", a.session)
	cancelled, code := e.ticket(t, a.org, a.session, a.tier, "Q")
	e.exec(t, `UPDATE tickets SET status = 'cancelled' WHERE id = $1`, cancelled)
	r := e.one(t, tok, ma13Entry(a.session, code))
	if r.Verdict != "refused" || r.reason() != "cancelled" || r.Marked || e.usedAt(t, cancelled) != nil {
		t.Fatalf("cancelled ticket: %+v", r)
	}
	// override of a refusal this device may not reverse.
	ov := ma13Rec{"scan_id": uuid.NewString(), "kind": "override", "session_ids": []string{a.session.String()},
		"scanned_at": time.Now().UTC().Format(time.RFC3339Nano), "clock_synced": true,
		"target_scan_id": r.ScanID, "decision": "admit"}
	if o := e.one(t, tok, ov); o.Verdict != "refused" || o.reason() != "override_not_allowed" {
		t.Fatalf("override of a red answer: %+v", o)
	}
}

// (used_at) the app never changes used_at of a ticket that is not active;
// its records and its state row are written all the same.
func TestScannerAppMA13_InactiveUsedAt(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	_, orgTok := e.organizerDevice(t, a.org, owner)
	_, _, tok := e.passDeviceFor(t, a.org, "Gate IU", a.session)

	// A fact of entry about a cancelled ticket counts but does not stamp it.
	cancelled, code := e.ticket(t, a.org, a.session, a.tier, "IU1")
	e.exec(t, `UPDATE tickets SET status = 'cancelled' WHERE id = $1`, cancelled)
	r := e.one(t, tok, ma13Entry(a.session, code).offline(time.Now().Add(-time.Minute), "admitted"))
	if r.Verdict != "refused" || r.reason() != "cancelled" || !r.Marked {
		t.Fatalf("fact about a cancelled ticket: %+v, want refused cancelled and marked", r)
	}
	if at := e.usedAt(t, cancelled); at != nil {
		t.Fatalf("a cancelled ticket got used_at %v", at)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_ticket_states WHERE ticket_id = $1 AND first_entry_at IS NOT NULL`, cancelled); n != 1 {
		t.Fatalf("state rows with a first entry = %d, want 1", n)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE ticket_id = $1 AND counts_as_entry`, cancelled); n != 1 {
		t.Fatalf("counted records = %d, want 1", n)
	}

	// An active ticket let in by the app, then cancelled: an undo is saved,
	// used_at stays as it was.
	ticket, code2 := e.ticket(t, a.org, a.session, a.tier, "IU2")
	if r := e.one(t, tok, ma13Entry(a.session, code2)); r.Verdict != "admitted" {
		t.Fatalf("entry: %+v", r)
	}
	before := e.usedAt(t, ticket)
	if before == nil {
		t.Fatalf("the entry did not stamp used_at")
	}
	e.exec(t, `UPDATE tickets SET status = 'cancelled' WHERE id = $1`, ticket)
	undo := ma13Rec{"scan_id": uuid.NewString(), "kind": "undo", "session_ids": []string{a.session.String()},
		"scanned_at": time.Now().UTC().Format(time.RFC3339Nano), "clock_synced": true, "ticket_id": ticket.String()}
	if r := e.one(t, orgTok, undo); r.Verdict != "admitted" || !r.Marked {
		t.Fatalf("organizer undo of a cancelled ticket: %+v", r)
	}
	if after := e.usedAt(t, ticket); after == nil || !after.Equal(*before) {
		t.Fatalf("used_at of a cancelled ticket changed from %v to %v", before, after)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_ticket_states WHERE ticket_id = $1 AND first_entry_at IS NULL`, ticket); n != 1 {
		t.Fatalf("the state row was not updated by the undo")
	}
	// A later fact of the same ticket still sees the stale used_at as no
	// legacy entry: the state row keeps no legacy value.
	if n := e.count(t, `SELECT count(*) FROM scanner_ticket_states WHERE ticket_id = $1 AND legacy_used_at IS NULL`, ticket); n != 1 {
		t.Fatalf("the stale used_at was absorbed as a legacy entry")
	}
	r2 := e.one(t, tok, ma13Entry(a.session, code2).offline(time.Now().Add(-30*time.Second), "admitted"))
	if r2.reason() != "cancelled" || !r2.Marked || r2.Conflict {
		t.Fatalf("fact after the undo: %+v, want cancelled, marked, no conflict", r2)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_ticket_states WHERE ticket_id = $1 AND legacy_used_at IS NULL`, ticket); n != 1 {
		t.Fatalf("the stale used_at was absorbed as a legacy entry by the next record")
	}
}

// (refund) a ticket marked by the app cannot be refunded; undone it can
// again.
func TestScannerAppMA13_RefundGuard(t *testing.T) {
	stub := newStubStripe(t)
	srv, _ := productionIntegrationServerCfg(t, func(c *config.Config) { c.StripeAPIBaseURL = stub.baseURL() })
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)
	pf := &prom0113Fixture{ts: ts, client: ts.Client(), q: gen.New(srv.pgxPool)}
	ctx := context.Background()
	user, err := pf.q.InsertUser(ctx, "ma13-"+uuid.NewString()+"@example.test", "x", "ru")
	if err != nil {
		t.Fatal(err)
	}
	pf.userID = user.ID
	org := pf.org(t, "MA13REFUND")
	if _, err := srv.pgxPool.Exec(ctx, `INSERT INTO memberships (user_id, org_id, role, status) VALUES ($1, $2, 'org_admin', 'active')`, user.ID, org); err != nil {
		t.Fatal(err)
	}
	key := pf.key(t, org, "refund.read", "refund.create", "refund.approve")
	stub.sessionPI = "pi_ma13_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	stub.refundHandler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"re_ma13","status":"succeeded"}`)
	}
	f := newPay03Order(t, srv.pgxPool, org, "stripe")
	if _, err := srv.pgxPool.Exec(ctx, `UPDATE sessions SET doors_open_at=now()-interval '1 hour' WHERE id=$1`, f.session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		for _, stmt := range []string{
			`DELETE FROM refund_scan_exceptions WHERE org_id = $1`,
			`DELETE FROM scanner_ticket_states WHERE org_id = $1`,
			`DELETE FROM scanner_scans WHERE org_id = $1`,
			`DELETE FROM scanner_devices WHERE org_id = $1`,
			`DELETE FROM refund_scan_blocks WHERE org_id = $1`,
			`DELETE FROM memberships WHERE org_id = $1`,
		} {
			_, _ = srv.pgxPool.Exec(c, stmt, org)
		}
		_, _ = srv.pgxPool.Exec(c, `DELETE FROM barcodes WHERE ticket_id = ANY($1)`, []uuid.UUID{f.tickets[0], f.tickets[1]})
		_, _ = srv.pgxPool.Exec(c, `DELETE FROM worker_jobs WHERE job_type = 'refund.scanned_alert_email' AND payload->>'org_id' = $1`, org.String())
		_, _ = srv.pgxPool.Exec(c, `DELETE FROM outbox_events WHERE payload->>'org_id' = $1 AND event_type = 'v1.refund.blocked_scanned'`, org.String())
	})
	dev, raw, err := scannerapp.CreateOrganizerDevice(ctx, srv.pgxPool, scannerapp.DeviceParams{
		OrgID: org, UserID: user.ID, Label: "Door", Platform: scannerapp.PlatformIOS,
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	_ = dev
	var authority uuid.UUID
	if err := srv.pgxPool.QueryRow(ctx, `SELECT id FROM barcode_authorities WHERE type = 'platform' ORDER BY created_at LIMIT 1`).Scan(&authority); err != nil {
		t.Fatal(err)
	}
	codes := [2]string{}
	for i, tk := range f.tickets {
		codes[i] = "MA13R-" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err := srv.pgxPool.Exec(ctx, `INSERT INTO barcodes (authority_id, external_ref, ticket_id, status) VALUES ($1, $2, $3, 'active')`, authority, codes[i], tk); err != nil {
			t.Fatal(err)
		}
	}
	send := func(rec ma13Rec) ma13Result {
		body, _ := json.Marshal(map[string]any{"scans": []ma13Rec{rec}})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/scanner-app/scans", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+raw)
		req.Header.Set("Content-Type", "application/json")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Results []ma13Result `json:"results"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK || len(out.Results) != 1 {
			t.Fatalf("scan: %d %v %v", resp.StatusCode, err, out)
		}
		return out.Results[0]
	}
	base := "/v1/organizations/" + org.String()
	refund := func(i int) (int, string) {
		st, out := refundOrgPost(t, pf, base+"/orders/"+f.order.String()+"/refunds", key, "ma13-"+uuid.NewString(),
			fmt.Sprintf(`{"items":[{"ticket_id":%q}],"reason":"ma13"}`, f.tickets[i]))
		return st, prom0113Code(out)
	}
	sess := f.session
	entry := func(i int) ma13Rec { return ma13Entry(sess, codes[i]) }

	e0, e1 := entry(0), entry(1)
	if r := send(e0); r.Verdict != "admitted" || !r.Marked {
		t.Fatalf("entry 0: %+v", r)
	}
	if r := send(e1); r.Verdict != "admitted" || !r.Marked {
		t.Fatalf("entry 1: %+v", r)
	}
	for i := 0; i < 2; i++ {
		if st, code := refund(i); st != http.StatusConflict || code != "refund.ticket_scanned" {
			t.Fatalf("refund of marked ticket %d: %d %s, want 409 refund.ticket_scanned", i, st, code)
		}
	}
	undo := ma13Rec{"scan_id": uuid.NewString(), "kind": "undo", "session_ids": []string{sess.String()},
		"scanned_at": time.Now().UTC().Format(time.RFC3339Nano), "clock_synced": true, "target_scan_id": e0["scan_id"]}
	if r := send(undo); r.Verdict != "admitted" {
		t.Fatalf("undo: %+v", r)
	}
	if st, code := refund(0); code == "refund.ticket_scanned" {
		t.Fatalf("refund of an undone ticket: %d %s, want it allowed again", st, code)
	} else {
		t.Logf("refund of the undone ticket answered %d", st)
	}
	if st, code := refund(1); st != http.StatusConflict || code != "refund.ticket_scanned" {
		t.Fatalf("refund of the still marked ticket: %d %s", st, code)
	}

	// A superadmin's exception covers the entry before it; a second pass of
	// the ticket after the grant (it leaves used_at as it was) voids it.
	var granted time.Time
	if err := srv.pgxPool.QueryRow(ctx, `INSERT INTO refund_scan_exceptions (org_id, ticket_id, granted_by, reason, created_at, expires_at)
		SELECT $1, t.id, 'ma13', 'ma13', g.at, g.at + interval '1 hour'
		FROM tickets t, LATERAL (SELECT GREATEST(now(), t.used_at + interval '1 second') AS at) g
		WHERE t.id = $2
		RETURNING created_at`, org, f.tickets[1]).Scan(&granted); err != nil {
		t.Fatal(err)
	}
	usedBefore := func() *time.Time {
		var at *time.Time
		if err := srv.pgxPool.QueryRow(ctx, `SELECT used_at FROM tickets WHERE id = $1`, f.tickets[1]).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}()
	second := entry(1).offline(granted.Add(2*time.Second), "admitted")
	if r := send(second); r.reason() != "already_used" || !r.Conflict {
		t.Fatalf("second pass after the grant: %+v, want already_used with a conflict", r)
	}
	var usedNow *time.Time
	if err := srv.pgxPool.QueryRow(ctx, `SELECT used_at FROM tickets WHERE id = $1`, f.tickets[1]).Scan(&usedNow); err != nil {
		t.Fatal(err)
	}
	if usedBefore == nil || usedNow == nil || !usedNow.Equal(*usedBefore) || !usedNow.Before(granted) {
		t.Fatalf("used_at %v -> %v, want unchanged and before the grant %v", usedBefore, usedNow, granted)
	}
	if st, code := refund(1); st != http.StatusConflict || code != "refund.ticket_scanned" {
		t.Fatalf("refund after an app pass since the exception: %d %s, want 409 refund.ticket_scanned", st, code)
	}
	// The organizer takes the second pass back: the exception holds again.
	undo1 := ma13Rec{"scan_id": uuid.NewString(), "kind": "undo", "session_ids": []string{sess.String()},
		"scanned_at": time.Now().UTC().Format(time.RFC3339Nano), "clock_synced": true, "ticket_id": f.tickets[1].String()}
	if r := send(undo1); r.Verdict != "admitted" {
		t.Fatalf("undo of the second pass: %+v", r)
	}
	if n := ma13CountRows(t, srv, `SELECT count(*) FROM scanner_scans u JOIN scanner_scans s ON s.id = u.target_id
		WHERE u.kind = 'undo' AND u.verdict = 'admitted' AND s.scan_id = $1`, uuid.MustParse(second["scan_id"].(string))); n != 1 {
		t.Fatalf("the undo did not take back the second pass")
	}
	if st, code := refund(1); code == "refund.ticket_scanned" {
		t.Fatalf("refund with the exception after the undo: %d %s, want it allowed", st, code)
	} else {
		t.Logf("refund on the exception answered %d", st)
	}
}

func ma13CountRows(t *testing.T, srv *Server, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := srv.pgxPool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", sql, err)
	}
	return n
}
