//go:build integration

// scanner_app_standing_integration_test.go — spec 75, sections 2-4 through
// the real router: standing passes, controller names, the replacing link, the
// letter with a pairing link and the overview.
package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

func newStandingEnv(t *testing.T) *ma15Env {
	t.Helper()
	e := newMA15Env(t)
	t.Cleanup(func() {
		ctx := context.Background()
		if _, err := e.srv.pgxPool.Exec(ctx, `DELETE FROM worker_jobs WHERE job_type = $1
			AND payload->>'pass_id' IN (SELECT id::text FROM scanner_passes WHERE org_id = ANY($2))`, scannerapp.JobTypePassEmail, e.orgs); err != nil {
			t.Logf("cleanup worker_jobs: %v", err)
		}
	})
	return e
}

func (e *ma15Env) manager(t *testing.T, org uuid.UUID) string {
	t.Helper()
	u := e.user(t, "manager")
	e.member(t, u, org, "organizer")
	return e.token(t, u)
}

func passPath(org uuid.UUID, pass string) string { return orgScanner(org) + "/passes/" + pass }

func (e *ma15Env) link(t *testing.T, org uuid.UUID, pass, tok, body string) ma11Pairing {
	t.Helper()
	var p ma11Pairing
	ma11Decode(t, e.want(t, http.StatusOK, "", http.MethodPost, passPath(org, pass)+"/link", tok, body), &p)
	return p
}

