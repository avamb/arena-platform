package conversions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func hashOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func newFailServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":{"code":100,"message":"bad"}}`))
	}))
}

func userData(t *testing.T, got map[string]any) map[string]any {
	t.Helper()
	return got["data"].([]any)[0].(map[string]any)["user_data"].(map[string]any)
}

func TestMetaSend_NameHashedNormalized(t *testing.T) {
	var got map[string]any
	srv := captureServer(t, &got)
	defer srv.Close()
	err := (MetaSender{BaseURL: srv.URL}).Send(context.Background(), "px", "tok", "", Purchase{Name: "  Anna  Maria Smith "})
	if err != nil {
		t.Fatal(err)
	}
	ud := userData(t, got)
	fn := ud["fn"].([]any)
	ln := ud["ln"].([]any)
	if len(fn) != 1 || fn[0] != hashOf("anna") {
		t.Fatalf("fn: %v", fn)
	}
	// everything after the first space is the last name
	if len(ln) != 1 || ln[0] != hashOf("maria smith") {
		t.Fatalf("ln: %v", ln)
	}
}

func TestMetaSend_NameSingleWordAndEmpty(t *testing.T) {
	var got map[string]any
	srv := captureServer(t, &got)
	defer srv.Close()
	m := MetaSender{BaseURL: srv.URL}
	if err := m.Send(context.Background(), "px", "tok", "", Purchase{Name: "Dana"}); err != nil {
		t.Fatal(err)
	}
	ud := userData(t, got)
	if ud["fn"].([]any)[0] != hashOf("dana") || ud["ln"] != nil {
		t.Fatalf("one word: %v", ud)
	}
	if err := m.Send(context.Background(), "px", "tok", "", Purchase{Name: "   "}); err != nil {
		t.Fatal(err)
	}
	ud = userData(t, got)
	if ud["fn"] != nil || ud["ln"] != nil {
		t.Fatalf("empty name wrote fields: %v", ud)
	}
}

func TestMetaSendEvent_NameHashed(t *testing.T) {
	var got map[string]any
	srv := captureServer(t, &got)
	defer srv.Close()
	ev := testCartEvent(KindAddToCart, 1)
	ev.Name = "Ivan Petrov"
	if err := (MetaSender{BaseURL: srv.URL}).SendEvent(context.Background(), "px", "tok", "", ev); err != nil {
		t.Fatal(err)
	}
	ud := userData(t, got)
	if ud["fn"].([]any)[0] != hashOf("ivan") || ud["ln"].([]any)[0] != hashOf("petrov") {
		t.Fatalf("user_data: %v", ud)
	}
}

func TestMetaSend_NameNotInError(t *testing.T) {
	srv := newFailServer()
	defer srv.Close()
	err := (MetaSender{BaseURL: srv.URL}).Send(context.Background(), "px", "tok", "", Purchase{Name: "Secret Person", Email: "s@example.com"})
	if err == nil {
		t.Fatal("expected error")
	}
	var se *SendError
	if !errors.As(err, &se) {
		t.Fatalf("not a SendError: %v", err)
	}
	for _, bad := range []string{"secret", "person", "s@example.com", hashOf("secret")} {
		if strings.Contains(strings.ToLower(err.Error()), bad) {
			t.Fatalf("error leaks %q: %v", bad, err)
		}
	}
}
