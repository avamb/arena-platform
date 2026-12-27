package authemail

// scanner_pass_email.go — the letter with the pairing link of a door
// controller (08_architecture/75_door_controllers_access_ru.md section 4).
//
// POST /v1/organizations/{org_id}/scanner/passes/{pass_id}/send-email queues
// a scanner.pass_email job (scannerapp.SendPassEmail); arena-worker writes
// the letter here. The link is built from the configured API origin, never
// from a request header. The address, the code and the link are never logged.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	emailadapter "github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// scannerPassText holds the words of one language.
type scannerPassText struct {
	subject, title      string // subject: %s = organization
	hello, helloName    string // helloName: %s = controller
	intro               string // %s = organization
	dates, standing     string // dates introduces the list of dates
	date, more          string // date: event, time, venue; more: %d
	stepsIntro          string
	steps               []string // first: %[1]s = Android, %[2]s = iPhone
	button, fallback    string
	validUntil, validOn string // validUntil: %s = date
	linkUntil           string // %s = date
	ignore, auto        string
	when                string // %[1]d day, %[2]s month, %[3]d year, %[4]s time, %[5]s zone
}

var scannerPassTexts = map[string]scannerPassText{
	"en": {
		subject:    "%s: check tickets at the door",
		title:      "Check tickets at the door",
		hello:      "Hello!",
		helloName:  "Hello, %s!",
		intro:      "%s invites you to check tickets at the door with the ArenaSoldOut app on your phone.",
		dates:      "You will check tickets for:",
		standing:   "You will check tickets for all events of the organization, the new ones too.",
		date:       "%s. Starts: %s. %s",
		more:       "And %d more.",
		stepsIntro: "What to do:",
		steps: []string{
			"Install the ArenaSoldOut app. Android: %[1]s. iPhone: %[2]s.",
			"Open this letter on the phone you will use at the door.",
			"Press the “Connect the phone” button below. The app opens the list of events.",
		},
		button:     "Connect the phone",
		fallback:   "If the button does not work, open this link on the phone:",
		validUntil: "The access works until %s.",
		validOn:    "The access works until the organizer turns it off.",
		linkUntil:  "You can connect with this link until %s. After that, ask the organizer for a new one.",
		ignore:     "Do not forward this letter: the link gives access to ticket checking. If you were not expecting it, do nothing.",
		auto:       "This letter was sent automatically. Please do not reply to it.",
		when:       "%[2]s %[1]d, %[3]d, %[4]s (%[5]s)",
	},
	"ru": {
		subject:    "%s: проверка билетов на входе",
		title:      "Проверка билетов на входе",
		hello:      "Здравствуйте!",
		helloName:  "Здравствуйте, %s!",
		intro:      "Организация «%s» приглашает вас проверять билеты на входе в приложении ArenaSoldOut на вашем телефоне.",
		dates:      "Вы будете проверять билеты на:",
		standing:   "Вы будете проверять билеты на все мероприятия организации, включая новые.",
		date:       "%s. Начало: %s. %s",
		more:       "И ещё: %d.",
		stepsIntro: "Что сделать:",
		steps: []string{
			"Установите приложение ArenaSoldOut. Android: %[1]s. iPhone: %[2]s.",
			"Откройте это письмо на телефоне, с которым будете стоять на входе.",
			"Нажмите кнопку «Подключить телефон» ниже. Приложение откроет список мероприятий.",
		},
		button:     "Подключить телефон",
		fallback:   "Если кнопка не работает, откройте на телефоне эту ссылку:",
		validUntil: "Доступ действует до %s.",
		validOn:    "Доступ действует, пока организатор его не отключит.",
		linkUntil:  "Ссылка подходит для подключения до %s. Потом попросите у организатора новую.",
		ignore:     "Не пересылайте это письмо: ссылка даёт доступ к проверке билетов. Если вы его не ждали, ничего не делайте.",
		auto:       "Письмо отправлено автоматически. Отвечать на него не нужно.",
		when:       "%[1]d %[2]s %[3]d, %[4]s (%[5]s)",
	},
	"uk": {
		subject:    "%s: перевірка квитків на вході",
		title:      "Перевірка квитків на вході",
		hello:      "Вітаємо!",
		helloName:  "Вітаємо, %s!",
		intro:      "Організація «%s» запрошує вас перевіряти квитки на вході в застосунку ArenaSoldOut на вашому телефоні.",
		dates:      "Ви будете перевіряти квитки на:",
		standing:   "Ви будете перевіряти квитки на всі заходи організації, зокрема нові.",
		date:       "%s. Початок: %s. %s",
		more:       "І ще: %d.",
		stepsIntro: "Що зробити:",
		steps: []string{
			"Установіть застосунок ArenaSoldOut. Android: %[1]s. iPhone: %[2]s.",
			"Відкрийте цей лист на телефоні, з яким стоятимете на вході.",
			"Натисніть кнопку «Підключити телефон» нижче. Застосунок відкриє список заходів.",
		},
		button:     "Підключити телефон",
		fallback:   "Якщо кнопка не працює, відкрийте на телефоні це посилання:",
		validUntil: "Доступ діє до %s.",
		validOn:    "Доступ діє, доки організатор його не вимкне.",
		linkUntil:  "Посилання підходить для підключення до %s. Потім попросіть в організатора нове.",
		ignore:     "Не пересилайте цей лист: посилання дає доступ до перевірки квитків. Якщо ви його не очікували, нічого не робіть.",
		auto:       "Лист надіслано автоматично. Відповідати на нього не потрібно.",
		when:       "%[1]d %[2]s %[3]d, %[4]s (%[5]s)",
	},
	"es": {
		subject:    "%s: control de entradas en la puerta",
		title:      "Control de entradas en la puerta",
		hello:      "¡Hola!",
		helloName:  "¡Hola, %s!",
		intro:      "La organización «%s» te invita a comprobar entradas en la puerta con la aplicación ArenaSoldOut en tu teléfono.",
		dates:      "Comprobarás las entradas de:",
		standing:   "Comprobarás las entradas de todos los eventos de la organización, también los nuevos.",
		date:       "%s. Inicio: %s. %s",
		more:       "Y %d más.",
		stepsIntro: "Qué hacer:",
		steps: []string{
			"Instala la aplicación ArenaSoldOut. Android: %[1]s. iPhone: %[2]s.",
			"Abre este correo en el teléfono que usarás en la puerta.",
			"Pulsa el botón «Conectar el teléfono» de abajo. La aplicación abre la lista de eventos.",
		},
		button:     "Conectar el teléfono",
		fallback:   "Si el botón no funciona, abre este enlace en el teléfono:",
		validUntil: "El acceso funciona hasta el %s.",
		validOn:    "El acceso funciona hasta que el organizador lo desactive.",
		linkUntil:  "El enlace sirve para conectar el teléfono hasta el %s. Después, pide uno nuevo al organizador.",
		ignore:     "No reenvíes este correo: el enlace da acceso al control de entradas. Si no lo esperabas, no hagas nada.",
		auto:       "Este correo se envió automáticamente. No hace falta responder.",
		when:       "%[1]d de %[2]s de %[3]d, %[4]s (%[5]s)",
	},
}

