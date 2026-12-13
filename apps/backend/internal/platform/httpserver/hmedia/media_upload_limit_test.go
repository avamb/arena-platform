package hmedia

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/mediastore"
)

// multipartBody builds a POST /v1/media body with a file part of size bytes
// and no owner_type, so a body the handler accepts stops at
// media.invalid_owner_type, before any storage or database call.
func multipartBody(t *testing.T, size int) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "poster.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(bytes.Repeat([]byte("x"), size)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, mw.FormDataContentType()
}

func postMedia(t *testing.T, h *Handler, size int) *httptest.ResponseRecorder {
	t.Helper()
	body, ct := multipartBody(t, size)
	req := httptest.NewRequest(http.MethodPost, "/v1/media", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	h.CreateMedia(rec, req)
	return rec
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return env.Error.Code
}

func TestCreateMedia_UploadLimit(t *testing.T) {
	newH := func() *Handler {
		return New(&mediastore.Repo{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}

	// A 4 MiB photo passes the multipart parse under the default cap.
	rec := postMedia(t, newH(), 4<<20)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "media.invalid_owner_type" {
		t.Fatalf("4 MiB upload: %d %s, want 400 media.invalid_owner_type (parsed)", rec.Code, rec.Body.String())
	}

	// A body above the configured cap answers 413 http.payload_too_large.
	rec = postMedia(t, newH().WithUploadMaxBytes(2<<20), 3<<20)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("3 MiB upload with 2 MiB cap: %d %s, want 413", rec.Code, rec.Body.String())
	}
	if got := errorCode(t, rec); got != "http.payload_too_large" {
		t.Fatalf("error code %q, want http.payload_too_large", got)
	}

	// 0 falls back to the 32 MiB default.
	if got := newH().WithUploadMaxBytes(0).uploadLimit(); got != DefaultUploadMaxBytes {
		t.Fatalf("uploadLimit with 0 = %d, want %d", got, DefaultUploadMaxBytes)
	}
}
