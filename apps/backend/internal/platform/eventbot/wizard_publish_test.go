package eventbot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// Whether a date added to an event goes on sale at once (wizard_publish.go).

// addedTo is an edit of an event of the given status with a new date.
func addedTo(t *testing.T, status openapi.EventItemStatus) (*wizardRun, *createdSite) {
	t.Helper()
	r, f := loadRun(t)
	f.event.Status = status
	f.tiers[f.sessions[0].Id] = []openapi.TicketTierItem{{Id: uuid.New(), Name: "Вход", PriceAmount: 5000, Currency: "CZK", Capacity: i32p(250)}}
	d, _, err := r.w.LoadEventDraft(context.Background(), f, r.ws, f.event.Id)
	if err != nil {
		t.Fatal(err)
	}
	r.d = d
	addDateAt(r, "18.12.2026", "18:00")
	return r, &createdSite{fakeEdit: f}
}

func TestPublish_AnAddedDateFollowsTheEvent(t *testing.T) {
	const told = "увидят новые сеансы сразу"
	for _, c := range []struct {
		opened, now openapi.EventItemStatus
		stops, want bool
	}{
		{"published", "published", false, true},
		{"draft", "draft", false, false},
		{"published", "draft", false, false},
		{"draft", "published", true, true},
	} {
		r, site := addedTo(t, c.opened)
		if got := strings.Contains(r.w.previewBody("ru", "", r.d), told); got != (c.opened == "published") {
			t.Errorf("%s: the preview tells of the sale: %v", c.opened, got)
		}
		site.event.Status = c.now
		out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key)
		if c.stops {
			if out.Done || out.Unknown || len(site.posts) != 0 || !strings.Contains(out.Reason, "опубликовали") {
				t.Fatalf("%s to %s: save = %+v, posts %d", c.opened, c.now, out, len(site.posts))
			}
			if !strings.Contains(r.w.previewBody("ru", "", r.d), told) {
				t.Error("the preview after it does not tell of the sale")
			}
			out = r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key)
		}
		if !out.Done || len(site.posts) != 1 || site.posts[0].Publish != c.want {
			t.Errorf("%s to %s: save = %+v, posts %+v", c.opened, c.now, out, site.posts)
		}
	}
}

// "Not yet" of a new event does not outlive the event being published.
func TestPublish_TheSecondDateOfANewEvent(t *testing.T) {
	for _, now := range []openapi.EventItemStatus{"draft", "published"} {
		r, site := newEvent(t)
		r.d.Publish, site.event.Status = false, now
		out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key)
		if now == "draft" {
			if !out.Done || len(site.posts) != 2 || site.posts[0].Publish || site.posts[1].Publish {
				t.Errorf("a draft event: save = %+v, posts %+v", out, site.posts)
			}
			continue
		}
		if out.Done || out.FailedIdx != 1 || len(site.posts) != 1 || !strings.Contains(out.Reason, "опубликовали") {
			t.Fatalf("a published event: save = %+v, %d posts", out, len(site.posts))
		}
		if res := r.w.settle(context.Background(), site, r.ws, r.d, true); res.Open || r.d.Mode != ModeEdit || !r.d.Publish {
			t.Fatalf("settle = %+v, mode %s, publish %v", res, r.d.Mode, r.d.Publish)
		}
		if out = r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key); !out.Done || len(site.posts) != 2 || !site.posts[1].Publish {
			t.Errorf("after the question: save = %+v, posts %+v", out, site.posts)
		}
	}
	// "Now" stays while the event is still a draft.
	r, site := newEvent(t)
	site.event.Status = "draft"
	if out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key); !out.Done || len(site.posts) != 2 || !site.posts[1].Publish {
		t.Errorf("save = %+v, posts %+v", out, site.posts)
	}
}

// No date is written while the status is not known.
func TestPublish_AnUnreadStatusStopsTheDate(t *testing.T) {
	r, site := addedTo(t, "published")
	site.event.Id = uuid.New()
	if out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key); out.Done || out.Unknown || len(site.posts) != 0 || r.d.Saved.Pending != nil {
		t.Fatalf("save = %+v, %d posts", out, len(site.posts))
	}
}

