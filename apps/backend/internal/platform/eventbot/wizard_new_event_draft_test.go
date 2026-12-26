package eventbot

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// oldDraft is the event of halfCreated as a draft of an older version holds
// it: a new event without keys, corrected after the first date was saved.
func oldDraft(r *wizardRun, site *createdSite, saved bool) *Draft {
	old := NewDraft()
	old.Key, old.Step, old.Untouched = "", stSummary, false
	old.Event = DraftEvent{Name: "Концерт", Age: "18+"}
	old.Currency = "CZK"
	old.Tickets = DraftTickets{Mode: ModeSingle, Categories: []DraftCategory{{Name: "Входной билет", PriceMinor: 7000}}}
	for _, s := range r.d.Sessions {
		s.SessionID, s.Ref, s.Tickets, s.External = "", "", nil, nil
		old.Sessions = append(old.Sessions, s)
	}
	old.Saved = DraftSaved{LastReason: "no answer"}
	if saved {
		old.Saved.EventID = site.event.Id.String()
		old.Saved.Sessions = []SavedSession{{SessionID: site.sessions[0].Id.String(), Done: true}, {}}
	}
	return old
}

func rowRef(r *wizardRun, n string) string { return "tg:" + r.ws.OrgID.String() + ":row:" + n }

// The keys of a draft stored before them are the ones its save would have
// used, whatever happens to its dates afterwards.
func TestOldDraft_KeepsTheKeysItMayHaveUsed(t *testing.T) {
	r, site := halfCreated(t)
	d := oldDraft(r, site, false)
	d.adoptRow(r.ws.OrgID, "row")
	if d.Key == "" || d.Key == "row" || len(d.OldRefs) != 2 || d.Sessions[1].Ref != rowRef(r, "2") || !d.unsettled() {
		t.Fatalf("key %q, refs %v, dates %+v", d.Key, d.OldRefs, d.Sessions)
	}
	d.removeDate(0)
	d.adoptRow(r.ws.OrgID, "row")
	if d.Sessions[0].Ref != rowRef(r, "2") || len(d.OldRefs) != 2 {
		t.Fatalf("a removed date moved the keys: %+v", d.Sessions)
	}
}

// Its first date was saved and corrected since: the corrections are changes.
func TestOldDraft_CorrectionsBecomeChanges(t *testing.T) {
	for name, saved := range map[string]bool{"the date was recorded": true, "its answer was lost": false} {
		r, site := halfCreated(t)
		d := oldDraft(r, site, saved)
		site.refs[rowRef(r, "1")] = site.sessions[0].Id.String()
		d.adoptRow(r.ws.OrgID, "row")
		res := r.w.settle(context.Background(), site, r.ws, d, true)
		if res.Open || len(d.OldRefs) != 0 || len(site.posts) != 0 {
			t.Fatalf("%s: settle = %+v, posts %d", name, res, len(site.posts))
		}
		if got := changeKeys(d); got != "age tickets:1 date:2" {
			t.Fatalf("%s: changes = %q", name, got)
		}
		if d.savedDone(0) || d.Sessions[0].Tickets.Categories[0].TierID == "" || !d.changesSite() || d.unsettled() {
			t.Fatalf("%s: the written date is not sent again: %+v", name, d.Sessions[0])
		}
	}
}

// The row held another event before: its session is not this draft's.
func TestOldDraft_AnotherEventUnderTheRowIsLeftAlone(t *testing.T) {
	r, site := halfCreated(t)
	d := oldDraft(r, site, false)
	d.Event.Name, d.Sessions[0].Date = "Другое мероприятие", "2026-12-20"
	site.refs[rowRef(r, "1")] = site.sessions[0].Id.String()
	d.adoptRow(r.ws.OrgID, "row")
	if res := r.w.settle(context.Background(), site, r.ws, d, true); res.Open || res.Found || d.Mode != ModeCreate {
		t.Fatalf("settle = %+v, mode %s", res, d.Mode)
	}
	if out := r.w.Save(context.Background(), site, r.ws, d, d.Key); !out.Done || strings.Contains(site.posts[0].ExternalRef, ":row:") {
		t.Fatalf("save = %+v, key %s", out, site.posts[0].ExternalRef)
	}
}

// A date that is at another time on the site by now stays there, and no second
// one is made at the old time.
func TestFollowCreated_TheTimeIsTheSites(t *testing.T) {
	r, site := halfCreated(t)
	d := oldDraft(r, site, true)
	d.Tickets.Categories[0].PriceMinor, d.Event.Age = 5000, "16+"
	d.adoptRow(r.ws.OrgID, "row")
	site.sessions[0].StartAt = site.sessions[0].StartAt.AddDate(0, 0, 5)
	res := r.w.settle(context.Background(), site, r.ws, d, true)
	if res.Open || len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "20.12.2026") {
		t.Fatalf("settle = %+v", res)
	}
	if len(d.Sessions) != 2 || d.Sessions[0].Date != "2026-12-20" || changeKeys(d) != "date:2" {
		t.Fatalf("dates %+v, changes %q", d.Sessions, changeKeys(d))
	}
}