// scannerPassWhen prints a time in the zone of the venue and names the zone;
// UTC when the zone is not known.
func scannerPassWhen(lang string, at time.Time, zone string) string {
	loc := time.UTC
	if zone != "" {
		if l, err := time.LoadLocation(zone); err == nil {
			loc = l
		}
	}
	at = at.In(loc)
	clock := at.Format("15:04") // allow:timeformat
	return fmt.Sprintf(scannerPassTexts[lang].when, at.Day(), organizerTexts[lang].months[at.Month()-1], at.Year(), clock, loc.String())
}

// renderScannerPassEmail builds the letter. Names are escaped by the HTML
// renderer of organizerLetter.
func renderScannerPassEmail(p scannerapp.PassEmailPayload, link string) (subject, htmlBody, textBody string) {
	lang := organizerLocale(p.Locale)
	t := scannerPassTexts[lang]
	oneLine := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	org := oneLine(p.OrgName)

	l := organizerLetter{
		lang: lang, subject: fmt.Sprintf(t.subject, org), title: t.title,
		stepsIntro: t.stepsIntro, button: t.button, fallback: t.fallback,
	}
	hello := t.hello
	if name := oneLine(p.ControllerName); name != "" {
		hello = fmt.Sprintf(t.helloName, name)
	}
	l.intro = []string{hello, fmt.Sprintf(t.intro, org)}
	switch {
	case p.Standing:
		l.intro = append(l.intro, t.standing)
	case len(p.Dates) > 0:
		l.intro = append(l.intro, t.dates)
		for _, d := range p.Dates {
			line := fmt.Sprintf(t.date, oneLine(d.EventName), scannerPassWhen(lang, d.StartAt, d.Timezone), oneLine(d.VenueName))
			l.intro = append(l.intro, strings.TrimSpace(line))
		}
		if p.MoreDates > 0 {
			l.intro = append(l.intro, fmt.Sprintf(t.more, p.MoreDates))
		}
	}
	l.steps = append([]string{fmt.Sprintf(t.steps[0], scannerapp.AndroidURL, scannerapp.IOSURL)}, t.steps[1:]...)
	valid := t.validOn
	if p.ValidUntil != nil {
		valid = fmt.Sprintf(t.validUntil, scannerPassWhen(lang, *p.ValidUntil, p.Timezone))
	}
	l.after = []string{valid}
	if p.LinkUntil != nil && (p.ValidUntil == nil || p.LinkUntil.Before(*p.ValidUntil)) {
		l.after = append(l.after, fmt.Sprintf(t.linkUntil, scannerPassWhen(lang, *p.LinkUntil, p.Timezone)))
	}
	l.after = append(l.after, t.ignore)
	l.footer = []string{t.auto}
	return l.subject, l.html(link), l.text(link)
}

