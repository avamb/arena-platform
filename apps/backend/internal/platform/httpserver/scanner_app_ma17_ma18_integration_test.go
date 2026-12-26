//go:build integration

// scanner_app_ma17_ma18_integration_test.go - spec 69, MA-17 (the VIP flag in
// the answer and the notice of a VIP entry) and MA-18 (double entries: the
// conflict mark, the list for the organizer's device and the Telegram message)
// through the real router, the real outbox rows and the real salesnotify
// store. Only the Telegram sender is a fake.
//
//	DATABASE_URL=... go test -tags integration -count=1 -p 1 \
//	    ./apps/backend/internal/platform/httpserver/ -run TestScannerAppMA17_
package httpserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesnotify"
)

type ma17Sender struct {
	mu   sync.Mutex
	sent []ma17Msg
}

type ma17Msg struct{ chat, text string }

func (s *ma17Sender) Send(_ context.Context, chat, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, ma17Msg{chat, text})
	return nil
}

func (s *ma17Sender) to(chat string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, m := range s.sent {
		if m.chat == chat {
			out = append(out, m.text)
		}
	}
	return out
}

type ma17Env struct {
	*ma13Env
	sender *ma17Sender
	disp   *salesnotify.Dispatcher
	chats  []string
}

func newMA17Env(t *testing.T) *ma17Env {
	t.Helper()
	e := &ma17Env{ma13Env: newMA13Env(t), sender: &ma17Sender{}}
	e.disp = salesnotify.NewDispatcher(salesnotify.NewPGStore(e.srv.pgxPool), e.sender, slog.Default())
	// Runs BEFORE the cleanup of newMA13Env (LIFO).
	t.Cleanup(func() {
		ctx := context.Background()
		exec := func(sql string, arg any) {
			if _, err := e.srv.pgxPool.Exec(ctx, sql, arg); err != nil {
				t.Logf("cleanup %q: %v", sql, err)
			}
		}
		exec(`DELETE FROM sales_notification_deliveries WHERE key IN (SELECT 'scanconflict:' || id FROM scanner_scans WHERE org_id = ANY($1))`, e.orgs)
		exec(`DELETE FROM sales_notification_deliveries WHERE key IN (SELECT 'vipscan:' || x FROM unnest($1::uuid[]) x)`, e.tickets)
		exec(`DELETE FROM scan_events WHERE ticket_id = ANY($1)`, e.tickets)
		exec(`DELETE FROM sales_notification_subscriptions WHERE chat_id = ANY($1)`, e.chats)
	})
	return e
}

// subscribe makes a Telegram chat of the organization (org NULL: the
// operator's).
func (e *ma17Env) subscribe(t *testing.T, org *uuid.UUID, chat string) {
	t.Helper()
	chat = chat + "-" + uuid.NewString()[:8]
	e.chats = append(e.chats, chat)
	e.exec(t, `INSERT INTO sales_notification_subscriptions (org_id, name, chat_id, on_order_paid, on_ticket_refunded)
	           VALUES ($1, $2, $3, true, true)`, org, "ma17", chat)
}

// lastChat is the chat id of the most recent subscribe call.
func (e *ma17Env) lastChat() string { return e.chats[len(e.chats)-1] }