func TestFollowCreated_NothingOfItIsLeft(t *testing.T) {
	r, site := newEvent(t)
	d := r.d
	d.Sessions = d.Sessions[:1]
	site.lost, site.down = map[string]bool{"15.12.2026": true}, true
	if out := r.w.Save(context.Background(), site, r.ws, d, d.Key); !out.Unknown {
		t.Fatalf("save = %+v", out)
	}
	site.down, site.lost = false, nil
	site.sessions[0].Status = "cancelled"
	if res := r.w.settle(context.Background(), site, r.ws, d, true); res.Open || d.Mode != ModeEdit {
		t.Fatalf("settle = %+v, mode %s", res, d.Mode)
	}
	screen := render(t, r)
	if data := buttonsData(screen); !strings.Contains(screen.Text, "все его сеансы отменены") || !strings.Contains(data, "e:date") || !strings.Contains(data, "event:"+site.event.Id.String()) {
		t.Fatalf("screen = %s %s", screen.Text, data)
	}
	addDateAt(r, "18.12.2026", "18:00")
	if out := r.w.Save(context.Background(), site, r.ws, d, d.Key); !out.Done || len(site.sessions) != 2 {
		t.Fatalf("save = %+v, %d dates", out, len(site.sessions))
	}

	// The event itself is gone: the draft is a new event again.
	r, site = halfCreated(t)
	d = oldDraft(r, site, true)
	d.adoptRow(r.ws.OrgID, "row")
	key := d.Key
	site.event.Id = uuid.New()
	if res := r.w.settle(context.Background(), site, r.ws, d, true); res.Open || len(res.Notes) != 1 || d.Mode != ModeCreate || d.Saved.EventID != "" || d.Key == key || d.unsettled() {
		t.Fatalf("settle = %+v, draft %+v", res, d.Saved)
	}
}

func TestFollowCreated_AnUnreadEventLeavesTheDraft(t *testing.T) {
	r, site := halfCreated(t)
	d := oldDraft(r, site, true)
	d.adoptRow(r.ws.OrgID, "row")
	site.failSessions = true
	if res := r.w.settle(context.Background(), site, r.ws, d, true); !res.Open || d.Mode != ModeCreate || d.Step != stSummary || !d.unsettled() {
		t.Fatalf("settle %+v, mode %s, step %s", res, d.Mode, d.Step)
	}
}

// ─── an answer that did not come ─────────────────────────────────────────────

// The date is on the site: the save goes on and ends as a save does.
func TestLostAnswer_ASavedDateIsFoundAtOnce(t *testing.T) {
	r, site := newEvent(t)
	site.lost = map[string]bool{"15.12.2026": true, "16.12.2026": true}
	out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key)
	if !out.Done || len(site.sessions) != 2 || len(site.posts) != 2 || r.d.Saved.Pending != nil {
		t.Fatalf("save = %+v, %d dates, %d posts", out, len(site.sessions), len(site.posts))
	}
	if r.d.Mode != ModeEdit || !r.d.Created || r.d.publishable() {
		t.Fatalf("mode %s, changes %q", r.d.Mode, changeKeys(r.d))
	}
}

// The bundle and its key are in the stored draft before it is sent, and the
// same bundle goes out again when the site has nothing under the key.
func TestLostAnswer_TheSameBundleIsSentAgain(t *testing.T) {
	r, site := newEvent(t)
	var stored []byte
	r.ws.keep = func(_ context.Context, d *Draft) error {
		if len(site.posts) == 0 {
			stored, _ = json.Marshal(d)
		}
		return nil
	}
	site.failDay, site.down = map[string]error{"15.12.2026": &APIError{Status: 502}}, true
	if out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key); !out.Unknown || out.FailedIdx != 0 {
		t.Fatalf("save = %+v", out)
	}
	var d Draft
	if err := json.Unmarshal(stored, &d); err != nil || d.Saved.Pending == nil || !d.unsettled() || d.Saved.Pending.Ref != d.Sessions[0].Ref {
		t.Fatalf("stored = %s (%v)", stored, err)
	}
	r.d, site.failDay = &d, nil
	if res := r.w.settle(context.Background(), site, r.ws, &d, true); !res.Open || len(site.posts) != 0 {
		t.Fatalf("a site that does not answer: %+v, posts %d", res, len(site.posts))
	}
	site.down = false
	want, _ := json.Marshal(d.Saved.Pending.Bundle)
	if res := r.w.settle(context.Background(), site, r.ws, &d, false); res.Open || res.Found || d.Saved.Pending == nil {
		t.Fatalf("a look alone = %+v", res)
	}
	if res := r.w.settle(context.Background(), site, r.ws, &d, true); res.Open || !res.Found || d.Saved.Pending != nil {
		t.Fatalf("settle = %+v", res)
	}
	if got, _ := json.Marshal(site.posts[0]); string(got) != string(want) {
		t.Errorf("sent %s\nwant %s", got, want)
	}
	if d.Mode != ModeEdit || changeKeys(&d) != "date:2" {
		t.Errorf("mode %s, changes %q", d.Mode, changeKeys(&d))
	}
}

