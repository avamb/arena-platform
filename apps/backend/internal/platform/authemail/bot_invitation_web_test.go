package authemail

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The bot invitation shows the web event center as a block of its own when it
// is configured, and stays as it was without it (spec 37, owner decision
// 2026-10-14).
func TestHandleBotInvitationEmail_NamesTheWebEventCenter(t *testing.T) {
	t.Parallel()
	const (
		center  = "https://events.example.test"
		botLink = "https://t.me/ArenaBot?start=inv_c0de"
	)
	expires := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	// ordered fails unless every part occurs, each after the previous one.
	ordered := func(t *testing.T, body string, parts ...string) {
		t.Helper()
		rest := body
		for _, part := range parts {
			i := strings.Index(rest, part)
			if i < 0 {
				t.Fatalf("%q is missing or out of order:\n%s", part, body)
			}
			rest = rest[i+len(part):]
		}
	}

	for _, tc := range []struct {
		locale, botButton, button, openInBrowser, fallback, ignore string
	}{
		{"en", "Open the bot", "Open the event center", "«🌐 Open in browser»", "If the button does not work", "If you were not expecting"},
		{"ru", "Открыть бота", "Открыть ивент-центр", "«🌐 Открыть в браузере»", "Если кнопка не работает", "Если вы не ждали"},
		{"es", "Abrir el bot", "Abrir el centro de eventos", "«🌐 Abrir en el navegador»", "Si el botón no funciona", "Si no esperabas"},
		{"uk", "Відкрити бота", "Відкрити івент-центр", "«🌐 Відкрити в браузері»", "Якщо кнопка не працює", "Якщо ви не очікували"},
	} {
		t.Run(tc.locale, func(t *testing.T) {
			t.Parallel()
			payload, _ := json.Marshal(BotInvitationEmailPayload{
				UserID: "u1", Email: "manager@example.test", Code: "c0de",
				ExpiresAt: expires, Role: "manager", Locale: tc.locale,
			})
			send := func(eventCenter string) *captureSender {
				sender := &captureSender{}
				h := NewHandler(HandlerOptions{Sender: sender, BotUsername: "ArenaBot", EventCenterURL: eventCenter})
				if err := h.HandleBotInvitationEmail(context.Background(), payload); err != nil {
					t.Fatalf("%q: %v", eventCenter, err)
				}
				return sender
			}

			msg := send(center + "/").message
			ordered(t, msg.HTMLBody,
				`href="`+botLink+`"`, tc.botButton,
				`href="`+center+`"`, tc.button,
				tc.openInBrowser, `href="`+center+`/forgot-password"`,
				tc.fallback, "<hr>")
			ordered(t, msg.TextBody,
				botLink, "2026-10-20T12:00:00Z",
				"\n"+center+"\n", tc.openInBrowser, "\n"+center+"/forgot-password\n",
				tc.ignore, "ArenaSoldOut.com")

			subject, htmlBody, textBody := renderBotInvitationEmail(tc.locale, "", "manager", botLink, expires)
			plain := send("").message
			if plain.Subject != subject || plain.HTMLBody != htmlBody || plain.TextBody != textBody {
				t.Errorf("the letter without the event center changed:\n%s\n%s", plain.HTMLBody, plain.TextBody)
			}
			if msg.Subject != subject {
				t.Errorf("subject = %q, want %q", msg.Subject, subject)
			}
		})
	}
}