// drain hands every outbox row of the tickets (the three event types of this
// task) to the dispatcher, the way the worker's fan-out does, in order. It
// can be called again: the once-only claim is what keeps a message from
// repeating.
func (e *ma17Env) drain(t *testing.T) {
	t.Helper()
	ids := make([]string, 0, len(e.tickets))
	for _, id := range e.tickets {
		ids = append(ids, id.String())
	}
	rows, err := e.srv.pgxPool.Query(context.Background(), `
		SELECT id::text, aggregate_type, aggregate_id, event_type, payload
		  FROM outbox_events
		 WHERE aggregate_id = ANY($1::text[]) AND event_type IN ('v1.ticket.scanned', 'v1.scanner.double_entry')
		 ORDER BY occurred_at, id`, ids)
	if err != nil {
		t.Fatal(err)
	}
	var evs []outbox.Event
	for rows.Next() {
		var ev outbox.Event
		var raw []byte
		if err := rows.Scan(&ev.ID, &ev.AggregateType, &ev.AggregateID, &ev.EventType, &raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &ev.Payload); err != nil {
			t.Fatal(err)
		}
		evs = append(evs, ev)
	}
	rows.Close()
	for _, ev := range evs {
		// Dispatch is the gate of the fan-out; Handle is what the queue runs.
		if err := e.disp.Dispatch(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
		e.disp.Handle(context.Background(), ev)
	}
}

func (e *ma17Env) ticketNumber(t *testing.T, ticket uuid.UUID) int64 {
	t.Helper()
	var n int64
	if err := e.srv.pgxPool.QueryRow(context.Background(), `SELECT system_ticket_id FROM tickets WHERE id = $1`, ticket).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

type ma17Entry struct {
	At             time.Time `json:"at"`
	Gate           string    `json:"gate"`
	ControllerName string    `json:"controller_name"`
	DeviceID       *string   `json:"device_id"`
	DeviceLabel    *string   `json:"device_label"`
	Source         string    `json:"source"`
	Offline        bool      `json:"offline"`
	TimeSuspect    bool      `json:"time_suspect"`
}

type ma17Conflicts struct {
	ServerTime time.Time `json:"server_time"`
	SessionID  string    `json:"session_id"`
	HasMore    bool      `json:"has_more"`
	Conflicts  []struct {
		ScanRecordID string    `json:"scan_record_id"`
		TicketID     string    `json:"ticket_id"`
		TicketNumber int64     `json:"ticket_number"`
		HolderName   *string   `json:"holder_name"`
		First        ma17Entry `json:"first"`
		Second       ma17Entry `json:"second"`
	} `json:"conflicts"`
}

func (e *ma17Env) conflicts(t *testing.T, token string, session uuid.UUID) ma17Conflicts {
	t.Helper()
	var out ma17Conflicts
	ma11Decode(t, e.want(t, http.StatusOK, "", http.MethodGet, "/v1/scanner-app/sessions/"+session.String()+"/conflicts", token, ""), &out)
	return out
}

// (MA-17) the card carries the real tickets.vip; a VIP first admission sends
// ONE message to the organization's chats, a repeat none.
func TestScannerAppMA17_VIPEntryNotice(t *testing.T) {
	e := newMA17Env(t)
	a, b := e.fixture(t, "A"), e.fixture(t, "B")
	e.exec(t, `UPDATE sessions SET start_at=now()+interval '20 minutes',end_at=now()+interval '2 hours' WHERE id=$1`, a.session)
	_, device, gate := e.passDeviceFor(t, a.org, "Gate A", a.session)
	e.exec(t, `UPDATE scanner_devices SET controller_name='Alex Controller' WHERE id=$1`, device.ID)
	vip, vipCode := e.ticket(t, a.org, a.session, a.tier, "Dana Guest")
	plain, plainCode := e.ticket(t, a.org, a.session, a.tier, "Plain Guest")
	e.exec(t, `UPDATE tickets SET vip = true WHERE id = $1`, vip)

	e.subscribe(t, &a.org, "ma17-org-a")
	chatA := e.lastChat()
	e.subscribe(t, &b.org, "ma17-org-b")
	chatB := e.lastChat()
	e.subscribe(t, nil, "ma17-operator")
	chatOp := e.lastChat()

	r := e.one(t, gate, ma13Entry(a.session, plainCode))
	if r.Verdict != "admitted" || r.Ticket["vip"] != false {
		t.Fatalf("plain ticket: %+v", r)
	}
	r = e.one(t, gate, ma13Entry(a.session, vipCode))
	if r.Verdict != "admitted" || r.Ticket["vip"] != true {
		t.Fatalf("vip ticket card: %+v, want vip=true", r)
	}
	e.drain(t)
	got := e.sender.to(chatA)
	if len(got) != 1 {
		t.Fatalf("messages to the organization's chat = %d (%v), want 1", len(got), got)
	}
	msg := got[0]
	for _, want := range []string{"VIP", "MA10 Event A", "Dana Guest", "Gate A", "Alex Controller", "Ticket #"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "Plain Guest") || strings.Contains(msg, "@") {
		t.Errorf("message leaks another guest or an address:\n%s", msg)
	}
	if n := len(e.sender.to(chatB)) + len(e.sender.to(chatOp)); n != 0 {
		t.Errorf("another organization's chat and the operator's got %d messages, want 0", n)
	}

	// A repeat scan, a second drain of the same rows, and the plain ticket's
	// own entry: nothing more.
	if r := e.one(t, gate, ma13Entry(a.session, vipCode)); r.reason() != "already_used" {
		t.Fatalf("repeat: %+v", r)
	}
	e.drain(t)
	e.drain(t)
	if n := len(e.sender.to(chatA)); n != 1 {
		t.Fatalf("messages after a repeat scan and two more drains = %d, want 1", n)
	}
	if e.usedAt(t, plain) == nil {
		t.Fatal("the plain ticket was not marked")
	}
}

// (MA-18) a second entry of one ticket is a conflict: the first by time stays
// first, the list shows both, one message goes out per conflict.
func TestScannerAppMA17_DoubleEntryConflict(t *testing.T) {
	e := newMA17Env(t)
	a, b := e.fixture(t, "A"), e.fixture(t, "B")
	owner, ownerB := e.user(t, "owner"), e.user(t, "ownerB")
	e.member(t, owner, a.org, "org_admin")
	e.member(t, ownerB, b.org, "org_admin")
	_, _, gateA := e.passDeviceFor(t, a.org, "Gate A", a.session)
	_, _, gateB := e.passDeviceFor(t, a.org, "Gate B", a.session)
	_, orgA := e.organizerDevice(t, a.org, owner)
	_, orgB := e.organizerDevice(t, b.org, ownerB)

	e.subscribe(t, &a.org, "ma17-conf-a")
	chatA := e.lastChat()
	e.subscribe(t, &b.org, "ma17-conf-b")
	chatB := e.lastChat()

	now := time.Now().UTC()
	// Ticket 1: Gate B's offline entry (earlier) arrives first, Gate A's
	// later offline entry arrives second and is the conflict.
	t1, code1 := e.ticket(t, a.org, a.session, a.tier, "Late Second")
	first := ma13Entry(a.session, code1).offline(now.Add(-4*time.Minute), "admitted")
	second := ma13Entry(a.session, code1).offline(now.Add(-2*time.Minute), "admitted")
	if r := e.one(t, gateB, first); r.Verdict != "admitted" || !r.Marked || r.Conflict {
		t.Fatalf("t1 first: %+v", r)
	}
	r := e.one(t, gateA, second)
	if r.Verdict != "refused" || r.reason() != "already_used" || !r.Conflict {
		t.Fatalf("t1 second: %+v, want refused already_used conflict", r)
	}
	// Ticket 2: the stored entry is the later one, the EARLIER fact arrives
	// late and turns the stored one into the conflict.
	t2, code2 := e.ticket(t, a.org, a.session, a.tier, "Early Late")
	stored := ma13Entry(a.session, code2).offline(now.Add(-1*time.Minute), "admitted")
	if r := e.one(t, gateA, stored); r.Verdict != "admitted" || r.Conflict {
		t.Fatalf("t2 stored: %+v", r)
	}
	if r := e.one(t, gateB, ma13Entry(a.session, code2).offline(now.Add(-5*time.Minute), "admitted")); r.Verdict != "admitted" || r.Conflict {
		t.Fatalf("t2 early fact: %+v, want the first entry", r)
	}
	// A replay of the conflicting fact changes nothing.
	if r := e.one(t, gateA, second); !r.Replayed || !r.Conflict {
		t.Fatalf("t1 replay: %+v", r)
	}

	for _, c := range []struct {
		ticket uuid.UUID
		at     time.Time
		gate   string
	}{{t1, now.Add(-4 * time.Minute), "Gate B"}, {t2, now.Add(-5 * time.Minute), "Gate B"}} {
		if at := e.usedAt(t, c.ticket); at == nil || at.Sub(c.at).Abs() > time.Second {
			t.Errorf("used_at of %s = %v, want the first entry %v", c.ticket, at, c.at)
		}
		if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE ticket_id = $1 AND conflict`, c.ticket); n != 1 {
			t.Errorf("conflict rows of %s = %d, want 1", c.ticket, n)
		}
		if n := e.count(t, `SELECT count(*) FROM scanner_scans s JOIN scanner_ticket_states st ON st.first_entry_scan = s.id
		                    WHERE s.ticket_id = $1 AND NOT s.conflict AND s.gate = $2`, c.ticket, c.gate); n != 1 {
			t.Errorf("the first entry of %s is not the one of %s", c.ticket, c.gate)
		}
	}

	e.drain(t)
	e.drain(t) // an outbox retry
	got := e.sender.to(chatA)
	if len(got) != 2 {
		t.Fatalf("conflict messages = %d (%v), want 2", len(got), got)
	}
	for _, m := range got {
		for _, want := range []string{"entered twice", "Gate A", "Gate B", "Ticket #"} {
			if !strings.Contains(m, want) {
				t.Errorf("message lacks %q:\n%s", want, m)
			}
		}
		if strings.Contains(m, "Late Second") || strings.Contains(m, "Early Late") || strings.Contains(m, "@") {
			t.Errorf("a conflict message carries a name or an address:\n%s", m)
		}
	}
	if n := len(e.sender.to(chatB)); n != 0 {
		t.Errorf("another organization's chat got %d messages", n)
	}

	// The list.
	list := e.conflicts(t, orgA, a.session)
	if len(list.Conflicts) != 2 || list.HasMore || list.SessionID != a.session.String() {
		t.Fatalf("conflict list: %+v", list)
	}
	byTicket := map[string]int{}
	for i, c := range list.Conflicts {
		byTicket[c.TicketID] = i
	}
	c1 := list.Conflicts[byTicket[t1.String()]]
	if c1.TicketNumber != e.ticketNumber(t, t1) || c1.HolderName == nil || *c1.HolderName != "Late Second" {
		t.Errorf("conflict 1: %+v", c1)
	}
	if c1.First.Gate != "Gate B" || c1.Second.Gate != "Gate A" || c1.First.Source != "arena_app" || !c1.First.Offline ||
		!c1.First.At.Before(c1.Second.At) || c1.First.DeviceID == nil || c1.Second.DeviceLabel == nil || *c1.Second.DeviceLabel != "Gate A phone" {
		t.Errorf("conflict 1 entries: %+v", c1)
	}
	c2 := list.Conflicts[byTicket[t2.String()]]
	if c2.First.Gate != "Gate B" || c2.Second.Gate != "Gate A" {
		t.Errorf("conflict 2 entries: %+v", c2)
	}

	// Isolation: a pass device is 403, another organization's organizer
	// device finds neither the date (404) nor any conflict of its own date.
	e.want(t, http.StatusForbidden, "scanner_app.organizer_only", http.MethodGet, "/v1/scanner-app/sessions/"+a.session.String()+"/conflicts", gateA, "")
	e.want(t, http.StatusNotFound, "scanner_app.session_not_found", http.MethodGet, "/v1/scanner-app/sessions/"+a.session.String()+"/conflicts", orgB, "")
	e.want(t, http.StatusNotFound, "scanner_app.session_not_found", http.MethodGet, "/v1/scanner-app/sessions/not-a-uuid/conflicts", orgA, "")
	e.want(t, http.StatusNotFound, "scanner_app.session_not_found", http.MethodGet, "/v1/scanner-app/sessions/"+b.session.String()+"/conflicts", orgA, "")
	if l := e.conflicts(t, orgB, b.session); len(l.Conflicts) != 0 {
		t.Errorf("organization B sees %d conflicts of its own date, want 0", len(l.Conflicts))
	}
	e.want(t, http.StatusUnauthorized, "", http.MethodGet, "/v1/scanner-app/sessions/"+a.session.String()+"/conflicts", "", "")
}

// (MA-18) the first entry was made outside the app (MACS): the notice and the
// list name ITS time, gate and source, not a blank legacy entry.
func TestScannerAppMA17_FirstEntryFromMACS(t *testing.T) {
	e := newMA17Env(t)
	a := e.fixture(t, "A")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	_, _, gate := e.passDeviceFor(t, a.org, "Gate A", a.session)
	_, orgA := e.organizerDevice(t, a.org, owner)
	e.subscribe(t, &a.org, "ma17-macs")
	chat := e.lastChat()

	ticket, code := e.ticket(t, a.org, a.session, a.tier, "Macs Guest")
	// The app only looks at the ticket first: no mark, but a state row.
	look := ma13Entry(a.session, code)
	look["kind"] = "check"
	if r := e.one(t, gate, look); r.Marked {
		t.Fatalf("check marked: %+v", r)
	}
	now := time.Now().UTC()
	macsAt := now.Add(-6 * time.Minute)
	e.exec(t, `INSERT INTO scan_events (org_id, session_id, ticket_id, credential_code, scanned_at, gate, result, source, scanner_label)
	           VALUES ($1, $2, $3, $4, $5, 'MACS Door', 'admitted', 'arena_scanner', 'Ola')`,
		a.org, a.session, ticket, "ma17-macs-"+uuid.NewString(), macsAt)
	e.exec(t, `UPDATE tickets SET used_at = $2 WHERE id = $1`, ticket, macsAt)

	r := e.one(t, gate, ma13Entry(a.session, code).offline(now.Add(-1*time.Minute), "admitted"))
	if r.reason() != "already_used" || !r.Conflict {
		t.Fatalf("offline entry after MACS: %+v", r)
	}
	list := e.conflicts(t, orgA, a.session)
	if len(list.Conflicts) != 1 {
		t.Fatalf("conflicts: %+v", list)
	}
	f := list.Conflicts[0].First
	if f.Source != "arena_scanner" || f.Gate != "MACS Door" || f.ControllerName != "Ola" || f.At.Sub(macsAt).Abs() > time.Second || f.DeviceID != nil {
		t.Errorf("first entry = %+v, want the outside-the-app entry", f)
	}
	if list.Conflicts[0].HolderName == nil || *list.Conflicts[0].HolderName != "Macs Guest" {
		t.Errorf("holder_name before the cutoff = %v", list.Conflicts[0].HolderName)
	}
	// Two hours after the end of the date the names are gone, as in the copy.
	e.exec(t, `UPDATE sessions SET start_at = now() - interval '6 hours', end_at = now() - interval '3 hours' WHERE id = $1`, a.session)
	if l := e.conflicts(t, orgA, a.session); len(l.Conflicts) != 1 || l.Conflicts[0].HolderName != nil {
		t.Errorf("holder_name after names_erase_at = %+v, want null", l.Conflicts)
	}
	e.drain(t)
	got := e.sender.to(chat)
	if len(got) != 1 || !strings.Contains(got[0], "MACS Door") || !strings.Contains(got[0], "Ola") {
		t.Fatalf("notice = %v, want one message naming the MACS gate", got)
	}
}
