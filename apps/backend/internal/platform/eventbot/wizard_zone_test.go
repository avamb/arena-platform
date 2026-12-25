package eventbot

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A date at a venue whose time zone the bot does not know.

// venueRefs answers one venue by its id, as the site does for an archived one.
type venueRefs struct {
	*sharedRefs
	one VenueRef
	err error
}

func (v *venueRefs) VenueByID(context.Context, string, string) (VenueRef, error) { return v.one, v.err }

// hiddenVenue is the edit run whose venue is in no list.
func hiddenVenue(t *testing.T) (*wizardRun, *fakeEdit, *venueRefs) {
	t.Helper()
	fake := newFakeRefs()
	v := fake.venues[0]
	v.ID = "00000000-0000-0000-0000-00000000a000"
	fake.venues = nil
	refs := &venueRefs{sharedRefs: &sharedRefs{fakeRefs: fake}, one: v}
	r := newWizardRun(t, fake)
	r.w.refs = refs
	f := newFakeEvent(r.ws.OrgID)
	tier := tierItem("Вход", 50000, 250, 0)
	f.tiers[f.sessions[0].Id] = append(f.tiers[f.sessions[0].Id], tier)
	return r, f, refs
}

func open(t *testing.T, r *wizardRun, f *fakeEdit) ([]string, error) {
	t.Helper()
	d, notes, err := r.w.LoadEventDraft(context.Background(), f, r.ws, f.event.Id)
	if err == nil {
		r.d = d
	}
	return notes, err
}

func TestZone_AVenueOutsideTheListsIsReadByItself(t *testing.T) {
	r, f, _ := hiddenVenue(t)
	if _, err := open(t, r, f); err != nil {
		t.Fatal(err)
	}
	if s := r.d.Sessions[0]; s.Time != "20:00" || s.Timezone != "Europe/Prague" || s.VenueName == "" {
		t.Fatalf("date = %+v", s)
	}
}

func TestZone_AFailedReadIsAnError(t *testing.T) {
	r, f, refs := hiddenVenue(t)
	refs.sharedRefs.err = errors.New("no list")
	if _, err := open(t, r, f); err == nil {
		t.Error("the shared list failed and the event was opened")
	}
	refs.sharedRefs.err, refs.err = nil, errors.New("no venue")
	if _, err := open(t, r, f); err == nil {
		t.Error("the venue was not read and the event was opened")
	}
	// The same right before a save.
	refs.err = nil
	if _, err := open(t, r, f); err != nil {
		t.Fatal(err)
	}
	r.press("e:tickets", stTName)
	r.text("Вход", stTPrice)
	r.text("600", stTChanges)
	r.press("no", stEditMenu)
	f.sessions[0].VenueId = uuid.New()
	refs.sharedRefs.err = errors.New("no list")
	if _, err := r.w.refreshDates(context.Background(), f, r.ws, r.d, freshPlan); err == nil {
		t.Error("the save goes on without the zone of the new venue")
	}
}

func TestZone_Unknown(t *testing.T) {
	for name, setUp := range map[string]func(*venueRefs){
		"nobody may read the venue": func(v *venueRefs) { v.err = &APIError{Status: 404, Code: "venue.not_found"} },
		"an answer without a zone":  func(v *venueRefs) { v.one.Timezone = "" },
	} {
		t.Run(name, func(t *testing.T) {
			r, f, refs := hiddenVenue(t)
			setUp(refs)
			notes, err := open(t, r, f)
			if err != nil {
				t.Fatal(err)
			}
			d := r.d
			if text := render(t, r).Text; !strings.Contains(text, "часовой пояс площадки неизвестен") || len(notes) != 1 {
				t.Fatalf("card:\n%s\nnotes %q", text, notes)
			}
			for _, button := range []string{"e:tickets", "e:currency"} {
				if note := r.press(button, stEditMenu); !strings.Contains(note, "часовой пояс") {
					t.Errorf("%s: %q", button, note)
				}
			}
			// A new date cannot take that venue over.
			r.press("e:date", stSDate)
			r.text("20.12.2026", stSTime)
			r.press("default", stSSame)
			if note := r.press("same", stSSame); !strings.Contains(note, "Выберите площадку из списка") {
				t.Errorf("the same venue: %q", note)
			}
			r.press("e:home", stEditMenu)
			// The event itself is edited as ever.
			r.press("e:name", stEvName)
			r.text("Новое имя", stEditMenu)
			io := &fakeSave{}
			if out := r.w.Save(context.Background(), io, r.ws, d, "d"); !out.Done || len(io.patches) != 1 || len(io.posts) != 0 {
				t.Errorf("save = %+v, patches %d, posts %d", out, len(io.patches), len(io.posts))
			}
		})
	}
}

// A date read once without its zone and now with it has not moved.
func TestZone_FoundLaterIsNotAMove(t *testing.T) {
	x := loadTwoDates(t)
	r, d := x.r, x.d
	r.press("e:tickets", stTDate)
	r.press("td:2", stTCatName)
	enterParallel(r, "Взрослый", "60", "20")
	s := &d.Sessions[1]
	s.VenueID, s.VenueName, s.Timezone = "", "", ""
	s.Time = x.s2.StartAt.UTC().Format("15:04") // allow:timeformat: wall-clock time of the draft
	if found := refresh(t, x, freshPlan); len(found.news) != 0 {
		t.Fatalf("news = %q", found.news)
	}
	if d.Sessions[1].Time != "20:00" {
		t.Fatalf("time = %s", d.Sessions[1].Time)
	}
	// A real move is still told.
	x.f.sessions[1].StartAt = x.f.sessions[1].StartAt.Add(24 * time.Hour)
	if found := refresh(t, x, freshPlan); len(found.news) != 1 {
		t.Fatalf("news = %q", found.news)
	}
}

func TestZone_NoDatesOfPricesWithoutIt(t *testing.T) {
	r, f := loadRun(t)
	f.tiers[f.sessions[0].Id] = append(f.tiers[f.sessions[0].Id], tierItem("Вход", 50000, 250, 0))
	if _, err := open(t, r, f); err != nil {
		t.Fatal(err)
	}
	toCopyQuestion(r)
	r.d.Sessions[1].Timezone = ""
	r.press("st:own", stTName)
	r.text("Вход", stTPrice)
	r.text("600", stTChanges)
	if note := r.press("yes", stTChanges); !strings.Contains(note, "Часовой пояс площадки неизвестен") {
		t.Errorf("note = %q", note)
	}
	r.press("no", stSConfirm)
}
