package eventbot

// scanner_passes.go — "Controllers" of the bot (spec 69, MA-12; spec 75,
// section 6). One controller is one link for one phone, with a name. A one-off
// controller checks the chosen dates, a permanent one every date of the
// organization. The rules (dates, windows, the phone limit, what a closed pass
// still does) are arena-api's: the bot reads the answers and says the refusals
// in words.
//
// The dialog keeps ONE bot_dialogs row of kind "scanner_pass". Presses are
// "sp:<kind>:<arg>". A press that names an event, a date, a pass or a phone
// carries that one UUID and works after the dialog ran out.
//
// The lists (this file):
//
//	sp:h                controllers of the organization   sp:st  permanent ones
//	sp:s:<session>      one date                          sp:l:<event>  one event
//	sp:hide|askshow|show:<event>  visitors' names in the scanner of the event
//
// Adding, sending and e-mail (scanner_pass_add.go):
//
//	sp:add              what for                          sp:pick  which event
//	sp:n:<event>        one-off or permanent              sp:a:<session>  the same for a date
//	sp:ne:<event> sp:nd:<session> sp:ns  ask the name     sp:u:<1|3|12|d|0>  the term
//	sp:cd:<calendar>    the calendar of the term          sp:snd:<pass>  send
//	sp:ln:<pass>        a new link                        sp:lk|lr:<pass>  keep or replace the phone
//	sp:em:<pass>        send by e-mail
//
// One controller (scanner_pass_card.go):
//
//	sp:v:<pass>         the screen                        sp:cfg:<pass>  settings
//	sp:off:<pass>       turn off (sp:offyes)              sp:ex:<pass>:<hours>  extend
//	sp:tm:<pass>        the term of a permanent one       sp:gn:<pass>:<0|1>  guest names
//	sp:dt:<pass>        the dates (sp:t:<i>, sp:ds)       sp:en:<pass>  the entrance (scanner_pass_scope.go)
//	sp:dv:<pass>        the phones                        sp:rv:<device>  remove a phone
//
// The person's own phone (scanner_app_devices.go): sp:me, sp:pc, sp:md.
//
// The buttons of a reminder name the organization, since the person may be
// working in another one: sp:rh, sp:ra, sp:rp (the Callback functions below).

import (
	"context"
	"encoding/base64"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"
)

const scannerPassDialogKind = "scanner_pass"

// The dialog's steps. spStepName, spStepTermDate and spStepEmail take typed
// text.
const (
	spStepName     = "name"     // waits for the typed name of a new controller
	spStepTerm     = "term"     // the term of a permanent controller is asked
	spStepTermDate = "termdate" // the calendar of the term
	spStepBusy     = "busy"     // the controller is being made: a second press does nothing
	spStepReady    = "ready"    // the link is held, to be sent
	spStepEmail    = "email"    // waits for the address
	spStepDates    = "dates"    // the dates of an existing pass are being changed
)

const (
	spMaxNameRunes = 80 // scanner_passes.controller_name, as the API
	spMaxDates     = 50 // dates of one event a controller is added for
	spListMax      = 10 // passes shown on the screen of an event
	spListDates    = 20 // date buttons on the controllers screen
)

// spExtendHours are the "extend" buttons of a one-off controller.
var spExtendHours = []int{2, 6}

