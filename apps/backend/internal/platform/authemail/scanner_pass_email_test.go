package authemail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	emailadapter "github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

func scannerPayload(locale string) scannerapp.PassEmailPayload {
	until := time.Date(2026, 12, 28, 2, 30, 0, 0, time.UTC)
	return scannerapp.PassEmailPayload{
		PassID: "p1", Email: "door@example.test", Code: "ABCDEFGH", OrgName: "Sala <b>Uno</b>\r\nX", ControllerName: `Anna "A"`,
		Dates: []scannerapp.PassEmailDate{{EventName: "Show <i>", StartAt: time.Date(2026, 12, 27, 19, 0, 0, 0, time.UTC),
			Timezone: "Europe/Madrid", VenueName: "Hall & Co"}},
		MoreDates: 3, ValidUntil: &until, Timezone: "Europe/Madrid", Locale: locale,
	}
}

func TestRenderScannerPassEmail_EveryLocale(t *testing.T) {
	t.Parallel()
	link := "https://api.example.test/scan/pair#ABCDEFGH"
	for locale, want := range map[string]string{
		"en": "December 27, 2026, 20:00 (Europe/Madrid)",
		"ru": "27 декабря 2026, 20:00 (Europe/Madrid)",
		"uk": "27 грудня 2026, 20:00 (Europe/Madrid)",
		"es": "27 de diciembre de 2026, 20:00 (Europe/Madrid)",
	} {
		subject, htmlBody, text := renderScannerPassEmail(scannerPayload(locale), link)
		if strings.ContainsAny(subject, "\r\n") || !strings.Contains(subject, "Sala <b>Uno</b> X") {
			t.Errorf("%s: subject %q", locale, subject)
		}
		if !strings.Contains(htmlBody, `<html lang="`+locale+`">`) || !strings.Contains(htmlBody, `href="`+link+`"`) || !strings.Contains(text, link) {
			t.Errorf("%s: the letter lacks its language or link", locale)
		}
		for _, raw := range []string{"<b>Uno", "Show <i>", `Anna "A"`, "Hall & Co"} {
			if strings.Contains(htmlBody, raw) {
				t.Errorf("%s: %q is not escaped", locale, raw)
			}
		}
		for _, part := range []string{want, "03:30 (Europe/Madrid)", scannerapp.AndroidURL, scannerapp.IOSURL, "Hall & Co"} {
			if !strings.Contains(text, part) {
				t.Errorf("%s: %q is missing in\n%s", locale, part, text)
			}
		}
		if strings.Contains(text, "%!") || strings.Contains(htmlBody, "%!") || strings.Contains(subject, "%!") {
			t.Errorf("%s: a broken format:\n%s", locale, text)
		}

		p := scannerPayload(locale)
		p.Standing, p.Dates, p.MoreDates, p.ValidUntil, p.ControllerName = true, nil, 0, nil, ""
		_, _, text = renderScannerPassEmail(p, link)
		if strings.Contains(text, scannerPassTexts[locale].linkUntil[:12]) {
			t.Errorf("%s: the end of a link that has none:\n%s", locale, text)
		}
		linkEnd := time.Date(2026, 12, 30, 19, 0, 0, 0, time.UTC)
		p.LinkUntil = &linkEnd
		_, _, text = renderScannerPassEmail(p, link)
		if !strings.Contains(text, scannerPassTexts[locale].linkUntil[:12]) || !strings.Contains(text, "30") || !strings.Contains(text, "20:00 (Europe/Madrid)") {
			t.Errorf("%s: until when the link works:\n%s", locale, text)
		}
		if !strings.Contains(text, scannerPassTexts[locale].standing) || !strings.Contains(text, scannerPassTexts[locale].validOn) || strings.Contains(text, "%!") {
			t.Errorf("%s: standing letter:\n%s", locale, text)
		}
	}
	if _, htmlBody, _ := renderScannerPassEmail(scannerPayload("cs"), link); !strings.Contains(htmlBody, `lang="en"`) {
		t.Error("an unknown locale is not English")
	}
}

type scannerPassSender struct{ msgs []emailadapter.Message }

func (c *scannerPassSender) Send(_ context.Context, m emailadapter.Message) error {
	c.msgs = append(c.msgs, m)
	return nil
}

func TestHandleScannerPassEmail(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	sender := &scannerPassSender{}
	opts := HandlerOptions{Sender: sender, Logger: slog.New(slog.NewTextHandler(&logs, nil)), APIPublicURL: "https://api.example.test/"}
	payload, err := json.Marshal(scannerPayload("en"))
	if err != nil {
		t.Fatal(err)
	}
	if err := NewHandler(opts).HandleScannerPassEmail(context.Background(), payload); err != nil {
		t.Fatal(err)
	}
	if len(sender.msgs) != 1 || sender.msgs[0].To != "door@example.test" || !strings.Contains(sender.msgs[0].HTMLBody, "https://api.example.test/scan/pair#ABCDEFGH") {
		t.Fatalf("messages = %+v", sender.msgs)
	}
	for _, secret := range []string{"ABCDEFGH", "door@example.test"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log holds %q: %s", secret, logs.String())
		}
	}
	opts.APIPublicURL = ""
	if err := NewHandler(opts).HandleScannerPassEmail(context.Background(), payload); err == nil || strings.Contains(err.Error(), "ABCDEFGH") {
		t.Errorf("without an API address: %v", err)
	}
	if err := NewHandler(opts).HandleScannerPassEmail(context.Background(), []byte(`{"email":"a@b.test"}`)); err == nil {
		t.Error("a payload without a code was accepted")
	}
}

type passCodeStub struct {
	live bool
	err  error
}

func (s passCodeStub) PassCodeLive(context.Context, uuid.UUID, string, time.Time) (bool, error) {
	return s.live, s.err
}

// The pass may be turned off, or its link replaced, while the letter waits.
func TestHandleScannerPassEmail_ChecksTheCodeAgain(t *testing.T) {
	t.Parallel()
	p := scannerPayload("en")
	p.PassID = uuid.NewString()
	payload, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name    string
		stub    passCodeStub
		letters int
		wantErr bool
	}{
		{"live", passCodeStub{live: true}, 1, false},
		{"dead", passCodeStub{}, 0, false},
		{"unknown: the job tries again", passCodeStub{err: errors.New("db")}, 0, true},
	} {
		sender := &scannerPassSender{}
		h := NewHandler(HandlerOptions{Sender: sender, APIPublicURL: "https://api.example.test", PassCodes: c.stub})
		if err := h.HandleScannerPassEmail(context.Background(), payload); (err != nil) != c.wantErr || len(sender.msgs) != c.letters {
			t.Errorf("%s: %d letters, %v", c.name, len(sender.msgs), err)
		}
	}
}
