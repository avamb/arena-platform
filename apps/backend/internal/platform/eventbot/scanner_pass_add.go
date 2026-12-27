package eventbot

// scanner_pass_add.go — adding a controller (spec 75, section 6): one-off or
// permanent, a name, the term of a permanent one, then the ready screen with
// the link, its QR picture and "Send". The presses are listed in
// scanner_passes.go.

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"net/mail"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// ─── what for ─────────────────────────────────────────────────────────────────

// spAddChoice is "Add controller" from the organization's screen.
func (b *Bot) spAddChoice(ctx context.Context, chatID int64, editMsgID *int, loc string) {
	b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, "bot.scan.add_q", nil), [][]models.InlineKeyboardButton{
		spBtn(b.texts.T(loc, "bot.scan.add_event_btn", nil), "sp:pick"),
		spBtn(b.texts.T(loc, "bot.scan.kind_standing_btn", nil), "sp:ns"),
		b.spBackRow(loc, "sp:h"), b.spHomeRow(loc),
	})
}

// spPickEvent offers the events that have an upcoming date.
func (b *Bot) spPickEvent(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string) {
	loc := id.Locale()
	ov, err := b.arena.ScannerOverview(ctx, jwt, id.Current.OrgID, nil)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "sp:add")
		return
	}
	var rows [][]models.InlineKeyboardButton
	seen := map[uuid.UUID]bool{}
	for _, s := range ov.Sessions {
		if !seen[s.EventID] && len(seen) < spListDates {
			seen[s.EventID] = true
			rows = append(rows, spBtn(truncate(s.EventName, 40)+" · "+shortDayTime(s.StartAt, s.Timezone), "sp:ne:"+s.EventID.String()))
		}
	}
	key := "bot.scan.pick_q"
	if len(rows) == 0 {
		key = "bot.scan.home_none"
	}
	rows = append(rows, b.spBackRow(loc, "sp:add"), b.spHomeRow(loc))
	b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, key, nil), rows)
}

func (b *Bot) spKind(ctx context.Context, chatID int64, editMsgID *int, loc, subject, btnKey, yes, back string) {
	b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, "bot.scan.kind_q", map[string]any{"Name": Esc(subject)}), [][]models.InlineKeyboardButton{
		spBtn(b.texts.T(loc, btnKey, nil), yes),
		spBtn(b.texts.T(loc, "bot.scan.kind_standing_btn", nil), "sp:ns"),
		b.spBackRow(loc, back), b.spHomeRow(loc),
	})
}

func (b *Bot) spKindForEvent(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, eventID uuid.UUID) {
	event, err := b.cardEvent(ctx, jwt, id.Current.OrgID, eventID)
	if err != nil {
		b.ecError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	b.spKind(ctx, chatID, editMsgID, id.Locale(), event.Name, "bot.scan.kind_event_btn", "sp:ne:"+eventID.String(), "sp:l:"+eventID.String())
}

func (b *Bot) spKindForDate(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, sessionID uuid.UUID) {
	d, _, ok := b.spReadDate(ctx, chatID, editMsgID, id, jwt, sessionID)
	if !ok {
		return
	}
	b.spKind(ctx, chatID, editMsgID, id.Locale(), d.EventName+", "+FormatWhen(d.StartAt, d.Timezone),
		"bot.scan.kind_date_btn", "sp:nd:"+sessionID.String(), "sp:s:"+sessionID.String())
}

// ─── the name ─────────────────────────────────────────────────────────────────

// spStartEvent asks the name of a controller for the upcoming dates of an event.
func (b *Bot) spStartEvent(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, eventID uuid.UUID) {
	loc := id.Locale()
	orgID := id.Current.OrgID
	event, err := b.cardEvent(ctx, jwt, orgID, eventID)
	if err != nil {
		b.ecError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	sessions, err := b.arena.ListSessions(ctx, jwt, orgID, eventID)
	if err != nil {
		b.ecError(ctx, chatID, editMsgID, id, err, "ec:o:"+eventID.String())
		return
	}
	now := time.Now()
	st := scannerPassDialog{OrgID: orgID, EventID: eventID, Subject: event.Name}
	for _, s := range sessions {
		if s.SalesMode != "external" && string(s.Status) != "cancelled" && s.EndAt.After(now) && len(st.SessionIDs) < spMaxDates {
			st.SessionIDs = append(st.SessionIDs, s.Id)
		}
	}
	if len(st.SessionIDs) == 0 {
		b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, "bot.scan.dates_none", map[string]any{"Name": Esc(event.Name)}),
			[][]models.InlineKeyboardButton{b.spBackRow(loc, "sp:l:"+eventID.String()), b.spHomeRow(loc)})
		return
	}
	st.AllDates = len(st.SessionIDs) > 1
	b.spAskName(ctx, chatID, editMsgID, id, st, "")
}