var scannerPassKeys = []string{
	"bot.scan.ctrl_btn", "bot.scan.app_btn",
	"bot.scan.home_text", "bot.scan.home_none", "bot.scan.date_btn", "bot.scan.standing_btn", "bot.scan.new_btn", "bot.scan.pair_btn", "bot.scan.list_btn",
	"bot.scan.standing_text", "bot.scan.standing_none",
	"bot.scan.date_text", "bot.scan.date_none", "bot.scan.date_gone", "bot.scan.date_standing", "bot.scan.new_date_btn",
	"bot.scan.list_head", "bot.scan.list_empty", "bot.scan.list_more", "bot.scan.list_date",
	"bot.scan.ctl_line", "bot.scan.kind_once", "bot.scan.kind_standing", "bot.scan.phone_on", "bot.scan.phone_off", "bot.scan.phone_seen", "bot.scan.advice",
	"bot.scan.cancel_btn",
	"bot.scan.add_q", "bot.scan.add_event_btn", "bot.scan.kind_q", "bot.scan.kind_event_btn", "bot.scan.kind_date_btn", "bot.scan.kind_standing_btn",
	"bot.scan.pick_q", "bot.scan.dates_none",
	"bot.scan.name_q_event", "bot.scan.name_q_date", "bot.scan.name_q_standing", "bot.scan.name_all_dates",
	"bot.scan.err_label_empty", "bot.scan.err_label_long",
	"bot.scan.term_q", "bot.scan.term_1m", "bot.scan.term_3m", "bot.scan.term_1y", "bot.scan.term_date", "bot.scan.term_none",
	"bot.scan.termdate_q",
	"bot.scan.created", "bot.scan.link_text", "bot.scan.link_done", "bot.scan.share_text",
	"bot.scan.send_btn", "bot.scan.send_tg_btn", "bot.scan.send_wa_btn", "bot.scan.send_mail_btn", "bot.scan.another_btn", "bot.scan.name_btn",
	"bot.scan.link_btn", "bot.scan.link_q", "bot.scan.link_keep_btn", "bot.scan.link_replace_btn",
	"bot.scan.email_q", "bot.scan.email_bad", "bot.scan.email_sent", "bot.scan.email_gone", "bot.scan.email_limit", "bot.scan.email_code",
	"bot.scan.st_on", "bot.scan.st_off", "bot.scan.st_closed",
	"bot.scan.line", "bot.scan.line_window", "bot.scan.line_phones", "bot.scan.line_dates", "bot.scan.line_term", "bot.scan.line_noterm",
	"bot.scan.note_off", "bot.scan.note_closed",
	"bot.scan.off_btn", "bot.scan.cfg_btn", "bot.scan.devs_btn", "bot.scan.back_card_btn",
	"bot.scan.confirm_off", "bot.scan.confirm_remove", "bot.scan.confirm_no", "bot.scan.confirm_yes", "bot.scan.off_done",
	"bot.scan.cfg_text", "bot.scan.cfg_dates_btn", "bot.scan.cfg_dates", "bot.scan.cfg_entry", "bot.scan.cfg_ext", "bot.scan.cfg_noext", "bot.scan.cfg_term_btn", "bot.scan.cfg_term",
	"bot.scan.cfg_names", "bot.scan.cfg_names_on_btn", "bot.scan.cfg_names_off_btn", "bot.scan.cfg_standing",
	"bot.scan.ext2_btn", "bot.scan.ext6_btn", "bot.scan.ext_done", "bot.scan.ext_none", "bot.scan.saved",
	"bot.scan.dates_q", "bot.scan.dates_save_btn", "bot.scan.err_dates_none", "bot.scan.err_dates_entry",
	"bot.scan.devs_head", "bot.scan.devs_none", "bot.scan.dev_line", "bot.scan.dev_never", "bot.scan.dev_unnamed",
	"bot.scan.dev_remove_btn", "bot.scan.dev_removed",
	"bot.scan.err_revoked", "bot.scan.err_window_ended", "bot.scan.err_window", "bot.scan.err_session", "bot.scan.err_membership",
	"bot.scan.gone", "bot.scan.dev_gone",
	"bot.scan.app_text", "bot.scan.app_pair_btn", "bot.scan.app_devs_btn", "bot.scan.app_code_text", "bot.scan.app_code_sent", "bot.scan.pair_need_member",
	"bot.scan.mydev_head", "bot.scan.mydev_none", "bot.scan.mydev_removed",
}

func init() { MessageKeys = append(MessageKeys, scannerPassKeys...) }

// ─── who may ──────────────────────────────────────────────────────────────────

// hasOwnScanRole reports whether the person's REAL membership in the current
// organization is owner or manager: what pairing the own phone needs.
func hasOwnScanRole(id *Identity) bool {
	if id == nil || id.Current == nil {
		return false
	}
	role := id.Current.Role
	if id.Superadmin { // the superadmin's list is synthetic owners: look at the real membership
		role = id.OwnRoles[id.Current.OrgID]
	}
	return role == membershipRoleOwner || role == membershipRoleManager
}

// canScannerPasses reports whether the person sees the controllers
// (scanner_pass.manage): the owner and the manager of the organization, and a
// platform superadmin in any organization. The API still decides every call.
func canScannerPasses(id *Identity) bool {
	if id == nil || id.Current == nil {
		return false
	}
	return id.Superadmin || hasOwnScanRole(id)
}

// ─── the buttons of a reminder (spec 75, section 5) ───────────────────────────

// A Telegram button carries at most 64 bytes, so the two UUIDs of a reminder
// button are written as 22 characters each.
func spShort(id uuid.UUID) string { return base64.RawURLEncoding.EncodeToString(id[:]) }

func spParseShort(s string) (uuid.UUID, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return uuid.Nil, false
	}
	id, err := uuid.FromBytes(raw)
	return id, err == nil
}

// ControllersCallback opens the controllers screen of an organization.
func ControllersCallback(orgID uuid.UUID) string { return "sp:rh:" + spShort(orgID) }

