package opsalert

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestSendConfirmed_4xxIsPermanentAndNotRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: message is too long"}`))
	}))
	defer srv.Close()
	n := NewTelegramNotifier("tok", "chat", "", WithBaseURL(srv.URL),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	err := n.SendConfirmed(context.Background(), "hi")
	if !errors.Is(err, ErrPermanent) {
		t.Fatalf("err = %v, want ErrPermanent", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1 (a permanent refusal is not retried)", hits.Load())
	}
}

func TestAttemptSend_StatusClasses(t *testing.T) {
	cases := []struct {
		code        int
		description string
		permanent   bool
	}{
		{400, "Bad Request: message is too long", true},
		{400, "Bad Request: can't parse entities: unsupported start tag", true},
		{400, "Bad Request: message text is empty", true},
		{400, "Bad Request: chat not found", false},
		{400, "Bad Request: group chat was upgraded to a supergroup chat", false},
		{400, "", false},
		{401, "Unauthorized", false},
		{403, "Forbidden: bot was blocked by the user", false},
		{403, "Forbidden: bot was kicked from the group chat", false},
		{404, "Not Found", false},
		{429, "Too Many Requests: retry after 5", false},
		{500, "", false},
		{502, "", false},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.code)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "description": c.description})
		}))
		n := NewTelegramNotifier("tok", "chat", "", WithBaseURL(srv.URL),
			WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
		err := n.attemptSend(context.Background(), srv.URL+"/x", []byte("{}"))
		srv.Close()
		if err == nil || errors.Is(err, ErrPermanent) != c.permanent {
			t.Errorf("status %d %q: err %v, want permanent=%v", c.code, c.description, err, c.permanent)
		}
	}
}