func (b *Bot) spStartDate(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, sessionID uuid.UUID) {
	d, _, ok := b.spReadDate(ctx, chatID, editMsgID, id, jwt, sessionID)
	if !ok {
		return
	}
	b.spAskName(ctx, chatID, editMsgID, id, scannerPassDialog{
		OrgID: id.Current.OrgID, EventID: d.EventID, SessionID: sessionID, SessionIDs: []uuid.UUID{sessionID},
		Subject: d.EventName + ", " + FormatWhen(d.StartAt, d.Timezone),
	}, "")
}

func (b *Bot) spStartStanding(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string) {
	b.spAskName(ctx, chatID, editMsgID, id, scannerPassDialog{OrgID: id.Current.OrgID, Standing: true, Tz: b.spOrgTimezone(ctx, jwt, id)}, "")
}

// spCancelTarget is where "Cancel" and "Back" of a new controller lead.
func spCancelTarget(st scannerPassDialog) string {
	switch {
	case st.Standing:
		return "sp:h"
	case st.SessionID != uuid.Nil:
		return "sp:s:" + st.SessionID.String()
	}
	return "sp:l:" + st.EventID.String()
}

func (b *Bot) spCancelRow(loc string, st scannerPassDialog) []models.InlineKeyboardButton {
	return spBtn(b.texts.T(loc, "bot.scan.cancel_btn", nil), spCancelTarget(st))
}

func (b *Bot) spAskName(ctx context.Context, chatID int64, editMsgID *int, id *Identity, st scannerPassDialog, prefix string) {
	loc := id.Locale()
	if editMsgID != nil {
		st.MsgID = *editMsgID
	}
	b.saveScannerPassState(ctx, id.Link.TelegramUserID, st, spStepName)
	key := "bot.scan.name_q_event"
	switch {
	case st.Standing:
		key = "bot.scan.name_q_standing"
	case st.SessionID != uuid.Nil:
		key = "bot.scan.name_q_date"
	}
	text := b.texts.T(loc, key, map[string]any{"Name": Esc(st.Subject)})
	if st.AllDates {
		text += "\n\n" + b.texts.T(loc, "bot.scan.name_all_dates", map[string]any{"Count": len(st.SessionIDs)})
	}
	b.spShow(ctx, chatID, editMsgID, prefix+text, [][]models.InlineKeyboardButton{b.spCancelRow(loc, st)})
}

// parseScannerPassName reads the typed name; the second result is the key of
// the reason when it is refused.
func parseScannerPassName(raw string) (string, string) {
	s := strings.Join(strings.Fields(raw), " ")
	if s == "" {
		return "", "bot.scan.err_label_empty"
	}
	if utf8.RuneCountInString(s) > spMaxNameRunes {
		return "", "bot.scan.err_label_long"
	}
	// The name goes into a letter; the API refuses a web address in it.
	if scannerapp.NamesAddress(s) {
		return "", "bot.scan.err_label_link"
	}
	return s, ""
}

// ─── typed text ───────────────────────────────────────────────────────────────

func spTakesText(step string) bool {
	return step == spStepName || step == spStepTermDate || step == spStepEmail
}

