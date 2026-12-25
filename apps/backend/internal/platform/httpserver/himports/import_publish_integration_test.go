//go:build integration

package himports

// An import and the statuses beside its own session: publish:true publishes
// the event with all its draft dates, a date added to a published event goes
// on sale with it, and what cannot be sold stays a draft.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
)

func (f *bundle525Fixture) date(n, day string, publish bool, event uuid.UUID) bil24compat.ImportSessionRequest {
	p := f.payload()
	p.ExternalRef += ":" + n
	p.ActionEvent.Day = day
	p.Publish = publish
	if event != uuid.Nil {
		p.Action.ArenaEventID = event.String()
	}
	return p
}

func (f *bundle525Fixture) send(h *Handler, p bil24compat.ImportSessionRequest) ImportSessionResponse {
	f.t.Helper()
	rec, out := f.call(h, p)
	if rec.Code != http.StatusOK {
		f.t.Fatalf("import %s: %d %s", p.ExternalRef, rec.Code, rec.Body.String())
	}
	return out
}

func (f *bundle525Fixture) wantStatus(label, table string, id uuid.UUID, want string) {
	f.t.Helper()
	var got string
	if err := f.pool.QueryRow(context.Background(), `SELECT status FROM `+table+` WHERE id = $1`, id).Scan(&got); err != nil {
		f.t.Fatal(err)
	}
	if got != want {
		f.t.Errorf("%s: %s is %q, want %q", label, table, got, want)
	}
}

func (f *bundle525Fixture) sql(q string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func warned(ws []Warning, code string) bool {
	for _, w := range ws {
		if w.Code == code {
			return true
		}
	}
	return false
}

func TestEventBundlePublish_SchedulesEveryDraftDate(t *testing.T) {
	pool := import517Pool(t)
	ctx := context.Background()
	f := newBundle525Fixture(t, ctx, pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)

	first := f.send(h, f.date("1", "26.04.2036", false, uuid.Nil))
	second := f.send(h, f.date("2", "27.04.2036", false, first.EventID))
	cancelled := f.send(h, f.date("3", "28.04.2036", false, first.EventID))
	f.sql(`UPDATE sessions SET status = 'cancelled' WHERE id = $1`, cancelled.SessionID)

	again := f.date("1", "26.04.2036", true, first.EventID)
	dryRun(t, f, h, again)
	f.wantStatus("after a dry run", "sessions", second.SessionID, "draft")
	f.wantStatus("after a dry run", "events", first.EventID, "draft")

	f.send(h, again)
	f.wantStatus("published", "events", first.EventID, "published")
	f.wantStatus("the date of the bundle", "sessions", first.SessionID, "scheduled")
	f.wantStatus("the other date", "sessions", second.SessionID, "scheduled")
	f.wantStatus("a cancelled date", "sessions", cancelled.SessionID, "cancelled")
	var changes int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM session_changes WHERE event_id = $1`, first.EventID).Scan(&changes); err != nil || changes != 0 {
		t.Errorf("%d change records (%v): going on sale moves no date", changes, err)
	}
}

func TestEventBundlePublish_ADateWithoutPricesStopsIt(t *testing.T) {
	pool := import517Pool(t)
	f := newBundle525Fixture(t, context.Background(), pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)

	first := f.send(h, f.date("1", "26.04.2036", false, uuid.Nil))
	bare := uuid.New()
	f.sql(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, currency, currency_source)
	  SELECT $1, event_id, venue_id, start_at, end_at, capacity_total, 'draft', currency, currency_source FROM sessions WHERE id = $2`, bare, first.SessionID)
	out := f.send(h, f.date("1", "26.04.2036", true, first.EventID))
	if !warned(out.Warnings, WarnPublishSkipped) {
		t.Errorf("warnings = %+v", out.Warnings)
	}
	f.wantStatus("not published", "events", first.EventID, "draft")
	f.wantStatus("a date without prices", "sessions", bare, "draft")
}

