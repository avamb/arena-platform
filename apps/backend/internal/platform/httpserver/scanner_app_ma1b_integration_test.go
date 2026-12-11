//go:build integration

// scanner_app_ma1b_integration_test.go - spec 69, MA-1B: the scan log CSV
// (organization route and organizer-device route) and the report after a date,
// through the real router, the real salesnotify store and the real job. Only
// the Telegram sender is a fake.
//
//	DATABASE_URL=... go test -tags integration -count=1 -p 1 \
//	    ./apps/backend/internal/platform/httpserver/ -run TestScannerAppMA1B_
package httpserver

import (
	"context"
	"encoding/csv"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/apikeys"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scanreport"
)

func ma1bParse(t *testing.T, body string) [][]string {
	t.Helper()
	if !strings.HasPrefix(body, "\xEF\xBB\xBF") {
		t.Fatalf("no BOM: %q", body[:min(len(body), 20)])
	}
	r := csv.NewReader(strings.NewReader(strings.TrimPrefix(body, "\xEF\xBB\xBF")))
	r.Comma = ';'
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v\n%s", err, body)
	}
	return recs
}

func ma1bCol(t *testing.T, header []string, name string) int {
	t.Helper()
	for i, h := range header {
		if h == name {
			return i
		}
	}
	t.Fatalf("no column %q in %v", name, header)
	return -1
}