// AddControllerCallback adds a controller for one date.
func AddControllerCallback(orgID, sessionID uuid.UUID) string {
	return "sp:ra:" + spShort(orgID) + ":" + spShort(sessionID)
}

// ConnectPhoneCallback makes the link of the person's own phone.
func ConnectPhoneCallback(orgID uuid.UUID) string { return "sp:rp:" + spShort(orgID) }

// ─── the dialog ───────────────────────────────────────────────────────────────

// spSess is one date on offer; On is the switch.
type spSess struct {
	ID    uuid.UUID `json:"id"`
	Label string    `json:"label"`
	On    bool      `json:"on"`
}

// scannerPassDialog is the dialog's state.
type scannerPassDialog struct {
	OrgID uuid.UUID `json:"org_id"`
	MsgID int       `json:"msg_id,omitempty"`

	// Who is being added, and for what: a permanent controller, a date
	// (SessionID), or the upcoming dates of an event (EventID alone).
	Standing   bool        `json:"standing,omitempty"`
	EventID    uuid.UUID   `json:"event_id,omitempty"`
	SessionID  uuid.UUID   `json:"session_id,omitempty"`
	SessionIDs []uuid.UUID `json:"session_ids,omitempty"`
	Subject    string      `json:"subject,omitempty"` // the event's name, or a date
	AllDates   bool        `json:"all_dates,omitempty"`
	Tz         string      `json:"tz,omitempty"`
	Name       string      `json:"name,omitempty"`
	Cal        *Draft      `json:"cal,omitempty"`

	// The ready screen: the link held for sending.
	Code string `json:"code,omitempty"`
	Link string `json:"link,omitempty"`

	// PassID is set on the ready screen and while a pass is being changed.
	PassID   *uuid.UUID  `json:"pass_id,omitempty"`
	Sessions []spSess    `json:"sessions,omitempty"` // the dates of the pass being changed
	Entrance *spEntrance `json:"entrance,omitempty"`
}

