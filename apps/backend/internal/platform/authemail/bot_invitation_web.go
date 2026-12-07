package authemail

// bot_invitation_web.go — the bot invitation also names the web event
// center (spec 08_architecture/37, owner decision 2026-10-14: links to the
// event center in the organizer's letters and in the bot). It is a block of
// its own right after the bot button, with its own button and the two ways to
// sign in: the bot's "Open in browser" button, or a password set on the event
// center's /forgot-password page. Without EVENT_CENTER_PUBLIC_URL the letter
// is unchanged.

import (
	"html"
	"strings"
)

// botInviteFallbackHTML opens the "if the button does not work" paragraph of
// every botInviteHTML* template; the web block goes right before it.
const botInviteFallbackHTML = `<p style="font-size:12px;color:#666">`

// botInviteWebTexts are the words of the web block in one locale.
type botInviteWebTexts struct {
	intro     string
	button    string
	signIn    string // the bot's button, then the lead-in to the password way
	emailHint string // follows the /forgot-password address
}

// botInviteWebBlock returns the words of the web block, per locale.
func botInviteWebBlock(locale string) botInviteWebTexts {
	switch normalizeLocale(locale) {
	case "ru":
		return botInviteWebTexts{
			intro:     "Работать можно и в браузере, в веб-ивент-центре.",
			button:    "Открыть ивент-центр",
			signIn:    "Чтобы войти, нажмите в боте «🌐 Открыть в браузере». Или задайте пароль на странице",
			emailHint: "Укажите там этот e-mail.",
		}
	case "uk":
		return botInviteWebTexts{
			intro:     "Працювати можна й у браузері, у веб-івент-центрі.",
			button:    "Відкрити івент-центр",
			signIn:    "Щоб увійти, натисніть у боті «🌐 Відкрити в браузері». Або задайте пароль на сторінці",
			emailHint: "Вкажіть там цей e-mail.",
		}
	case "es":
		return botInviteWebTexts{
			intro:     "También puedes trabajar en el navegador, en el centro de eventos web.",
			button:    "Abrir el centro de eventos",
			signIn:    "Para entrar, pulsa «🌐 Abrir en el navegador» en el bot. O crea una contraseña en la página",
			emailHint: "Indica allí este correo.",
		}
	default:
		return botInviteWebTexts{
			intro:     "You can also work in the browser, in the web event center.",
			button:    "Open the event center",
			signIn:    "To sign in, press «🌐 Open in browser» in the bot. Or set a password on this page:",
			emailHint: "Enter this e-mail address there.",
		}
	}
}

// withEventCenterLine adds the web block to a rendered bot invitation. It goes
// before the fallback paragraph of the HTML body and, in the text body, right
// after the bot link and its validity.
func withEventCenterLine(locale, eventCenter, htmlBody, textBody string) (string, string) {
	if eventCenter == "" {
		return htmlBody, textBody
	}
	t := botInviteWebBlock(locale)
	safe := html.EscapeString(eventCenter)
	forgot := eventCenter + "/forgot-password"
	safeForgot := html.EscapeString(forgot)
	block := `<p>` + html.EscapeString(t.intro) + `</p>
  <p style="margin:24px 0">
    <a href="` + safe + `"
       style="background:#1a73e8;color:#fff;padding:12px 24px;border-radius:4px;text-decoration:none;font-weight:bold;display:inline-block">
      ` + html.EscapeString(t.button) + `
    </a>
  </p>
  <p>` + html.EscapeString(t.signIn) + ` <a href="` + safeForgot + `" style="word-break:break-all">` + safeForgot + `</a><br>
     ` + html.EscapeString(t.emailHint) + `</p>
  `
	htmlBody = strings.Replace(htmlBody, botInviteFallbackHTML, block+botInviteFallbackHTML, 1)

	// The text body ends with: validity, "ignore this e-mail", "", footer.
	lines := strings.Split(textBody, "\n")
	if n := len(lines); n >= 3 {
		tail := append([]string{
			"", t.intro, eventCenter, t.signIn, forgot, t.emailHint, "",
		}, lines[n-3:]...)
		lines = append(lines[:n-3], tail...)
	}
	return htmlBody, strings.Join(lines, "\n")
}