// (MA-1B) content, order, escaping, names, isolation of both routes.
func TestScannerAppMA1B_ScanLogCSV(t *testing.T) {
	e := newMA17Env(t)
	a, b := e.fixture(t, "A"), e.fixture(t, "B")
	owner, ownerB := e.user(t, "owner"), e.user(t, "ownerB")
	e.member(t, owner, a.org, "org_admin")
	e.member(t, ownerB, b.org, "org_admin")
	tokA, tokB := e.token(t, owner), e.token(t, ownerB)
	_, _, gateA := e.passDeviceFor(t, a.org, "Gate A", a.session)
	_, _, gateB := e.passDeviceFor(t, a.org, "Gate B", a.session)
	_, orgDev := e.organizerDevice(t, a.org, owner)
	_, orgDevB := e.organizerDevice(t, b.org, ownerB)

	t1, c1 := e.ticket(t, a.org, a.session, a.tier, "=1+1")
	_, c2 := e.ticket(t, a.org, a.session, a.tier, `Say "Hi"; Bob`)
	t3, _ := e.ticket(t, a.org, a.session, a.tier, "Macs Guest")
	e.exec(t, `UPDATE tickets SET holder_email = 'secret@example.com' WHERE id = $1`, t1)

	now := time.Now().UTC()
	if r := e.one(t, gateA, ma13Entry(a.session, c1)); r.Verdict != "admitted" {
		t.Fatalf("entry 1: %+v", r)
	}
	if r := e.one(t, gateB, ma13Entry(a.session, c1)); r.reason() != "already_used" {
		t.Fatalf("repeat: %+v", r)
	}
	if r := e.one(t, gateB, ma13Entry(a.session, c2).offline(now.Add(-time.Minute), "admitted")); r.Verdict != "admitted" {
		t.Fatalf("offline entry: %+v", r)
	}
	look := ma13Entry(a.session, c2)
	look["kind"] = "check"
	e.one(t, gateA, look)
	macsAt := now.Add(-20 * time.Minute)
	e.exec(t, `INSERT INTO scan_events (org_id, session_id, ticket_id, credential_code, scanned_at, gate, result, source, scanner_label)
	           VALUES ($1, $2, $3, $4, $5, 'MACS Door', 'admitted', 'arena_scanner', 'Ola')`,
		a.org, a.session, t3, "ma1b-"+uuid.NewString(), macsAt)

	path := "/v1/organizations/" + a.org.String() + "/sessions/" + a.session.String() + "/scan-log.csv"
	body := e.want(t, http.StatusOK, "", http.MethodGet, path, tokA, "")
	recs := ma1bParse(t, body)
	head := recs[0]
	if got := strings.Join(head, "|"); !strings.HasPrefix(got, "Time|Record|Verdict|Reason|Ticket|Order number|Category|Sector|Row|Seat|Gate|Controller|Device|Source|Offline|Double entry|Guest") {
		t.Fatalf("header = %s", got)
	}
	// 3 app records (entry, refused repeat, offline entry; the check is left
	// out) and the MACS first admission.
	if len(recs) != 1+4 {
		t.Fatalf("rows = %d, want 4 data rows:\n%s", len(recs)-1, body)
	}
	tm, kind, verdict, reason := ma1bCol(t, head, "Time"), ma1bCol(t, head, "Record"), ma1bCol(t, head, "Verdict"), ma1bCol(t, head, "Reason")
	gate, src, off, guest := ma1bCol(t, head, "Gate"), ma1bCol(t, head, "Source"), ma1bCol(t, head, "Offline"), ma1bCol(t, head, "Guest")
	for i := 2; i < len(recs); i++ {
		if recs[i][tm] < recs[i-1][tm] {
			t.Errorf("rows not in time order: %q before %q", recs[i-1][tm], recs[i][tm])
		}
		if recs[i][kind] == "check" {
			t.Errorf("a check is in the log: %v", recs[i])
		}
	}
	var sawMacs, sawRefused, sawOffline, sawFormula, sawQuote bool
	for _, r := range recs[1:] {
		switch {
		case r[src] == "arena_scanner" && r[gate] == "MACS Door" && r[kind] == "entry" && r[verdict] == "admitted":
			sawMacs = true
		case r[verdict] == "refused" && r[reason] == "already_used":
			sawRefused = true
		case r[off] == "yes":
			sawOffline = true
		}
		if r[guest] == "'=1+1" {
			sawFormula = true
		}
		if r[guest] == `Say "Hi"; Bob` {
			sawQuote = true
		}
	}
	if !sawMacs || !sawRefused || !sawOffline || !sawFormula || !sawQuote {
		t.Errorf("macs=%v refused=%v offline=%v formula=%v quote=%v\n%s", sawMacs, sawRefused, sawOffline, sawFormula, sawQuote, body)
	}
	if strings.Contains(body, "secret@example.com") || strings.Contains(body, "@") {
		t.Errorf("the log carries an address:\n%s", body)
	}

	// The header is localized, the values are not.
	ru := ma1bParse(t, e.want(t, http.StatusOK, "", http.MethodGet, path+"?locale=ru", tokA, ""))
	if ru[0][0] != "Время" || ru[1][kind] != recs[1][kind] {
		t.Errorf("ru header %v", ru[0])
	}

	// The organizer's device gets the same file.
	devPath := "/v1/scanner-app/sessions/" + a.session.String() + "/scan-log.csv"
	dev := ma1bParse(t, e.want(t, http.StatusOK, "", http.MethodGet, devPath, orgDev, ""))
	if len(dev) != len(recs) || dev[0][len(dev[0])-1] != "Guest" {
		t.Errorf("device log: %d rows, header %v", len(dev), dev[0])
	}
	// A pass device is refused, another organization's device does not see the date.
	e.want(t, http.StatusForbidden, "scanner_app.organizer_only", http.MethodGet, devPath, gateA, "")
	e.want(t, http.StatusNotFound, "scanner_app.session_not_found", http.MethodGet, devPath, orgDevB, "")
	e.want(t, http.StatusNotFound, "scanner_app.session_not_found", http.MethodGet, "/v1/scanner-app/sessions/nope/scan-log.csv", orgDev, "")
	e.want(t, http.StatusUnauthorized, "", http.MethodGet, devPath, "", "")

	// Organization isolation.
	e.want(t, http.StatusForbidden, "permissions.denied", http.MethodGet, path, tokB, "")
	bPath := "/v1/organizations/" + b.org.String() + "/sessions/" + b.session.String() + "/scan-log.csv"
	e.want(t, http.StatusForbidden, "permissions.denied", http.MethodGet, bPath, tokA, "")
	// Another organization's date under one's own organization path is a 404.
	e.want(t, http.StatusNotFound, "session.not_found", http.MethodGet,
		"/v1/organizations/"+a.org.String()+"/sessions/"+b.session.String()+"/scan-log.csv", tokA, "")
	if l := ma1bParse(t, e.want(t, http.StatusOK, "", http.MethodGet, bPath, tokB, "")); len(l) != 1 {
		t.Errorf("organization B's empty log has %d rows", len(l))
	}

	// An organization API key with the two scopes reads the log, without names.
	_, rawKey, err := apikeys.Issue(context.Background(), apikeys.NewStoreFromQueries(gen.New(e.srv.pgxPool)), apikeys.IssueInput{
		OrgID: a.org, Name: "ma1b-" + uuid.NewString()[:8], Scopes: []string{"scan_event.read", "session.read"}, CreatedBy: owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.srv.pgxPool.Exec(context.Background(), `DELETE FROM api_keys WHERE org_id = $1`, a.org)
	})
	kl := ma1bParse(t, e.want(t, http.StatusOK, "", http.MethodGet, path, rawKey, ""))
	if len(kl) != len(recs) || strings.Contains(strings.Join(kl[0], "|"), "Guest") {
		t.Errorf("API key log: %d rows, header %v", len(kl), kl[0])
	}
	for _, r := range kl {
		if strings.Contains(strings.Join(r, "|"), "Macs Guest") {
			t.Errorf("API key log carries a name: %v", r)
		}
	}

	// Two hours after the end of the date the names are gone: no column.
	e.exec(t, `UPDATE sessions SET start_at = now() - interval '6 hours', end_at = now() - interval '3 hours' WHERE id = $1`, a.session)
	late := e.want(t, http.StatusOK, "", http.MethodGet, path, tokA, "")
	if strings.Contains(late, "Guest") || strings.Contains(late, "Macs Guest") || strings.Contains(late, "Bob") {
		t.Errorf("names after the cutoff:\n%s", late)
	}
	if len(ma1bParse(t, late)) != len(recs) {
		t.Errorf("rows changed after the cutoff")
	}
	if l := ma1bParse(t, e.want(t, http.StatusOK, "", http.MethodGet, devPath, orgDev, "")); l[0][len(l[0])-1] == "Guest" {
		t.Errorf("device log has names after the cutoff")
	}
}