// scannerPassText takes the typed text and reports whether it was taken.
func (b *Bot) scannerPassText(ctx context.Context, chatID int64, from *models.User, text string) bool {
	var st scannerPassDialog
	step, found, expired, err := b.dialogs.Load(ctx, from.ID, scannerPassDialogKind, &st)
	if err != nil {
		b.logger.Error("eventbot: scanner pass dialog load failed", slog.Int64("telegram_user_id", from.ID), slog.String("error", err.Error()))
		return false
	}
	if expired {
		if !spTakesText(step) {
			return false
		}
		loc := NormalizeLocale(from.LanguageCode)
		if id, _, err := b.resolveIdentity(ctx, from.ID); err == nil {
			loc = id.Locale()
		}
		b.send(ctx, chatID, b.texts.T(loc, "bot.dialog_expired", nil), &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{b.spHomeRow(loc)}})
		return true
	}
	if !found || !spTakesText(step) {
		return false
	}
	id, jwt, err := b.resolveIdentity(ctx, from.ID)
	if err != nil || id.Current == nil || id.Current.OrgID != st.OrgID || !canScannerPasses(id) {
		b.leaveScannerPass(ctx, from.ID)
		return false
	}
	return b.spTyped(ctx, chatID, from, id, jwt, text)
}

// spTyped is the typed text of a resolved person. One at a time: a text sent
// twice makes one controller.
func (b *Bot) spTyped(ctx context.Context, chatID int64, from *models.User, id *Identity, jwt, text string) bool {
	defer b.spLock(from.ID)()
	st, step, found := b.loadScannerPassState(ctx, from.ID, id.Current.OrgID)
	if !found || !spTakesText(step) {
		return false
	}
	loc := id.Locale()
	edit := spDialogMsg(st)
	switch step {
	case spStepName:
		name, errKey := parseScannerPassName(text)
		if errKey != "" {
			b.spAskName(ctx, chatID, edit, id, st, b.texts.T(loc, errKey, nil)+"\n\n")
			return true
		}
		st.Name = name
		if st.Standing {
			b.spAskTerm(ctx, chatID, edit, id, st, "")
			return true
		}
		b.spCreate(ctx, chatID, edit, id, jwt, st, nil)
	case spStepTermDate:
		b.spTermDateInput(ctx, chatID, edit, id, jwt, st, text, "")
	case spStepEmail:
		b.spSendEmail(ctx, chatID, edit, id, jwt, st, text)
	}
	return true
}

// ─── the term of a permanent controller ───────────────────────────────────────

func (b *Bot) spAskTerm(ctx context.Context, chatID int64, editMsgID *int, id *Identity, st scannerPassDialog, prefix string) {
	loc := id.Locale()
	if editMsgID != nil {
		st.MsgID = *editMsgID
	}
	st.Cal = nil
	b.saveScannerPassState(ctx, id.Link.TelegramUserID, st, spStepTerm)
	btn := func(key, arg string) []models.InlineKeyboardButton {
		return spBtn(b.texts.T(loc, key, nil), "sp:u:"+arg)
	}
	back := "sp:h"
	if st.PassID != nil {
		back = "sp:cfg:" + st.PassID.String()
	}
	b.spShow(ctx, chatID, editMsgID, prefix+b.texts.T(loc, "bot.scan.term_q", map[string]any{"Name": Esc(st.Name)}), [][]models.InlineKeyboardButton{
		btn("bot.scan.term_1m", "1"), btn("bot.scan.term_3m", "3"), btn("bot.scan.term_1y", "12"),
		btn("bot.scan.term_date", "d"), btn("bot.scan.term_none", "0"),
		spBtn(b.texts.T(loc, "bot.scan.cancel_btn", nil), back),
	})
}

// spTermPress handles the term buttons and the calendar; the caller holds the
// person's lock.
func (b *Bot) spTermPress(ctx context.Context, chatID int64, msgID int, from *models.User, id *Identity, jwt, kind, arg string) {
	st, step, found := b.loadScannerPassState(ctx, from.ID, id.Current.OrgID)
	if found && (step == spStepBusy || step == spStepReady) {
		return // the second tap of a double tap
	}
	if !found || (step != spStepTerm && step != spStepTermDate) {
		b.spExpired(ctx, chatID, &msgID, id.Locale())
		return
	}
	if kind == "cd" {
		if step == spStepTermDate {
			b.spTermDateInput(ctx, chatID, &msgID, id, jwt, st, "", arg)
		}
		return
	}
	months := map[string]int{"1": 1, "3": 3, "12": 12}
	switch {
	case arg == "0":
		b.spTermChosen(ctx, chatID, &msgID, id, jwt, st, nil)
	case arg == "d":
		st.Cal = &Draft{Version: draftSchemaVersion, Step: stSDate, Sessions: []DraftSession{{Timezone: st.Tz}}}
		b.spShowTermDate(ctx, chatID, &msgID, id, st, "")
	case months[arg] > 0:
		until := time.Now().UTC().AddDate(0, months[arg], 0).Truncate(time.Minute)
		b.spTermChosen(ctx, chatID, &msgID, id, jwt, st, &until)
	}
}