func TestScannerAppStanding_PassAndPhone(t *testing.T) {
	e := newStandingEnv(t)
	a, b := e.fix(t, "A"), e.fix(t, "B")
	tok := e.manager(t, a.org)
	create := orgScanner(a.org) + "/passes"

	e.want(t, http.StatusBadRequest, "scanner_pass.standing_scope", http.MethodPost, create, tok,
		`{"kind":"standing","controller_name":"Anna","sessions":[`+ma11Session(a.session)+`]}`)
	for _, body := range []string{
		`{"kind":"standing"}`, `{"kind":"standing","controller_name":"  ","label":"x"}`,
		`{"kind":"standing","controller_name":"` + strings.Repeat("я", 81) + `"}`, `{"controller_name":"Anna"}`, `{"kind":"other","label":"x"}`,
	} {
		e.want(t, http.StatusUnprocessableEntity, "scanner_pass.invalid", http.MethodPost, create, tok, body)
	}
	e.want(t, http.StatusUnprocessableEntity, "scanner_pass.invalid_window", http.MethodPost, create, tok,
		`{"kind":"standing","controller_name":"Anna","valid_until":"2020-01-01T00:00:00Z"}`)

	e.want(t, http.StatusUnprocessableEntity, "scanner_pass.invalid_name", http.MethodPost, create, tok,
		`{"kind":"standing","controller_name":"see https://example.test"}`)

	pass, link := e.createPass(t, a.org, tok, `{"kind":"standing","controller_name":"Anna"}`)
	if link.ExpiresAt == nil || link.ExpiresAt.Sub(time.Now().Add(7*24*time.Hour)).Abs() > time.Minute {
		t.Fatalf("the link of a standing pass works until %v, want 7 days", link.ExpiresAt)
	}
	std, stdLink := e.createPass(t, a.org, tok, `{"controller_name":"Vera","sessions":[`+ma11Session(a.session)+`]}`)
	if std.ValidUntil == nil || stdLink.ExpiresAt == nil || !stdLink.ExpiresAt.Equal(*std.ValidUntil) {
		t.Fatalf("the link of a standard pass works until %v, want %v", stdLink.ExpiresAt, std.ValidUntil)
	}
	if pass.Kind != "standing" || pass.Label != "Anna" || pass.MaxDevices != 1 || pass.ValidFrom == nil || pass.ValidUntil != nil ||
		pass.State != "active" || pass.Sessions == nil || len(pass.Sessions) != 0 {
		t.Fatalf("pass = %+v", pass)
	}
	raw := e.want(t, http.StatusOK, "", http.MethodGet, passPath(a.org, pass.ID), tok, "")
	if !strings.Contains(raw, `"controller_name":"Anna"`) {
		t.Fatalf("no controller_name: %s", raw)
	}

	phone := e.pair(t, link.Code, "Somebody else")
	if phone.Me == nil || phone.Me.Pass == nil || phone.Me.Kind != "pass" || phone.Me.Pass.Kind != "standing" || phone.Me.Pass.ValidUntil != nil {
		t.Fatalf("me = %+v", phone.Me)
	}
	// A date created after the pairing.
	later := uuid.New()
	e.exec(t, `INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, currency, currency_source)
	      VALUES ($1, $2, $3, now() + interval '1 hour', now() + interval '3 hours', 100, 'EUR', 'override')`, later, a.event, a.venue)
	e.sessionIDs = append(e.sessionIDs, later)
	list := e.sessions(t, phone.AccessToken)
	if !hasSession(list, later) || !hasSession(list, a.session) || hasSession(list, b.session) {
		t.Fatalf("sessions = %+v", list)
	}
	me, body := e.me(t, phone.AccessToken, "")
	var ids []string
	for _, s := range me.Pass.Sessions {
		if s.AllTiers == nil || !*s.AllTiers || s.TierIDs == nil {
			t.Errorf("date in me: %s", body)
		}
		ids = append(ids, s.SessionID)
	}
	if !slices.Contains(ids, later.String()) || slices.Contains(ids, b.session.String()) || !strings.Contains(body, `"valid_until":null`) {
		t.Errorf("me = %s", body)
	}
	_, code := e.sell(t, a.org, later, nil, "Guest")
	if p, _ := e.copyPage(t, phone.AccessToken, later, ""); !p.has(code) || p.NamesIncluded {
		t.Errorf("copy of the new date = %+v", p)
	}
	e.want(t, http.StatusNotFound, "", http.MethodGet, copyPath(b.session, ""), phone.AccessToken, "")
	e.want(t, http.StatusNotFound, "", http.MethodGet, "/v1/scanner-app/sessions/"+b.session.String(), phone.AccessToken, "")
	_, foreign := e.sell(t, b.org, b.session, &b.tier, "Guest")
	if r := e.one(t, phone.AccessToken, ma13Entry(b.session, foreign)); r.reason() != "not_found" || r.Ticket != nil {
		t.Errorf("ticket of another organization: %+v", r)
	}
	ticket, own := e.sell(t, a.org, a.session, &a.tier, "Guest")
	if r := e.one(t, phone.AccessToken, ma13Entry(a.session, own)); r.Verdict != "admitted" || e.usedAt(t, ticket) == nil {
		t.Errorf("own ticket: %+v", r)
	}
	var recorded string
	if err := e.srv.pgxPool.QueryRow(context.Background(), `SELECT controller_name FROM scanner_scans WHERE ticket_id = $1`, ticket).Scan(&recorded); err != nil || recorded != "Anna" {
		t.Errorf("the history names %q, %v", recorded, err)
	}

	t.Run("change", func(t *testing.T) {
		path := passPath(a.org, pass.ID)
		var p ma11Pass
		until := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
		ma11Decode(t, e.want(t, http.StatusOK, "", http.MethodPatch, path, tok, `{"valid_until":"`+until.Format(time.RFC3339)+`"}`), &p)
		if p.ValidUntil == nil || !p.ValidUntil.Equal(until) {
			t.Fatalf("with an end: %+v", p)
		}
		p = ma11Pass{}
		ma11Decode(t, e.want(t, http.StatusOK, "", http.MethodPatch, path, tok, `{"valid_until":null}`), &p)
		if p.ValidUntil != nil || p.State != "active" {
			t.Fatalf("without an end: %+v", p)
		}
		e.want(t, http.StatusBadRequest, "scanner_pass.standing_scope", http.MethodPatch, path, tok, `{"sessions":[`+ma11Session(a.session)+`]}`)
		p = ma11Pass{}
		ma11Decode(t, e.want(t, http.StatusOK, "", http.MethodPatch, path, tok, `{"controller_name":"Olga"}`), &p)
		if p.Label != "Olga" || len(p.Devices) != 1 || p.Devices[0].ControllerName != "Olga" {
			t.Fatalf("renamed: %+v", p)
		}
		std, _ := e.createPass(t, a.org, tok, ma11PassBody("Door", 1, ma11Session(a.session)))
		if std.Kind != "standard" || std.ValidUntil == nil {
			t.Fatalf("standard pass = %+v", std)
		}
		e.want(t, http.StatusUnprocessableEntity, "scanner_pass.invalid_window", http.MethodPatch, passPath(a.org, std.ID), tok, `{"valid_until":null}`)
		e.want(t, http.StatusBadRequest, "scanner_pass.invalid_body", http.MethodPatch, path, tok, `{"label":null}`)
	})

	t.Run("a new phone takes the place", func(t *testing.T) {
		if st, _, out := e.call(t, http.MethodPost, "/v1/scanner-app/pair", "", ma11IP(), pairBody(e.link(t, a.org, pass.ID, tok, "").Code, "")); st != http.StatusConflict {
			t.Fatalf("ordinary link: %d %s", st, out)
		}
		e.want(t, http.StatusBadRequest, "scanner_pass.invalid_body", http.MethodPost, passPath(a.org, pass.ID)+"/link", tok, `{"replace_device":`)
		l := e.link(t, a.org, pass.ID, tok, `{"replace_device":true}`)
		if st := e.meStatus(t, phone.AccessToken); st != http.StatusOK {
			t.Fatalf("the old phone before the pairing: %d", st)
		}
		next := e.pair(t, l.Code, "")
		// The old phone may still send what it kept, nothing else.
		e.want(t, http.StatusForbidden, "scanner_app.pass_closed", http.MethodGet, "/v1/scanner-app/sessions", phone.AccessToken, "")
		if st := e.meStatus(t, phone.AccessToken); st != http.StatusOK {
			t.Errorf("the old phone after the pairing: %d", st)
		}
		if got := e.audits(t, "v1.scanner_app.device_revoke", phone.Me.Device.ID); len(got) != 1 || got[0].Reason != scannerapp.ReasonDeviceReplaced || got[0].ActorID != next.Me.Device.ID {
			t.Errorf("audit = %+v", got)
		}
		phone = next
	})

	t.Run("turned off", func(t *testing.T) {
		e.want(t, http.StatusNoContent, "", http.MethodDelete, passPath(a.org, pass.ID), tok, "")
		e.want(t, http.StatusForbidden, "scanner_app.pass_closed", http.MethodGet, "/v1/scanner-app/sessions", phone.AccessToken, "")
		_, code := e.sell(t, a.org, a.session, &a.tier, "Guest")
		if r := e.one(t, phone.AccessToken, ma13Entry(a.session, code)); r.reason() != "pass_closed" {
			t.Errorf("scan with a closed pass: %+v", r)
		}
	})
}