func (b *Bot) loadScannerPassState(ctx context.Context, tg int64, orgID uuid.UUID) (st scannerPassDialog, step string, found bool) {
	step, found, _, err := b.dialogs.Load(ctx, tg, scannerPassDialogKind, &st)
	if err != nil {
		b.logger.Error("eventbot: scanner pass dialog load failed", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
		return scannerPassDialog{OrgID: orgID}, "", false
	}
	if !found || st.OrgID != orgID {
		return scannerPassDialog{OrgID: orgID}, "", false
	}
	return st, step, true
}

func (b *Bot) saveScannerPassState(ctx context.Context, tg int64, st scannerPassDialog, step string) {
	orgID := st.OrgID
	if err := b.dialogs.Save(ctx, tg, &orgID, scannerPassDialogKind, step, st, dialogTTL); err != nil {
		b.logger.Error("eventbot: scanner pass dialog save failed", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
	}
}

func (b *Bot) leaveScannerPass(ctx context.Context, tg int64) {
	if err := b.dialogs.Delete(ctx, tg, scannerPassDialogKind); err != nil {
		b.logger.Warn("eventbot: scanner pass dialog clear failed", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
	}
}

// spDialogMsg is the message a typed answer redraws.
func spDialogMsg(st scannerPassDialog) *int {
	if st.MsgID == 0 {
		return nil
	}
	m := st.MsgID
	return &m
}

// spEndTyping ends a question that waits for typed text. The link of a ready
// screen stays, so it can still be sent.
func (b *Bot) spEndTyping(ctx context.Context, tg int64, orgID uuid.UUID) {
	st, step, found := b.loadScannerPassState(ctx, tg, orgID)
	switch {
	case !found || step == spStepReady:
	case step == spStepEmail:
		b.saveScannerPassState(ctx, tg, st, spStepReady)
	default:
		b.leaveScannerPass(ctx, tg)
	}
}

// spBtn helps to write keyboards: one button per row.
func spBtn(text, data string) []models.InlineKeyboardButton {
	return []models.InlineKeyboardButton{{Text: text, CallbackData: data}}
}

func (b *Bot) spHomeRow(loc string) []models.InlineKeyboardButton {
	return spBtn(b.texts.T(loc, "bot.btn_home", nil), "home")
}

func (b *Bot) spBackRow(loc, data string) []models.InlineKeyboardButton {
	return spBtn("« "+b.texts.T(loc, "bot.btn_back", nil), data)
}

func (b *Bot) spShow(ctx context.Context, chatID int64, editMsgID *int, text string, rows [][]models.InlineKeyboardButton) {
	b.reply(ctx, chatID, editMsgID, clipMessage(text, maxMessageRunes), &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (b *Bot) spExpired(ctx context.Context, chatID int64, editMsgID *int, loc string) {
	b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, "bot.dialog_expired", nil), [][]models.InlineKeyboardButton{
		spBtn(b.texts.T(loc, "bot.scan.ctrl_btn", nil), "sp:h"), b.spHomeRow(loc),
	})
}

// spLock holds the lock of one person's presses and returns its release.
func (b *Bot) spLock(tg int64) func() {
	return b.spLocks.lock(uuid.NewSHA1(uuid.NameSpaceOID, []byte("sp:"+strconv.FormatInt(tg, 10))))
}

// ─── the press router ─────────────────────────────────────────────────────────

// scannerPassCallback handles every "sp:<data>" press.
func (b *Bot) scannerPassCallback(ctx context.Context, chatID int64, msgID int, from *models.User, data string) {
	kind, arg, _ := strings.Cut(data, ":")
	if kind == "rh" || kind == "ra" || kind == "rp" {
		b.spReminderPress(ctx, chatID, msgID, from, kind, arg)
		return
	}
	id, jwt, ok := b.ecIdentity(ctx, chatID, &msgID, from)
	if !ok {
		return
	}
	b.spRoute(ctx, chatID, msgID, from, id, jwt, data)
}

// spReminderPress handles a button of a reminder, which names its organization.
func (b *Bot) spReminderPress(ctx context.Context, chatID int64, msgID int, from *models.User, kind, arg string) {
	id, jwt, err := b.resolveIdentity(ctx, from.ID)
	if err != nil {
		b.replyIdentityError(ctx, chatID, from, err)
		return
	}
	b.spReminder(ctx, chatID, msgID, from, id, jwt, kind, arg)
}

// spReminder moves the person to the organization of the reminder and opens
// what its button says.
func (b *Bot) spReminder(ctx context.Context, chatID int64, msgID int, from *models.User, id *Identity, jwt, kind, arg string) {
	first, second, _ := strings.Cut(arg, ":")
	orgID, ok := spParseShort(first)
	if !ok {
		return
	}
	data := "h"
	switch kind {
	case "rp":
		data = "pc"
	case "ra":
		sessionID, ok := spParseShort(second)
		if !ok {
			return
		}
		data = "a:" + sessionID.String()
	}
	if id.Current == nil || id.Current.OrgID != orgID {
		var found *Membership
		for i := range id.Memberships {
			if id.Memberships[i].OrgID == orgID {
				found = &id.Memberships[i]
				break
			}
		}
		if found == nil {
			b.spShow(ctx, chatID, &msgID, b.texts.T(id.Locale(), "bot.ec.no_rights", nil), [][]models.InlineKeyboardButton{b.spHomeRow(id.Locale())})
			return
		}
		id.Current = found
		if b.queries != nil {
			if err := b.queries.SetBotTelegramLinkCurrentOrg(ctx, from.ID, &orgID); err != nil {
				b.logger.Warn("eventbot: current organization not remembered", slog.Int64("telegram_user_id", from.ID), slog.String("error", err.Error()))
			}
			b.an.forget(from.ID)
		}
	}
	b.spRoute(ctx, chatID, msgID, from, id, jwt, data)
}

// spRoute is a press of a resolved person.
func (b *Bot) spRoute(ctx context.Context, chatID int64, msgID int, from *models.User, id *Identity, jwt, data string) {
	loc := id.Locale()
	e := &msgID
	if !canScannerPasses(id) {
		b.spShow(ctx, chatID, e, b.texts.T(loc, "bot.ec.no_rights", nil), [][]models.InlineKeyboardButton{b.spHomeRow(loc)})
		return
	}
	kind, arg, _ := strings.Cut(data, ":")
	// The presses that read the dialog run one at a time: the second tap of a
	// double tap waits and then finds the step already taken.
	switch kind {
	case "u", "cd":
		defer b.spLock(from.ID)()
		b.spTermPress(ctx, chatID, msgID, from, id, jwt, kind, arg)
		return
	case "t", "ds":
		defer b.spLock(from.ID)()
		b.spDatesPress(ctx, chatID, msgID, from, id, jwt, kind, arg)
		return
	case "c", "ca", "sm", "cm", "ok":
		defer b.spLock(from.ID)()
		b.spEntrancePress(ctx, chatID, e, id, jwt, kind, arg)
		return
	case "snd", "em":
		defer b.spLock(from.ID)()
		if passID, err := uuid.Parse(arg); err == nil {
			b.spSendPress(ctx, chatID, e, id, jwt, kind, passID)
		}
		return
	}
	// Every other press ends a question that waits for typed text.
	b.spEndTyping(ctx, from.ID, id.Current.OrgID)

	argID, argErr := uuid.Parse(arg)
	switch kind {
	case "h":
		b.spHome(ctx, chatID, e, id, jwt, "")
	case "st":
		b.spStanding(ctx, chatID, e, id, jwt)
	case "add":
		b.spAddChoice(ctx, chatID, e, loc)
	case "pick":
		b.spPickEvent(ctx, chatID, e, id, jwt)
	case "ns":
		b.spStartStanding(ctx, chatID, e, id, jwt)
	case "me":
		b.spShowApp(ctx, chatID, e, id, "")
	case "pc":
		b.spPairMyPhone(ctx, chatID, e, id, jwt)
	case "md":
		b.spShowMyDevices(ctx, chatID, e, id, jwt, "")
	case "ex":
		pass, hours, _ := strings.Cut(arg, ":")
		passID, err := uuid.Parse(pass)
		h, herr := strconv.Atoi(hours)
		if err != nil || herr != nil || (h != spExtendHours[0] && h != spExtendHours[1]) {
			return
		}
		b.spExtend(ctx, chatID, e, id, jwt, passID, h)
	case "gn":
		pass, on, _ := strings.Cut(arg, ":")
		if passID, err := uuid.Parse(pass); err == nil {
			b.spGuestNames(ctx, chatID, e, id, jwt, passID, on == "1")
		}
	default:
		if argErr != nil {
			// A button of an older screen (a phone count, "Next").
			if kind == "d" || kind == "nx" || kind == "cg" || kind == "bk" {
				b.spExpired(ctx, chatID, e, loc)
			}
			return
		}
		b.spIDPress(ctx, chatID, msgID, from, id, jwt, kind, argID)
	}
}

// spIDPress handles the presses that name one thing.
func (b *Bot) spIDPress(ctx context.Context, chatID int64, msgID int, from *models.User, id *Identity, jwt, kind string, argID uuid.UUID) {
	e := &msgID
	switch kind {
	case "l", "x":
		b.spList(ctx, chatID, e, id, jwt, argID, "")
	case "s":
		b.spDateScreen(ctx, chatID, e, id, jwt, argID)
	case "n":
		b.spKindForEvent(ctx, chatID, e, id, jwt, argID)
	case "a":
		b.spKindForDate(ctx, chatID, e, id, jwt, argID)
	case "ne":
		b.spStartEvent(ctx, chatID, e, id, jwt, argID)
	case "nd":
		b.spStartDate(ctx, chatID, e, id, jwt, argID)
	case "v":
		b.spShowCard(ctx, chatID, e, id, jwt, argID, "")
	case "cfg":
		b.spSettings(ctx, chatID, e, id, jwt, argID, "")
	case "off":
		loc := id.Locale()
		b.spConfirmChange(ctx, chatID, e, loc, "bot.scan.confirm_off", "sp:offyes:"+argID.String(), "sp:v:"+argID.String())
	case "offyes":
		b.spTurnOff(ctx, chatID, e, id, jwt, argID)
	case "ln":
		b.spNewLinkAsk(ctx, chatID, e, id, jwt, argID)
	case "lk", "lr":
		defer b.spLock(from.ID)()
		b.spNewLink(ctx, chatID, e, id, jwt, argID, kind == "lr")
	case "tm":
		b.spTermOfPass(ctx, chatID, e, id, jwt, argID)
	case "dt":
		defer b.spLock(from.ID)()
		b.spOpenDates(ctx, chatID, e, id, jwt, argID)
	case "en":
		defer b.spLock(from.ID)()
		b.spOpenEntrance(ctx, chatID, e, id, jwt, argID, "")
	case "dv":
		b.spShowPassDevices(ctx, chatID, e, id, jwt, argID, "")
	case "rv", "rvyes":
		b.spRemoveDevice(ctx, chatID, e, id, jwt, argID, kind == "rvyes")
	case "hide", "askshow", "show":
		b.spPrivacy(ctx, chatID, e, id, jwt, kind, argID)
	}
}

func (b *Bot) spPrivacy(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt, kind string, eventID uuid.UUID) {
	loc := id.Locale()
	arg := eventID.String()
	if kind == "askshow" {
		b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, "bot.scan.privacy_confirm", nil), [][]models.InlineKeyboardButton{
			spBtn(b.texts.T(loc, "bot.scan.privacy_show", nil), "sp:show:"+arg),
			spBtn(b.texts.T(loc, "bot.scan.cancel_btn", nil), "sp:l:"+arg),
		})
		return
	}
	enabled := kind == "hide"
	if _, err := b.arena.ScannerPrivacy(ctx, jwt, id.Current.OrgID, eventID, &enabled); err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "sp:l:"+arg)
		return
	}
	b.spList(ctx, chatID, editMsgID, id, jwt, eventID, "")
}