// spShowTermDate draws the wizard's calendar with the dialog's callbacks.
func (b *Bot) spShowTermDate(ctx context.Context, chatID int64, editMsgID *int, id *Identity, st scannerPassDialog, note string) {
	loc := id.Locale()
	if editMsgID != nil {
		st.MsgID = *editMsgID
	}
	nav := func(rows ...[]Button) [][]Button { return rows }
	scr := b.wizard.dateQuestion(loc, st.Cal, note, b.texts.T(loc, "bot.scan.termdate_q", map[string]any{"Name": Esc(st.Name)}), nav)
	b.saveScannerPassState(ctx, id.Link.TelegramUserID, st, spStepTermDate)
	var rows [][]models.InlineKeyboardButton
	for _, row := range scr.Buttons {
		out := make([]models.InlineKeyboardButton, 0, len(row))
		for _, btn := range row {
			data := btn.Data
			if data != calNoop {
				data = "sp:cd:" + data
			}
			out = append(out, models.InlineKeyboardButton{Text: btn.Label, CallbackData: data})
		}
		rows = append(rows, out)
	}
	back := "sp:h"
	if st.PassID != nil {
		back = "sp:cfg:" + st.PassID.String()
	}
	rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.cancel_btn", nil), back))
	b.spShow(ctx, chatID, editMsgID, scr.Text, rows)
}

// spTermDateInput feeds a typed date or a calendar press to the wizard's date
// machinery. The pass works to the end of the chosen day.
func (b *Bot) spTermDateInput(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, st scannerPassDialog, text, data string) {
	loc := id.Locale()
	if st.Cal == nil {
		b.spExpired(ctx, chatID, editMsgID, loc)
		return
	}
	out, handled, note := b.wizard.dateInput(loc, st.Cal, text, data)
	if handled {
		if note != "" {
			note += "\n\n"
		}
		b.spShowTermDate(ctx, chatID, editMsgID, id, st, note)
		return
	}
	iso, ok := ParseDate(out)
	if !ok {
		b.spShowTermDate(ctx, chatID, editMsgID, id, st, b.texts.T(loc, "bot.wz.err_date", nil)+"\n\n")
		return
	}
	zone, ok := venueZone(st.Tz)
	if !ok {
		zone = time.UTC
	}
	day, err := time.ParseInLocation("2006-01-02", iso, zone)
	if err != nil {
		return
	}
	until := day.AddDate(0, 0, 1).Add(-time.Minute).UTC()
	b.spTermChosen(ctx, chatID, editMsgID, id, jwt, st, &until)
}

// spTermChosen makes the new permanent controller, or writes the new term of an
// existing one. A nil until is "no end date".
func (b *Bot) spTermChosen(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, st scannerPassDialog, until *time.Time) {
	if st.PassID == nil {
		b.spCreate(ctx, chatID, editMsgID, id, jwt, st, until)
		return
	}
	var value any
	if until != nil {
		value = *until
	}
	passID := *st.PassID
	b.leaveScannerPass(ctx, id.Link.TelegramUserID)
	if _, err := b.arena.PatchScannerPass(ctx, jwt, id.Current.OrgID, passID, map[string]any{"valid_until": value}); err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "sp:cfg:"+passID.String())
		return
	}
	b.spShowCard(ctx, chatID, editMsgID, id, jwt, passID, b.texts.T(id.Locale(), "bot.scan.saved", nil)+"\n\n")
}

// ─── making ───────────────────────────────────────────────────────────────────

