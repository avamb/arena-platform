package opsalert

import (
	"context"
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
	for code, permanent := range map[int]bool{400: true, 403: true, 429: false, 500: false, 502: false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
		}))
		n := NewTelegramNotifier("tok", "chat", "", WithBaseURL(srv.URL),
			WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
		err := n.attemptSend(context.Background(), srv.URL+"/x", []byte("{}"))
		srv.Close()
		if errors.Is(err, ErrPermanent) != permanent {
			t.Errorf("status %d: permanent=%v, want %v (err %v)", code, errors.Is(err, ErrPermanent), permanent, err)
		}
	}
}
