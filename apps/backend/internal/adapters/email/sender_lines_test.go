package email

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"strings"
	"testing"
)

func TestBuildMIMEMessage_LinesStayShortAndDecodeBack(t *testing.T) {
	pdf := make([]byte, 900_000)
	for i := range pdf {
		pdf[i] = byte(i * 7)
	}
	subject := strings.Repeat("A very long event name ", 60)
	raw, err := buildMIMEMessage("a@arena.example", Message{
		To: "b@example.test", Subject: subject,
		HTMLBody: "<p>" + strings.Repeat("x", 5000) + "</p>", TextBody: strings.Repeat("y ", 3000),
		Attachments: []Attachment{{Filename: "ticket-1.pdf", ContentType: "application/pdf", Data: pdf}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range bytes.Split(raw, []byte("\r\n")) {
		if len(line) > 998 {
			t.Fatalf("line of %d octets", len(line))
		}
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	got, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if err != nil || strings.TrimSpace(got) != strings.TrimSpace(subject) {
		t.Errorf("subject decodes to %q, %v", got, err)
	}
	_, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	for {
		part, err := mr.NextPart()
		if err != nil {
			t.Fatalf("attachment not found: %v", err)
		}
		if part.FileName() == "" {
			continue
		}
		enc, err := io.ReadAll(part)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(enc), "\r\n") {
			if len(line) > 76 {
				t.Fatalf("base64 line %d has %d characters", i, len(line))
			}
		}
		dec, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(enc), "\r\n", ""))
		if err != nil || !bytes.Equal(dec, pdf) {
			t.Fatalf("attachment does not decode back: %v", err)
		}
		return
	}
}