// ─── the lists ────────────────────────────────────────────────────────────────

// spStatus is "on", "off" (turned off by a person) or "closed" (the window is over).
func spStatus(p ScannerPass, now time.Time) string {
	switch {
	case p.RevokedAt != nil:
		return "off"
	case p.State != nil && *p.State == "closed":
		return "closed"
	case p.ValidUntil != nil && !now.Before(*p.ValidUntil):
		return "closed"
	}
	return "on"
}

// spName is the controller's name; a pass made before spec 75 has a label only.
func spName(p ScannerPass) string {
	if p.ControllerName != nil && strings.TrimSpace(*p.ControllerName) != "" {
		return *p.ControllerName
	}
	return p.Label
}

// spPhoneState says whether the controller's phone is connected and when it was
// last heard of.
func (b *Bot) spPhoneState(loc string, c ScannerController, tz string) string {
	switch {
	case c.PhonesConnected == 0:
		return b.texts.T(loc, "bot.scan.phone_off", nil)
	case c.LastSeenAt == nil:
		return b.texts.T(loc, "bot.scan.phone_on", nil)
	}
	return b.texts.T(loc, "bot.scan.phone_seen", map[string]any{"When": FormatWhen(*c.LastSeenAt, tz)})
}

// spControllerLines writes one line for each controller and returns its buttons.
func (b *Bot) spControllerLines(loc string, list []ScannerController, tz string) (string, [][]models.InlineKeyboardButton) {
	var text strings.Builder
	var rows [][]models.InlineKeyboardButton
	for _, c := range list {
		kind, mark := "bot.scan.kind_once", "👤 "
		if c.Kind == spKindStanding {
			kind, mark = "bot.scan.kind_standing", "⭐ "
		}
		text.WriteString("\n" + mark + b.texts.T(loc, "bot.scan.ctl_line", map[string]any{
			"Name": Esc(c.Name), "Label": b.texts.T(loc, kind, nil), "State": b.spPhoneState(loc, c, tz),
		}))
		rows = append(rows, spBtn(mark+truncate(c.Name, 40), "sp:v:"+c.PassID.String()))
	}
	return text.String(), rows
}

