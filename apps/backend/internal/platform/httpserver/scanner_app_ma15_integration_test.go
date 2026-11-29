//go:build integration

// scanner_app_ma15_integration_test.go - spec 69, MA-15 (the offline copy of a
// date and its changes) through the real router, on the fixtures of the MA-13
// tests. The journal is delayed until the open transactions of the whole
// cluster end, so a change is polled for up to 20 seconds.
//
//	DATABASE_URL=... go test -tags integration -count=1 -p 1 \
//	    ./apps/backend/internal/platform/httpserver/ -run TestScannerAppMA15_
package httpserver

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

type ma15Env struct {
	*ma13Env
	sessionIDs []uuid.UUID
}

func newMA15Env(t *testing.T) *ma15Env {
	t.Helper()
	e := &ma15Env{}
	// Registered first, so it runs LAST: the deletes of the other cleanups
	// write journal rows too.
	t.Cleanup(func() {
		if len(e.sessionIDs) == 0 {
			return
		}
		// The server's pool is closed by now: a connection of its own.
		ctx := context.Background()
		conn, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL"))
		if err != nil {
			t.Logf("cleanup journal: %v", err)
			return
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, `DELETE FROM scanner_copy_journal WHERE session_id = ANY($1)`, e.sessionIDs); err != nil {
			t.Logf("cleanup journal: %v", err)
		}
	})
	e.ma13Env = newMA13Env(t)
	t.Cleanup(func() {
		ctx := context.Background()
		if _, err := e.srv.pgxPool.Exec(ctx, `DELETE FROM scanner_copy_downloads WHERE org_id = ANY($1)`, e.orgs); err != nil {
			t.Logf("cleanup downloads: %v", err)
		}
		if _, err := e.srv.pgxPool.Exec(ctx,
			`DELETE FROM audit_events WHERE action = 'v1.scanner_app.copy_downloaded' AND metadata->>'org_id' = ANY($1::text[])`, orgStrings(e.orgs)); err != nil {
			t.Logf("cleanup audit: %v", err)
		}
	})
	return e
}

func orgStrings(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out
}

// fixture15 is a fixture of ma10 with a second category on the first date and
// the dates remembered for the cleanup.
type ma15Fix struct {
	ma10Fixture
	tierB uuid.UUID
}

func (e *ma15Env) fix(t *testing.T, label string) ma15Fix {
	t.Helper()
	f := ma15Fix{ma10Fixture: e.fixture(t, label), tierB: uuid.New()}
	e.exec(t, `INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, currency) VALUES ($1, $2, 'Balcony', 'fixed', 'EUR')`, f.tierB, f.session)
	e.sessionIDs = append(e.sessionIDs, f.session, f.session2)
	return f
}

// sell makes an invitation ticket of the date (tier nil: without a category)
// with a platform barcode and returns it with the code.
func (e *ma15Env) sell(t *testing.T, org, session uuid.UUID, tier *uuid.UUID, holder string) (uuid.UUID, string) {
	t.Helper()
	ctx := context.Background()
	issuance, ticket := uuid.New(), uuid.New()
	e.exec(t, `INSERT INTO complimentary_issuances (id, org_id, session_id, tier_id, qty, batch_id) VALUES ($1, $2, $3, $4, 1, $5)`,
		issuance, org, session, tier, "ma15-"+issuance.String())
	e.exec(t, `INSERT INTO tickets (id, session_id, tier_id, status, complimentary_issuance_id, issued_at, holder_name)
	           VALUES ($1, $2, $3, 'active', $4, now(), $5)`, ticket, session, tier, issuance, holder)
	code := "MA15-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	var authority uuid.UUID
	if err := e.srv.pgxPool.QueryRow(ctx, `SELECT id FROM barcode_authorities WHERE type = 'platform' ORDER BY created_at LIMIT 1`).Scan(&authority); err != nil {
		t.Fatalf("platform authority: %v", err)
	}
	e.exec(t, `INSERT INTO barcodes (authority_id, external_ref, ticket_id, status) VALUES ($1, $2, $3, 'active')`, authority, code, ticket)
	e.tickets = append(e.tickets, ticket)
	return ticket, code
}

