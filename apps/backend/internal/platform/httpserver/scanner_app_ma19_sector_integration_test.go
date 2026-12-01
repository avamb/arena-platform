//go:build integration

package httpserver

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The sector keys and seat keys are deliberately unrelated to their display
// labels and contain a separator: access must follow the plan's exact mapping.
func ma19SectorFixture(t *testing.T, e *ma15Env, f ma15Fix) uuid.UUID {
	t.Helper()
	plan, version := uuid.New(), uuid.New()
	e.exec(t, `INSERT INTO seating_plans (id, venue_id, owner_org_id, name, plan_type, status) VALUES ($1,$2,$3,'MA19 sector','assigned_seats','active')`, plan, f.venue, f.org)
	geometry := `{"sections":[{"key":"west|opaque","name":"Same","rows":[{"key":"r","name":"1","seats":[{"key":"opaque:one","number":"1"}]}]},{"key":"","name":"Same","rows":[{"key":"r","name":"1","seats":[{"key":"opaque:two","number":"2"}]}]}]}`
	e.exec(t, `INSERT INTO seating_plan_versions (id,seating_plan_id,version_number,geometry,geometry_checksum,capacity_seated) VALUES ($1,$2,1,$3::jsonb,$4,2)`, version, plan, geometry, version.String())
	e.exec(t, `UPDATE sessions SET seating_plan_version_id=$2 WHERE id=$1`, f.session, version)
	e.exec(t, `INSERT INTO session_seats (session_id,seat_key,sector_name,row_name,seat_number,tier_id,kind) VALUES ($1,'opaque:one','Same','1','1',NULL,'seat'),($1,'opaque:two','Same','1','2',$2,'seat'),($1,'ga|t1|000001','','','',$2,'ga_unit')`, f.session, f.tier)
	t.Cleanup(func() {
		ctx := context.Background()
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`DELETE FROM scanner_pass_sessions WHERE session_id=$1`, []any{f.session}},
			{`DELETE FROM session_seats WHERE session_id=$1`, []any{f.session}},
			{`UPDATE sessions SET seating_plan_version_id=NULL WHERE id=$1`, []any{f.session}},
			{`DELETE FROM seating_plan_versions WHERE id=$1`, []any{version}},
			{`DELETE FROM seating_plans WHERE id=$1`, []any{plan}},
		} {
			if _, err := e.srv.pgxPool.Exec(ctx, q.sql, q.args...); err != nil {
				t.Errorf("sector cleanup: %v", err)
			}
		}
	})
	return version
}

func ma19SectorSession(session, version uuid.UUID, keys string) string {
	return fmt.Sprintf(`{"session_id":%q,"plan_version_id":%q,"sector_keys":%s}`, session.String(), version.String(), keys)
}