// spHome is the controllers screen of the organization.
func (b *Bot) spHome(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt, note string) {
	loc := id.Locale()
	ov, err := b.arena.ScannerOverview(ctx, jwt, id.Current.OrgID, nil)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "mn:door")
		return
	}
	text := note + b.texts.T(loc, "bot.scan.home_text", nil)
	var rows [][]models.InlineKeyboardButton
	if len(ov.Sessions) == 0 {
		text += "\n\n" + b.texts.T(loc, "bot.scan.home_none", nil)
	}
	for i, s := range ov.Sessions {
		if i >= spListDates {
			break
		}
		rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.date_btn", map[string]any{
			"When": shortDayTime(s.StartAt, s.Timezone), "Name": truncate(s.EventName, 30), "N": s.PhonesConnected,
		}), "sp:s:"+s.SessionID.String()))
	}
	rows = append(rows,
		spBtn(b.texts.T(loc, "bot.scan.standing_btn", map[string]any{"N": len(ov.Standing)}), "sp:st"),
		spBtn(b.texts.T(loc, "bot.scan.new_btn", nil), "sp:add"),
		spBtn(b.texts.T(loc, "bot.scan.pair_btn", nil), "sp:pc"),
		b.spBackRow(loc, "mn:door"), b.spHomeRow(loc))
	b.spShow(ctx, chatID, editMsgID, text, rows)
}

// shortDayTime is "30.12 19:00" in the venue's zone.
func shortDayTime(t time.Time, tz string) string {
	full := FormatWhen(t, tz) // "02.01.2006 15:04", with " UTC" without a zone
	if len(full) >= 16 {
		return full[:5] + full[10:]
	}
	return full
}

func (b *Bot) spStanding(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string) {
	loc := id.Locale()
	ov, err := b.arena.ScannerOverview(ctx, jwt, id.Current.OrgID, nil)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "sp:h")
		return
	}
	tz := ""
	if len(ov.Sessions) > 0 {
		tz = ov.Sessions[0].Timezone
	}
	text := b.texts.T(loc, "bot.scan.standing_text", nil)
	lines, rows := b.spControllerLines(loc, ov.Standing, tz)
	if len(ov.Standing) == 0 {
		text += "\n\n" + b.texts.T(loc, "bot.scan.standing_none", nil)
	} else {
		text += "\n" + lines
	}
	rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.new_btn", nil), "sp:ns"), b.spBackRow(loc, "sp:h"), b.spHomeRow(loc))
	b.spShow(ctx, chatID, editMsgID, text, rows)
}