// tierPass makes a pass of the date that takes only the listed categories and
// a device of it.
func (e *ma15Env) tierPass(t *testing.T, org, session uuid.UUID, tiers []uuid.UUID, names bool) (uuid.UUID, scannerapp.Device, string) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	from, until := now.Add(-time.Hour), now.Add(5*time.Hour)
	passID, err := scannerapp.CreatePass(context.Background(), e.srv.pgxPool, scannerapp.CreatePassParams{
		OrgID: org, Label: "MA15 tiers", Kind: scannerapp.PassKindStandard, ValidFrom: &from, ValidUntil: &until, MaxDevices: 5,
		Sessions: []scannerapp.CreatePassSession{{SessionID: session, TierIDs: tiers}},
	}, now)
	if err != nil {
		t.Fatalf("CreatePass: %v", err)
	}
	if names {
		e.exec(t, `UPDATE scanner_passes SET show_guest_names = true WHERE id = $1`, passID)
	}
	d, raw := e.moreDevice(t, org, passID, "MA15 phone")
	return passID, d, raw
}

type ma15Ticket struct {
	TicketID    string     `json:"ticket_id"`
	Number      string     `json:"number"`
	OrderNumber *string    `json:"order_number"`
	TierID      *string    `json:"tier_id"`
	State       string     `json:"state"`
	EnteredAt   *time.Time `json:"entered_at"`
	Inside      bool       `json:"inside"`
	HolderName  *string    `json:"holder_name"`
	FirstEntry  *struct {
		At             time.Time `json:"at"`
		Gate           string    `json:"gate"`
		ControllerName string    `json:"controller_name"`
	} `json:"first_entry"`
	Codes []struct {
		Code    string `json:"code"`
		Source  string `json:"source"`
		Revoked bool   `json:"revoked"`
	} `json:"codes"`
}

type ma15Head struct {
	ServerTime    time.Time `json:"server_time"`
	SessionID     string    `json:"session_id"`
	Cursor        string    `json:"cursor"`
	ValidUntil    time.Time `json:"valid_until"`
	NamesEraseAt  time.Time `json:"names_erase_at"`
	NamesIncluded bool      `json:"names_included"`
	Session       struct {
		StartAt     time.Time  `json:"start_at"`
		EndAt       time.Time  `json:"end_at"`
		DoorsOpenAt *time.Time `json:"doors_open_at"`
		Status      string     `json:"status"`
		ExitEnabled bool       `json:"exit_enabled"`
	} `json:"session"`
	Categories []struct {
		TierID string `json:"tier_id"`
		Name   string `json:"name"`
	} `json:"categories"`
	Tickets []ma15Ticket `json:"tickets"`
}

type ma15Page struct {
	ma15Head
	NextPageToken *string  `json:"next_page_token"`
	Samples       []string `json:"samples"`
}

type ma15Changes struct {
	ma15Head
	HasMore          bool     `json:"has_more"`
	RemovedTicketIDs []string `json:"removed_ticket_ids"`
	Samples          []string `json:"samples"`
}

func (p ma15Head) has(code string) bool {
	for _, tk := range p.Tickets {
		for _, c := range tk.Codes {
			if c.Code == code {
				return true
			}
		}
	}
	return false
}

func copyPath(session uuid.UUID, query string) string {
	p := "/v1/scanner-app/sessions/" + session.String() + "/copy"
	if query != "" {
		p += "?" + query
	}
	return p
}

func changesPath(session uuid.UUID, query string) string {
	p := "/v1/scanner-app/sessions/" + session.String() + "/changes"
	if query != "" {
		p += "?" + query
	}
	return p
}