// PassCodeChecker tells whether a pairing code still opens its pass.
type PassCodeChecker interface {
	PassCodeLive(ctx context.Context, passID uuid.UUID, code string, now time.Time) (bool, error)
}

// PGPassCodes implements PassCodeChecker over the scanner tables.
type PGPassCodes struct{ DB gen.DBTX }

// PassCodeLive implements PassCodeChecker.
func (p PGPassCodes) PassCodeLive(ctx context.Context, passID uuid.UUID, code string, now time.Time) (bool, error) {
	return scannerapp.PassCodeLive(ctx, p.DB, passID, code, now)
}

// HandleScannerPassEmail is the worker.HandlerFunc for scanner.pass_email. A
// handler built without APIPublicURL cannot build the link and returns an
// error, so the job retries instead of mailing a dead one.
// A pass turned off, or a code replaced or used up, while the job waited: the
// job ends without a letter.
func (h *Handler) HandleScannerPassEmail(ctx context.Context, payload []byte) error {
	var p scannerapp.PassEmailPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Errorf("authemail: decode scanner pass payload: %w", err)
	}
	if p.Email == "" || p.Code == "" {
		return fmt.Errorf("authemail: scanner pass payload missing email or code")
	}
	if h.apiPublicURL == "" {
		return fmt.Errorf("authemail: scanner pass e-mail needs API_PUBLIC_URL")
	}
	if h.passCodes != nil {
		passID, err := uuid.Parse(p.PassID)
		if err != nil {
			return fmt.Errorf("authemail: scanner pass payload has a wrong pass id")
		}
		live, err := h.passCodes.PassCodeLive(ctx, passID, p.Code, h.now())
		if err != nil {
			return fmt.Errorf("authemail: check the code of pass %s: %w", p.PassID, err)
		}
		if !live {
			h.logger.Info("authemail: scanner pass email not sent, its link no longer works", slog.String("pass_id", p.PassID))
			return nil
		}
	}
	subject, htmlBody, textBody := renderScannerPassEmail(p, scannerapp.PairLink(h.apiPublicURL, p.Code))

	h.logger.Info("authemail: sending scanner pass email", slog.String("pass_id", p.PassID))
	if err := h.sender.Send(ctx, emailadapter.Message{
		To:       p.Email,
		Subject:  subject,
		HTMLBody: htmlBody,
		TextBody: textBody,
	}); err != nil {
		return fmt.Errorf("authemail: send scanner pass email of pass %s: %w", p.PassID, err)
	}
	h.logger.Info("authemail: scanner pass email delivered", slog.String("pass_id", p.PassID))
	return nil
}
