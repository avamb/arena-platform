//go:build integration

// scanner_app_ma16_integration_test.go - spec 69 section 5.3, MA-16 (the hint
// socket) through the real router, a real httptest listener and the real
// LISTEN/NOTIFY fan-out, on the fixtures of the MA-13 and MA-15 tests.
//
//	DATABASE_URL=... go test -tags integration -count=1 -p 1 \
//	    ./apps/backend/internal/platform/httpserver/ -run TestScannerAppMA16_
package httpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

type ma16Env struct {
	*ma15Env
}

func newMA16Env(t *testing.T) *ma16Env {
	t.Helper()
	e := &ma16Env{newMA15Env(t)}
	// The connects of the test client count against the address limit: start
	// and end with none.
	e.clearAttempts(t)
	t.Cleanup(func() { e.clearAttempts(t) })
	// Registered last, so it runs FIRST: the sockets, the LISTEN connection
	// and the poller close before the listener and the pool.
	t.Cleanup(func() { e.srv.closeScannerHub() })
	return e
}

func ma16LocalHashes() []string {
	return []string{scannerapp.HashIP("127.0.0.1"), scannerapp.HashIP("::1")}
}

func (e *ma16Env) clearAttempts(t *testing.T) {
	if _, err := e.srv.pgxPool.Exec(context.Background(), `DELETE FROM scanner_ws_attempts WHERE ip_hash = ANY($1)`, ma16LocalHashes()); err != nil {
		t.Logf("clear socket attempts: %v", err)
	}
}

func (e *ma16Env) ticket(t *testing.T, token string) string {
	t.Helper()
	st, body := e.do(t, http.MethodPost, "/v1/scanner-app/ws-ticket", token, "", "")
	if st != http.StatusOK {
		t.Fatalf("ws-ticket: %d %s", st, body)
	}
	var out struct {
		Ticket           string    `json:"ticket"`
		ExpiresAt        time.Time `json:"expires_at"`
		ExpiresInSeconds int       `json:"expires_in_seconds"`
	}
	ma11Decode(t, body, &out)
	if !strings.HasPrefix(out.Ticket, scannerapp.WSTicketWirePrefix) || out.ExpiresInSeconds != 30 {
		t.Fatalf("ws-ticket body: %s", body)
	}
	if d := time.Until(out.ExpiresAt); d <= 0 || d > time.Minute {
		t.Fatalf("ticket expires in %v", d)
	}
	return out.Ticket
}

func (e *ma16Env) wsURL(ticket string) string {
	u := "ws" + strings.TrimPrefix(e.ts.URL, "http") + "/v1/scanner-app/ws"
	if ticket != "" {
		u += "?ticket=" + url.QueryEscape(ticket)
	}
	return u
}

// ma16Sock is a client socket with a reader of its own: coder/websocket
// closes the connection when a Read's context ends, so a test that waits
// for silence must not time a Read out.
type ma16Sock struct {
	c    *websocket.Conn
	msgs chan ma16Msg
	end  chan error
}

func newMA16Sock(c *websocket.Conn) *ma16Sock {
	s := &ma16Sock{c: c, msgs: make(chan ma16Msg, 64), end: make(chan error, 1)}
	go func() {
		for {
			typ, data, err := c.Read(context.Background())
			if err != nil {
				s.end <- err
				return
			}
			if typ != websocket.MessageText {
				s.end <- errors.New("binary frame")
				return
			}
			var m ma16Msg
			m.text = string(data)
			if err := json.Unmarshal(data, &m.raw); err != nil {
				s.end <- err
				return
			}
			if m.typ() == "ping" {
				continue
			}
			s.msgs <- m
		}
	}()
	return s
}

// dial opens a socket with the ticket; it returns the HTTP status of a
// refused upgrade (socket nil).
func (e *ma16Env) dial(t *testing.T, ticket string) (*ma16Sock, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, e.wsURL(ticket), nil)
	if err != nil {
		if resp == nil {
			t.Fatalf("dial: %v", err)
		}
		return nil, resp.StatusCode
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return newMA16Sock(c), http.StatusSwitchingProtocols
}