type warningSite struct {
	*createdSite
	code string
}

func (s warningSite) ImportEventBundle(ctx context.Context, jwt string, org uuid.UUID, req bil24compat.ImportSessionRequest) (ImportResult, error) {
	res, err := s.createdSite.ImportEventBundle(ctx, jwt, org, req)
	raw, _ := json.Marshal(map[string]any{"warnings": []map[string]string{{"code": s.code, "message": "x"}}})
	_ = json.Unmarshal(raw, &res)
	return res, err
}

// A bundle without an answer goes out as it was, and what the server says
// about it reaches the person.
func TestPublish_AStoredBundleIsNotChanged(t *testing.T) {
	r, site := addedTo(t, "draft")
	site.failDay = map[string]error{"18.12.2026": &APIError{Status: 502}}
	if out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key); !out.Unknown || r.d.Saved.Pending == nil {
		t.Fatalf("save = %+v", out)
	}
	want, _ := json.Marshal(r.d.Saved.Pending.Bundle)
	site.failDay = nil
	res := r.w.settle(context.Background(), warningSite{site, "import.session_left_draft"}, r.ws, r.d, true)
	if !res.Found || len(res.Warned) != 1 || !strings.Contains(res.Warned[0], "остался черновиком") || !contains(r.d.Saved.Warnings, res.Warned[0]) {
		t.Fatalf("settle = %+v, warnings %q", res, r.d.Saved.Warnings)
	}
	if got, _ := json.Marshal(site.posts[0]); string(got) != string(want) || site.posts[0].Publish {
		t.Errorf("sent %s\nwant %s", got, want)
	}
}

// The event was created in part and goes on as an edit: what is on the site is
// changed by the rules of an edit, what is not is a date like any other.
func TestHalfCreated_FollowsTheRulesOfAnEdit(t *testing.T) {
	r, site := halfCreated(t)
	d := r.d
	first := site.sessions[0].Id
	tier := site.tiers[first][0].Id.String()
	r.press("e:name", stEvName)
	r.text("Концерт, новое имя", stEditMenu)
	r.press("e:tickets", stTDate)
	r.press("td:1", stTName)
	r.text("Вход у двери", stTPrice)
	r.text("70", stTChanges)
	r.press("no", stEditMenu)
	if out := r.w.Save(context.Background(), site, r.ws, d, d.Key); !out.Done {
		t.Fatalf("save = %+v", out)
	}
	if len(site.patches) != 1 || site.patches[0].Name == nil || *site.patches[0].Name != "Концерт, новое имя" {
		t.Errorf("patches = %+v", site.patches)
	}
	if len(site.posts) != 2 {
		t.Fatalf("%d posts", len(site.posts))
	}
	old, added := site.posts[0], site.posts[1]
	if ev := old.ActionEvent; ev.ArenaSessionID != first.String() || ev.Day != "" || ev.Time != "" || old.ExternalRef != "" || old.Publish {
		t.Errorf("the date on the site = %+v, key %q", ev, old.ExternalRef)
	}
	if c := old.CategoryList; len(c) != 1 || c[0].ArenaTierID != tier || c[0].CategoryPriceName != "Вход у двери" || c[0].Availability != 0 {
		t.Errorf("its categories = %+v", c)
	}
	if ev := added.ActionEvent; ev.ArenaSessionID != "" || ev.Day != "16.12.2026" || ev.Time != "20:00" || added.ExternalRef == "" || !added.Publish || added.CategoryList[0].ArenaTierID != "" {
		t.Errorf("the date to add = %+v, key %q, publish %v", ev, added.ExternalRef, added.Publish)
	}
}