// spCreate makes the controller once and answers with the ready screen.
func (b *Bot) spCreate(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, st scannerPassDialog, until *time.Time) {
	tg := id.Link.TelegramUserID
	b.saveScannerPassState(ctx, tg, st, spStepBusy)
	in := ScannerPassCreate{ControllerName: st.Name}
	if st.Standing {
		in.Kind = spKindStanding
		if until != nil {
			from := time.Now().UTC().Truncate(time.Second)
			in.ValidFrom, in.ValidUntil = &from, until
		}
	} else {
		for _, sid := range st.SessionIDs {
			in.Sessions = append(in.Sessions, ScannerPassDate{SessionID: sid})
		}
	}
	created, err := b.arena.CreateScannerPass(ctx, jwt, id.Current.OrgID, in)
	if err != nil {
		b.leaveScannerPass(ctx, tg)
		b.spError(ctx, chatID, editMsgID, id, err, spCancelTarget(st))
		return
	}
	passID := created.Pass.Id
	st.PassID, st.Code, st.Link, st.Cal = &passID, created.Pairing.Code, created.Pairing.Link, nil
	head := b.texts.T(id.Locale(), "bot.scan.created", map[string]any{"Name": Esc(st.Name)})
	b.spDeliver(ctx, chatID, editMsgID, id, st, created.Pairing.QrPng, head)
}

// spLinkText is the text with the link, to forward to the controller.
func (b *Bot) spLinkText(loc string, st scannerPassDialog) string {
	return b.texts.T(loc, "bot.scan.link_text", map[string]any{
		"Name": Esc(st.Name), "URL": Esc(st.Link), "Code": Esc(st.Code), "Android": ScannerAndroidURL, "IOS": ScannerIOSURL,
	}) + b.spLinkTerm(loc, st, "\n\n")
}

// spLinkTerm says how long the link of a permanent controller works; the link
// of a one-off controller works as long as the controller does.
func (b *Bot) spLinkTerm(loc string, st scannerPassDialog, sep string) string {
	switch {
	case !st.Standing:
		return ""
	case st.Phones > 1:
		return sep + b.texts.T(loc, "bot.scan.link_term_many", nil)
	}
	return sep + b.texts.T(loc, "bot.scan.link_term", nil)
}

// spDeliver sends the QR picture and then the ready screen.
func (b *Bot) spDeliver(ctx context.Context, chatID int64, editMsgID *int, id *Identity, st scannerPassDialog, qr *string, head string) {
	loc := id.Locale()
	linkText := b.spLinkText(loc, st)
	if !b.spSendQR(ctx, chatID, qr, "controller-"+st.Code+".png", linkText) {
		head += "\n\n" + linkText
	}
	b.spShowReady(ctx, chatID, editMsgID, id, st, head)
}

// spShowReady keeps the link in the dialog and draws the send buttons.
func (b *Bot) spShowReady(ctx context.Context, chatID int64, editMsgID *int, id *Identity, st scannerPassDialog, head string) {
	loc := id.Locale()
	if editMsgID != nil {
		st.MsgID = *editMsgID
	}
	b.saveScannerPassState(ctx, id.Link.TelegramUserID, st, spStepReady)
	share := b.texts.T(loc, "bot.scan.share_text", map[string]any{"Name": st.Name, "Android": ScannerAndroidURL, "IOS": ScannerIOSURL, "Code": st.Code}) + b.spLinkTerm(loc, st, "\n")
	esc := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
	text := head + "\n\n" + b.texts.T(loc, "bot.scan.advice", nil)

	another := "sp:ne:" + st.EventID.String()
	list := "sp:l:" + st.EventID.String()
	switch {
	case st.Standing:
		another, list = "sp:ns", "sp:st"
	case st.SessionID != uuid.Nil:
		another, list = "sp:nd:"+st.SessionID.String(), "sp:s:"+st.SessionID.String()
	}
	rows := [][]models.InlineKeyboardButton{
		{{Text: b.texts.T(loc, "bot.scan.send_tg_btn", nil), URL: "https://t.me/share/url?url=" + esc(st.Link) + "&text=" + esc(share)}},
		{{Text: b.texts.T(loc, "bot.scan.send_wa_btn", nil), URL: "https://wa.me/?text=" + esc(share+"\n"+st.Link)}},
		spBtn(b.texts.T(loc, "bot.scan.send_mail_btn", nil), "sp:em:"+st.PassID.String()),
		spBtn(b.texts.T(loc, "bot.scan.another_btn", nil), another),
		spBtn(b.texts.T(loc, "bot.scan.name_btn", map[string]any{"Name": truncate(st.Name, 30)}), "sp:v:"+st.PassID.String()),
		spBtn(b.texts.T(loc, "bot.scan.list_btn", nil), list),
		b.spHomeRow(loc),
	}
	b.spShow(ctx, chatID, editMsgID, text, rows)
}