func TestScannerAppMA19_SectorScopeValidationAndCopy(t *testing.T) {
	t.Setenv("SCANNER_SECTORS_ENABLED", "true")
	e := newMA15Env(t)
	a, b := e.fix(t, "sector A"), e.fix(t, "sector B")
	version := ma19SectorFixture(t, e, a)
	foreign := ma19SectorFixture(t, e, b)
	owner := e.user(t, "sector owner")
	e.member(t, owner, a.org, "org_admin")
	tok := e.token(t, owner)
	session := ma19SectorSession(a.session, version, `["west|opaque"]`)
	pass, _ := e.createPass(t, a.org, tok, ma11PassBody("West", 2, session))
	_, _ = e.createPass(t, a.org, tok, ma11PassBody("East", 2, ma19SectorSession(a.session, version, `[""]`)))
	path := orgScanner(a.org) + "/passes/" + pass.ID
	for _, bad := range []string{
		ma19SectorSession(a.session, foreign, `["west|opaque"]`),
		ma19SectorSession(a.session, version, `["missing"]`),
		ma19SectorSession(a.session, version, `["west|opaque","west|opaque"]`),
		fmt.Sprintf(`{"session_id":%q,"plan_version_id":%q,"sector_keys":["west|opaque"],"tier_ids":[%q]}`, a.session.String(), version.String(), a.tier.String()),
	} {
		e.want(t, http.StatusUnprocessableEntity, "", http.MethodPatch, path, tok, `{"sessions":[`+bad+`]}`)
		body := e.want(t, http.StatusOK, "", http.MethodGet, path, tok, "")
		var result struct {
			Sessions []struct {
				PlanVersionID string   `json:"plan_version_id"`
				SectorKeys    []string `json:"sector_keys"`
			} `json:"sessions"`
		}
		ma11Decode(t, body, &result)
		if len(result.Sessions) != 1 || result.Sessions[0].PlanVersionID != version.String() || len(result.Sessions[0].SectorKeys) != 1 || result.Sessions[0].SectorKeys[0] != "west|opaque" {
			t.Fatalf("invalid PATCH changed scope: %s", body)
		}
	}
	// An opaque seat key belonging to two sections cannot be assigned safely.
	var geometry string
	if err := e.srv.pgxPool.QueryRow(context.Background(), `SELECT geometry::text FROM seating_plan_versions WHERE id=$1`, version).Scan(&geometry); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `UPDATE seating_plan_versions SET geometry=jsonb_set(geometry, '{sections,1,rows,0,seats,0,key}', '"opaque:one"'::jsonb) WHERE id=$1`, version)
	e.want(t, http.StatusUnprocessableEntity, "", http.MethodPatch, path, tok, `{"sessions":[`+session+`]}`)
	e.exec(t, `UPDATE seating_plan_versions SET geometry=$2::jsonb WHERE id=$1`, version, geometry)
	_, deviceToken := e.moreDevice(t, a.org, uuid.MustParse(pass.ID), "sector phone")
	own, _ := e.sell(t, a.org, a.session, nil, "seat without tier")
	other, otherCode := e.sell(t, a.org, a.session, &a.tier, "other seat")
	ga, _ := e.sell(t, a.org, a.session, &a.tierB, "GA")
	unseated, _ := e.sell(t, a.org, a.session, &a.tier, "without seat")
	unknown, _ := e.sell(t, a.org, a.session, &a.tier, "unknown")
	empty, _ := e.sell(t, a.org, a.session, &a.tier, "empty")
	for _, x := range []struct {
		id  uuid.UUID
		key string
	}{{own, "opaque:one"}, {other, "opaque:two"}, {ga, "ga|t1|000001"}, {unknown, "missing"}, {empty, ""}} {
		e.exec(t, `UPDATE tickets SET seat_key=$2 WHERE id=$1`, x.id, x.key)
	}
	_, all, _ := e.copyAll(t, deviceToken, a.session, 0)
	for _, id := range []uuid.UUID{own, ga, unseated} {
		if _, ok := all[id.String()]; !ok {
			t.Errorf("eligible ticket %s absent", id)
		}
	}
	for _, id := range []uuid.UUID{other, unknown, empty} {
		if _, ok := all[id.String()]; ok {
			t.Errorf("out of scope ticket %s leaked", id)
		}
	}
	e.exec(t, `UPDATE tickets SET scanner_message='sector private' WHERE id=$1`, other)
	wrong := e.one(t, deviceToken, ma13Entry(a.session, otherCode))
	if wrong.Verdict != "refused" || wrong.reason() != "wrong_gate" || wrong.Marked || wrong.Ticket["message"] != nil || len(wrong.AllowedGates) != 1 || wrong.AllowedGates[0] != "East" {
		t.Fatalf("wrong gate exposed ticket or admitted entry: %+v", wrong)
	}
	fact := e.one(t, deviceToken, ma13Entry(a.session, otherCode).offline(time.Now().UTC(), "admitted"))
	if fact.Verdict != "refused" || fact.reason() != "wrong_gate" || !fact.Marked || fact.Ticket["message"] != nil || fact.Counters == nil || fact.Counters.TicketsTotal != 6 || fact.Counters.Entered != 1 {
		t.Fatalf("offline fact and global counters: %+v", fact)
	}
	feed := e.newFeed(t, deviceToken, a.session)
	e.exec(t, `UPDATE tickets SET seat_key='opaque:one' WHERE id=$1`, other)
	feed.until("ticket enters sector", func() bool { _, ok := feed.tickets[other.String()]; return ok })
	e.exec(t, `UPDATE tickets SET seat_key='opaque:two' WHERE id=$1`, other)
	feed.until("ticket leaves sector", func() bool { return feed.removed[other.String()] })
	e.exec(t, `UPDATE sessions SET seating_plan_version_id=NULL WHERE id=$1`, a.session)
	_, stale, _ := e.copyAll(t, deviceToken, a.session, 0)
	for _, id := range []uuid.UUID{own, other, unknown, empty} {
		if _, ok := stale[id.String()]; ok {
			t.Errorf("stale plan exposed seated or unknown ticket %s", id)
		}
	}
	for _, id := range []uuid.UUID{ga, unseated} {
		if _, ok := stale[id.String()]; !ok {
			t.Errorf("stale plan excluded unseated ticket %s", id)
		}
	}
	e.exec(t, `UPDATE sessions SET seating_plan_version_id=$2 WHERE id=$1`, a.session, version)
	// The empty section key is a real key, not an omitted scope.
	e.want(t, http.StatusOK, "", http.MethodPatch, path, tok, `{"sessions":[`+ma19SectorSession(a.session, version, `[""]`)+`]}`)
	_, all, _ = e.copyAll(t, deviceToken, a.session, 0)
	if _, ok := all[other.String()]; !ok {
		t.Fatal("explicit empty section key was ignored")
	}
	if _, ok := all[own.String()]; ok {
		t.Fatal("previous section remained in scope")
	}
}