// open gets a ticket for the device token and opens a socket with it.
func (e *ma16Env) open(t *testing.T, token string) *ma16Sock {
	t.Helper()
	s, st := e.dial(t, e.ticket(t, token))
	if s == nil {
		t.Fatalf("socket refused: %d", st)
	}
	return s
}

type ma16Msg struct {
	raw  map[string]any
	text string
}

func (m ma16Msg) typ() string { s, _ := m.raw["type"].(string); return s }

var errMA16Quiet = errors.New("no message")

// ma16Next returns the next message that is not a ping, the close error of
// the socket, or errMA16Quiet when nothing came within the wait.
func ma16Next(s *ma16Sock, within time.Duration) (ma16Msg, error) {
	select {
	case m := <-s.msgs:
		return m, nil
	case err := <-s.end:
		s.end <- err
		// The reader queues a message before it reports the close: a
		// message still queued comes first.
		select {
		case m := <-s.msgs:
			return m, nil
		default:
		}
		return ma16Msg{}, err
	case <-time.After(within):
		return ma16Msg{}, errMA16Quiet
	}
}

func ma16CheckHint(t *testing.T, m ma16Msg, forbidden ...string) {
	t.Helper()
	if m.typ() != "changes" {
		t.Fatalf("unexpected message %s", m.text)
	}
	if len(m.raw) != 2 {
		t.Fatalf("a hint carries more than type and session_id: %s", m.text)
	}
	for _, f := range forbidden {
		if f != "" && strings.Contains(m.text, f) {
			t.Fatalf("hint %s carries %q", m.text, f)
		}
	}
}

// ma16ExpectChanges waits for a changes hint of the date; every hint seen on
// the way must carry nothing but the type and the date.
func ma16ExpectChanges(t *testing.T, s *ma16Sock, session uuid.UUID, within time.Duration, forbidden ...string) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		m, err := ma16Next(s, time.Until(deadline))
		if err != nil {
			t.Fatalf("no changes hint of %s within %v: %v", session, within, err)
		}
		ma16CheckHint(t, m, forbidden...)
		if m.raw["session_id"] == session.String() {
			return
		}
	}
}

// ma16ExpectSilence fails when a message arrives within d or the socket ends.
func ma16ExpectSilence(t *testing.T, s *ma16Sock, d time.Duration, label string) {
	t.Helper()
	m, err := ma16Next(s, d)
	if err == nil {
		t.Fatalf("%s: unexpected message %s", label, m.text)
	}
	if !errors.Is(err, errMA16Quiet) {
		t.Fatalf("%s: socket ended: %v", label, err)
	}
}

// ma16ExpectNoHintOf fails when a hint of the date arrives within d or the
// socket ends; hints of other dates are allowed.
func ma16ExpectNoHintOf(t *testing.T, s *ma16Sock, session uuid.UUID, d time.Duration, label string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		m, err := ma16Next(s, time.Until(deadline))
		if errors.Is(err, errMA16Quiet) {
			return
		}
		if err != nil {
			t.Fatalf("%s: socket ended: %v", label, err)
		}
		ma16CheckHint(t, m)
		if m.raw["session_id"] == session.String() {
			t.Fatalf("%s: hint of %s: %s", label, session, m.text)
		}
	}
}

