//go:build integration

package httpserver

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Updating scope must validate every tier against the same session and leave
// the previous scope intact if any one tier is invalid or foreign.
func TestScannerAppMA19_CategoryPatchIsAtomicAndOrgScoped(t *testing.T) {
	e := newMA15Env(t)
	a, b := e.fix(t, "A"), e.fix(t, "B")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	token := e.token(t, owner)
	p, _ := e.createPass(t, a.org, token, ma11PassBody("Door", 2, ma11Session(a.session, a.tier)))
	path := orgScanner(a.org) + "/passes/" + p.ID
	body := `{"sessions":[` + ma11Session(a.session, a.tierB) + `]}`
	var got ma11Pass
	ma11Decode(t, e.want(t, http.StatusOK, "", http.MethodPatch, path, token, body), &got)
	assertTier := func(p ma11Pass) {
		t.Helper()
		if len(p.Sessions) != 1 || p.Sessions[0].SessionID != a.session.String() || p.Sessions[0].AllTiers || len(p.Sessions[0].TierIDs) != 1 || p.Sessions[0].TierIDs[0] != a.tierB.String() {
			t.Fatalf("expected only new category after PATCH: %+v", p.Sessions)
		}
	}
	assertTier(got)
	for _, bad := range []uuid.UUID{a.tier2, b.tier} {
		body = `{"sessions":[` + ma11Session(a.session, a.tier, bad) + `]}`
		e.want(t, http.StatusUnprocessableEntity, "scanner_pass.invalid_tier", http.MethodPatch, path, token, body)
		got = ma11Pass{}
		ma11Decode(t, e.want(t, http.StatusOK, "", http.MethodGet, path, token, ""), &got)
		assertTier(got)
	}
	foreign := `{"sessions":[` + ma11Session(b.session, b.tier) + `]}`
	e.want(t, http.StatusUnprocessableEntity, "scanner_pass.invalid_session", http.MethodPatch, path, token, foreign)
	got = ma11Pass{}
	ma11Decode(t, e.want(t, http.StatusOK, "", http.MethodGet, path, token, ""), &got)
	assertTier(got)
}

// A wrong gate refuses an online question, but an offline admitted fact must
// still count as entry. Counters always include every category in the date.
func TestScannerAppMA19_GatesOfflineFactAndGlobalCounters(t *testing.T) {
	e := newMA15Env(t)
	a := e.fix(t, "gates")
	passA, _, tokenA := e.tierPass(t, a.org, a.session, []uuid.UUID{a.tier}, false)
	passB, _, _ := e.tierPass(t, a.org, a.session, []uuid.UUID{a.tierB}, false)
	closed, _, _ := e.tierPass(t, a.org, a.session, []uuid.UUID{a.tierB}, false)
	e.exec(t, `UPDATE scanner_passes SET label='West' WHERE id=$1`, passA)
	e.exec(t, `UPDATE scanner_passes SET label='East' WHERE id=$1`, passB)
	e.exec(t, `UPDATE scanner_passes SET label='Closed',revoked_at=now() WHERE id=$1`, closed)
	own, ownCode := e.sell(t, a.org, a.session, &a.tier, "A")
	other, otherCode := e.sell(t, a.org, a.session, &a.tierB, "B")
	_, _ = e.sell(t, a.org, a.session, nil, "No category")
	question := e.one(t, tokenA, ma13Entry(a.session, otherCode))
	if question.Verdict != "refused" || question.reason() != "wrong_gate" || question.Marked || len(question.AllowedGates) != 1 || question.AllowedGates[0] != "East" {
		t.Fatalf("wrong gate question: %+v", question)
	}
	if e.usedAt(t, other) != nil {
		t.Fatal("online refusal marked a ticket")
	}
	record := ma13Entry(a.session, otherCode).offline(time.Now().UTC(), "admitted")
	fact := e.one(t, tokenA, record)
	if fact.Verdict != "refused" || fact.reason() != "wrong_gate" || !fact.Marked || len(fact.AllowedGates) != 1 || fact.AllowedGates[0] != "East" {
		t.Fatalf("offline fact: %+v", fact)
	}
	if e.usedAt(t, other) == nil {
		t.Fatal("admitted offline fact was lost")
	}
	if fact.Counters == nil || fact.Counters.TicketsTotal != 3 || fact.Counters.Entered != 1 {
		t.Fatalf("global counters after offline entry: %+v", fact.Counters)
	}
	firstAt := *e.usedAt(t, other)
	replay := e.one(t, tokenA, record)
	if !replay.Replayed || replay.Verdict != fact.Verdict || replay.reason() != fact.reason() || replay.Marked != fact.Marked || replay.Counters == nil || replay.Counters.Entered != 1 || replay.Counters.TicketsTotal != 3 || !e.usedAt(t, other).Equal(firstAt) {
		t.Fatalf("offline fact replay changed decision, counters or entry time: %+v", replay)
	}
	accepted := e.one(t, tokenA, ma13Entry(a.session, ownCode))
	if accepted.Verdict != "admitted" || !accepted.Marked || e.usedAt(t, own) == nil {
		t.Fatalf("own category: %+v", accepted)
	}
	if accepted.Counters == nil || accepted.Counters.TicketsTotal != 3 || accepted.Counters.Entered != 2 {
		t.Fatalf("global counters after online entry: %+v", accepted.Counters)
	}
	list := e.sessions(t, tokenA)
	if len(list) != 1 || list[0].SessionID != a.session.String() || list[0].Counters.TicketsTotal != 3 || list[0].Counters.Entered != 2 {
		t.Fatalf("session global counters: %+v", list)
	}
}
