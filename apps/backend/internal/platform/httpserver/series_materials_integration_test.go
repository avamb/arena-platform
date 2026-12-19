//go:build integration

package httpserver

// series_materials_integration_test.go — migration 0255: the photos
// (.../series/{series_id}/photos) and the video links (.../videos) of a tour,
// and their public side in the tour feed. Every request goes through the REAL
// router, so the permission gate, the organization binding, the tour check and
// the handlers run together. Modeled on event_materials_integration_test.go.
//
//	DATABASE_URL=... go test -tags integration -p 1 ./apps/backend/internal/platform/httpserver/ -run TestSeriesMaterials

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
)

// series creates a tour of orgID directly (the tour routes are not under test).
func (f *evMatFixture) series(t *testing.T, orgID uuid.UUID) uuid.UUID {
	t.Helper()
	s, err := f.q.CreateEventSeries(context.Background(), orgID, gen.EventSeriesParams{
		Slug: "tour-" + uuid.NewString()[:8], Name: "SerMat Tour " + uuid.NewString()[:6], HideChildrenInLists: true,
	})
	if err != nil {
		t.Fatalf("CreateEventSeries: %v", err)
	}
	return s.ID
}

func seriesBase(orgID, seriesID uuid.UUID) string {
	return "/v1/organizations/" + orgID.String() + "/series/" + seriesID.String()
}