// spFindDate finds an upcoming date in the overview.
func spFindDate(ov ScannerOverview, sessionID uuid.UUID) (ScannerOverviewDate, bool) {
	for _, s := range ov.Sessions {
		if s.SessionID == sessionID {
			return s, true
		}
	}
	return ScannerOverviewDate{}, false
}

// spReadDate reads one upcoming date, answering the screen itself when it cannot.
func (b *Bot) spReadDate(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, sessionID uuid.UUID) (ScannerOverviewDate, ScannerOverview, bool) {
	loc := id.Locale()
	ov, err := b.arena.ScannerOverview(ctx, jwt, id.Current.OrgID, nil)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "sp:h")
		return ScannerOverviewDate{}, ov, false
	}
	d, found := spFindDate(ov, sessionID)
	if !found {
		b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, "bot.scan.date_gone", nil), [][]models.InlineKeyboardButton{
			b.spBackRow(loc, "sp:h"), b.spHomeRow(loc),
		})
		return ScannerOverviewDate{}, ov, false
	}
	return d, ov, true
}

func (b *Bot) spDateScreen(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, sessionID uuid.UUID) {
	loc := id.Locale()
	d, ov, ok := b.spReadDate(ctx, chatID, editMsgID, id, jwt, sessionID)
	if !ok {
		return
	}
	text := b.texts.T(loc, "bot.scan.date_text", map[string]any{
		"Name": Esc(d.EventName), "When": FormatWhen(d.StartAt, d.Timezone), "Venue": Esc(d.VenueName),
		"N": d.PhonesConnected, "Total": d.TicketsTotal,
	})
	lines, rows := b.spControllerLines(loc, d.Controllers, d.Timezone)
	if len(d.Controllers) == 0 {
		text += "\n\n" + b.texts.T(loc, "bot.scan.date_none", nil)
	} else {
		text += "\n" + lines
	}
	if len(ov.Standing) > 0 {
		standing, standingRows := b.spControllerLines(loc, ov.Standing, d.Timezone)
		text += "\n\n" + b.texts.T(loc, "bot.scan.date_standing", nil) + standing
		rows = append(rows, standingRows...)
	}
	if d.PhonesConnected < 2 {
		text += "\n\n" + b.texts.T(loc, "bot.scan.advice", nil)
	}
	rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.new_date_btn", nil), "sp:a:"+sessionID.String()),
		b.spBackRow(loc, "sp:h"), b.spHomeRow(loc))
	b.spShow(ctx, chatID, editMsgID, text, rows)
}

// spTimezone is the zone of the venue of the pass's first date, or of the
// nearest date of the organization for a permanent controller; "" when it
// cannot be read (the times are then shown in UTC and say so).
func (b *Bot) spTimezone(ctx context.Context, jwt string, id *Identity, p ScannerPass) string {
	if p.Kind == spKindStanding {
		return b.spOrgTimezone(ctx, jwt, id)
	}
	if len(p.Sessions) == 0 {
		return ""
	}
	sum, err := b.arena.SessionSummary(ctx, jwt, id.Current.OrgID, p.Sessions[0].SessionId)
	if err != nil || sum.Session.VenueTimezone == nil {
		return ""
	}
	return *sum.Session.VenueTimezone
}

func (b *Bot) spOrgTimezone(ctx context.Context, jwt string, id *Identity) string {
	ov, err := b.arena.ScannerOverview(ctx, jwt, id.Current.OrgID, nil)
	if err != nil || len(ov.Sessions) == 0 {
		return ""
	}
	return ov.Sessions[0].Timezone
}

// spWindow is the pass's window as "from to until" in the venue's zone, or ""
// for a pass without one.
func (b *Bot) spWindow(loc string, p ScannerPass, tz string) string {
	if p.ValidFrom == nil || p.ValidUntil == nil {
		return ""
	}
	return b.texts.T(loc, "bot.scan.line_window", map[string]any{"When": FormatWhen(*p.ValidFrom, tz), "Until": FormatWhen(*p.ValidUntil, tz)})
}

func (b *Bot) spStateText(loc, status string) string {
	return b.texts.T(loc, "bot.scan.st_"+status, nil)
}