func TestScannerAppStanding_SendEmail(t *testing.T) {
	e := newStandingEnv(t)
	a, b := e.fix(t, "A"), e.fix(t, "B")
	tok, tokB := e.manager(t, a.org), e.manager(t, b.org)
	pass, link := e.createPass(t, a.org, tok, `{"controller_name":"Anna","sessions":[`+ma11Session(a.session)+`,`+ma11Session(a.session2)+`]}`)
	if pass.MaxDevices != 1 || pass.Label != "Anna" {
		t.Fatalf("pass = %+v", pass)
	}
	other, otherLink := e.createPass(t, a.org, tok, `{"kind":"standing","controller_name":"Boris"}`)
	path := passPath(a.org, pass.ID) + "/send-email"
	addr := func() string { return "door+" + uuid.NewString()[:12] + "@example.com" }
	body := func(to, code string) string {
		return `{"email":"` + to + `","code":"` + code + `","locale":"ru"}`
	}

	e.want(t, http.StatusBadRequest, "scanner_pass.invalid_body", http.MethodPost, path, tok, "")
	e.want(t, http.StatusUnprocessableEntity, "scanner_pass.invalid_email", http.MethodPost, path, tok, body("Anna <a@example.com>", link.Code))
	e.want(t, http.StatusUnprocessableEntity, "scanner_pass.invalid_email", http.MethodPost, path, tok, body("", link.Code))
	for name, code := range map[string]string{"wrong": "ABCDEFGH", "empty": "", "of another pass": otherLink.Code} {
		t.Run("code "+name, func(t *testing.T) {
			e.want(t, http.StatusUnprocessableEntity, "scanner_pass.invalid_code", http.MethodPost, path, tok, body(addr(), code))
		})
	}
	e.want(t, http.StatusNotFound, "scanner_pass.not_found", http.MethodPost, passPath(b.org, pass.ID)+"/send-email", tokB, body(addr(), link.Code))
	e.want(t, http.StatusForbidden, "", http.MethodPost, path, tokB, body(addr(), link.Code))

	to := addr()
	e.want(t, http.StatusAccepted, "", http.MethodPost, path, tok, body(strings.ToUpper(to), strings.ToLower(link.Code[:4]+"-"+link.Code[4:])))
	var raw string
	if err := e.srv.pgxPool.QueryRow(context.Background(), `SELECT payload::text FROM worker_jobs WHERE job_type = $1 AND payload->>'email' = $2`,
		scannerapp.JobTypePassEmail, to).Scan(&raw); err != nil {
		t.Fatalf("the job: %v", err)
	}
	var p scannerapp.PassEmailPayload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	if p.Code != link.Code || p.ControllerName != "Anna" || p.Locale != "ru" || len(p.Dates) != 2 || p.Dates[0].Timezone != "Europe/Madrid" ||
		p.ValidUntil == nil || p.Standing || p.OrgName == "" {
		t.Errorf("payload = %+v", p)
	}
	if n := e.count(t, `SELECT count(*) FROM audit_events WHERE action = 'v1.scanner_pass.send_email' AND resource_id = $1
		AND (metadata::text ILIKE '%' || $2 || '%' OR metadata::text LIKE '%' || $3 || '%')`, pass.ID, to, link.Code); n != 0 {
		t.Error("the audit row holds the address or the code")
	}

	t.Run("five an hour to one address, of every organization", func(t *testing.T) {
		for range 4 {
			e.want(t, http.StatusAccepted, "", http.MethodPost, path, tok, body(to, link.Code))
		}
		st, h, out := e.call(t, http.MethodPost, path, tok, "", body(to, link.Code))
		if st != http.StatusTooManyRequests || sec1Code(out) != "scanner_pass.email_limit" {
			t.Fatalf("the sixth letter: %d %s", st, out)
		}
		if n, err := strconv.Atoi(h.Get("Retry-After")); err != nil || n < 1 || n > 3600 {
			t.Errorf("Retry-After = %q", h.Get("Retry-After"))
		}
		passB, linkB := e.createPass(t, b.org, tokB, `{"kind":"standing","controller_name":"Olga"}`)
		e.want(t, http.StatusTooManyRequests, "scanner_pass.email_limit", http.MethodPost, passPath(b.org, passB.ID)+"/send-email", tokB, body(to, linkB.Code))
	})
	t.Run("twenty an hour of one organization", func(t *testing.T) {
		otherPath := passPath(a.org, other.ID) + "/send-email"
		for range 15 {
			e.want(t, http.StatusAccepted, "", http.MethodPost, otherPath, tok, body(addr(), otherLink.Code))
		}
		e.want(t, http.StatusTooManyRequests, "scanner_pass.email_limit", http.MethodPost, otherPath, tok, body(addr(), otherLink.Code))
		e.exec(t, `UPDATE scanner_pass_emails SET created_at = created_at - interval '61 minutes' WHERE org_id = $1`, a.org)
		e.want(t, http.StatusAccepted, "", http.MethodPost, otherPath, tok, body(addr(), otherLink.Code))
	})
	t.Run("an old code and a closed pass", func(t *testing.T) {
		fresh := e.link(t, a.org, pass.ID, tok, "")
		e.want(t, http.StatusUnprocessableEntity, "scanner_pass.invalid_code", http.MethodPost, path, tok, body(addr(), link.Code))
		e.exec(t, `UPDATE scanner_passes SET valid_from = now() - interval '2 hours', valid_until = now() - interval '1 hour' WHERE id = $1`, pass.ID)
		e.want(t, http.StatusUnprocessableEntity, "scanner_pass.invalid_code", http.MethodPost, path, tok, body(addr(), fresh.Code))
	})
}