func TestSeriesMaterials_PhotosCRUDLimitsAndOrder(t *testing.T) {
	f := newEvMatFixture(t)
	orgA := f.org(t, "A")
	keyA := f.key(t, orgA, "event.read", "event.update")
	sA := f.series(t, orgA)
	ph := seriesBase(orgA, sA) + "/photos"

	var photo []uuid.UUID
	for i := 0; i < 32; i++ {
		photo = append(photo, f.media(t, &orgA, "event_series", false))
	}
	add := func(m uuid.UUID, caption string) (int, map[string]any) {
		return f.do(t, http.MethodPost, ph, keyA, fmt.Sprintf(`{"media_id":%q,"caption":%q}`, m, caption))
	}

	st, body := f.do(t, http.MethodGet, ph, keyA, "")
	if st != http.StatusOK || len(ids(t, body)) != 0 || body["max_items"] != float64(30) {
		t.Fatalf("empty list: %d %v", st, body)
	}

	st, body = add(photo[0], "  Opening night  ")
	wantStatus(t, "add first", st, body, http.StatusCreated, "")
	if body["position"] != float64(0) || body["caption"] != "Opening night" || body["media_id"] != photo[0].String() || body["series_id"] != sA.String() {
		t.Fatalf("first item wrong: %v", body)
	}
	if u, _ := body["url"].(string); !strings.Contains(u, photo[0].String()) {
		t.Fatalf("photo url %q does not name the media object", u)
	}
	st, body = add(photo[0], "")
	wantStatus(t, "duplicate", st, body, http.StatusConflict, "series.gallery_duplicate")

	for i := 1; i < 30; i++ {
		if st, body = add(photo[i], ""); st != http.StatusCreated {
			t.Fatalf("add %d: %d %v", i, st, body)
		}
	}
	st, body = add(photo[30], "")
	wantStatus(t, "31st photo", st, body, http.StatusConflict, "series.gallery_full")
	if n := f.count(t, `SELECT count(*) FROM event_series_photos WHERE series_id=$1`, sA); n != 30 {
		t.Fatalf("rows after refused 31st = %d, want 30", n)
	}

	for _, c := range []struct {
		body, code string
		status     int
	}{
		{`{"media_id":"nope"}`, "series.invalid_media_id", 400},
		{`{"media_id":"` + photo[31].String() + `","caption":"` + strings.Repeat("я", 201) + `"}`, "series.invalid_caption", 400},
	} {
		if st, body := f.do(t, http.MethodPost, ph, keyA, c.body); st != c.status || prom0113Code(body) != c.code {
			t.Errorf("POST %.50s: %d %q, want %d %s", c.body, st, prom0113Code(body), c.status, c.code)
		}
	}

	// Caption: set, clear.
	_, body = f.do(t, http.MethodGet, ph, keyA, "")
	order := ids(t, body)
	item0 := ph + "/" + order[0]
	if st, body = f.do(t, http.MethodPatch, item0, keyA, `{"caption":" New "}`); st != http.StatusOK || body["caption"] != "New" {
		t.Fatalf("patch caption: %d %v", st, body)
	}
	if st, body = f.do(t, http.MethodPatch, item0, keyA, `{"caption":null}`); st != http.StatusOK || body["caption"] != nil {
		t.Fatalf("clear caption: %d %v", st, body)
	}
	if st, body := f.do(t, http.MethodPatch, ph+"/"+uuid.NewString(), keyA, `{"caption":"x"}`); st != http.StatusNotFound || prom0113Code(body) != "series.photo_not_found" {
		t.Errorf("unknown item: %d %q", st, prom0113Code(body))
	}

	// Reorder: full reversal in ONE statement.
	rev := make([]string, len(order))
	for i, id := range order {
		rev[len(order)-1-i] = id
	}
	st, body = f.do(t, http.MethodPut, ph+"/order", keyA, `{"item_ids":["`+strings.Join(rev, `","`)+`"]}`)
	if st != http.StatusOK || strings.Join(ids(t, body), ",") != strings.Join(rev, ",") {
		t.Fatalf("reorder: %d %v", st, body)
	}
	pos := positions(t, body)
	for i, p := range pos {
		if p != i {
			t.Fatalf("positions after reorder = %v", pos)
		}
	}
	st, body = f.do(t, http.MethodPut, ph+"/order", keyA, `{"item_ids":["`+strings.Join(rev[1:], `","`)+`"]}`)
	wantStatus(t, "missing one", st, body, http.StatusConflict, "series.photos_order_mismatch")
	st, body = f.do(t, http.MethodPut, ph+"/order", keyA, `{"item_ids":["`+rev[0]+`","`+rev[0]+`"]}`)
	wantStatus(t, "repeated", st, body, http.StatusBadRequest, "series.invalid_order")

	// Delete from the middle: the gap closes and the next insert goes last.
	if st, body = f.do(t, http.MethodDelete, ph+"/"+rev[2], keyA, ""); st != http.StatusNoContent {
		t.Fatalf("delete: %d %v", st, body)
	}
	_, body = f.do(t, http.MethodGet, ph, keyA, "")
	want := append([]string{rev[0], rev[1]}, rev[3:]...)
	if strings.Join(ids(t, body), ",") != strings.Join(want, ",") {
		t.Fatalf("after delete: ids %v", ids(t, body))
	}
	for i, p := range positions(t, body) {
		if p != i {
			t.Fatalf("positions after delete = %v", positions(t, body))
		}
	}
	if st, body = f.do(t, http.MethodDelete, ph+"/"+rev[2], keyA, ""); st != http.StatusNotFound || prom0113Code(body) != "series.photo_not_found" {
		t.Fatalf("delete twice: %d %v", st, body)
	}
	if st, body = add(photo[30], "last"); st != http.StatusCreated || body["position"] != float64(29) {
		t.Fatalf("add after delete: %d %v", st, body)
	}

	for action, min := range map[string]int{"v1.series_photo.add": 31, "v1.series_photo.update": 2, "v1.series_photo.reorder": 1, "v1.series_photo.remove": 1} {
		if n := f.count(t, `SELECT count(*) FROM audit_events WHERE action=$1 AND metadata->>'series_id'=$2`, action, sA.String()); n < min {
			t.Errorf("audit %s rows = %d, want >= %d", action, n, min)
		}
	}
}