// spList draws the controllers of one event.
func (b *Bot) spList(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, eventID uuid.UUID, note string) {
	loc := id.Locale()
	orgID := id.Current.OrgID
	event, err := b.cardEvent(ctx, jwt, orgID, eventID)
	if err != nil {
		b.ecError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	passes, err := b.arena.ListScannerPasses(ctx, jwt, orgID, &eventID)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "ec:o:"+eventID.String())
		return
	}
	ov, err := b.arena.ScannerOverview(ctx, jwt, orgID, &eventID)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "ec:o:"+eventID.String())
		return
	}
	now := time.Now()
	text := note + b.texts.T(loc, "bot.scan.list_head", map[string]any{"Name": Esc(event.Name)})
	tz, few := "", false
	for _, d := range ov.Sessions {
		tz = d.Timezone
		few = few || d.PhonesConnected < 2
		text += "\n" + b.texts.T(loc, "bot.scan.list_date", map[string]any{"When": FormatWhen(d.StartAt, d.Timezone), "N": d.PhonesConnected})
	}
	// The permanent controllers come from the overview; the list may carry them
	// too, so they are not shown twice.
	shown := make([]ScannerPass, 0, len(passes))
	for _, p := range passes {
		if p.Kind != spKindStanding {
			shown = append(shown, p)
		}
	}
	more := 0
	if len(shown) > spListMax {
		more = len(shown) - spListMax
		shown = shown[:spListMax]
	}
	var rows [][]models.InlineKeyboardButton
	if len(shown) == 0 && len(ov.Standing) == 0 {
		text += "\n\n" + b.texts.T(loc, "bot.scan.list_empty", nil)
	}
	if len(shown) > 0 {
		text += "\n"
	}
	for _, p := range shown {
		status := b.spStateText(loc, spStatus(p, now))
		text += "\n👤 " + b.texts.T(loc, "bot.scan.line", map[string]any{"Label": Esc(spName(p)), "State": status}) +
			" · " + b.texts.T(loc, "bot.scan.line_phones", map[string]any{"N": p.Accepted, "Total": p.MaxDevices})
		rows = append(rows, spBtn(truncate(spName(p), 40)+" · "+status, "sp:v:"+p.Id.String()))
	}
	if len(ov.Standing) > 0 {
		lines, standingRows := b.spControllerLines(loc, ov.Standing, tz)
		text += "\n" + lines
		rows = append(rows, standingRows...)
	}
	if more > 0 {
		text += "\n\n" + b.texts.T(loc, "bot.scan.list_more", map[string]any{"Count": more})
	}
	if few {
		text += "\n\n" + b.texts.T(loc, "bot.scan.advice", nil)
	}
	rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.new_btn", nil), "sp:n:"+eventID.String()))
	text += "\n\n🔒 " + b.texts.T(loc, "bot.scan.privacy_title", nil) + "\n"
	if hidden, privacyErr := b.arena.ScannerPrivacy(ctx, jwt, orgID, eventID, nil); privacyErr != nil {
		text += b.texts.T(loc, "bot.scan.privacy_error", nil)
		rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.privacy_retry", nil), "sp:l:"+eventID.String()))
	} else if hidden {
		text += b.texts.T(loc, "bot.scan.privacy_on", nil)
		rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.privacy_show", nil), "sp:askshow:"+eventID.String()))
	} else {
		text += b.texts.T(loc, "bot.scan.privacy_off", nil)
		rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.privacy_hide", nil), "sp:hide:"+eventID.String()))
	}
	rows = append(rows, b.cardBackRows(loc, eventID)...)
	b.spShow(ctx, chatID, editMsgID, text, rows)
}

// ─── refusals ─────────────────────────────────────────────────────────────────

// spError answers a failed call: the refusals the bot has words for first,
// the standard screens for the rest. back is the callback of the one button.
func (b *Bot) spError(ctx context.Context, chatID int64, editMsgID *int, id *Identity, err error, back string) {
	loc := id.Locale()
	key := ""
	switch APIErrorCode(err) {
	case "scanner_pass.not_found":
		key = "bot.scan.gone"
	case "scanner_pass.revoked":
		key = "bot.scan.err_revoked"
	case "scanner_pass.window_ended":
		key = "bot.scan.err_window_ended"
	case "scanner_pass.invalid_window":
		key = "bot.scan.err_window"
	case "scanner_pass.invalid_session":
		key = "bot.scan.err_session"
	case "scanner_pass.invalid_tier":
		key = "bot.scan.err_tier"
	case "scanner_pass.invalid":
		key = "bot.scan.err_invalid"
	case "scanner_pass.invalid_code":
		key = "bot.scan.email_code"
	case "scanner_pass.email_limit":
		key = "bot.scan.email_limit"
	case "scanner.membership_required":
		key = "bot.scan.err_membership"
	case "scanner.device_not_found":
		key = "bot.scan.dev_gone"
	}
	if key == "" {
		b.ecError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	rows := [][]models.InlineKeyboardButton{b.spHomeRow(loc)}
	if back != "" && back != "home" {
		rows = [][]models.InlineKeyboardButton{b.spBackRow(loc, back), b.spHomeRow(loc)}
	}
	b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, key, nil), rows)
}
