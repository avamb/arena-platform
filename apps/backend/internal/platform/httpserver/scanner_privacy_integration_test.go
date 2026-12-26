//go:build integration

package httpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestScannerEventPrivacy(t *testing.T) {
	e := newMA15Env(t)
	a, b := e.fix(t, "privacy"), e.fix(t, "other")
	user := e.user(t, "owner")
	e.member(t, user, a.org, "org_admin")
	token := e.token(t, user)
	path := orgScanner(a.org) + "/events/" + a.event.String() + "/privacy"
	ctx := context.Background()
	tx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var hidden bool
	if err = tx.QueryRow(ctx, `INSERT INTO events (id,org_id,name) VALUES ($1,$2,'default privacy') RETURNING scanner_privacy`, uuid.New(), a.org).Scan(&hidden); err != nil || hidden {
		t.Fatalf("new event default %v: %v", hidden, err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	e.want(t, 404, "event.not_found", "GET", orgScanner(a.org)+"/events/"+b.event.String()+"/privacy", token, "")
	e.want(t, 404, "", "PUT", orgScanner(a.org)+"/events/"+b.event.String()+"/privacy", token, `{"enabled":false}`)
	e.want(t, 400, "", "PUT", path, token, `{}`)
	id, code := e.sell(t, a.org, a.session, &a.tier, "Private Guest")
	e.exec(t, `UPDATE tickets SET scanner_message='Private Note' WHERE id=$1`, id)
	_, _, tok := e.tierPass(t, a.org, a.session, nil, true)
	first, _, _ := e.copyAll(t, tok, a.session, 0)
	if !first.NamesIncluded {
		t.Fatal("precondition: names allowed")
	}
	e.want(t, 200, "", "PUT", path, token, `{"enabled":true}`)
	if !strings.Contains(e.want(t, 200, "", "GET", path, token, ""), "true") {
		t.Fatal("policy not saved")
	}
	e.want(t, 410, "", "GET", changesPath(a.session, "after="+first.Cursor), tok, "")
	private, _, pages := e.copyAll(t, tok, a.session, 0)
	if private.NamesIncluded || strings.Contains(strings.Join(pages, ""), "Private ") {
		t.Fatal("copy leaked visitor data")
	}
	e.want(t, 200, "", "GET", changesPath(a.session, "after="+private.Cursor), tok, "")
	r := e.one(t, tok, ma13Entry(a.session, code))
	if r.Verdict != "admitted" || !r.Marked || r.Ticket == nil || r.Ticket["holder_name"] != nil || r.Ticket["message"] != nil {
		t.Fatalf("bad scan card: %v", r.Ticket)
	}
	e.want(t, 200, "", "PUT", path, token, `{"enabled":false}`)
	restored, _, _ := e.copyAll(t, tok, a.session, 0)
	if !restored.NamesIncluded {
		t.Fatal("names did not return after explicit opt-out")
	}
}