func TestSeriesMaterials_PhotoMediaMustBeThisOrganizationsTourPicture(t *testing.T) {
	f := newEvMatFixture(t)
	orgA, orgB := f.org(t, "A"), f.org(t, "B")
	keyA := f.key(t, orgA, "event.read", "event.update")
	sA := f.series(t, orgA)
	ph := seriesBase(orgA, sA) + "/photos"

	cases := map[string]uuid.UUID{
		"foreign organization": f.media(t, &orgB, "event_series", false),
		"wrong owner type":     f.media(t, &orgA, "event_gallery", false),
		"deleted":              f.media(t, &orgA, "event_series", true),
		"no organization":      f.media(t, nil, "event_series", false),
		"unknown":              uuid.New(),
	}
	for name, id := range cases {
		st, body := f.do(t, http.MethodPost, ph, keyA, fmt.Sprintf(`{"media_id":%q}`, id))
		if st != http.StatusUnprocessableEntity || prom0113Code(body) != "series.invalid_media" {
			t.Errorf("%s: %d %q, want 422 series.invalid_media", name, st, prom0113Code(body))
		}
	}
	if n := f.count(t, `SELECT count(*) FROM event_series_photos WHERE series_id=$1`, sA); n != 0 {
		t.Fatalf("refused photos left %d rows", n)
	}
}

func TestSeriesMaterials_ConcurrentAddsYieldExactlyTheCap(t *testing.T) {
	f := newEvMatFixture(t)
	orgA := f.org(t, "A")
	keyA := f.key(t, orgA, "event.read", "event.update")
	sA := f.series(t, orgA)
	base := seriesBase(orgA, sA)

	race := func(t *testing.T, n, limit int, path, fullCode string, body func(i int) string) {
		var wg sync.WaitGroup
		var mu sync.Mutex
		created, full := 0, 0
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				st, b := f.do(t, http.MethodPost, path, keyA, body(i))
				mu.Lock()
				defer mu.Unlock()
				switch {
				case st == http.StatusCreated:
					created++
				case st == http.StatusConflict && prom0113Code(b) == fullCode:
					full++
				default:
					t.Errorf("race add: %d %v", st, b)
				}
			}(i)
		}
		wg.Wait()
		if created != limit || full != n-limit {
			t.Fatalf("%s: created %d, full %d, want %d and %d", path, created, full, limit, n-limit)
		}
		_, b := f.do(t, http.MethodGet, path, keyA, "")
		for i, p := range positions(t, b) {
			if p != i {
				t.Fatalf("%s: positions after the race = %v", path, positions(t, b))
			}
		}
	}

	var media []uuid.UUID
	for i := 0; i < 40; i++ {
		media = append(media, f.media(t, &orgA, "event_series", false))
	}
	race(t, 40, 30, base+"/photos", "series.gallery_full", func(i int) string {
		return fmt.Sprintf(`{"media_id":%q}`, media[i])
	})
	race(t, 16, 10, base+"/videos", "series.videos_full", func(i int) string {
		return fmt.Sprintf(`{"url":"https://example.com/v/%d"}`, i)
	})
}