// copyPage reads one page and expects 200.
func (e *ma15Env) copyPage(t *testing.T, tok string, session uuid.UUID, query string) (ma15Page, string) {
	t.Helper()
	body := e.want(t, http.StatusOK, "", http.MethodGet, copyPath(session, query), tok, "")
	var p ma15Page
	ma11Decode(t, body, &p)
	if p.Cursor == "" || p.SessionID != session.String() || p.ServerTime.IsZero() || p.ValidUntil.Before(p.ServerTime) {
		t.Fatalf("copy page: %s", body)
	}
	return p, body
}

// copyAll downloads every page; it returns the first page, all tickets and
// the raw bodies.
func (e *ma15Env) copyAll(t *testing.T, tok string, session uuid.UUID, limit int) (ma15Page, map[string]ma15Ticket, []string) {
	t.Helper()
	first, body := e.copyPage(t, tok, session, "limit="+strconv.Itoa(limit))
	bodies := []string{body}
	all := map[string]ma15Ticket{}
	for _, tk := range first.Tickets {
		all[tk.TicketID] = tk
	}
	page := first
	for i := 0; page.NextPageToken != nil; i++ {
		if i > 100 {
			t.Fatal("pages never ended")
		}
		next, body := e.copyPage(t, tok, session, "limit="+strconv.Itoa(limit)+"&page_token="+*page.NextPageToken)
		if next.Cursor != first.Cursor {
			t.Errorf("cursor differs between pages")
		}
		if len(next.Samples) != 0 {
			t.Errorf("samples on a later page: %v", next.Samples)
		}
		bodies = append(bodies, body)
		for _, tk := range next.Tickets {
			if _, dup := all[tk.TicketID]; dup {
				t.Errorf("ticket %s on two pages", tk.TicketID)
			}
			all[tk.TicketID] = tk
		}
		page = next
	}
	return first, all, bodies
}

// feed follows the changes of one device on one date.
type ma15Feed struct {
	t       *testing.T
	e       *ma15Env
	tok     string
	session uuid.UUID
	cursor  string
	tickets map[string]ma15Ticket
	removed map[string]bool
}

func (e *ma15Env) newFeed(t *testing.T, tok string, session uuid.UUID) *ma15Feed {
	t.Helper()
	first, all, _ := e.copyAll(t, tok, session, 0)
	f := &ma15Feed{t: t, e: e, tok: tok, session: session, cursor: first.Cursor, tickets: all, removed: map[string]bool{}}
	for i := 0; i < 100; i++ {
		if !f.read().HasMore {
			return f
		}
	}
	t.Fatal("changes never ended")
	return nil
}

func (f *ma15Feed) read() ma15Changes {
	f.t.Helper()
	body := f.e.want(f.t, http.StatusOK, "", http.MethodGet, changesPath(f.session, "after="+f.cursor), f.tok, "")
	var c ma15Changes
	ma11Decode(f.t, body, &c)
	if c.Cursor == "" || c.SessionID != f.session.String() {
		f.t.Fatalf("changes: %s", body)
	}
	f.cursor = c.Cursor
	for _, tk := range c.Tickets {
		f.tickets[tk.TicketID] = tk
		delete(f.removed, tk.TicketID)
	}
	for _, id := range c.RemovedTicketIDs {
		f.removed[id] = true
		delete(f.tickets, id)
	}
	return c
}