func TestEventBundlePublish_ADateAddedToAPublishedEvent(t *testing.T) {
	pool := import517Pool(t)
	f := newBundle525Fixture(t, context.Background(), pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)

	first := f.send(h, f.date("1", "26.04.2036", false, uuid.Nil))
	f.wantStatus("publish:false", "sessions", first.SessionID, "draft")
	// The event is published from the list, then the other date is sent again.
	f.sql(`UPDATE sessions SET status = 'scheduled' WHERE id = $1`, first.SessionID)
	f.sql(`UPDATE events SET status = 'published' WHERE id = $1`, first.EventID)
	late := f.date("2", "27.04.2036", false, first.EventID)
	status := ""
	for _, d := range dryRun(t, f, h, late).Defaults {
		if d.Name == "session_status" {
			status = d.Value
		}
	}
	if status != "scheduled" {
		t.Errorf("the dry run says the new date is %q", status)
	}
	second := f.send(h, late)
	f.wantStatus("a new date", "sessions", second.SessionID, "scheduled")
	if warned(second.Warnings, "import.session_left_draft") {
		t.Errorf("warnings = %+v", second.Warnings)
	}

	// A date somebody keeps as a draft stays one, and the answer says so.
	f.sql(`UPDATE sessions SET status = 'draft' WHERE id = $1`, second.SessionID)
	if dry := dryRun(t, f, h, late); !warned(dry.Warnings, "import.session_left_draft") {
		t.Errorf("dry run warnings = %+v", dry.Warnings)
	}
	if out := f.send(h, late); !warned(out.Warnings, "import.session_left_draft") {
		t.Errorf("warnings = %+v", out.Warnings)
	}
	f.wantStatus("a kept draft", "sessions", second.SessionID, "draft")
	late.Publish = true
	f.send(h, late)
	f.wantStatus("publish:true", "sessions", second.SessionID, "scheduled")
}

func TestEventBundlePublish_ADateSoldByAPartner(t *testing.T) {
	pool := import517Pool(t)
	f := newBundle525Fixture(t, context.Background(), pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)
	partner := func(n, day string, publish bool, event uuid.UUID) bil24compat.ImportSessionRequest {
		p := f.date(n, day, publish, event)
		p.CategoryList = nil
		p.ActionEvent.ExternalSale = json.RawMessage(`{"url":"https://www.eventim.de/event/1","sellerName":"Eventim"}`)
		return p
	}

	only := f.send(h, partner("1", "26.04.2036", true, uuid.Nil))
	if warned(only.Warnings, WarnPublishSkipped) {
		t.Errorf("warnings = %+v", only.Warnings)
	}
	f.wantStatus("a partner's date alone", "events", only.EventID, "published")

	other := f.date("2", "26.05.2036", false, uuid.Nil)
	other.Action.ActionName, other.Action.FullActionName = "Bundle525 mixed", "Bundle525 mixed"
	own := f.send(h, other)
	ext := partner("3", "27.05.2036", true, own.EventID)
	ext.Action = other.Action
	ext.Action.ArenaEventID = own.EventID.String()
	mixed := f.send(h, ext)
	f.wantStatus("a mixed event", "events", own.EventID, "published")
	f.wantStatus("its own date", "sessions", own.SessionID, "scheduled")
	f.wantStatus("its partner's date", "sessions", mixed.SessionID, "scheduled")
}

func TestBil24SessionPublish_SchedulesEveryDraftDate(t *testing.T) {
	pool := import517Pool(t)
	ctx := context.Background()
	f := newImport517Fixture(t, ctx, pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)
	rec, first := f.call(h, f.payload())
	if rec.Code != http.StatusOK {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	// A second draft date of the event, with a category of its own.
	other := uuid.New()
	for _, q := range []string{
		`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, currency, currency_source)
		  SELECT $1, event_id, venue_id, start_at + interval '1 day', end_at + interval '1 day', capacity_total, 'draft', currency, currency_source FROM sessions WHERE id = $2`,
		`INSERT INTO ticket_tiers (session_id, name, pricing_mode, price_amount, currency)
		  SELECT $1, name, pricing_mode, price_amount, currency FROM ticket_tiers WHERE session_id = $2 LIMIT 1`,
	} {
		if _, err := pool.Exec(ctx, q, other, first.SessionID); err != nil {
			t.Fatal(err)
		}
	}
	p := f.payload()
	p.Publish = true
	if rec, _ := f.call(h, p); rec.Code != http.StatusOK {
		t.Fatalf("publish: %d %s", rec.Code, rec.Body.String())
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM sessions WHERE id = $1`, other).Scan(&status); err != nil || status != "scheduled" {
		t.Errorf("the other date is %q (%v)", status, err)
	}
}