// spSendQR sends the QR picture as a photo whose caption is the text to
// forward. It reports whether the photo went out; without one (no picture, a
// failed send) the caller shows the text itself.
func (b *Bot) spSendQR(ctx context.Context, chatID int64, qr *string, filename, caption string) bool {
	if qr == nil || *qr == "" {
		return false
	}
	png, err := base64.StdEncoding.DecodeString(*qr)
	if err != nil || len(png) == 0 {
		b.logger.Warn("eventbot: scanner pairing qr not decoded")
		return false
	}
	if _, err := b.tg.SendPhoto(ctx, &tgbot.SendPhotoParams{
		ChatID:    chatID,
		Photo:     &models.InputFileUpload{Filename: filename, Data: bytes.NewReader(png)},
		Caption:   caption,
		ParseMode: models.ParseModeHTML,
	}); err != nil {
		b.logger.Warn("eventbot: send scanner qr failed", slog.Int64("chat_id", chatID), slog.String("error", unwrapURLError(err).Error()))
		return false
	}
	return true
}

// ─── send and new link ────────────────────────────────────────────────────────

// spSendPress handles "Send" of a controller and "E-mail"; the caller holds the
// person's lock. The code is only known while the dialog holds it.
func (b *Bot) spSendPress(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt, kind string, passID uuid.UUID) {
	loc := id.Locale()
	st, _, found := b.loadScannerPassState(ctx, id.Link.TelegramUserID, id.Current.OrgID)
	held := found && st.Code != "" && st.PassID != nil && *st.PassID == passID
	if kind == "snd" && held {
		// The controller may have been turned off, or a phone may have used
		// the link, since it was made.
		pass, err := b.arena.GetScannerPass(ctx, jwt, id.Current.OrgID, passID)
		if err != nil {
			b.spError(ctx, chatID, editMsgID, id, err, "home")
			return
		}
		used := pass.Kind == spKindStanding && pass.Accepted >= pass.MaxDevices
		held = spStatus(pass, time.Now()) == "on" && !used
	}
	switch {
	case kind == "snd" && held:
		b.spShowReady(ctx, chatID, editMsgID, id, st, b.spLinkText(loc, st))
	case kind == "snd":
		b.spNewLinkAsk(ctx, chatID, editMsgID, id, jwt, passID, false)
	case !held:
		b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, "bot.scan.email_gone", nil), [][]models.InlineKeyboardButton{
			spBtn(b.texts.T(loc, "bot.scan.link_btn", nil), "sp:ln:"+passID.String()),
			b.spBackRow(loc, "sp:v:"+passID.String()), b.spHomeRow(loc),
		})
	default:
		if editMsgID != nil {
			st.MsgID = *editMsgID
		}
		b.saveScannerPassState(ctx, id.Link.TelegramUserID, st, spStepEmail)
		b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, "bot.scan.email_q", map[string]any{"Name": Esc(st.Name)}), [][]models.InlineKeyboardButton{
			spBtn(b.texts.T(loc, "bot.scan.cancel_btn", nil), "sp:snd:"+passID.String()),
		})
	}
}

func (b *Bot) spSendEmail(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, st scannerPassDialog, text string) {
	loc := id.Locale()
	address := strings.TrimSpace(text)
	parsed, err := mail.ParseAddress(address)
	if st.PassID == nil {
		b.spExpired(ctx, chatID, editMsgID, loc)
		return
	}
	passID := *st.PassID
	if err != nil || parsed.Address != address {
		b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, "bot.scan.email_bad", nil), [][]models.InlineKeyboardButton{
			spBtn(b.texts.T(loc, "bot.scan.cancel_btn", nil), "sp:snd:"+passID.String()),
		})
		return
	}
	err = b.arena.SendScannerPassEmail(ctx, jwt, id.Current.OrgID, passID, address, st.Code, loc)
	switch {
	case err == nil:
		b.spShowReady(ctx, chatID, editMsgID, id, st, b.texts.T(loc, "bot.scan.email_sent", map[string]any{"Email": Esc(address)}))
	case APIErrorCode(err) == "scanner_pass.invalid_code":
		b.leaveScannerPass(ctx, id.Link.TelegramUserID)
		b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, "bot.scan.email_code", nil), [][]models.InlineKeyboardButton{
			spBtn(b.texts.T(loc, "bot.scan.link_btn", nil), "sp:ln:"+passID.String()), b.spHomeRow(loc),
		})
	default:
		b.saveScannerPassState(ctx, id.Link.TelegramUserID, st, spStepReady)
		b.spError(ctx, chatID, editMsgID, id, err, "sp:snd:"+passID.String())
	}
}

