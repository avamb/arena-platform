package eventbot

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// A draft stored before it had a key goes on under the id of its row.
func TestSaveKey_AnOldDraftKeepsTheRowID(t *testing.T) {
	d := NewDraft()
	if d.saveKey("row") != d.Key || d.Key == "" {
		t.Errorf("a new draft saves under %q", d.saveKey("row"))
	}
	d.Key = ""
	if d.saveKey("row") != "row" {
		t.Errorf("an old draft saves under %q", d.saveKey("row"))
	}
}

// A draft of an older version was corrected after a part save and still holds
// it as a new event: the corrections become changes of the edit.
func TestFollowCreated_CorrectionsOfAnOldDraft(t *testing.T) {
	r, site, _ := halfCreated(t, false)
	old := NewDraft()
	old.Key, old.Step, old.Publish = "", stSummary, true
	old.Event = DraftEvent{Name: "Другое имя", Age: "16+"}
	old.Currency = "CZK"
	old.Tickets = DraftTickets{Mode: ModeSingle, Categories: []DraftCategory{{Name: "Вход", PriceMinor: 7000}}}
	for _, s := range r.d.Sessions {
		s.SessionID, s.Tickets, s.External = "", nil, nil
		old.Sessions = append(old.Sessions, s)
	}
	old.Saved = DraftSaved{ActionID: 1, EventID: site.event.Id.String(), Sessions: []SavedSession{{SessionID: site.sessions[0].Id.String(), Done: true}, {}}}
	moved := *old
	moved.Sessions = append([]DraftSession(nil), old.Sessions...)
	moved.Sessions[0].Date = "2026-12-20"
	moved.Saved.Sessions = append([]SavedSession(nil), old.Saved.Sessions...)

	if err := r.w.followCreated(context.Background(), site, r.ws, old); err != nil {
		t.Fatal(err)
	}
	if got := changeKeys(old); got != "name tickets:1 date:2" {
		t.Fatalf("changes = %q", got)
	}
	if old.savedDone(0) || old.Sessions[0].Tickets.Categories[0].TierID == "" || !old.changesSite() {
		t.Fatalf("the written date is not sent again: %+v", old.Sessions[0])
	}

	// Its dates were entered again: the one on the site stays, the entered one
	// is a new date under a key nothing was written with.
	if err := r.w.followCreated(context.Background(), site, r.ws, &moved); err != nil {
		t.Fatal(err)
	}
	if len(moved.Sessions) != 3 || moved.Sessions[0].Date != "2026-12-15" || moved.Sessions[2].Date != "2026-12-20" || moved.Sessions[2].SessionID != "" {
		t.Fatalf("dates = %+v", moved.Sessions)
	}
}

func TestFollowCreated_AnUnreadEventLeavesTheDraft(t *testing.T) {
	r, site, _ := halfCreated(t, false)
	d := NewDraft()
	d.Step, d.Saved.EventID = stSummary, site.event.Id.String()
	site.failSessions = true
	if err := r.w.followCreated(context.Background(), site, r.ws, d); err == nil || d.Mode != ModeCreate || d.Step != stSummary {
		t.Fatalf("err %v, mode %s, step %s", err, d.Mode, d.Step)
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
	x.d.Event.Name = "Другое имя " + uuid.NewString()
	if !x.d.holdsWork() {
		t.Error("an edit with a change holds work")
	}
}