// Its categories are set up in the web event center meanwhile: they stay, and
// the date that is missing is still saved.
func TestHalfCreated_TheWebsCategoriesStay(t *testing.T) {
	r, site := newEvent(t)
	site.lost, site.down = map[string]bool{"15.12.2026": true}, true
	if out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key); !out.Unknown {
		t.Fatalf("save = %+v", out)
	}
	site.lost, site.down, site.posts = nil, false, nil
	first := site.sessions[0].Id
	site.rules = map[uuid.UUID][]openapi.SmartPriceRule{first: {{Status: "active"}}}
	if res := r.w.settle(context.Background(), site, r.ws, r.d, true); res.Open || !res.Found {
		t.Fatalf("settle = %+v", res)
	}
	if !r.d.ticketsOf(0).WebOnly || r.d.Sessions[0].Dirty {
		t.Fatalf("date 1 = %+v", r.d.Sessions[0])
	}
	if out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key); !out.Done || len(site.posts) != 1 || site.posts[0].ActionEvent.Day != "16.12.2026" {
		t.Fatalf("save = %+v, posts %+v", out, site.posts)
	}
}

// The event is not on sale as the stored bundle says: nothing goes out until
// the person has read it, and then the same key goes with the new status.
func TestPublish_AStoredBundleWaitsForAnAnswer(t *testing.T) {
	for _, c := range []struct {
		opened, now openapi.EventItemStatus
		says        string
	}{{"published", "draft", "сняли с продажи"}, {"draft", "published", "опубликовали"}} {
		r, site := addedTo(t, c.opened)
		site.failDay = map[string]error{"18.12.2026": &APIError{Status: 502}}
		if out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key); !out.Unknown {
			t.Fatalf("save = %+v", out)
		}
		ref := r.d.Saved.Pending.Ref
		site.failDay, site.event.Status = nil, c.now
		out := r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key)
		if out.Done || out.Unknown || len(site.posts) != 0 || r.d.Saved.Pending == nil || !strings.Contains(out.Reason, c.says) {
			t.Fatalf("%s to %s: save = %+v, %d posts", c.opened, c.now, out, len(site.posts))
		}
		out = r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key)
		if !out.Done || len(site.posts) != 1 || site.posts[0].ExternalRef != ref || site.posts[0].Publish != (c.now == "published") {
			t.Errorf("%s to %s: save = %+v, posts %+v", c.opened, c.now, out, site.posts)
		}
	}
}

// The event of a stored bundle cannot be read, or is gone.
func TestPublish_AStoredBundleWithoutItsEvent(t *testing.T) {
	r, site := addedTo(t, "published")
	site.failDay = map[string]error{"18.12.2026": &APIError{Status: 502}}
	_ = r.w.Save(context.Background(), site, r.ws, r.d, r.d.Key)
	site.failDay = nil
	foreign := foreign404{createdSite: site, event: &APIError{Status: 404}}
	if res := r.w.settle(context.Background(), foreign, r.ws, r.d, true); !res.Open || r.d.Saved.Pending == nil || len(site.posts) != 0 {
		t.Fatalf("not read: settle = %+v", res)
	}
	foreign.event = &APIError{Status: 404, Code: "event.not_found"}
	if res := r.w.settle(context.Background(), foreign, r.ws, r.d, true); res.Open || res.Refused == "" || r.d.Saved.Pending != nil || len(site.posts) != 0 {
		t.Fatalf("gone: settle = %+v", res)
	}
}

// foreign404 answers reads of the event, or of its dates, with an error.
type foreign404 struct {
	*createdSite
	event, sessions error
}

func (s foreign404) GetEvent(ctx context.Context, jwt string, id uuid.UUID) (openapi.EventItem, error) {
	if s.event != nil {
		return openapi.EventItem{}, s.event
	}
	return s.createdSite.GetEvent(ctx, jwt, id)
}

func (s foreign404) ListSessions(ctx context.Context, jwt string, org, id uuid.UUID) ([]openapi.SessionItem, error) {
	if s.sessions != nil {
		return nil, s.sessions
	}
	return s.createdSite.ListSessions(ctx, jwt, org, id)
}

