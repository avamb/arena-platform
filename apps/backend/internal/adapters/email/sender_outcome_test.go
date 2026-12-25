package email

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

// scriptedSMTP accepts one message; onRcpt answers RCPT TO, onData runs after
// the final dot and answers it ("" closes the connection).
func scriptedSMTP(t *testing.T, rcpt string, onData func() string) *SMTPSender {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		say := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }
		say("220 fake ESMTP")
		inData := false
		for sc := bufio.NewScanner(conn); sc.Scan(); {
			line := sc.Text()
			switch {
			case inData:
				if line == "." {
					inData = false
					reply := onData()
					if reply == "" {
						return
					}
					say(reply)
				}
			case strings.HasPrefix(line, "RCPT"):
				say(rcpt)
			case line == "DATA":
				inData = true
				say("354 go ahead")
			default:
				say("250 OK")
			}
		}
	}()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	return NewSMTPSender(SMTPConfig{Host: host, Port: port, From: "tickets@example.com"})
}

func letter(to string) Message { return Message{To: to, Subject: "x", HTMLBody: "x"} }

func isPermanent(err error) bool {
	for ; err != nil; err = unwrap(err) {
		if p, ok := err.(interface{ Permanent() bool }); ok && p.Permanent() { //nolint:errorlint // walks the chain
			return true
		}
	}
	return false
}

func unwrap(err error) error {
	u, ok := err.(interface{ Unwrap() error }) //nolint:errorlint // walks the chain
	if !ok {
		return nil
	}
	return u.Unwrap()
}

// TestSMTPSender_FailureKinds: which failures may be repeated.
func TestSMTPSender_FailureKinds(t *testing.T) {
	cases := []struct {
		name, to, rcpt, data string
		unknown, permanent   bool
	}{
		{"mailbox unknown", "a@example.com", "550 5.1.1 no such user", "250 OK", false, true},
		{"mailbox busy", "a@example.com", "450 4.2.1 try later", "250 OK", false, false},
		{"not an address", "nobody", "250 OK", "250 OK", false, true},
		{"address with a line break", "a@example.com\r\nRCPT TO:<b@example.com>", "250 OK", "250 OK", false, true},
		{"message refused for now", "a@example.com", "250 OK", "451 4.3.0 try later", false, false},
		{"message refused", "a@example.com", "250 OK", "554 5.6.0 refused", false, false},
		{"no answer to the message", "a@example.com", "250 OK", "", true, true},
		{"unreadable answer", "a@example.com", "250 OK", "??", true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := scriptedSMTP(t, c.rcpt, func() string { return c.data })
			err := s.Send(context.Background(), letter(c.to))
			if err == nil {
				t.Fatal("the send must fail")
			}
			if IsOutcomeUnknown(err) != c.unknown || isPermanent(err) != c.permanent {
				t.Fatalf("%v: unknown = %v, permanent = %v", err, IsOutcomeUnknown(err), isPermanent(err))
			}
		})
	}
}

// TestSMTPSender_ShutdownWaitsForTheAnswer: a shutdown between the final dot
// and the server's 250 used to cut the connection, and the next start sent the
// same letter again.
func TestSMTPSender_ShutdownWaitsForTheAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := scriptedSMTP(t, "250 OK", func() string {
		cancel()
		time.Sleep(300 * time.Millisecond)
		return "250 2.0.0 OK: queued as <late@relay>"
	})
	rc, err := s.SendReceipt(ctx, letter("a@example.com"))
	if err != nil || rc.MessageID != "late@relay" {
		t.Fatalf("receipt = %+v, err = %v; want the late 250", rc, err)
	}
}

// TestSMTPSender_ShutdownWaitIsBounded: a server that never answers does not
// hold the shutdown; the outcome is unknown then.
func TestSMTPSender_ShutdownWaitIsBounded(t *testing.T) {
	old := finalReplyWait
	finalReplyWait = 200 * time.Millisecond
	defer func() { finalReplyWait = old }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	s := scriptedSMTP(t, "250 OK", func() string { cancel(); <-release; return "" })
	start := time.Now()
	err := s.Send(ctx, letter("a@example.com"))
	if !IsOutcomeUnknown(err) {
		t.Fatalf("err = %v, want an unknown outcome", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("the shutdown waited %s", d)
	}
}
