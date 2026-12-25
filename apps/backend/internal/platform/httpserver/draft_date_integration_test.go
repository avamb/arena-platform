//go:build integration

package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// A date that is still a draft inside a published event is neither shown nor
// sold; scheduling it puts it on sale.
func TestDraftDateOfPublishedEvent_NotOfferedNorSold(t *testing.T) {
	srv, staff := staffSaleServer(t, newStubStripe(t).baseURL())
	pool, ctx := srv.pgxPool, t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "draftdate")
	t.Cleanup(f.cleanup)
	session, tier := f.addSecondDate(t, ctx)
	hybrid, _, _ := f.addHybridSession(t, ctx)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM checkout_consents WHERE org_id = $1`, f.orgID)
	})
	mustExec(t, ctx, pool, `UPDATE sessions SET status = 'draft' WHERE id IN ($1, $2)`, session, hybrid)

	feedHas := func(id uuid.UUID) bool {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/public/feeds/"+f.feedToken+"/events/"+f.eventID.String(), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("feed = %d %s", rec.Code, rec.Body.String())
		}
		return strings.Contains(rec.Body.String(), id.String())
	}
	cart := func() map[string]any {
		return map[string]any{
			"session_id": session.String(), "ga_items": []map[string]any{{"tier_id": tier.String(), "quantity": 1}},
			"buyer": map[string]any{"email": f.buyerMail, "name": "Draft Buyer", "phone": f.buyerPhone},
		}
	}
	reserveBody, _ := json.Marshal(map[string]any{"session_id": session, "channel_id": f.channelID, "org_id": f.orgID, "tier_id": tier, "quantity": 1})

	if feedHas(session) || feedHas(hybrid) || !feedHas(f.sessionID) {
		t.Fatal("the feed must show the scheduled date and no draft one")
	}
	for path, body := range map[string]map[string]any{
		"/checkout/quote": cart(), "/checkout/start": cart(),
	} {
		if code, out := f.postJSON(t, srv, f.feedToken, path, body); code != http.StatusForbidden || !strings.Contains(string(out), "feed.session_not_on_feed") {
			t.Errorf("%s of a draft date = %d %s; want 403 feed.session_not_on_feed", path, code, out)
		}
	}
	code, out := staff(http.MethodPost, "/v1/reservations", string(reserveBody))
	if code != http.StatusConflict || prom0113Code(out) != "session.not_scheduled" {
		t.Errorf("staff reservation on a draft date = %d %v; want 409 session.not_scheduled", code, out)
	}
	for _, id := range []uuid.UUID{session, hybrid} {
		if held, sold := placesOf(t, ctx, pool, id); held != 0 || sold != 0 {
			t.Fatalf("places taken on a draft date: %d held, %d sold", held, sold)
		}
	}

	// The events list does not call an event on sale for its draft dates.
	facts := func() gen.EventSalesFacts {
		t.Helper()
		all, err := gen.New(pool).ListEventSalesFacts(ctx, []uuid.UUID{f.eventID})
		if err != nil {
			t.Fatal(err)
		}
		return all[f.eventID]
	}
	if got := facts(); !got.Selling || got.FutureSessions != 3 || got.FutureDraftSessions != 2 {
		t.Errorf("facts next to a scheduled date = %+v", got)
	}
	mustExec(t, ctx, pool, `UPDATE sessions SET status = 'draft' WHERE id = $1`, f.sessionID)
	if got := facts(); got.Selling || got.PlacesLeft || got.FutureDraftSessions != 3 {
		t.Errorf("facts of an event with draft dates only = %+v; want nothing on sale", got)
	}
	mustExec(t, ctx, pool, `UPDATE sessions SET status = 'scheduled' WHERE id = $1`, f.sessionID)

	// Publishing the published event again changes nothing.
	eventPath := "/v1/organizations/" + f.orgID.String() + "/events/" + f.eventID.String()
	if code, out = staff(http.MethodPost, eventPath+"/status", `{"status":"published"}`); code != http.StatusOK {
		t.Fatalf("repeated publish = %d %v", code, out)
	}
	if feedHas(session) {
		t.Fatal("a repeated publish put the draft date on sale")
	}

	// The organizer schedules the date: it is on sale.
	if code, out = staff(http.MethodPatch, eventPath+"/sessions/"+session.String(), `{"status":"scheduled"}`); code != http.StatusOK {
		t.Fatalf("schedule the date = %d %v", code, out)
	}
	if !feedHas(session) {
		t.Fatal("a scheduled date is missing from the feed")
	}
	if code, body := f.postJSON(t, srv, f.feedToken, "/checkout/start", cart()); code != http.StatusCreated {
		t.Fatalf("start on the scheduled date = %d %s; want 201", code, body)
	}
}

// A click on a seat of a draft date holds nothing.
func TestDraftDateOfPublishedEvent_NoClickHold(t *testing.T) {
	pool, ctx := integrationPool(t), t.Context()
	f := newPHFixture(t, ctx, pool, 1, 3)
	srv := buildPHServer(t, pool)
	mustExec(t, ctx, pool, `UPDATE sessions SET status = 'draft' WHERE id = $1`, f.sessions[0])
	code, out := phPost(t, srv, f, phClick(f.sessions[0], "dev-draft", phSeat(1)), "")
	if code < 400 || code >= 500 || out.HoldToken != "" {
		t.Fatalf("click on a draft date = %d %+v; want a refusal", code, out)
	}
	if st := phSeatStatus(t, ctx, pool, f.sessions[0], phSeat(1)); st != "available" {
		t.Fatalf("the seat of a draft date is %s", st)
	}
	mustExec(t, ctx, pool, `UPDATE sessions SET status = 'scheduled' WHERE id = $1`, f.sessions[0])
	if code, out = phPost(t, srv, f, phClick(f.sessions[0], "dev-draft", phSeat(1)), ""); code != http.StatusCreated {
		t.Fatalf("click on the scheduled date = %d %q; want 201", code, out.code())
	}
}
