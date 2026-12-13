package salesnotify

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

func TestTelegramSender_ClosedPortErrorHasNoToken(t *testing.T) {
	const token = "123456:TESTTOKEN-must-not-leak"
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	s := NewTelegramSender(token, "http://"+addr)
	s.sleep = func(context.Context, time.Duration) {}
	err = s.Send(context.Background(), "chat", "hi")
	if err == nil {
		t.Fatal("expected an error for a closed port")
	}
	if strings.Contains(err.Error(), "TESTTOKEN") {
		t.Errorf("error text leaks the token: %v", err)
	}
}