func TestSeriesMaterials_VideosParseLimitAndOrder(t *testing.T) {
	f := newEvMatFixture(t)
	orgA := f.org(t, "A")
	keyA := f.key(t, orgA, "event.read", "event.update")
	sA := f.series(t, orgA)
	vid := seriesBase(orgA, sA) + "/videos"
	post := func(url string) (int, map[string]any) {
		return f.do(t, http.MethodPost, vid, keyA, fmt.Sprintf(`{"url":%q}`, url))
	}

	st, body := post("https://www.youtube.com/watch?v=dQw4w9WgXcQ")
	if st != http.StatusCreated || body["provider"] != "youtube" || body["video_id"] != "dQw4w9WgXcQ" || body["position"] != float64(0) || body["series_id"] != sA.String() {
		t.Fatalf("youtube: %d %v", st, body)
	}
	if st, body = post("https://cdn.example.com/clip.mp4"); st != http.StatusCreated || body["provider"] != "https" || body["video_id"] != nil {
		t.Fatalf("mp4 link: %d %v", st, body)
	}
	for i := 2; i < 10; i++ {
		if st, body = post(fmt.Sprintf("https://example.com/promo/%d", i)); st != http.StatusCreated {
			t.Fatalf("add %d: %d %v", i, st, body)
		}
	}
	st, body = post("https://youtu.be/aaaaaaaaaaa")
	wantStatus(t, "11th video", st, body, http.StatusConflict, "series.videos_full")
	if n := f.count(t, `SELECT count(*) FROM event_series_videos WHERE series_id=$1`, sA); n != 10 {
		t.Fatalf("rows = %d, want 10", n)
	}

	_, list := f.do(t, http.MethodGet, vid, keyA, "")
	order := ids(t, list)
	if st, body = f.do(t, http.MethodDelete, vid+"/"+order[3], keyA, ""); st != http.StatusNoContent {
		t.Fatalf("delete: %d %v", st, body)
	}
	for _, bad := range []string{"http://youtu.be/dQw4w9WgXcQ", "javascript:alert(1)", "", "https://u:p@example.com/"} {
		st, body := post(bad)
		if st != http.StatusBadRequest || prom0113Code(body) != "series.invalid_video_url" {
			t.Errorf("%.40q: %d %q, want 400 series.invalid_video_url", bad, st, prom0113Code(body))
		}
	}

	_, list = f.do(t, http.MethodGet, vid, keyA, "")
	order = ids(t, list)
	rev := make([]string, len(order))
	for i, id := range order {
		rev[len(order)-1-i] = id
	}
	st, body = f.do(t, http.MethodPut, vid+"/order", keyA, `{"video_ids":["`+strings.Join(rev, `","`)+`"]}`)
	if st != http.StatusOK || strings.Join(ids(t, body), ",") != strings.Join(rev, ",") {
		t.Fatalf("reorder: %d %v", st, body)
	}
	st, body = f.do(t, http.MethodPut, vid+"/order", keyA, `{"video_ids":["`+rev[0]+`"]}`)
	wantStatus(t, "short list", st, body, http.StatusConflict, "series.videos_order_mismatch")

	if st, _ = f.do(t, http.MethodDelete, vid+"/"+rev[0], keyA, ""); st != http.StatusNoContent {
		t.Fatalf("delete first: %d", st)
	}
	if st, body = post("https://youtu.be/bbbbbbbbbbb"); st != http.StatusCreated || body["position"] != float64(8) {
		t.Fatalf("add after delete: %d %v", st, body)
	}
	if st, body = f.do(t, http.MethodDelete, vid+"/"+uuid.NewString(), keyA, ""); st != http.StatusNotFound || prom0113Code(body) != "series.video_not_found" {
		t.Fatalf("unknown video: %d %v", st, body)
	}
	for action, min := range map[string]int{"v1.series_video.add": 11, "v1.series_video.remove": 2, "v1.series_video.reorder": 1} {
		if n := f.count(t, `SELECT count(*) FROM audit_events WHERE action=$1 AND metadata->>'series_id'=$2`, action, sA.String()); n < min {
			t.Errorf("audit %s rows = %d, want >= %d", action, n, min)
		}
	}
}