func (f *ma15Feed) until(what string, ok func() bool) {
	f.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		f.read()
		if ok() {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("%s: never arrived", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestScannerAppMA15_Scope(t *testing.T) {
	e := newMA15Env(t)
	a, b := e.fix(t, "A"), e.fix(t, "B")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	_, orgTok := e.organizerDevice(t, a.org, owner)

	t1, c1 := e.sell(t, a.org, a.session, &a.tier, "Guest One")
	_, c2 := e.sell(t, a.org, a.session, &a.tierB, "Guest Two")
	t3, c3 := e.sell(t, a.org, a.session, nil, "Guest Three")
	_, c4 := e.sell(t, a.org, a.session2, &a.tier2, "Other Date")
	_, cB := e.sell(t, b.org, b.session, &b.tier, "Foreign")

	// A pass of one category: its category and the ticket without one.
	_, _, passTok := e.tierPass(t, a.org, a.session, []uuid.UUID{a.tier}, false)
	first, all, bodies := e.copyAll(t, passTok, a.session, 0)
	if !first.has(c1) || !first.has(c3) || first.has(c2) || first.has(c4) || first.has(cB) || len(all) != 2 {
		t.Fatalf("pass copy holds %d tickets: %+v", len(all), first.Tickets)
	}
	if _, ok := all[t1.String()]; !ok {
		t.Errorf("own category ticket missing")
	}
	if tk := all[t3.String()]; tk.TierID != nil || tk.State != "active" || tk.EnteredAt != nil || tk.FirstEntry != nil || tk.Inside {
		t.Errorf("ticket without a category: %+v", tk)
	}
	if len(first.Categories) != 1 || first.Categories[0].TierID != a.tier.String() {
		t.Errorf("pass categories = %+v, want only its own", first.Categories)
	}
	for _, body := range bodies {
		for _, secret := range []string{c2, c4, cB, b.org.String(), b.session.String(), "Guest One", "Guest Three", "holder_name"} {
			if strings.Contains(body, secret) {
				t.Errorf("a pass without names or beyond its scope got %q", secret)
			}
		}
	}
	if first.NamesIncluded || !first.NamesEraseAt.After(first.ServerTime) || first.Session.Status != "scheduled" {
		t.Errorf("head = %+v", first.ma15Head)
	}

	// The same pass with names.
	_, _, namesTok := e.tierPass(t, a.org, a.session, []uuid.UUID{a.tier}, true)
	named, namedAll, _ := e.copyAll(t, namesTok, a.session, 0)
	if !named.NamesIncluded || namedAll[t1.String()].HolderName == nil || *namedAll[t1.String()].HolderName != "Guest One" {
		t.Errorf("pass with names: %+v", named.Tickets)
	}

	// An organizer device: the whole date, names included.
	org, orgAll, _ := e.copyAll(t, orgTok, a.session, 0)
	if !org.has(c1) || !org.has(c2) || !org.has(c3) || org.has(c4) || org.has(cB) || len(orgAll) != 3 || !org.NamesIncluded {
		t.Fatalf("organizer copy: %+v", org.Tickets)
	}
	if h := orgAll[t1.String()].HolderName; h == nil || *h != "Guest One" {
		t.Errorf("organizer got no name: %+v", orgAll[t1.String()])
	}

	// Dates outside the device are the one 404; a bad id too.
	for name, c := range map[string]struct{ tok, cursor string }{"pass": {passTok, first.Cursor}, "organizer": {orgTok, org.Cursor}} {
		e.want(t, http.StatusNotFound, "scanner_app.session_not_found", http.MethodGet, copyPath(b.session, ""), c.tok, "")
		e.want(t, http.StatusNotFound, "scanner_app.session_not_found", http.MethodGet, changesPath(b.session, "after="+c.cursor), c.tok, "")
		_ = name
	}
	e.want(t, http.StatusNotFound, "scanner_app.session_not_found", http.MethodGet, copyPath(a.session2, ""), passTok, "")
	e.want(t, http.StatusNotFound, "scanner_app.session_not_found", http.MethodGet, "/v1/scanner-app/sessions/not-a-uuid/copy", orgTok, "")
	e.want(t, http.StatusUnauthorized, "", http.MethodGet, copyPath(a.session, ""), "", "")
}

func TestScannerAppMA15_PagesAndAudit(t *testing.T) {
	e := newMA15Env(t)
	a := e.fix(t, "A")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	dev, orgTok := e.organizerDevice(t, a.org, owner)
	for i := 0; i < 3; i++ {
		e.sell(t, a.org, a.session, &a.tier, "P")
	}
	first, all, bodies := e.copyAll(t, orgTok, a.session, 1)
	if len(all) != 3 || len(bodies) != 3 {
		t.Fatalf("limit=1 gave %d pages with %d tickets, want 3 and 3", len(bodies), len(all))
	}
	if first.NextPageToken == nil {
		t.Fatalf("first page has no next_page_token")
	}
	last := bodies[len(bodies)-1]
	if !strings.Contains(last, `"next_page_token":null`) || !strings.Contains(last, `"samples":[]`) {
		t.Errorf("last page: %s", last)
	}
	// One download = one audit row, the later pages add none.
	if rows := e.audits(t, "v1.scanner_app.copy_downloaded", a.session.String()); len(rows) != 1 ||
		rows[0].ActorType != "device" || rows[0].ActorID != dev.ID.String() {
		t.Errorf("audit rows = %+v, want one of the device", rows)
	}
	// A limit that is not a number or out of range does not fail.
	for _, q := range []string{"limit=abc", "limit=-5", "limit=999999"} {
		e.want(t, http.StatusOK, "", http.MethodGet, copyPath(a.session, q), orgTok, "")
	}
	// A page token of another device is the invalid cursor.
	_, _, otherTok := e.tierPass(t, a.org, a.session, nil, false)
	e.want(t, http.StatusBadRequest, "scanner_app.invalid_cursor", http.MethodGet,
		copyPath(a.session, "limit=1&page_token="+*first.NextPageToken), otherTok, "")
	e.want(t, http.StatusBadRequest, "scanner_app.invalid_cursor", http.MethodGet, copyPath(a.session, "page_token=garbage"), orgTok, "")
	// And a bad or missing cursor of the changes.
	e.want(t, http.StatusBadRequest, "scanner_app.invalid_cursor", http.MethodGet, changesPath(a.session, "after=garbage"), orgTok, "")
	e.want(t, http.StatusBadRequest, "scanner_app.invalid_cursor", http.MethodGet, changesPath(a.session, ""), orgTok, "")
}

func TestScannerAppMA15_Gzip(t *testing.T) {
	e := newMA15Env(t)
	a := e.fix(t, "A")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	_, orgTok := e.organizerDevice(t, a.org, owner)
	_, code := e.sell(t, a.org, a.session, &a.tier, "Z")

	get := func(path, enc string) (*http.Response, []byte) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, e.ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+orgTok)
		req.Header.Set("Accept-Encoding", enc)
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, raw
	}
	resp, raw := get(copyPath(a.session, ""), "gzip")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != "gzip" ||
		!strings.Contains(resp.Header.Get("Vary"), "Accept-Encoding") {
		t.Fatalf("gzip copy: %d %v", resp.StatusCode, resp.Header)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("not gzip: %v", err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	var p ma15Page
	if err := json.Unmarshal(plain, &p); err != nil || !p.has(code) {
		t.Fatalf("gunzipped copy: %v %s", err, plain)
	}
	// The changes too, and a plain request is not compressed.
	cresp, craw := get(changesPath(a.session, "after="+p.Cursor), "gzip, deflate")
	if cresp.StatusCode != http.StatusOK || cresp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip changes: %d %v %s", cresp.StatusCode, cresp.Header, craw)
	}
	resp, raw = get(copyPath(a.session, ""), "identity")
	if resp.Header.Get("Content-Encoding") != "" || !strings.Contains(resp.Header.Get("Vary"), "Accept-Encoding") || !json.Valid(raw) {
		t.Fatalf("identity copy: %v", resp.Header)
	}
}

func TestScannerAppMA15_Changes(t *testing.T) {
	e := newMA15Env(t)
	a := e.fix(t, "A")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	_, orgTok := e.organizerDevice(t, a.org, owner)
	_, _, gateTok := e.passDeviceFor(t, a.org, "Gate M", a.session)
	_, _, tierTok := e.tierPass(t, a.org, a.session, []uuid.UUID{a.tier}, false)

	known, knownCode := e.sell(t, a.org, a.session, &a.tier, "Known")
	feed := e.newFeed(t, orgTok, a.session)
	tierFeed := e.newFeed(t, tierTok, a.session)
	if _, ok := feed.tickets[known.String()]; !ok {
		t.Fatalf("the copy lacks the ticket sold before it")
	}
	if c := feed.read(); len(c.Tickets) != 0 || len(c.RemovedTicketIDs) != 0 || c.HasMore {
		// An idle read may still repeat rows at or after the horizon, but never invent removals.
		if len(c.RemovedTicketIDs) != 0 {
			t.Fatalf("idle changes removed %v", c.RemovedTicketIDs)
		}
	}

	// A sale reaches the cursor of both devices, in the scope of each.
	sold, soldCode := e.sell(t, a.org, a.session, &a.tier, "Fresh Sale")
	other, _ := e.sell(t, a.org, a.session, &a.tierB, "Other Category")
	feed.until("sale", func() bool { _, ok := feed.tickets[sold.String()]; return ok })
	tierFeed.until("sale on the pass", func() bool { _, ok := tierFeed.tickets[sold.String()]; return ok })
	if tk := feed.tickets[sold.String()]; len(tk.Codes) == 0 || tk.Codes[0].Code != soldCode || tk.Codes[0].Source != "barcode" || tk.Codes[0].Revoked {
		t.Errorf("sold ticket codes: %+v", tk.Codes)
	}
	if feed.tickets[sold.String()].HolderName == nil {
		t.Errorf("organizer feed lacks the name")
	}
	if tk := tierFeed.tickets[sold.String()]; tk.HolderName != nil {
		t.Errorf("pass feed got a name: %+v", tk)
	}
	feed.until("other category", func() bool { _, ok := feed.tickets[other.String()]; return ok })
	tierFeed.read()
	if _, leaked := tierFeed.tickets[other.String()]; leaked {
		t.Errorf("a ticket of another category reached the pass feed")
	}

	// A return: the ticket stays, its state changes.
	e.exec(t, `UPDATE tickets SET status = 'cancelled', cancelled_at = now() WHERE id = $1`, sold)
	feed.until("cancel", func() bool { return feed.tickets[sold.String()].State != "active" })
	if st := feed.tickets[sold.String()].State; st != "cancelled" && st != "refunded" {
		t.Errorf("state after the return = %q", st)
	}

	// An entry on another device arrives by the cursor.
	r := e.one(t, gateTok, ma13Entry(a.session, knownCode))
	if r.Verdict != "admitted" {
		t.Fatalf("entry: %+v", r)
	}
	feed.until("entry", func() bool { return feed.tickets[known.String()].EnteredAt != nil })
	tk := feed.tickets[known.String()]
	if !tk.Inside || tk.FirstEntry == nil || tk.FirstEntry.Gate == "" {
		t.Errorf("entered ticket: %+v", tk)
	}

	// A move to another date and a category of another pass: removed.
	e.exec(t, `UPDATE tickets SET session_id = $2, tier_id = $3 WHERE id = $1`, known, a.session2, a.tier2)
	feed.until("move", func() bool { return feed.removed[known.String()] })
	tierFeed.until("move on the pass", func() bool { return tierFeed.removed[known.String()] })
	e.exec(t, `UPDATE tickets SET tier_id = $2 WHERE id = $1`, other, a.tier)
	tierFeed.until("category into the pass", func() bool { _, ok := tierFeed.tickets[other.String()]; return ok })
	e.exec(t, `UPDATE tickets SET tier_id = $2 WHERE id = $1`, other, a.tierB)
	tierFeed.until("category out of the pass", func() bool { return tierFeed.removed[other.String()] })
}

func TestScannerAppMA15_Refusals(t *testing.T) {
	e := newMA15Env(t)
	a := e.fix(t, "A")
	e.sell(t, a.org, a.session, &a.tier, "R")

	// 429: the eleventh download of the hour.
	_, _, limTok := e.tierPass(t, a.org, a.session, nil, false)
	for i := 0; i < 10; i++ {
		e.want(t, http.StatusOK, "", http.MethodGet, copyPath(a.session, ""), limTok, "")
	}
	st, h, body := e.call(t, http.MethodGet, copyPath(a.session, ""), limTok, "", "")
	if st != http.StatusTooManyRequests || sec1Code(body) != "scanner_app.too_many_downloads" {
		t.Fatalf("11th download: %d %s", st, body)
	}
	secs, err := strconv.Atoi(h.Get("Retry-After"))
	if err != nil || secs < 1 || secs > 3600 {
		t.Errorf("Retry-After = %q", h.Get("Retry-After"))
	}
	var env struct {
		Error struct {
			Details struct {
				RetryAfter int `json:"retry_after_seconds"`
			} `json:"details"`
		} `json:"error"`
	}
	ma11Decode(t, body, &env)
	if env.Error.Details.RetryAfter != secs {
		t.Errorf("details.retry_after_seconds = %d, header %d", env.Error.Details.RetryAfter, secs)
	}
	// The limit is per device: the changes and another device still work.
	_, _, freshTok := e.tierPass(t, a.org, a.session, nil, false)
	e.want(t, http.StatusOK, "", http.MethodGet, copyPath(a.session, ""), freshTok, "")

	// 410: the categories of the pass change.
	passID, _, tok := e.tierPass(t, a.org, a.session, []uuid.UUID{a.tier}, false)
	first, _ := e.copyPage(t, tok, a.session, "limit=1")
	e.exec(t, `INSERT INTO scanner_pass_tiers (pass_id, session_id, tier_id) VALUES ($1, $2, $3)`, passID, a.session, a.tierB)
	e.want(t, http.StatusGone, "scanner_app.copy_stale", http.MethodGet, changesPath(a.session, "after="+first.Cursor), tok, "")
	if first.NextPageToken != nil {
		e.want(t, http.StatusGone, "scanner_app.copy_stale", http.MethodGet,
			copyPath(a.session, "limit=1&page_token="+*first.NextPageToken), tok, "")
	}
	// A new download works and its cursor is good.
	fresh, _ := e.copyPage(t, tok, a.session, "")
	e.want(t, http.StatusOK, "", http.MethodGet, changesPath(a.session, "after="+fresh.Cursor), tok, "")

	// 403: a closed pass; 401: a revoked device.
	closedPass, closedDev, closedTok := e.passDeviceFor(t, a.org, "Gate Closed", a.session)
	e.exec(t, `UPDATE scanner_passes SET valid_from = now() - interval '3 hours', valid_until = now() - interval '1 hour' WHERE id = $1`, closedPass)
	e.exec(t, `UPDATE scanner_devices SET created_at = now() - interval '4 hours' WHERE id = $1`, closedDev.ID)
	e.want(t, http.StatusForbidden, "scanner_app.pass_closed", http.MethodGet, copyPath(a.session, ""), closedTok, "")
	e.want(t, http.StatusForbidden, "scanner_app.pass_closed", http.MethodGet, changesPath(a.session, "after="+fresh.Cursor), closedTok, "")

	_, revDev, revTok := e.passDeviceFor(t, a.org, "Gate Revoked", a.session)
	e.want(t, http.StatusOK, "", http.MethodGet, copyPath(a.session, ""), revTok, "")
	if _, err := scannerapp.RevokeDevice(context.Background(), e.srv.pgxPool, a.org, revDev.ID, nil, "revoked_by_user", time.Now().UTC()); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	e.want(t, http.StatusUnauthorized, "", http.MethodGet, copyPath(a.session, ""), revTok, "")
	e.want(t, http.StatusUnauthorized, "", http.MethodGet, changesPath(a.session, "after=x"), revTok, "")
}