func TestScannerAppMA16_TicketIsSingleUseShortAndHashed(t *testing.T) {
	e := newMA16Env(t)
	f := e.fix(t, "MA16 ticket")
	_, dev, token := e.passDeviceFor(t, f.org, "MA16 ticket", f.session)

	// No token, a JWT-less garbage token: the ticket route is the device's.
	if st, _ := e.do(t, http.MethodPost, "/v1/scanner-app/ws-ticket", "", "", ""); st != http.StatusUnauthorized {
		t.Fatalf("ws-ticket without a token: %d", st)
	}

	tk := e.ticket(t, token)
	sum := sha256.Sum256([]byte(tk))
	if n := e.count(t, `SELECT count(*) FROM scanner_ws_tickets WHERE device_id = $1 AND ticket_hash = $2`, dev.ID, hex.EncodeToString(sum[:])); n != 1 {
		t.Fatalf("%d stored rows with the ticket's hash, want 1", n)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_ws_tickets WHERE ticket_hash = $1`, tk); n != 0 {
		t.Fatal("the raw ticket is stored")
	}

	// Connect with no ticket and with garbage: 401 before the upgrade.
	for _, bad := range []string{"", "swt_nope", token} {
		if c, st := e.dial(t, bad); c != nil || st != http.StatusUnauthorized {
			t.Fatalf("dial with %q: %d", bad, st)
		}
	}

	c, st := e.dial(t, tk)
	if c == nil {
		t.Fatalf("first use of the ticket: %d", st)
	}
	_ = c.c.Close(websocket.StatusNormalClosure, "")
	if c2, st := e.dial(t, tk); c2 != nil || st != http.StatusUnauthorized {
		t.Fatalf("second use of the ticket: %d", st)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_ws_tickets WHERE device_id = $1`, dev.ID); n != 0 {
		t.Fatalf("%d tickets left after use", n)
	}

	// An expired ticket is refused and gone.
	old := e.ticket(t, token)
	e.exec(t, `UPDATE scanner_ws_tickets SET expires_at = now() - interval '1 second' WHERE device_id = $1`, dev.ID)
	if c3, st := e.dial(t, old); c3 != nil || st != http.StatusUnauthorized {
		t.Fatalf("expired ticket: %d", st)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_ws_tickets WHERE device_id = $1`, dev.ID); n != 0 {
		t.Fatalf("%d tickets left after an expired connect", n)
	}

	// A ticket of a device revoked since: 401.
	late := e.ticket(t, token)
	if _, err := scannerapp.RevokeDevice(context.Background(), e.srv.pgxPool, f.org, dev.ID, nil, "ma16", time.Now()); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	if c4, st := e.dial(t, late); c4 != nil || st != http.StatusUnauthorized {
		t.Fatalf("ticket of a revoked device: %d", st)
	}
}

func TestScannerAppMA16_TooManyTickets(t *testing.T) {
	e := newMA16Env(t)
	f := e.fix(t, "MA16 limit")
	_, _, token := e.passDeviceFor(t, f.org, "MA16 limit", f.session)
	for i := 0; i < scannerapp.WSTicketsPerDevice; i++ {
		e.ticket(t, token)
	}
	st, body := e.do(t, http.MethodPost, "/v1/scanner-app/ws-ticket", token, "", "")
	if st != http.StatusTooManyRequests || !strings.Contains(body, "scanner_app.too_many_ws_tickets") {
		t.Fatalf("ticket over the limit: %d %s", st, body)
	}
}

// A scan on device A reaches device B of the same date as a bare hint; a
// device whose pass does not take the date and a device of another
// organization hear nothing.
func TestScannerAppMA16_ScanOnOneDeviceHintsTheOthers(t *testing.T) {
	e := newMA16Env(t)
	f := e.fix(t, "MA16 hint")
	g := e.fix(t, "MA16 other org")
	const holder = "Ma16 Holder Name"
	_, code := e.sell(t, f.org, f.session, &f.tier, holder)

	passID, _, tokenA := e.passDeviceFor(t, f.org, "MA16 gate A", f.session)
	_, tokenB := e.moreDevice(t, f.org, passID, "MA16 gate B")
	_, _, tokenOtherDate := e.passDeviceFor(t, f.org, "MA16 other date", f.session2)
	_, _, tokenOtherOrg := e.passDeviceFor(t, g.org, "MA16 other org", g.session)

	b := e.open(t, tokenB)
	otherDate := e.open(t, tokenOtherDate)
	otherOrg := e.open(t, tokenOtherOrg)

	start := time.Now()
	if r := e.one(t, tokenA, ma13Entry(f.session, code)); r.Verdict != "admitted" {
		t.Fatalf("scan on A: %+v", r)
	}
	ma16ExpectChanges(t, b, f.session, 2*time.Second, holder, code)
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("hint after %v", el)
	}
	ma16ExpectNoHintOf(t, otherDate, f.session, 700*time.Millisecond, "device of another date")
	ma16ExpectSilence(t, otherOrg, 100*time.Millisecond, "device of another organization")

	// A change outside the app (a cancelled ticket) is hinted too.
	e.exec(t, `UPDATE tickets SET status = 'cancelled' WHERE session_id = $1`, f.session)
	ma16ExpectChanges(t, b, f.session, 2*time.Second, holder, code)
	ma16ExpectSilence(t, otherOrg, 300*time.Millisecond, "device of another organization")
}

// A date taken off the pass stops being hinted at once.
func TestScannerAppMA16_PassChangeStopsTheHints(t *testing.T) {
	e := newMA16Env(t)
	f := e.fix(t, "MA16 scope")
	passID, _, token := e.passDeviceFor(t, f.org, "MA16 scope", f.session, f.session2)
	c := e.open(t, token)

	e.exec(t, `DELETE FROM scanner_pass_sessions WHERE pass_id = $1 AND session_id = $2`, passID, f.session)
	// The pass change is a notification: the socket re-reads its dates at
	// once. Leave it a moment, then change both dates, the dropped one first.
	time.Sleep(time.Second)
	e.sell(t, f.org, f.session, &f.tier, "Gone Date")
	e.sell(t, f.org, f.session2, &f.tier2, "Kept Date")
	for {
		m, err := ma16Next(c, 3*time.Second)
		if err != nil {
			t.Fatalf("no hint of the kept date: %v", err)
		}
		if m.raw["session_id"] == f.session.String() {
			t.Fatalf("hint of a date the pass no longer takes: %s", m.text)
		}
		if m.raw["session_id"] == f.session2.String() {
			break
		}
	}
	ma16ExpectNoHintOf(t, c, f.session, 700*time.Millisecond, "after the kept date")
}

// Revoking a device closes its sockets with "revoked" within seconds;
// closing a pass ends them with "pass_closed".
func TestScannerAppMA16_RevokeClosesTheSocket(t *testing.T) {
	e := newMA16Env(t)
	f := e.fix(t, "MA16 revoke")
	passID, dev, token := e.passDeviceFor(t, f.org, "MA16 revoke", f.session)
	c1 := e.open(t, token)
	c2 := e.open(t, token)

	start := time.Now()
	if _, err := scannerapp.RevokeDevice(context.Background(), e.srv.pgxPool, f.org, dev.ID, nil, "ma16", time.Now()); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	for i, c := range []*ma16Sock{c1, c2} {
		m, err := ma16Next(c, 5*time.Second)
		if err != nil || m.typ() != "revoked" || len(m.raw) != 1 {
			t.Fatalf("socket %d: %s %v, want revoked", i, m.text, err)
		}
		_, err = ma16Next(c, 5*time.Second)
		if st := websocket.CloseStatus(err); st != 4401 {
			t.Fatalf("socket %d closed with %v (%v), want 4401", i, st, err)
		}
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("revoke closed the sockets after %v", el)
	}

	// A device of a pass that is turned off.
	_, token2 := e.moreDevice(t, f.org, passID, "MA16 pass closed")
	c3 := e.open(t, token2)
	if _, err := scannerapp.RevokePass(context.Background(), e.srv.pgxPool, f.org, passID, nil, time.Now()); err != nil {
		t.Fatalf("RevokePass: %v", err)
	}
	m, err := ma16Next(c3, 5*time.Second)
	if err != nil || m.typ() != "pass_closed" {
		t.Fatalf("pass closed: %s %v", m.text, err)
	}
	_, err = ma16Next(c3, 5*time.Second)
	if st := websocket.CloseStatus(err); st != 4403 {
		t.Fatalf("closed with %v (%v), want 4403", st, err)
	}
	// And its new ticket is refused: the device is upload-only now.
	if st, body := e.do(t, http.MethodPost, "/v1/scanner-app/ws-ticket", token2, "", ""); st != http.StatusForbidden || !strings.Contains(body, "scanner_app.pass_closed") {
		t.Fatalf("ticket of a closed pass: %d %s", st, body)
	}
}

// A device keeps at most three sockets: the fourth closes the oldest.
func TestScannerAppMA16_SocketsPerDeviceAreCapped(t *testing.T) {
	e := newMA16Env(t)
	f := e.fix(t, "MA16 cap")
	_, _, token := e.passDeviceFor(t, f.org, "MA16 cap", f.session)
	first := e.open(t, token)
	e.open(t, token)
	e.open(t, token)
	e.open(t, token)
	_, err := ma16Next(first, 5*time.Second)
	if st := websocket.CloseStatus(err); st != 4409 {
		t.Fatalf("oldest socket closed with %v (%v), want 4409", st, err)
	}
}

// The socket is one-way: a message from the phone closes it.
func TestScannerAppMA16_PhoneMessageClosesTheSocket(t *testing.T) {
	e := newMA16Env(t)
	f := e.fix(t, "MA16 oneway")
	_, _, token := e.passDeviceFor(t, f.org, "MA16 oneway", f.session)
	c := e.open(t, token)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.c.Write(ctx, websocket.MessageText, []byte(`{"type":"hello"}`)); err != nil {
		t.Fatalf("write: %v", err)
	}
	_, err := ma16Next(c, 5*time.Second)
	if st := websocket.CloseStatus(err); st != websocket.StatusPolicyViolation {
		t.Fatalf("closed with %v (%v), want policy violation", st, err)
	}
}

// The production listener has read and write timeouts; a socket must outlive
// them: the handler clears the deadlines of the hijacked connection.
func TestScannerAppMA16_SocketOutlivesServerTimeouts(t *testing.T) {
	e := newMA16Env(t)
	f := e.fix(t, "MA16 timeouts")
	_, _, token := e.passDeviceFor(t, f.org, "MA16 timeouts", f.session)

	ts := httptest.NewUnstartedServer(e.srv.Router())
	ts.Config.ReadTimeout = 700 * time.Millisecond
	ts.Config.WriteTimeout = 700 * time.Millisecond
	ts.Start()
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	u := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/scanner-app/ws?ticket=" + url.QueryEscape(e.ticket(t, token))
	c, _, err := websocket.Dial(ctx, u, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	s := newMA16Sock(c)

	ma16ExpectSilence(t, s, 2*time.Second, "past the server timeouts")
	e.sell(t, f.org, f.session, &f.tier, "Late Guest")
	ma16ExpectChanges(t, s, f.session, 2*time.Second)
}

// Two connects racing with one ticket: exactly one upgrades.
func TestScannerAppMA16_OneTicketOneSocketUnderRace(t *testing.T) {
	e := newMA16Env(t)
	f := e.fix(t, "MA16 race")
	_, _, token := e.passDeviceFor(t, f.org, "MA16 race", f.session)
	for round := 0; round < 5; round++ {
		tk := e.ticket(t, token)
		type res struct {
			ok bool
			st int
		}
		out := make(chan res, 2)
		start := make(chan struct{})
		for i := 0; i < 2; i++ {
			go func() {
				<-start
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				c, resp, err := websocket.Dial(ctx, e.wsURL(tk), nil)
				if err != nil {
					st := 0
					if resp != nil {
						st = resp.StatusCode
					}
					out <- res{false, st}
					return
				}
				_ = c.CloseNow()
				out <- res{true, http.StatusSwitchingProtocols}
			}()
		}
		close(start)
		a, b := <-out, <-out
		if a.ok == b.ok {
			t.Fatalf("round %d: %+v and %+v, want exactly one upgrade", round, a, b)
		}
		if refused := map[bool]res{a.ok: a, b.ok: b}[false]; refused.st != http.StatusUnauthorized {
			t.Fatalf("round %d: the loser got %d, want 401", round, refused.st)
		}
	}
}

// A demo pass hears its date; a device of another organization, a demo pass
// too, hears nothing of it.
func TestScannerAppMA16_DemoPassAndForeignOrganization(t *testing.T) {
	e := newMA16Env(t)
	f := e.fix(t, "MA16 demo")
	g := e.fix(t, "MA16 demo foreign")
	demo := func(org, session uuid.UUID, label string) string {
		t.Helper()
		passID, err := scannerapp.CreatePass(context.Background(), e.srv.pgxPool, scannerapp.CreatePassParams{
			OrgID: org, Label: label, Kind: scannerapp.PassKindDemo, MaxDevices: 3,
			Sessions: []scannerapp.CreatePassSession{{SessionID: session}},
		}, time.Now().UTC())
		if err != nil {
			t.Fatalf("CreatePass demo: %v", err)
		}
		_, raw := e.moreDevice(t, org, passID, label+" phone")
		return raw
	}
	mine := e.open(t, demo(f.org, f.session, "MA16 demo"))
	foreign := e.open(t, demo(g.org, g.session, "MA16 demo foreign"))
	e.sell(t, f.org, f.session, &f.tier, "Demo Guest")
	ma16ExpectChanges(t, mine, f.session, 3*time.Second, "Demo Guest")
	ma16ExpectSilence(t, foreign, 1500*time.Millisecond, "device of another organization")
}

// An organizer device whose person loses the membership is closed as revoked.
func TestScannerAppMA16_OrganizerLosesMembership(t *testing.T) {
	e := newMA16Env(t)
	f := e.fix(t, "MA16 organizer")
	owner := e.user(t, "ma16owner")
	e.member(t, owner, f.org, "org_admin")
	_, token := e.organizerDevice(t, f.org, owner)
	c := e.open(t, token)
	e.sell(t, f.org, f.session, &f.tier, "Organizer Guest")
	ma16ExpectChanges(t, c, f.session, 3*time.Second, "Organizer Guest")

	e.exec(t, `UPDATE memberships SET status = 'revoked' WHERE user_id = $1 AND org_id = $2`, owner, f.org)
	m, err := ma16Next(c, 5*time.Second)
	for err == nil && m.typ() == "changes" {
		m, err = ma16Next(c, 5*time.Second)
	}
	if err != nil || m.typ() != "revoked" {
		t.Fatalf("after the membership was revoked: %s %v, want revoked", m.text, err)
	}
	_, err = ma16Next(c, 5*time.Second)
	if st := websocket.CloseStatus(err); st != 4401 {
		t.Fatalf("closed with %v (%v), want 4401", st, err)
	}
}

// The address limit of GET /ws: past the failed connects of the window the
// connect is 429 before the ticket is looked at (the ticket survives).
func TestScannerAppMA16_ConnectLimitPerAddress(t *testing.T) {
	e := newMA16Env(t)
	f := e.fix(t, "MA16 address")
	_, dev, token := e.passDeviceFor(t, f.org, "MA16 address", f.session)
	tk := e.ticket(t, token)
	for _, h := range ma16LocalHashes() {
		e.exec(t, `INSERT INTO scanner_ws_attempts (ip_hash, failed, created_at)
		           SELECT $1, true, now() FROM generate_series(1, $2::int)`, h, scannerapp.MaxFailedSocketConnectsPerIP)
	}
	if c, st := e.dial(t, tk); c != nil || st != http.StatusTooManyRequests {
		t.Fatalf("connect past the limit: %d", st)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_ws_tickets WHERE device_id = $1`, dev.ID); n != 1 {
		t.Fatalf("%d tickets left, the refused connect must not take it", n)
	}
	e.clearAttempts(t)
	if c, st := e.dial(t, tk); c == nil {
		t.Fatalf("connect after the window cleared: %d", st)
	}
}
