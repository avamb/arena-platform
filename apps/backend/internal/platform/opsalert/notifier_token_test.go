package opsalert

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
)

func TestSendConfirmed_ClosedPortErrorHasNoToken(t *testing.T) {
	const token = "123456:TESTTOKEN-must-not-leak"
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close() // nothing listens here any more

	var logs strings.Builder
	n := NewTelegramNotifier(token, "chat", "test",
		WithBaseURL("http://"+addr), WithLogger(textLogger(&logs)))
	err = n.SendConfirmed(context.Background(), "hi")
	if err == nil {
		t.Fatal("expected an error for a closed port")
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "TESTTOKEN") {
		t.Errorf("error text leaks the token: %v", err)
	}
	if strings.Contains(logs.String(), "TESTTOKEN") {
		t.Errorf("log leaks the token: %s", logs.String())
	}
}

func textLogger(w *strings.Builder) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, nil))
}