func TestScannerAppStanding_Overview(t *testing.T) {
	e := newStandingEnv(t)
	a, b := e.fix(t, "A"), e.fix(t, "B")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	tok := e.token(t, owner)
	path := "/v1/organizations/" + a.org.String() + "/scanner-overview"

	type controller struct {
		PassID          string     `json:"pass_id"`
		Name            string     `json:"name"`
		Kind            string     `json:"kind"`
		State           string     `json:"state"`
		ValidUntil      *time.Time `json:"valid_until"`
		AllTiers        bool       `json:"all_tiers"`
		PhonesConnected int        `json:"phones_connected"`
		MaxDevices      int        `json:"max_devices"`
		LastSeenAt      *time.Time `json:"last_seen_at"`
		CreatedAt       time.Time  `json:"created_at"`
	}
	type session struct {
		SessionID       string       `json:"session_id"`
		EventName       string       `json:"event_name"`
		Timezone        *string      `json:"timezone"`
		VenueName       *string      `json:"venue_name"`
		TicketsTotal    int          `json:"tickets_total"`
		PhonesConnected int          `json:"phones_connected"`
		Controllers     []controller `json:"controllers"`
	}
	type overview struct {
		Sessions []session    `json:"sessions"`
		Standing []controller `json:"standing"`
	}
	read := func(query string) overview {
		t.Helper()
		var o overview
		ma11Decode(t, e.want(t, http.StatusOK, "", http.MethodGet, path+query, tok, ""), &o)
		return o
	}

	if raw := e.want(t, http.StatusOK, "", http.MethodGet, path+"?event_id="+b.event.String(), tok, ""); strings.TrimSpace(raw) != `{"sessions":[],"standing":[]}` {
		t.Fatalf("an event of another organization: %s", raw)
	}
	e.want(t, http.StatusBadRequest, "scanner_pass.invalid_filter", http.MethodGet, path+"?event_id=x", tok, "")
	e.want(t, http.StatusForbidden, "", http.MethodGet, "/v1/organizations/"+b.org.String()+"/scanner-overview", tok, "")

	e.sell(t, a.org, a.session, &a.tier, "Guest")
	e.sell(t, a.org, a.session, &a.tierB, "Guest")
	gone, _ := e.sell(t, a.org, a.session, &a.tier, "Guest")
	e.exec(t, `UPDATE tickets SET status = 'cancelled' WHERE id = $1`, gone)

	gate, gateLink := e.createPass(t, a.org, tok, `{"controller_name":"Anna","max_devices":2,"sessions":[`+ma11Session(a.session, a.tier)+`]}`)
	e.pair(t, gateLink.Code, "")
	off, _ := e.createPass(t, a.org, tok, ma11PassBody("Off", 1, ma11Session(a.session)))
	e.want(t, http.StatusNoContent, "", http.MethodDelete, passPath(a.org, off.ID), tok, "")
	forever, foreverLink := e.createPass(t, a.org, tok, `{"kind":"standing","controller_name":"Boris"}`)
	e.pair(t, foreverLink.Code, "")
	// Ends before the dates (in 10 days) start: listed, but not counted there.
	short, shortLink := e.createPass(t, a.org, tok, `{"kind":"standing","controller_name":"Clara","valid_until":"`+time.Now().Add(48*time.Hour).UTC().Format(time.RFC3339)+`"}`)
	e.pair(t, shortLink.Code, "")
	mine := e.pair(t, e.organizerCode(t, a.org, tok).Code, "")

	for name, sql := range map[string]string{
		"cancelled": `UPDATE sessions SET status = 'cancelled' WHERE id = $1`,
		"draft":     `UPDATE sessions SET status = 'draft' WHERE id = $1`,
		"external":  `UPDATE sessions SET sales_mode = 'external', external_ticket_url = 'https://example.com/x', external_seller_name = 'Partner' WHERE id = $1`,
		"past":      `UPDATE sessions SET start_at = now() - interval '7 hours', end_at = now() + interval '1 hour', doors_open_at = NULL WHERE id = $1`,
	} {
		id := uuid.New()
		e.exec(t, `INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, currency, currency_source)
		      VALUES ($1, $2, $3, now() + interval '1 day', now() + interval '2 days', 100, 'EUR', 'override')`, id, a.event, a.venue)
		e.sessionIDs = append(e.sessionIDs, id)
		e.exec(t, sql, id)
		for _, s := range read("").Sessions {
			if s.SessionID == id.String() {
				t.Errorf("the %s date is in the overview", name)
			}
		}
	}

	o := read("?event_id=" + a.event.String())
	if len(o.Sessions) != 2 || o.Sessions[0].SessionID != a.session.String() || o.Sessions[1].SessionID != a.session2.String() {
		t.Fatalf("sessions = %+v", o.Sessions)
	}
	s := o.Sessions[0]
	if s.TicketsTotal != 2 || s.PhonesConnected != 3 || s.EventName == "" || s.VenueName == nil || s.Timezone == nil || *s.Timezone != "Europe/Madrid" {
		t.Errorf("first date = %+v", s)
	}
	if len(s.Controllers) != 1 || s.Controllers[0].PassID != gate.ID || s.Controllers[0].Name != "Anna" || s.Controllers[0].AllTiers ||
		s.Controllers[0].PhonesConnected != 1 || s.Controllers[0].MaxDevices != 2 || s.Controllers[0].State != "active" || s.Controllers[0].ValidUntil == nil {
		t.Errorf("controllers = %+v", s.Controllers)
	}
	if o.Sessions[1].PhonesConnected != 2 || len(o.Sessions[1].Controllers) != 0 || o.Sessions[1].TicketsTotal != 0 {
		t.Errorf("second date = %+v", o.Sessions[1])
	}
	if len(o.Standing) != 2 || o.Standing[0].PassID != forever.ID || o.Standing[0].Kind != "standing" || !o.Standing[0].AllTiers || o.Standing[1].PassID != short.ID {
		t.Errorf("standing = %+v", o.Standing)
	}

	// A phone whose refresh token expired and the phone of a person who left
	// the team check nothing any more.
	e.exec(t, `UPDATE scanner_devices SET refresh_expires_at = now() - interval '1 minute' WHERE pass_id = $1`, gate.ID)
	e.exec(t, `UPDATE users SET deactivated_at = now() WHERE id = (SELECT user_id FROM scanner_devices WHERE id = $1)`, mine.Me.Device.ID)
	got, err := scannerapp.ReadOverview(context.Background(), e.srv.pgxPool, a.org, nil, time.Now())
	if err != nil || len(got.Sessions) != 2 || got.Sessions[0].PhonesConnected != 1 || got.Sessions[0].Controllers[0].PhonesConnected != 0 {
		t.Errorf("after both phones are gone: %+v, %v", got, err)
	}
}