// spShowOff says that the controller does not work now, and offers the one step
// that changes it. A new link turns a controller on, so it is never made
// without being asked for by name.
func (b *Bot) spShowOff(ctx context.Context, chatID int64, editMsgID *int, id *Identity, pass ScannerPass, status string) {
	loc := id.Locale()
	pid := pass.Id.String()
	text := "<b>" + Esc(spName(pass)) + "</b>\n" + b.texts.T(loc, "bot.scan.note_"+status, nil)
	next := spBtn(b.texts.T(loc, "bot.scan.on_btn", nil), "sp:on:"+pid)
	if status == "closed" {
		next = spBtn(b.texts.T(loc, "bot.scan.cfg_btn", nil), "sp:cfg:"+pid)
	}
	b.spShow(ctx, chatID, editMsgID, text, [][]models.InlineKeyboardButton{next, b.spBackRow(loc, "sp:v:"+pid), b.spHomeRow(loc)})
}

// spNewLinkAsk asks what happens to the connected phone, and makes the link at
// once when there is none. turnOn is the press that says "turn on"; without it
// a controller that is off stays off.
func (b *Bot) spNewLinkAsk(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, passID uuid.UUID, turnOn bool) {
	loc := id.Locale()
	pass, err := b.arena.GetScannerPass(ctx, jwt, id.Current.OrgID, passID)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	status := spStatus(pass, time.Now())
	if status == "closed" || (status == "off" && !turnOn) {
		b.spShowOff(ctx, chatID, editMsgID, id, pass, status)
		return
	}
	if pass.Accepted == 0 {
		b.spNewLink(ctx, chatID, editMsgID, id, jwt, passID, false, turnOn)
		return
	}
	question, replace, keep := "bot.scan.link_q", "sp:lr:", "sp:lk:"
	if status == "off" {
		question, replace, keep = "bot.scan.link_q_off", "sp:onr:", "sp:onk:"
	}
	b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, question, map[string]any{
		"Name": Esc(spName(pass)), "N": pass.Accepted, "Total": pass.MaxDevices,
	}), [][]models.InlineKeyboardButton{
		spBtn(b.texts.T(loc, "bot.scan.link_replace_btn", nil), replace+passID.String()),
		spBtn(b.texts.T(loc, "bot.scan.link_keep_btn", nil), keep+passID.String()),
		b.spBackRow(loc, "sp:v:"+passID.String()), b.spHomeRow(loc),
	})
}

// spNewLink makes a new link and shows its ready screen. A controller that is
// off is turned on only with turnOn.
func (b *Bot) spNewLink(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, passID uuid.UUID, replace, turnOn bool) {
	if !turnOn {
		// An older screen: the controller may be off by now.
		pass, err := b.arena.GetScannerPass(ctx, jwt, id.Current.OrgID, passID)
		if err != nil {
			b.spError(ctx, chatID, editMsgID, id, err, "home")
			return
		}
		if status := spStatus(pass, time.Now()); status != "on" {
			b.spShowOff(ctx, chatID, editMsgID, id, pass, status)
			return
		}
	}
	link, err := b.arena.LinkScannerPass(ctx, jwt, id.Current.OrgID, passID, replace)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "sp:v:"+passID.String())
		return
	}
	pass, err := b.arena.GetScannerPass(ctx, jwt, id.Current.OrgID, passID)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	st := scannerPassDialog{OrgID: id.Current.OrgID, PassID: &passID, Name: spName(pass), Code: link.Code, Link: link.Link,
		Standing: pass.Kind == spKindStanding, Phones: pass.MaxDevices}
	if ev, ok := spPassEvent(pass); ok && !st.Standing {
		st.EventID = ev
	}
	b.spDeliver(ctx, chatID, editMsgID, id, st, link.QrPng, b.texts.T(id.Locale(), "bot.scan.link_done", nil))
}