// Only the event's own "not found" means that it was deleted.
func TestFollowCreated_AnyOther404LeavesTheDraft(t *testing.T) {
	for name, s := range map[string]foreign404{
		"no code":      {event: &APIError{Status: 404}},
		"another code": {event: &APIError{Status: 404, Code: "route.not_found"}},
		"the dates":    {sessions: &APIError{Status: 404, Code: "event.not_found"}},
	} {
		r, site := halfCreated(t)
		s.createdSite = site
		d := oldDraft(r, site, true)
		d.adoptRow(r.ws.OrgID, "row")
		key, saved := d.Key, d.Saved.EventID
		if res := r.w.settle(context.Background(), s, r.ws, d, true); !res.Open || d.Key != key || d.Saved.EventID != saved {
			t.Errorf("%s: settle = %+v, saved %+v", name, res, d.Saved)
		}
		// The event of an old key is not known either.
		d = oldDraft(r, site, false)
		site.refs[rowRef(r, "1")] = site.sessions[0].Id.String()
		d.adoptRow(r.ws.OrgID, "row")
		refs := len(d.OldRefs)
		if res := r.w.settle(context.Background(), s, r.ws, d, true); !res.Open || (s.event != nil && len(d.OldRefs) != refs) {
			t.Errorf("%s: an old key: settle = %+v, keys %d", name, res, len(d.OldRefs))
		}
	}
}

type silentSite struct {
	*createdSite
	left *int
}

func (s silentSite) ImportEventBundle(ctx context.Context, jwt string, org uuid.UUID, req bil24compat.ImportSessionRequest) (ImportResult, error) {
	if *s.left > 0 {
		*s.left--
		return ImportResult{}, nil // a success that names nothing, and nothing was saved
	}
	return s.createdSite.ImportEventBundle(ctx, jwt, org, req)
}

func TestLostAnswer_ASuccessWithoutIDsIsNoAnswer(t *testing.T) {
	r, site := newEvent(t)
	left := 2
	io := silentSite{site, &left}
	for i := 0; i < 2; i++ { // the save, then the repeat of its bundle
		if out := r.w.Save(context.Background(), io, r.ws, r.d, r.d.Key); !out.Unknown || r.d.Saved.Pending == nil || r.d.savedDone(0) {
			t.Fatalf("save %d = %+v, %+v", i+1, out, r.d.Saved)
		}
	}
	if out := r.w.Save(context.Background(), io, r.ws, r.d, r.d.Key); !out.Done || len(site.sessions) != 2 {
		t.Fatalf("save = %+v, %d dates", out, len(site.sessions))
	}
}

// relaySite sends imports through the real client to a server of its own.
type relaySite struct {
	*createdSite
	client *ArenaClient
}

func (s relaySite) ImportEventBundle(ctx context.Context, jwt string, org uuid.UUID, req bil24compat.ImportSessionRequest) (ImportResult, error) {
	return s.client.ImportEventBundle(ctx, jwt, org, req)
}

// An answer without a code of the API is not a refusal, whatever its status:
// something on the way gave it.
func TestLostAnswer_AForeignRefusalIsNoAnswer(t *testing.T) {
	const refusal = `{"error":{"code":"import.invalid_venue","message":"no"}}`
	for _, c := range []struct {
		status  int
		body    string
		unknown bool
	}{
		{404, "<html>not found</html>", true},
		{413, "", true},
		{403, `{"message":"blocked"}`, true},
		{404, refusal, false},
		{422, refusal, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
			rw.WriteHeader(c.status)
			_, _ = rw.Write([]byte(c.body))
		}))
		r, site := newEvent(t)
		out := r.w.Save(context.Background(), relaySite{site, NewArenaClient(srv.URL, "token", srv.Client())}, r.ws, r.d, r.d.Key)
		srv.Close()
		if out.Unknown != c.unknown || (r.d.Saved.Pending != nil) != c.unknown {
			t.Errorf("%d %q: unknown %v, mark %v, want %v", c.status, c.body, out.Unknown, r.d.Saved.Pending != nil, c.unknown)
		}
	}
}