func TestLostAnswer_WhatClearsTheMark(t *testing.T) {
	for status, unknown := range map[int]bool{400: false, 409: false, 422: false, 429: false, 408: true, 500: true, 502: true, 504: true} {
		r, site := newEvent(t)
		site.failDay = map[string]error{"15.12.2026": &APIError{Status: status, Code: "import.refused"}}
		out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key)
		if out.Unknown != unknown || (r.d.Saved.Pending != nil) != unknown {
			t.Errorf("%d: unknown %v, mark %v", status, out.Unknown, r.d.Saved.Pending != nil)
		}
	}
	r, site := newEvent(t)
	site.failDay = map[string]error{"15.12.2026": &APIError{Status: 409, Code: "import.external_ref_conflict"}}
	if out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key); !out.Unknown {
		t.Errorf("a key in use = %+v", out)
	}
}

// A date added to an edited event.
func TestLostAnswer_AnAddedDate(t *testing.T) {
	r, site := halfCreated(t)
	if out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key); !out.Done {
		t.Fatalf("save = %+v", out)
	}
	d, _, err := r.w.LoadEventDraft(context.Background(), site, r.ws, site.event.Id)
	if err != nil {
		t.Fatal(err)
	}
	r.d = d
	addDateAt(r, "18.12.2026", "18:00")
	site.lost, site.down = map[string]bool{"18.12.2026": true}, true
	if out := r.w.Save(context.Background(), site, r.ws, d, d.Key); !out.Unknown || !d.unsettled() {
		t.Fatalf("save = %+v", out)
	}
	site.down = false
	if res := r.w.settle(context.Background(), site, r.ws, d, true); !res.Found || d.publishable() || len(d.Sessions) != 3 || d.Sessions[2].SessionID == "" {
		t.Fatalf("settle = %+v, dates %+v", res, d.Sessions)
	}
	if len(site.sessions) != 3 {
		t.Fatalf("%d dates on the site", len(site.sessions))
	}
}

func TestEnsureTickets_AsksForWhatIsMissing(t *testing.T) {
	r := toTickets(t)
	r.d.Tickets = DraftTickets{Mode: ModeParallel, Categories: []DraftCategory{{Name: "Взрослый", Places: 1}}}
	if note := r.w.EnsureTickets("ru", r.d); note != "" {
		t.Fatalf("a whole ticket part is asked again: %q", note)
	}
	r.d.Tickets.Categories = append(r.d.Tickets.Categories, DraftCategory{Places: 5})
	if note := r.w.EnsureTickets("ru", r.d); !strings.Contains(note, "нет названия") || r.d.Step != stTMode {
		t.Fatalf("note %q, step %s", note, r.d.Step)
	}
	r.d.Tickets = DraftTickets{Mode: ModeSingle, Categories: []DraftCategory{{Name: "Вход"}}, Schedule: []DraftPriceStep{{From: "2026-12-01"}, {PriceMinor: 5}}}
	if note := r.w.EnsureTickets("ru", r.d); !strings.Contains(note, "нет даты") || r.d.Step != stTChangeDate || len(r.d.Tickets.Schedule) != 1 {
		t.Fatalf("note %q, step %s, schedule %+v", note, r.d.Step, r.d.Tickets.Schedule)
	}
}

// Only a draft that holds something is asked about before another takes its
// place.
func TestHoldsWork(t *testing.T) {
	if NewDraft().holdsWork() {
		t.Error("a draft nobody answered holds nothing")
	}
	r := newWizardRun(t, newFakeRefs())
	if !r.d.holdsWork() {
		t.Error("an answered draft holds work")
	}
	x := loadTwoDates(t)
	if x.d.holdsWork() {
		t.Error("an edit without a change holds nothing")
	}
	c := CopyDraft(x.d)
	if c.holdsWork() {
		t.Error("a copy nobody touched holds nothing")
	}
	x.r.d = c
	x.r.text("18.12.2026", stSTime)
	if !c.holdsWork() {
		t.Error("a copy with a date holds work")
	}
	x = loadTwoDates(t)
	x.r.press("e:date", stSDate)
	if x.d.holdsWork() {
		t.Error("an opened question holds nothing")
	}
	x.r.text("18.12.2026", stSTime)
	if !x.d.holdsWork() {
		t.Error("a date being entered is work")
	}
	x = loadTwoDates(t)
	x.r.press("e:tickets", stTDate)
	x.r.press("td:1", stTCatName)
	x.r.text("Взрослый", stTCatPrice)
	if !x.d.holdsWork() {
		t.Error("categories being entered are work")
	}
	x = loadTwoDates(t)
	x.d.Event.Name = "Другое имя " + uuid.NewString()
	if !x.d.holdsWork() {
		t.Error("an edit with a change holds work")
	}
}