// A phone another one took the place of: it sends what it kept and nothing more.
func TestScannerAppStanding_ReplacedPhone(t *testing.T) {
	e := newStandingEnv(t)
	a := e.fix(t, "A")
	tok := e.manager(t, a.org)
	pass, link := e.createPass(t, a.org, tok, `{"kind":"standing","controller_name":"Anna"}`)
	old := e.pair(t, link.Code, "")
	kept, keptCode := e.sell(t, a.org, a.session, &a.tier, "Guest")
	_, askCode := e.sell(t, a.org, a.session, &a.tier, "Guest 2")
	e.exec(t, `UPDATE scanner_devices SET created_at = now() - interval '1 hour' WHERE pass_id = $1`, pass.ID)
	e.exec(t, `UPDATE scanner_passes SET valid_from = now() - interval '2 hours' WHERE id = $1`, pass.ID)
	fresh := e.link(t, a.org, pass.ID, tok, `{"replace_device":true}`)
	e.sessions(t, old.AccessToken) // works in full until the new phone connects
	seen := time.Now().Add(-10 * time.Minute)
	e.pair(t, fresh.Code, "")

	for _, path := range []string{"/v1/scanner-app/sessions", copyPath(a.session, "")} {
		e.want(t, http.StatusForbidden, "scanner_app.pass_closed", http.MethodGet, path, old.AccessToken, "")
	}
	e.want(t, http.StatusForbidden, "scanner_app.pass_closed", http.MethodPost, "/v1/scanner-app/ws-ticket", old.AccessToken, "")
	if _, body := e.me(t, old.AccessToken, ""); !strings.Contains(body, `"state":"closed"`) {
		t.Errorf("me of the replaced phone: %s", body)
	}
	if r := e.one(t, old.AccessToken, ma13Entry(a.session, askCode)); r.Verdict != "refused" || r.reason() != "pass_closed" {
		t.Errorf("an online check: %+v", r)
	}
	if r := e.one(t, old.AccessToken, ma13Entry(a.session, keptCode).offline(seen, "admitted")); r.Verdict != "admitted" || e.usedAt(t, kept) == nil {
		t.Errorf("a check kept offline: %+v", r)
	}
	st, renewed, out := e.refresh(t, old.RefreshToken)
	if st != http.StatusOK {
		t.Fatalf("refresh: %d %s", st, out)
	}
	e.want(t, http.StatusForbidden, "scanner_app.pass_closed", http.MethodGet, "/v1/scanner-app/sessions", renewed.AccessToken, "")
	if n := e.count(t, `SELECT count(*) FROM audit_events WHERE action = 'v1.scanner_app.device_revoke' AND metadata->>'reason' = 'device_replaced' AND metadata->>'org_id' = $1`, a.org.String()); n != 1 {
		t.Errorf("%d audit rows of the replacement", n)
	}
}