func TestSeriesMaterials_AuditRecordsTheClientChannel(t *testing.T) {
	f := newEvMatFixture(t)
	orgA := f.org(t, "A")
	keyA := f.key(t, orgA, "event.read", "event.update")
	sA := f.series(t, orgA)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, f.ts.URL+seriesBase(orgA, sA)+"/videos",
		strings.NewReader(`{"url":"https://example.com/promo"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+keyA)
	req.Header.Set("X-Client-Channel", "event_center_web")
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("add with channel: %d", resp.StatusCode)
	}
	if n := f.count(t, `SELECT count(*) FROM audit_events WHERE action='v1.series_video.add' AND metadata->>'series_id'=$1 AND metadata->>'via'='event_center_web'`, sA.String()); n != 1 {
		t.Fatalf("audit rows with via=event_center_web = %d, want 1", n)
	}
}

func TestSeriesMaterials_GatesAndOrganizationBoundary(t *testing.T) {
	f := newEvMatFixture(t)
	orgA, orgB := f.org(t, "A"), f.org(t, "B")
	keyA := f.key(t, orgA, "event.read", "event.update")
	keyReadOnly := f.key(t, orgA, "event.read")
	keyNoEvent := f.key(t, orgA, "promoter.read")
	keyB := f.key(t, orgB, "event.read", "event.update")
	sA, sB := f.series(t, orgA), f.series(t, orgB)
	mediaA := f.media(t, &orgA, "event_series", false)
	mediaB := f.media(t, &orgB, "event_series", false)

	baseA := seriesBase(orgA, sA)
	st, body := f.do(t, http.MethodPost, baseA+"/photos", keyA, fmt.Sprintf(`{"media_id":%q}`, mediaA))
	if st != http.StatusCreated {
		t.Fatalf("seed photo: %d %v", st, body)
	}
	photoA := body["id"].(string)
	st, body = f.do(t, http.MethodPost, baseA+"/videos", keyA, `{"url":"https://example.com/v"}`)
	if st != http.StatusCreated {
		t.Fatalf("seed video: %d %v", st, body)
	}
	videoA := body["id"].(string)

	for _, p := range []string{"/photos", "/videos"} {
		if st, _ := f.do(t, http.MethodGet, baseA+p, keyReadOnly, ""); st != http.StatusOK {
			t.Errorf("read-only GET %s: %d", p, st)
		}
		if st, _ := f.do(t, http.MethodGet, baseA+p, keyNoEvent, ""); st != http.StatusForbidden {
			t.Errorf("key without event.read GET %s: %d, want 403", p, st)
		}
	}
	writes := []struct{ method, path, body string }{
		{http.MethodPost, "/photos", fmt.Sprintf(`{"media_id":%q}`, mediaA)},
		{http.MethodPut, "/photos/order", `{"item_ids":["` + photoA + `"]}`},
		{http.MethodPatch, "/photos/" + photoA, `{"caption":"x"}`},
		{http.MethodDelete, "/photos/" + photoA, ""},
		{http.MethodPost, "/videos", `{"url":"https://example.com/w"}`},
		{http.MethodPut, "/videos/order", `{"video_ids":["` + videoA + `"]}`},
		{http.MethodDelete, "/videos/" + videoA, ""},
	}
	for _, w := range writes {
		if st, _ := f.do(t, w.method, baseA+w.path, keyReadOnly, w.body); st != http.StatusForbidden {
			t.Errorf("read-only key %s %s: %d, want 403", w.method, w.path, st)
		}
	}

	// An agent (a membership role without event.update) is refused too.
	ctx := context.Background()
	u, err := f.q.InsertUser(ctx, "sermat-agent-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatalf("InsertUser: %v", err)
	}
	if _, err := f.q.InsertMembership(ctx, u.ID, orgA, "agent"); err != nil {
		t.Fatalf("InsertMembership: %v", err)
	}
	agent, _, err := auth.IssueJWT(f.secret, u.ID, nil, nil, "arena-api", "arena-api", time.Hour)
	if err != nil {
		t.Fatalf("IssueJWT: %v", err)
	}
	for _, w := range writes {
		if st, _ := f.do(t, w.method, baseA+w.path, agent, w.body); st != http.StatusForbidden {
			t.Errorf("agent %s %s: %d, want 403", w.method, w.path, st)
		}
	}

	// Organization B's key, through ITS OWN organization path, names A's tour:
	// every route answers 404 series.not_found and A's rows do not move.
	baseB := seriesBase(orgB, sA)
	foreign := []struct{ method, path, body string }{
		{http.MethodGet, "/photos", ""},
		{http.MethodGet, "/videos", ""},
		{http.MethodPost, "/photos", fmt.Sprintf(`{"media_id":%q}`, mediaB)},
		{http.MethodPut, "/photos/order", `{"item_ids":["` + photoA + `"]}`},
		{http.MethodPatch, "/photos/" + photoA, `{"caption":"hijack"}`},
		{http.MethodDelete, "/photos/" + photoA, ""},
		{http.MethodPost, "/videos", `{"url":"https://example.com/hijack"}`},
		{http.MethodPut, "/videos/order", `{"video_ids":["` + videoA + `"]}`},
		{http.MethodDelete, "/videos/" + videoA, ""},
	}
	for _, c := range foreign {
		st, body := f.do(t, c.method, baseB+c.path, keyB, c.body)
		if st != http.StatusNotFound || prom0113Code(body) != "series.not_found" {
			t.Errorf("foreign tour %s %s: %d %q, want 404 series.not_found", c.method, c.path, st, prom0113Code(body))
		}
	}
	if st, _ := f.do(t, http.MethodGet, baseA+"/photos", keyB, ""); st != http.StatusForbidden {
		t.Errorf("org B key on org A path: %d, want 403", st)
	}
	if st, _ := f.do(t, http.MethodGet, seriesBase(orgA, sB)+"/photos", keyA, ""); st != http.StatusNotFound {
		t.Errorf("A's key on B's tour: %d", st)
	}
	if n := f.count(t, `SELECT count(*) FROM event_series_photos WHERE series_id=$1 AND caption IS NULL`, sA); n != 1 {
		t.Errorf("A's photo changed by the foreign calls")
	}
	if n := f.count(t, `SELECT count(*) FROM event_series_videos WHERE series_id=$1`, sA); n != 1 {
		t.Errorf("A's videos changed by the foreign calls: %d", n)
	}
	if n := f.count(t, `SELECT count(*) FROM event_series_photos WHERE series_id=$1`, sB); n != 0 {
		t.Errorf("a photo landed on B's tour")
	}

	// A child id of a sibling tour of the same organization is not reachable.
	sA2 := f.series(t, orgA)
	if st, body := f.do(t, http.MethodDelete, seriesBase(orgA, sA2)+"/photos/"+photoA, keyA, ""); st != http.StatusNotFound || prom0113Code(body) != "series.photo_not_found" {
		t.Errorf("photo through a sibling tour: %d %q", st, prom0113Code(body))
	}
	if st, body := f.do(t, http.MethodDelete, seriesBase(orgA, sA2)+"/videos/"+videoA, keyA, ""); st != http.StatusNotFound || prom0113Code(body) != "series.video_not_found" {
		t.Errorf("video through a sibling tour: %d %q", st, prom0113Code(body))
	}

	// Unknown tour: 404. Archived tour: reads work, writes are 409.
	if st, body := f.do(t, http.MethodGet, seriesBase(orgA, uuid.New())+"/videos", keyA, ""); st != http.StatusNotFound || prom0113Code(body) != "series.not_found" {
		t.Errorf("unknown tour: %d %q", st, prom0113Code(body))
	}
	if _, err := f.q.ArchiveEventSeries(ctx, sA2, orgA); err != nil {
		t.Fatalf("ArchiveEventSeries: %v", err)
	}
	if st, _ := f.do(t, http.MethodGet, seriesBase(orgA, sA2)+"/photos", keyA, ""); st != http.StatusOK {
		t.Errorf("archived tour GET: %d, want 200", st)
	}
	if st, body := f.do(t, http.MethodPost, seriesBase(orgA, sA2)+"/videos", keyA, `{"url":"https://example.com/x"}`); st != http.StatusConflict || prom0113Code(body) != "series.archived" {
		t.Errorf("archived tour POST: %d %q, want 409 series.archived", st, prom0113Code(body))
	}

	if st, _ := f.do(t, http.MethodDelete, baseA+"/photos/not-a-uuid", keyA, ""); st != http.StatusBadRequest {
		t.Errorf("bad item id: %d", st)
	}
}

// TestSeriesMaterials_PublicFeedGalleryVideosAndHero proves the tour feed
// shows the photos and videos in order, maps the video kinds and takes the
// first photo as hero_url when the tour has no wide photo of its own.
func TestSeriesMaterials_PublicFeedGalleryVideosAndHero(t *testing.T) {
	f := newEvMatFixture(t)
	ctx := context.Background()
	orgA := f.org(t, "A")
	keyA := f.key(t, orgA, "event.read", "event.update")
	sA := f.series(t, orgA)
	sEmpty := f.series(t, orgA)

	ch, err := f.q.InsertSalesChannel(ctx, orgA, "SerMat channel "+uuid.NewString()[:6], "merchant_of_record", "stripe", nil, "5.00", nil, json.RawMessage(`{"hosted_page":{"enabled":true}}`))
	if err != nil {
		t.Fatalf("InsertSalesChannel: %v", err)
	}
	ft, err := f.q.InsertFeedToken(ctx, "sermat-token-"+uuid.NewString(), ch.ID, "series materials test")
	if err != nil {
		t.Fatalf("InsertFeedToken: %v", err)
	}
	for _, sid := range []uuid.UUID{sA, sEmpty} {
		ev, err := f.q.InsertEvent(ctx, orgA, "SerMat published "+uuid.NewString()[:6], nil, "published", "public", nil, "text")
		if err != nil {
			t.Fatalf("InsertEvent: %v", err)
		}
		s := sid
		if _, err := f.q.SetEventSeries(ctx, ev.ID, orgA, &s); err != nil {
			t.Fatalf("SetEventSeries: %v", err)
		}
		if _, err := f.q.PublishEvent(ctx, ev.ID, ft.ID, nil); err != nil {
			t.Fatalf("PublishEvent: %v", err)
		}
	}

	base := seriesBase(orgA, sA)
	m1, m2 := f.media(t, &orgA, "event_series", false), f.media(t, &orgA, "event_series", false)
	for _, m := range []uuid.UUID{m1, m2} {
		if st, body := f.do(t, http.MethodPost, base+"/photos", keyA, fmt.Sprintf(`{"media_id":%q}`, m)); st != http.StatusCreated {
			t.Fatalf("add photo: %d %v", st, body)
		}
	}
	// Swap the two photos so the feed must follow position, not insertion.
	_, list := f.do(t, http.MethodGet, base+"/photos", keyA, "")
	order := ids(t, list)
	if st, body := f.do(t, http.MethodPut, base+"/photos/order", keyA, `{"item_ids":["`+order[1]+`","`+order[0]+`"]}`); st != http.StatusOK {
		t.Fatalf("reorder: %d %v", st, body)
	}
	for _, u := range []string{
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		"https://vimeo.com/76979871",
		"https://rutube.ru/video/0123456789abcdef0123456789abcdef/",
		"https://cdn.example.com/clip.MP4",
		"https://example.com/promo",
	} {
		if st, body := f.do(t, http.MethodPost, base+"/videos", keyA, fmt.Sprintf(`{"url":%q}`, u)); st != http.StatusCreated {
			t.Fatalf("add video %s: %d %v", u, st, body)
		}
	}

	type feedVideo struct {
		URL      string  `json:"url"`
		EmbedURL *string `json:"embed_url"`
		Kind     string  `json:"kind"`
	}
	type feedTour struct {
		ID      string      `json:"id"`
		HeroURL *string     `json:"hero_url"`
		Gallery []string    `json:"gallery"`
		Videos  []feedVideo `json:"videos"`
	}
	get := func(path string, out any) {
		t.Helper()
		resp := integDoRequest(t, f.client, http.MethodGet, f.ts.URL+path, "", "")
		raw := integReadBody(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, resp.StatusCode, raw)
		}
		if err := json.Unmarshal([]byte(raw), out); err != nil {
			t.Fatalf("decode %s: %v (%s)", path, err, raw)
		}
		if !strings.Contains(raw, `"gallery":[`) || !strings.Contains(raw, `"videos":[`) {
			t.Fatalf("gallery/videos must be arrays, never null: %s", raw)
		}
	}

	var one feedTour
	get("/v1/public/feeds/"+ft.Token+"/series/"+sA.String(), &one)
	if len(one.Gallery) != 2 || !strings.Contains(one.Gallery[0], m2.String()) || !strings.Contains(one.Gallery[1], m1.String()) {
		t.Fatalf("gallery = %v, want m2 then m1", one.Gallery)
	}
	if one.HeroURL == nil || *one.HeroURL != one.Gallery[0] {
		t.Fatalf("hero_url = %v, want the first photo %s", one.HeroURL, one.Gallery[0])
	}
	wantKinds := []string{"youtube", "vimeo", "rutube", "mp4", "link"}
	if len(one.Videos) != len(wantKinds) {
		t.Fatalf("videos = %+v", one.Videos)
	}
	for i, k := range wantKinds {
		v := one.Videos[i]
		if v.Kind != k {
			t.Errorf("video %d kind = %q, want %q", i, v.Kind, k)
		}
		switch k {
		case "link":
			if v.EmbedURL != nil {
				t.Errorf("link has embed_url %q", *v.EmbedURL)
			}
		case "mp4":
			if v.EmbedURL == nil || *v.EmbedURL != v.URL {
				t.Errorf("mp4 embed_url = %v, want the url", v.EmbedURL)
			}
		default:
			if v.EmbedURL == nil || !strings.HasPrefix(*v.EmbedURL, "https://") || *v.EmbedURL == v.URL {
				t.Errorf("%s embed_url = %v", k, v.EmbedURL)
			}
		}
	}
	if one.Videos[0].EmbedURL == nil || *one.Videos[0].EmbedURL != "https://www.youtube-nocookie.com/embed/dQw4w9WgXcQ" {
		t.Errorf("youtube embed = %v", one.Videos[0].EmbedURL)
	}

	// The list route shows both tours; the empty one has [] and no hero.
	var list2 struct {
		Items []feedTour `json:"items"`
	}
	get("/v1/public/feeds/"+ft.Token+"/series", &list2)
	if len(list2.Items) != 2 {
		t.Fatalf("feed list has %d tours, want 2", len(list2.Items))
	}
	for _, it := range list2.Items {
		switch it.ID {
		case sEmpty.String():
			if len(it.Gallery) != 0 || len(it.Videos) != 0 || it.HeroURL != nil {
				t.Errorf("empty tour: %+v", it)
			}
		case sA.String():
			if len(it.Gallery) != 2 || len(it.Videos) != 5 {
				t.Errorf("tour in list: %+v", it)
			}
		}
	}

	// An explicit wide photo wins over the first photo; a deleted media object
	// drops out of the gallery.
	hero := f.media(t, &orgA, "event_series", false)
	if _, err := f.pool.Exec(ctx, `UPDATE event_series SET hero_media_id=$1 WHERE id=$2`, hero, sA); err != nil {
		t.Fatalf("set hero: %v", err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE media_objects SET deleted_at=now() WHERE id=$1`, m2); err != nil {
		t.Fatalf("delete media: %v", err)
	}
	get("/v1/public/feeds/"+ft.Token+"/series/"+sA.String(), &one)
	if one.HeroURL == nil || !strings.Contains(*one.HeroURL, hero.String()) {
		t.Errorf("explicit hero_url = %v, want %s", one.HeroURL, hero)
	}
	if len(one.Gallery) != 1 || !strings.Contains(one.Gallery[0], m1.String()) {
		t.Errorf("gallery after deleting a media object = %v", one.Gallery)
	}
}