// (MA-1B) a pass device never gets names even before the cutoff: it has no
// route to the log at all (organizer only, covered above); the report carries
// no person at all.
func TestScannerAppMA1B_SessionReport(t *testing.T) {
	e := newMA17Env(t)
	a, b := e.fixture(t, "A"), e.fixture(t, "B")
	t.Cleanup(func() {
		_, _ = e.srv.pgxPool.Exec(context.Background(), `DELETE FROM sales_notification_deliveries WHERE key = ANY($1)`,
			[]string{"scanreport:" + a.session.String(), "scanreport:" + b.session.String()})
	})
	_, _, gateA := e.passDeviceFor(t, a.org, "Gate A", a.session)
	_, _, gateB := e.passDeviceFor(t, a.org, "Gate B", a.session)
	_, c1 := e.ticket(t, a.org, a.session, a.tier, "Name One")
	_, c2 := e.ticket(t, a.org, a.session, a.tier, "Name Two")
	e.ticket(t, a.org, a.session, a.tier, "Name Three")
	now := time.Now().UTC()
	e.one(t, gateA, ma13Entry(a.session, c1).offline(now.Add(-4*time.Minute), "admitted"))
	e.one(t, gateB, ma13Entry(a.session, c2))
	if r := e.one(t, gateB, ma13Entry(a.session, c1).offline(now.Add(-2*time.Minute), "admitted")); !r.Conflict {
		t.Fatalf("expected a conflict: %+v", r)
	}

	e.subscribe(t, &a.org, "ma1b-a")
	chatA := e.lastChat()
	e.subscribe(t, &b.org, "ma1b-b")
	chatB := e.lastChat()
	e.subscribe(t, nil, "ma1b-op")
	chatOp := e.lastChat()
	job := scanreport.New(scanreport.Options{Pool: e.srv.pgxPool, Announcer: e.disp})

	// The date is not over yet: nothing.
	if n, err := job.RunOnce(context.Background(), now); err != nil || n != 0 {
		t.Fatalf("early run: n=%d err=%v", n, err)
	}
	// Two hours after the end, the report; the switch off first: nothing.
	e.exec(t, `UPDATE sessions SET start_at = now() - interval '6 hours', end_at = now() - interval '3 hours' WHERE id = $1`, a.session)
	e.exec(t, `UPDATE sales_notification_subscriptions SET on_session_report = false WHERE chat_id = $1`, chatA)
	if n, err := job.RunOnce(context.Background(), now); err != nil || n != 0 || len(e.sender.to(chatA)) != 0 {
		t.Fatalf("switch off: n=%d err=%v msgs=%v", n, err, e.sender.to(chatA))
	}
	e.exec(t, `UPDATE sales_notification_subscriptions SET on_session_report = true WHERE chat_id = $1`, chatA)
	if n, err := job.RunOnce(context.Background(), now); err != nil || n != 1 {
		t.Fatalf("run: n=%d err=%v", n, err)
	}
	// A repeat sends nothing.
	if n, err := job.RunOnce(context.Background(), now); err != nil || n != 0 {
		t.Fatalf("repeat: n=%d err=%v", n, err)
	}
	got := e.sender.to(chatA)
	if len(got) != 1 {
		t.Fatalf("messages = %d (%v), want 1", len(got), got)
	}
	for _, want := range []string{"Entry report", "MA10 Event A", "Entered <b>2</b> of 3 (66.7%)", "General — 2 / 3",
		"Gate A — 1", "Gate B — 1", "Double entries: 1", "offline: 2"} {
		if !strings.Contains(got[0], want) {
			t.Errorf("report lacks %q:\n%s", want, got[0])
		}
	}
	for _, bad := range []string{"Name One", "Name Two", "Name Three", "@"} {
		if strings.Contains(got[0], bad) {
			t.Errorf("report carries %q:\n%s", bad, got[0])
		}
	}
	if n := len(e.sender.to(chatB)) + len(e.sender.to(chatOp)); n != 0 {
		t.Errorf("another organization's chat and the operator's got %d messages", n)
	}
}
