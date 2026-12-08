package httpserver

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	httpadapter "github.com/abhteam/arena_new/apps/backend/internal/adapters/http"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hmedia"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hvenueplan"
)

// POST /v1/media gets its own body limit (MEDIA_UPLOAD_MAX_BYTES); every
// other route keeps the global 1 MiB, the plan upload routes keep theirs.
func TestUploadBodyLimit_MediaRoute(t *testing.T) {
	limit := uploadBodyLimit(0)
	cases := []struct {
		method, path string
		want         int64
	}{
		{http.MethodPost, "/v1/media", hmedia.DefaultUploadMaxBytes},
		{http.MethodPost, "/v1/media/", hmedia.DefaultUploadMaxBytes},
		{http.MethodPost, "/v1/media/x/poster-facts", 0},
		{http.MethodPut, "/v1/media", 0},
		{http.MethodPost, "/v1/organizations/o/venues/v/plan-intakes", hvenueplan.CreateBodyLimit},
		{http.MethodPost, "/v1/admin/plan-intakes/i/drafts", hvenueplan.DraftBodyLimit},
		{http.MethodPost, "/v1/organizations/o/venues", 0},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, c.path, nil)
		if got := limit(r); got != c.want {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, got, c.want)
		}
	}
	if got := uploadBodyLimit(5 << 20)(httptest.NewRequest(http.MethodPost, "/v1/media", nil)); got != 5<<20 {
		t.Errorf("configured 5 MiB: %d", got)
	}

	read := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	post := func(mw http.Handler, path string, size int) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(bytes.Repeat([]byte("x"), size))))
		return rec
	}

	def := httpadapter.JSONBodyLimitWithOverride(1<<20, uploadBodyLimit(0))(read)
	if rec := post(def, "/v1/media", 4<<20); rec.Code != http.StatusOK {
		t.Errorf("POST /v1/media 4 MiB: %d, want 200", rec.Code)
	}
	for _, path := range []string{"/v1/organizations/o/venues", "/v1/media/x/poster-facts"} {
		if rec := post(def, path, 2<<20); rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("POST %s 2 MiB: %d, want 413", path, rec.Code)
		}
	}

	small := httpadapter.JSONBodyLimitWithOverride(1<<20, uploadBodyLimit(2<<20))(read)
	rec := post(small, "/v1/media", 3<<20)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("POST /v1/media 3 MiB over a 2 MiB limit: %d, want 413", rec.Code)
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if env.Error.Code != "http.payload_too_large" {
		t.Errorf("error code %q, want http.payload_too_large", env.Error.Code)
	}
}
