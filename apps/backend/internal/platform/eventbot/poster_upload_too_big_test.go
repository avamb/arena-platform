package eventbot

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

// An upload the API refuses with 413 (body over MEDIA_UPLOAD_MAX_BYTES) is
// told to the person as "poster too big", not as a failed upload.
func TestPosterUpload_413IsTooBig(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = w.Write([]byte(`{"error":{"code":"http.payload_too_large","message":"too big"}}`))
	}))
	defer srv.Close()

	c := NewArenaClient(srv.URL, "", srv.Client())
	_, err := c.UploadPoster(context.Background(), "jwt", uuid.New(), "poster.jpg", "image/jpeg", []byte("\xff\xd8\xff"))
	if err == nil {
		t.Fatal("UploadPoster: want an error on 413")
	}
	if !posterUploadTooBig(err) {
		t.Fatalf("posterUploadTooBig(%v) = false, want true", err)
	}
	if posterUploadTooBig(&APIError{Status: http.StatusInternalServerError}) {
		t.Fatal("a 500 must stay poster_failed")
	}
	if posterUploadTooBig(errors.New("network")) {
		t.Fatal("a transport error must stay poster_failed")
	}
	// The text itself is covered by TestPosterTooBig_SaysHow.
}
