package eventbot

// sessions_dialog.go — the "Sessions" screens of an event: pick one date,
// MOVE it to another date and time, or CANCEL it (or the whole event).
//
// Moving a date is not adding one. The event card's "+ Date" creates a second
// session; this dialog rewrites the EXISTING session in place, so the tickets
// already sold stay in it and the event never shows two sessions. The change
// goes through PATCH of that session, whose server side
// (internal/platform/sessionchange) queues the buyers' letters in the same
// transaction — the bot therefore always shows the numbers first (the dry run
// GET .../change-impact), lets the organizer edit the message the buyers will
// read, and writes only after one explicit press.
//
// Unlike the event wizard this dialog is not a draft: every move or cancel is
// applied at once and cannot be "saved for later", so its state lives in
// memory for sesDialogTTL and a restart merely asks the person to open the
// sessions again. It reuses the wizard's calendar and typed-date confirmation
// (wizard_dates.go) through a throwaway Draft that carries only the venue
// zone, so a date can never be mistyped into the past.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesstate"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sessionchange"
)

// Dialog modes.
const (
	sesModeMove      = "move"
	sesModeCancel    = "cancel"
	sesModeCancelAll = "cancel_all"
)

// Dialog steps.
const (
	sesStepList    = "list"
	sesStepCard    = "card"
	sesStepDate    = "date"
	sesStepTime    = "time"
	sesStepConfirm = "confirm"
	// sesStepType is the last step of a CANCELLATION: the organizer has to
	// type the cancel word. A button press alone never cancels a session —
	// buyers are emailed and there is no undo.
	sesStepType  = "type"
	sesStepMsg   = "msg"
	sesStepEmail = "email"
	sesStepPhone = "phone"
	sesStepHide  = "hide"
	sesStepDone  = "done"
)

// sesItem is one session of the open event.
type sesItem struct {
	ID     uuid.UUID
	Start  time.Time
	Status string
	Tz     string
	Active int64 // live tickets; -1 when the summary could not be read
	Raw    openapi.SessionItem
}

func (i sesItem) cancelled() bool { return i.Status == "cancelled" }

// sesImpact is the dry run, merged over the sessions a cancel-all touches.
type sesImpact struct {
	Kinds      []string
	Orders     int
	Tickets    int
	NoAddress  int
	SiteOrders int
	Blocked    string
	Contact    openapi.OrganizerContact
	Default    string
	Old, New   string // formatted dates (move)
}

type sessionDialog struct {
	OrgID     uuid.UUID
	EventID   uuid.UUID
	EventName string
	Items     []sesItem
	Cur       int
	Mode      string
	Step      string
	// Cal is the throwaway draft the wizard's calendar runs on.
	Cal        *Draft
	Date, Time string // the chosen local date (YYYY-MM-DD) and time (HH:MM)
	// Message is the organizer's text for the buyers; MessageSet is true once
	// they edited or cleared it (until then it is the suggested default).
	Message    string
	MessageSet bool
	Impact     *sesImpact
	Email      string
	Phone      string
	MsgID      int
	// Result is what the last write reported, for the done screen.
	Result string
	// CanSales: the person may read sales figures, so the card offers the
	// summary and the export of the date (event_summary.go, event_csv.go).
	CanSales bool
	// SalesTo is the sales state the confirm screen offers (sessions_sales_state.go).
	SalesTo string
	// SalesCheck: the latest state change must reach WordPress sites, so the
	// card offers to ask whether it did.
	SalesCheck bool
	Handover   *handoverDialog
	// dropped is set by drop(); a dropped dialog is not written back.
	dropped bool
}

// sesDialogKind is the bot_dialogs kind of the Sessions dialog (EC-40).
const sesDialogKind = "sessions"

// sessionDialogs keeps the Sessions dialog in bot_dialogs (DialogStore), so a
// bot restart or a deploy no longer drops a move or a cancellation half-way.
// The handlers mutate the *sessionDialog they were given, so every entry
// point writes it back before each reply (saveBeforeReply) and once more when
// it is done (save), unless it dropped the dialog first.
type sessionDialogs struct {
	store DialogStore
}

func newSessionDialogs(store DialogStore) *sessionDialogs {
	return &sessionDialogs{store: store}
}

// put stores a fresh dialog and starts its 30 minutes.
func (s *sessionDialogs) put(ctx context.Context, id int64, d *sessionDialog) {
	d.dropped = false
	s.save(ctx, id, d)
}

// save writes the dialog back and slides its expiry. A dropped dialog stays
// gone.
func (s *sessionDialogs) save(ctx context.Context, id int64, d *sessionDialog) {
	if d == nil || d.dropped {
		return
	}
	org := d.OrgID
	if err := s.store.Save(ctx, id, &org, sesDialogKind, d.Step, d, dialogTTL); err != nil {
		slog.Default().Error("sessions dialog: save failed", "error", err.Error())
	}
}

// saveBeforeReply makes every Telegram request sent on the returned ctx write
// d back first (reply_hook.go): the handlers below change d and then reply,
// and the step the reply asks about must already be stored when the person
// sees it. The deferred save still runs at the end for a handler that changes
// d after its last reply, or does not reply at all.
func (s *sessionDialogs) saveBeforeReply(ctx context.Context, id int64, d *sessionDialog) context.Context {
	return withSaveBeforeReply(ctx, func() { s.save(ctx, id, d) })
}

// get returns the live dialog. expired is true exactly once after it lapsed,
// and only when it lapsed on a step that waits for typed text: a text typed
// after a card or a list expired is just a stray text, not an answer that
// went missing.
func (s *sessionDialogs) get(ctx context.Context, id int64) (d *sessionDialog, ok, expired bool) {
	var dlg sessionDialog
	step, found, lapsed, err := s.store.Load(ctx, id, sesDialogKind, &dlg)
	if err != nil {
		slog.Default().Error("sessions dialog: load failed", "error", err.Error())
		return nil, false, false
	}
	if !found {
		return nil, false, lapsed && sesWaitsForText(step)
	}
	return &dlg, true, false
}

// sesWaitsForText: the steps whose answer is a typed text.
func sesWaitsForText(step string) bool {
	switch step {
	case sesStepDate, sesStepTime, sesStepMsg, sesStepEmail, sesStepPhone, sesStepType, sesStepSalesEnd, sesStepDoors, sesStepHandoverSearch, sesStepHandoverReason:
		return true
	}
	return false
}

// drop ends the dialog; the entry point that holds d will not write it back.
func (s *sessionDialogs) drop(ctx context.Context, id int64, d *sessionDialog) {
	if d != nil {
		d.dropped = true
	}
	if err := s.store.Delete(ctx, id, sesDialogKind); err != nil {
		slog.Default().Error("sessions dialog: delete failed", "error", err.Error())
	}
}

// ─── helpers ──────────────────────────────────────────────────────────────────

// errNoVenueZone: a local time cannot be turned into an instant.
var errNoVenueZone = errors.New("eventbot: the venue's time zone is unknown")

// sesStart turns the chosen local date and time into the instant the session
// starts at, in the venue's zone. An unknown zone is an error, never UTC.
func sesStart(date, hhmm, tz string) (time.Time, error) {
	loc, ok := venueZone(tz)
	if !ok {
		return time.Time{}, errNoVenueZone
	}
	// allow:timeformat: parsing the organizer's own date and time, not a wire timestamp
	return time.ParseInLocation("2006-01-02 15:04", date+" "+hhmm, loc)
}

func (i sesItem) localTime(tz string) string { return sesClock(i.Start, tz) }

// sesZoneReady makes sure the zone of the open session is known before a time
// question starts; a zone the list could not read is read once more here.
func (b *Bot) sesZoneReady(ctx context.Context, jwt string, dlg *sessionDialog) bool {
	it := &dlg.Items[dlg.Cur]
	if _, ok := venueZone(it.Tz); ok {
		return true
	}
	it.Tz = b.readVenueZone(ctx, jwt, dlg.OrgID, it.ID)
	_, ok := venueZone(it.Tz)
	return ok
}

// readVenueZone reads the zone of a session's venue, "" when it cannot.
func (b *Bot) readVenueZone(ctx context.Context, jwt string, orgID, sessionID uuid.UUID) string {
	sum, err := b.arena.SessionSummary(ctx, jwt, orgID, sessionID)
	if err != nil {
		b.logger.Warn("eventbot: venue zone read failed", slog.String("session_id", sessionID.String()), slog.String("error", err.Error()))
		return ""
	}
	return deref(sum.Session.VenueTimezone)
}

// sesNoZone refuses a time question or a typed time while the venue's zone is
// unknown. retry is the press that starts the question again ("mv", "se",
// "dr") and reads the zone anew.
func (b *Bot) sesNoZone(ctx context.Context, chatID int64, msgID *int, loc string, dlg *sessionDialog, retry string) {
	dlg.Step, dlg.Mode, dlg.Impact = sesStepCard, "", nil
	b.sesReply(ctx, chatID, msgID, dlg, b.sesT(loc, "bot.ses.no_zone", nil), [][]Button{
		{b.sesBtn(loc, "bot.ses.no_zone_btn", retry, nil)},
		b.sesNav(loc, "card"), b.sesHomeRow(loc),
	})
}

// sesMoveBlocked refuses the next step of a move while the zone is unknown.
func (b *Bot) sesMoveBlocked(ctx context.Context, chatID int64, msgID *int, loc string, dlg *sessionDialog) bool {
	if dlg.Mode != sesModeMove {
		return false
	}
	if _, ok := venueZone(dlg.Items[dlg.Cur].Tz); ok {
		return false
	}
	b.sesNoZone(ctx, chatID, msgID, loc, dlg, "mv")
	return true
}

// sesKeyboard turns wizard-style buttons into inline buttons whose callbacks
// carry the "ses:" prefix.
func sesKeyboard(rows [][]Button) *models.InlineKeyboardMarkup {
	out := make([][]models.InlineKeyboardButton, 0, len(rows))
	for _, r := range rows {
		line := make([]models.InlineKeyboardButton, 0, len(r))
		for _, b := range r {
			data := "ses:" + b.Data
			if strings.HasPrefix(b.Data, "ql:") {
				data = b.Data // hands the press over to the Links and QR dialog (spec 43)
			}
			if strings.HasPrefix(b.Data, planDataPrefix) {
				data = b.Data // hands the press over to the seating plan intake
			}
			switch {
			case b.URL != "" && b.WebApp:
				line = append(line, models.InlineKeyboardButton{Text: b.Label, WebApp: &models.WebAppInfo{URL: b.URL}})
			case b.URL != "":
				line = append(line, models.InlineKeyboardButton{Text: b.Label, URL: b.URL})
			default:
				line = append(line, models.InlineKeyboardButton{Text: b.Label, CallbackData: data})
			}
		}
		out = append(out, line)
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: out}
}

func contactLabel(c openapi.OrganizerContact) string {
	parts := []string{}
	if c.Name != "" {
		parts = append(parts, Esc(c.Name))
	}
	if c.Email != "" {
		parts = append(parts, Esc(c.Email))
	}
	if c.Phone != "" && !c.PhoneHidden {
		parts = append(parts, Esc(c.Phone))
	}
	return strings.Join(parts, ", ")
}

func (b *Bot) sesT(loc, key string, vals map[string]any) string { return b.texts.T(loc, key, vals) }

// sesBtn builds a button labelled by a catalog key.
func (b *Bot) sesBtn(loc, key, data string, vals map[string]any) Button {
	return Button{Label: b.sesT(loc, key, vals), Data: data}
}

func (b *Bot) sesNav(loc string, back string) []Button {
	row := []Button{}
	if back != "" {
		row = append(row, Button{Label: "« " + b.sesT(loc, "bot.btn_back", nil), Data: back})
	}
	return row
}

// sesHome is the row every screen ends with. It uses the plain "home" callback
// of the bot, so its prefix is rewritten by sesKeyboard — handled by "home" in
// sessionsCallback.
func (b *Bot) sesHomeRow(loc string) []Button {
	return []Button{{Label: b.sesT(loc, "bot.btn_home", nil), Data: "home"}}
}

// ─── loading ──────────────────────────────────────────────────────────────────

// loadSesItems lists the event's sessions with each one's zone and live
// ticket count (best effort: a summary that fails leaves the count unknown).
func (b *Bot) loadSesItems(ctx context.Context, jwt string, orgID, eventID uuid.UUID) ([]sesItem, error) {
	sessions, err := b.arena.ListSessions(ctx, jwt, orgID, eventID)
	if err != nil {
		return nil, err
	}
	items := make([]sesItem, 0, len(sessions))
	for _, s := range sessions {
		it := sesItem{ID: s.Id, Start: s.StartAt, Status: string(s.Status), Active: -1, Raw: s}
		if sum, err := b.arena.SessionSummary(ctx, jwt, orgID, s.Id); err == nil {
			if sum.Session.VenueTimezone != nil {
				it.Tz = *sum.Session.VenueTimezone
			}
			it.Active = sum.Tickets.Active
		} else {
			b.logger.Warn("eventbot: session summary failed", slog.String("session_id", s.Id.String()), slog.String("error", err.Error()))
		}
		items = append(items, it)
	}
	return items, nil
}

// ─── entry ────────────────────────────────────────────────────────────────────

// sessionsOpen starts the dialog for an event and shows its sessions.
func (b *Bot) sessionsOpen(ctx context.Context, chatID int64, editMsgID *int, from *models.User, eventID uuid.UUID) {
	id, jwt, err := b.resolveIdentity(ctx, from.ID)
	if err != nil {
		b.replyIdentityError(ctx, chatID, from, err)
		return
	}
	if id.Current == nil {
		b.showOrgChooserFor(ctx, chatID, editMsgID, id)
		return
	}
	orgID := id.Current.OrgID
	events, err := b.arena.ListEvents(ctx, jwt, orgID)
	if err != nil {
		b.replyAPIError(ctx, chatID, editMsgID, id, err)
		return
	}
	name := ""
	for _, e := range events {
		if e.Id == eventID {
			name = e.Name
		}
	}
	if name == "" {
		b.showEvents(ctx, chatID, editMsgID, from, 1)
		return
	}
	items, err := b.loadSesItems(ctx, jwt, orgID, eventID)
	if err != nil {
		b.replyAPIError(ctx, chatID, editMsgID, id, err)
		return
	}
	dlg := &sessionDialog{OrgID: orgID, EventID: eventID, EventName: name, Items: items, Cur: -1, Step: sesStepList, CanSales: canViewSales(id)}
	if editMsgID != nil {
		dlg.MsgID = *editMsgID
	}
	b.sessions.put(ctx, from.ID, dlg)
	b.sesShow(ctx, chatID, editMsgID, id, jwt, from, dlg, "")
}

// sesReply edits the dialog's one message (or sends it).
func (b *Bot) sesReply(ctx context.Context, chatID int64, msgID *int, dlg *sessionDialog, text string, rows [][]Button) {
	if msgID == nil && dlg.MsgID != 0 {
		m := dlg.MsgID
		msgID = &m
	}
	b.reply(ctx, chatID, msgID, text, sesKeyboard(rows))
}

// sesShow renders the screen of the dialog's current step.
func (b *Bot) sesShow(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, from *models.User, dlg *sessionDialog, note string) {
	loc := id.Locale()
	prefix := ""
	if note != "" {
		prefix = note + "\n\n"
	}
	switch dlg.Step {
	case sesStepList:
		b.sesShowList(ctx, chatID, msgID, loc, dlg, prefix)
	case sesStepCard:
		b.sesShowCard(ctx, chatID, msgID, jwt, loc, dlg, prefix, from != nil && chatID == from.ID)
	case sesStepDate:
		b.sesShowDate(ctx, chatID, msgID, loc, dlg, prefix)
	case sesStepTime:
		b.sesShowTime(ctx, chatID, msgID, loc, dlg, prefix)
	case sesStepConfirm:
		b.sesShowConfirm(ctx, chatID, msgID, loc, dlg, prefix)
	case sesStepMsg:
		b.sesReply(ctx, chatID, msgID, dlg, prefix+b.sesT(loc, "bot.ses.msg_ask", nil), [][]Button{
			{b.sesBtn(loc, "bot.ses.msg_clear_btn", "nomsg", nil), b.sesBtn(loc, "bot.ses.msg_default_btn", "defmsg", nil)},
			b.sesNav(loc, "confirm"),
		})
	case sesStepType:
		b.sesShowType(ctx, chatID, msgID, loc, dlg, prefix)
	case sesStepSalesEnd:
		b.sesShowSalesEnd(ctx, chatID, msgID, loc, dlg, prefix)
	case sesStepDoors:
		b.sesShowDoors(ctx, chatID, msgID, loc, dlg, prefix)
	case sesStepSalesState:
		b.sesShowSalesState(ctx, chatID, msgID, jwt, loc, dlg, prefix, from != nil && chatID == from.ID)
	case sesStepEmail:
		name := ""
		if dlg.Impact != nil {
			name = dlg.Impact.Contact.TargetName
		}
		b.sesReply(ctx, chatID, msgID, dlg, prefix+b.sesT(loc, "bot.ses.contact_ask_email", map[string]any{"Name": Esc(name)}), [][]Button{
			b.sesNav(loc, "card"), b.sesHomeRow(loc),
		})
	case sesStepPhone:
		b.sesReply(ctx, chatID, msgID, dlg, prefix+b.sesT(loc, "bot.ses.contact_ask_phone", nil), [][]Button{
			{b.sesBtn(loc, "bot.ses.contact_no_phone_btn", "nophone", nil)},
			b.sesNav(loc, "card"),
		})
	case sesStepHide:
		b.sesReply(ctx, chatID, msgID, dlg, prefix+b.sesT(loc, "bot.ses.contact_show_phone_q", nil), [][]Button{
			{b.sesBtn(loc, "bot.ses.contact_show_btn", "hide:0", nil), b.sesBtn(loc, "bot.ses.contact_hide_btn", "hide:1", nil)},
		})
	case sesStepDone:
		b.sesReply(ctx, chatID, msgID, dlg, prefix+dlg.Result, [][]Button{
			{{Label: b.sesT(loc, "bot.ses.to_sessions_btn", nil), Data: "list:" + dlg.EventID.String()}},
			b.sesHomeRow(loc),
		})
	}
}

func (b *Bot) sesShowList(ctx context.Context, chatID int64, msgID *int, loc string, dlg *sessionDialog, prefix string) {
	text := prefix + b.sesT(loc, "bot.ses.list_title", map[string]any{"Name": Esc(dlg.EventName)})
	rows := [][]Button{}
	if len(dlg.Items) == 0 {
		text += "\n\n" + b.sesT(loc, "bot.ses.list_empty", nil)
	} else {
		text += "\n\n" + b.sesT(loc, "bot.ses.card_hint", nil)
	}
	active := 0
	for n, it := range dlg.Items {
		label := FormatWhen(it.Start, it.Tz)
		if it.cancelled() {
			label = "✖ " + label + " · " + b.sesT(loc, "bot.session_cancelled", nil)
		} else {
			active++
			if it.Active > 0 {
				label += " · 🎟 " + fmt.Sprint(it.Active)
			}
		}
		rows = append(rows, []Button{{Label: label, Data: fmt.Sprintf("o:%d", n)}})
	}
	if active > 1 {
		rows = append(rows, []Button{b.sesBtn(loc, "bot.ses.cancel_all_btn", "cxall", nil)})
	}
	rows = append(rows, []Button{{Label: "« " + b.sesT(loc, "bot.btn_back", nil), Data: "event"}}, b.sesHomeRow(loc))
	b.sesReply(ctx, chatID, msgID, dlg, text, rows)
}

func (b *Bot) sesShowCard(ctx context.Context, chatID int64, msgID *int, jwt, loc string, dlg *sessionDialog, prefix string, private bool) {
	if dlg.Cur < 0 || dlg.Cur >= len(dlg.Items) {
		dlg.Step = sesStepList
		b.sesShowList(ctx, chatID, msgID, loc, dlg, prefix)
		return
	}
	it := dlg.Items[dlg.Cur]
	text := prefix + "<b>" + Esc(dlg.EventName) + "</b>\n" + b.sessionLine(ctx, jwt, loc, dlg.OrgID, it.Raw)
	rows := [][]Button{}
	if dlg.CanSales {
		rows = append(rows, []Button{b.sesBtn(loc, "bot.ec.summary_btn", "sm", nil), b.sesBtn(loc, "bot.ec.csv_btn", "csv", nil)})
		rows = append(rows, []Button{b.sesBtn(loc, "bot.ord.btn", "or", nil)})
		if !it.cancelled() {
			// The guest list of the date (guest_list.go).
			rows = append(rows, []Button{b.sesBtn(loc, "bot.gl.btn", "gl", nil)})
			// Who has not come in yet (M2).
			rows = append(rows, []Button{b.sesBtn(loc, "bot.ses.not_entered_btn", "ne:1", nil)})
		}
	}
	if private && b.arena.canListHandovers(ctx, jwt, dlg.OrgID) {
		rows = append(rows, []Button{b.sesBtn(loc, "bot.handover.title", "h:open", nil)})
	}
	if !it.cancelled() {
		text += "\n" + b.sesSaleTimesLine(loc, it)
		if line := b.sesSalesStateLine(loc, it); line != "" {
			text += "\n" + line
		}
		text += "\n\n" + b.sesT(loc, "bot.ses.card_hint", nil)
		if dlg.CanSales {
			rows = append(rows, []Button{b.sesBtn(loc, "bot.cat.btn", "ct", nil)}) // categories of the date (EC-15)
		}
		if dlg.CanSales && isSeatedSession(it.Raw) {
			// The seat layout of the date (S3c) and its seat map on the web.
			line := []Button{b.sesBtn(loc, "bot.sl.btn", "sl", nil)}
			if bt, ok := b.schemeButton(chatID, loc, dlg.OrgID, dlg.EventID, it.ID); ok {
				line = append(line, bt)
			}
			rows = append(rows, line)
			// Close and open rows and seats of the date (seat_close.go).
			rows = append(rows, []Button{b.sesBtn(loc, "bot.sk.btn", "sk", nil)})
			// Another plan for the venue of the date (spec 64): an intake of
			// its own, the date itself is not touched.
			if it.Raw.VenueId != uuid.Nil {
				rows = append(rows, []Button{{Label: b.sesT(loc, "bot.wz.plan_in_upload_btn", nil), Data: planDataPrefix + "up:" + it.Raw.VenueId.String()}})
			}
		}
		if dlg.CanSales {
			rows = append(rows, []Button{b.salesLinkSessionButton(loc, it.ID)}) // QR / link of the date (spec 43)
		}
		rows = append(rows,
			[]Button{b.sesBtn(loc, "bot.ses.move_btn", "mv", nil)},
			[]Button{b.sesBtn(loc, "bot.ses.sales_end_btn", "se", nil), b.sesBtn(loc, "bot.ses.doors_btn", "dr", nil)},
		)
		if it.Raw.SalesMode != "external" {
			label, action := "bot.ses.enable_exit", "exiton"
			if it.Raw.ScanExitEnabled != nil && *it.Raw.ScanExitEnabled {
				label, action = "bot.ses.disable_exit", "exitoff"
			}
			rows = append(rows, []Button{b.sesBtn(loc, label, action, nil)})
		}
		if row := b.sesSalesStateRow(loc, it); len(row) > 0 {
			rows = append(rows, row)
		}
		if dlg.SalesCheck {
			rows = append(rows, []Button{b.sesBtn(loc, "bot.ses.ss_check_btn", "ssck", nil)})
		}
		rows = append(rows, []Button{b.sesBtn(loc, "bot.ses.cancel_btn", "cx", nil)})
	}
	rows = append(rows, b.sesNav(loc, "list:"+dlg.EventID.String()), b.sesHomeRow(loc))
	b.sesReply(ctx, chatID, msgID, dlg, text, rows)
}

func (b *Bot) sesShowDate(ctx context.Context, chatID int64, msgID *int, loc string, dlg *sessionDialog, prefix string) {
	it := dlg.Items[dlg.Cur]
	question := b.sesT(loc, "bot.ses.move_date_q", map[string]any{"Now": Esc(FormatWhen(it.Start, it.Tz))})
	nav := func(rows ...[]Button) [][]Button {
		return append(rows, b.sesNav(loc, "card"), b.sesHomeRow(loc))
	}
	scr := b.wizard.dateQuestion(loc, dlg.Cal, prefix, question, nav)
	b.sesReply(ctx, chatID, msgID, dlg, scr.Text, scr.Buttons)
}

func (b *Bot) sesShowTime(ctx context.Context, chatID int64, msgID *int, loc string, dlg *sessionDialog, prefix string) {
	it := dlg.Items[dlg.Cur]
	cur := it.localTime(it.Tz)
	b.sesReply(ctx, chatID, msgID, dlg, prefix+b.sesT(loc, "bot.ses.move_time_q", map[string]any{
		"Date": Esc(DisplayDate(dlg.Date)), "Time": cur,
	}), [][]Button{
		{b.sesBtn(loc, "bot.ses.keep_time_btn", "t:"+cur, map[string]any{"Time": cur})},
		b.sesNav(loc, "mv"), b.sesHomeRow(loc),
	})
}

func (b *Bot) sesShowConfirm(ctx context.Context, chatID int64, msgID *int, loc string, dlg *sessionDialog, prefix string) {
	imp := dlg.Impact
	if imp == nil {
		dlg.Step = sesStepCard
		return
	}
	var head string
	switch dlg.Mode {
	case sesModeMove:
		head = b.sesT(loc, "bot.ses.confirm_move", map[string]any{"Old": Esc(imp.Old), "New": Esc(imp.New)})
		if len(imp.Kinds) > 0 {
			head += "\n" + b.sesT(loc, "bot.ses.move_scanner", nil)
		}
	case sesModeCancelAll:
		head = b.sesT(loc, "bot.ses.confirm_cancel_all", map[string]any{"Name": Esc(dlg.EventName), "N": b.activeCount(dlg)})
	default:
		head = b.sesT(loc, "bot.ses.confirm_cancel", map[string]any{"Old": Esc(imp.Old)})
	}
	text := prefix + head
	back := b.sesNav(loc, "card")
	if dlg.Mode == sesModeCancelAll {
		back = b.sesNav(loc, "list:"+dlg.EventID.String())
	}
	rows := [][]Button{}

	switch {
	case dlg.Mode == sesModeMove && len(imp.Kinds) == 0:
		text += "\n\n" + b.sesT(loc, "bot.ses.no_change", nil)
		rows = append(rows, back, b.sesHomeRow(loc))
	case imp.Blocked == sessionchange.BlockedSiteRoute:
		text += "\n\n" + b.sesT(loc, "bot.ses.site_blocked", map[string]any{"N": imp.SiteOrders})
		rows = append(rows, back, b.sesHomeRow(loc))
	case imp.Orders == 0:
		text += "\n\n" + b.sesT(loc, "bot.ses.no_buyers", nil)
		rows = append(rows, []Button{b.sesBtn(loc, b.goKey(dlg, false), "go", nil)}, back, b.sesHomeRow(loc))
	default:
		buyersKey := "bot.ses.buyers_move"
		if dlg.Mode != sesModeMove {
			buyersKey = "bot.ses.buyers_cancel"
		}
		text += "\n\n" + b.sesT(loc, buyersKey, map[string]any{
			"Tickets": imp.Tickets, "Orders": imp.Orders, "Contact": contactLabel(imp.Contact),
		})
		if imp.NoAddress > 0 {
			text += "\n" + b.sesT(loc, "bot.ses.no_address", map[string]any{"N": imp.NoAddress})
		}
		if dlg.Message != "" {
			text += "\n\n" + b.sesT(loc, "bot.ses.message_label", map[string]any{"Text": Esc(dlg.Message)})
		} else {
			text += "\n\n" + b.sesT(loc, "bot.ses.message_none", nil)
		}
		if dlg.Mode != sesModeMove {
			text += "\n\n" + b.sesT(loc, "bot.ses.refund_note", nil)
		}
		rows = append(rows,
			[]Button{b.sesBtn(loc, b.goKey(dlg, true), "go", nil)},
			[]Button{b.sesBtn(loc, "bot.ses.msg_edit_btn", "msg", nil)},
			back, b.sesHomeRow(loc))
	}
	b.sesReply(ctx, chatID, msgID, dlg, text, rows)
}

// sesShowType asks for the cancel word. It names what is about to be
// cancelled and how many buyers are written to, and says plainly that nothing
// happens until the word is sent.
func (b *Bot) sesShowType(ctx context.Context, chatID int64, msgID *int, loc string, dlg *sessionDialog, prefix string) {
	subject := ""
	switch dlg.Mode {
	case sesModeCancelAll:
		subject = b.sesT(loc, "bot.ses.type_subject_all", map[string]any{"Name": Esc(dlg.EventName), "N": b.activeCount(dlg)})
	default:
		if dlg.Impact != nil {
			subject = b.sesT(loc, "bot.ses.type_subject_one", map[string]any{"Old": Esc(dlg.Impact.Old)})
		}
	}
	orders := 0
	if dlg.Impact != nil {
		orders = dlg.Impact.Orders
	}
	b.sesReply(ctx, chatID, msgID, dlg, prefix+b.sesT(loc, "bot.ses.type_ask", map[string]any{
		"Subject": subject, "Orders": orders, "Word": b.sesCancelWord(loc),
	}), [][]Button{b.sesNav(loc, "confirm"), b.sesHomeRow(loc)})
}

// sesCancelWord is the phrase the organizer types to cancel a session, in
// their language. It differs from the order's (ordCancelWord): a phrase typed
// for one never cancels the other.
func (b *Bot) sesCancelWord(loc string) string {
	return b.sesT(loc, sesCancelWordKey, nil)
}

// sesIsCancelWord reports whether the typed text is the explicit command: the
// phrase of the organizer's language, or the English one in any language.
func (b *Bot) sesIsCancelWord(loc, text string) bool {
	return b.typedPhrase(loc, sesCancelWordKey, text)
}

func (b *Bot) goKey(dlg *sessionDialog, notify bool) string {
	switch dlg.Mode {
	case sesModeMove:
		if notify {
			return "bot.ses.go_move_btn"
		}
		return "bot.ses.go_move_free_btn"
	case sesModeCancelAll:
		if notify {
			return "bot.ses.go_cancel_all_btn"
		}
		return "bot.ses.go_cancel_all_free_btn"
	default:
		if notify {
			return "bot.ses.go_cancel_btn"
		}
		return "bot.ses.go_cancel_free_btn"
	}
}

func (b *Bot) activeCount(dlg *sessionDialog) int {
	n := 0
	for _, it := range dlg.Items {
		if !it.cancelled() {
			n++
		}
	}
	return n
}

// ─── the dry run ──────────────────────────────────────────────────────────────

// sesComputeImpact asks arena-api what the pending move/cancel would do and
// merges the answers (a cancel of the whole event asks once per session).
func (b *Bot) sesComputeImpact(ctx context.Context, jwt, loc string, dlg *sessionDialog) (*sesImpact, error) {
	out := &sesImpact{Kinds: []string{}}
	ask := func(it sesItem, start *time.Time, cancel bool) (openapi.SessionChangeImpact, error) {
		return b.arena.ChangeImpact(ctx, jwt, dlg.OrgID, it.ID, start, cancel, loc)
	}
	merge := func(r openapi.SessionChangeImpact) {
		out.Orders += r.Orders
		out.Tickets += r.Tickets
		out.NoAddress += r.NoAddress
		out.SiteOrders += r.SiteOrders
		out.Contact = r.Contact
		if out.Default == "" {
			out.Default = r.DefaultMessage
		}
		if out.Blocked == "" || r.Blocked == sessionchange.BlockedSiteRoute {
			if r.Blocked != "" {
				out.Blocked = r.Blocked
			}
		}
		if len(r.Kinds) > 0 {
			out.Kinds = r.Kinds
		}
	}
	switch dlg.Mode {
	case sesModeMove:
		it := dlg.Items[dlg.Cur]
		start, err := sesStart(dlg.Date, dlg.Time, it.Tz)
		if err != nil {
			return nil, err
		}
		r, err := ask(it, &start, false)
		if err != nil {
			return nil, err
		}
		merge(r)
		out.Old, out.New = FormatWhen(it.Start, it.Tz), FormatWhen(start, it.Tz)
	case sesModeCancel:
		it := dlg.Items[dlg.Cur]
		r, err := ask(it, nil, true)
		if err != nil {
			return nil, err
		}
		merge(r)
		out.Old = FormatWhen(it.Start, it.Tz)
	case sesModeCancelAll:
		for _, it := range dlg.Items {
			if it.cancelled() {
				continue
			}
			r, err := ask(it, nil, true)
			if err != nil {
				return nil, err
			}
			merge(r)
		}
	}
	return out, nil
}

// sesToConfirm runs the dry run and moves the dialog to the right screen: the
// organizer-contact questions when buyers have nobody to write to, otherwise
// the confirmation.
func (b *Bot) sesToConfirm(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, from *models.User, dlg *sessionDialog, note string) {
	loc := id.Locale()
	if b.sesMoveBlocked(ctx, chatID, msgID, loc, dlg) {
		return
	}
	imp, err := b.sesComputeImpact(ctx, jwt, loc, dlg)
	if err != nil {
		b.sesFail(ctx, chatID, msgID, id, dlg, err)
		return
	}
	dlg.Impact = imp
	if !dlg.MessageSet {
		dlg.Message = imp.Default
	}
	dlg.Step = sesStepConfirm
	if imp.Blocked == sessionchange.BlockedContactMissing {
		dlg.Step = sesStepEmail
	}
	b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, note)
}

// sesFail answers an API failure without losing the dialog.
func (b *Bot) sesFail(ctx context.Context, chatID int64, msgID *int, id *Identity, dlg *sessionDialog, err error) {
	loc := id.Locale()
	if IsAPIError(err, http.StatusForbidden) {
		b.sesReply(ctx, chatID, msgID, dlg, b.sesT(loc, "bot.wz.err_forbidden", nil), [][]Button{b.sesHomeRow(loc)})
		return
	}
	b.logger.Warn("eventbot: sessions dialog call failed", slog.String("error", err.Error()))
	b.sesReply(ctx, chatID, msgID, dlg, b.sesT(loc, "bot.ses.failed", nil), [][]Button{
		b.sesNav(loc, "card"), b.sesHomeRow(loc),
	})
}

// ─── callbacks ────────────────────────────────────────────────────────────────

// sessionsCallback handles every "ses:<data>" button.
func (b *Bot) sessionsCallback(ctx context.Context, chatID int64, msgID int, from *models.User, data string) {
	if strings.HasPrefix(data, "list:") {
		if eventID, err := uuid.Parse(strings.TrimPrefix(data, "list:")); err == nil {
			b.sessionsOpen(ctx, chatID, &msgID, from, eventID)
		}
		return
	}
	id, jwt, err := b.resolveIdentity(ctx, from.ID)
	if err != nil {
		b.replyIdentityError(ctx, chatID, from, err)
		return
	}
	if id.Current == nil {
		b.showOrgChooserFor(ctx, chatID, &msgID, id)
		return
	}
	loc := id.Locale()
	dlg, ok, _ := b.sessions.get(ctx, from.ID)
	if !ok || dlg.OrgID != id.Current.OrgID {
		b.reply(ctx, chatID, &msgID, b.sesT(loc, "bot.ses.expired", nil), b.backKeyboard(loc, "events:1"))
		return
	}
	dlg.MsgID = msgID
	defer b.sessions.save(ctx, from.ID, dlg)
	ctx = b.sessions.saveBeforeReply(ctx, from.ID, dlg)

	// The calendar's own callbacks.
	if dlg.Step == sesStepDate && (data == calNoop || strings.HasPrefix(data, calCallback) ||
		strings.HasPrefix(data, pickCallback) || strings.HasPrefix(data, confirmPrefix)) {
		b.sesDateInput(ctx, chatID, &msgID, id, jwt, from, dlg, "", data)
		return
	}

	switch {
	case data == "event":
		b.sessions.drop(ctx, from.ID, dlg)
		b.showEvent(ctx, chatID, &msgID, from, dlg.EventID, 1)
	case data == "home":
		b.sessions.drop(ctx, from.ID, dlg)
		b.showHome(ctx, chatID, &msgID, from, "")
	case data == "card":
		dlg.Step, dlg.Mode, dlg.Impact = sesStepCard, "", nil
		dlg.Handover = nil
		dlg.MessageSet = false
		b.sesShow(ctx, chatID, &msgID, id, jwt, from, dlg, "")
	case strings.HasPrefix(data, "o:"):
		var n int
		if _, err := fmt.Sscanf(strings.TrimPrefix(data, "o:"), "%d", &n); err != nil || n < 0 || n >= len(dlg.Items) {
			return
		}
		dlg.Cur, dlg.Step, dlg.Mode, dlg.Impact, dlg.MessageSet = n, sesStepCard, "", nil, false
		dlg.Handover = nil
		dlg.SalesTo, dlg.SalesCheck = "", false
		b.sesShow(ctx, chatID, &msgID, id, jwt, from, dlg, "")
	case strings.HasPrefix(data, "h:"):
		if chatID == from.ID && dlg.Cur >= 0 && dlg.Cur < len(dlg.Items) {
			b.handoverCallback(ctx, chatID, &msgID, id, jwt, dlg, strings.TrimPrefix(data, "h:"))
		}
	case data == "or":
		if dlg.Cur < 0 || dlg.Cur >= len(dlg.Items) || !canViewSales(id) {
			return
		}
		it := dlg.Items[dlg.Cur]
		session, event := it.ID, dlg.EventID
		b.showOrdersFresh(ctx, chatID, &msgID, from, ordersScope{
			SessionID: &session, BackEvent: &event, Name: dlg.EventName + " · " + FormatWhen(it.Start, it.Tz),
		})
	case strings.HasPrefix(data, "ne:"):
		if dlg.Cur < 0 || dlg.Cur >= len(dlg.Items) || !canViewSales(id) || dlg.Items[dlg.Cur].cancelled() {
			return
		}
		it := dlg.Items[dlg.Cur]
		scope := "<b>" + Esc(FormatWhen(it.Start, it.Tz)) + "</b>"
		b.showNotEntered(ctx, chatID, &msgID, from, id, jwt, it.ID, scope, ParsePage(strings.TrimPrefix(data, "ne:")))
	case data == "ct":
		if dlg.Cur < 0 || dlg.Cur >= len(dlg.Items) || !canCategories(id) || dlg.Items[dlg.Cur].cancelled() {
			return
		}
		session, event, name := dlg.Items[dlg.Cur].ID, dlg.EventID, dlg.EventName
		b.sessions.drop(ctx, from.ID, dlg)
		b.categoriesOpen(ctx, chatID, &msgID, id, jwt, event, session, name)
	case data == "sl":
		if dlg.Cur < 0 || dlg.Cur >= len(dlg.Items) || !canSeatLayout(id) || dlg.Items[dlg.Cur].cancelled() {
			return
		}
		session, event, name := dlg.Items[dlg.Cur].ID, dlg.EventID, dlg.EventName
		b.sessions.drop(ctx, from.ID, dlg)
		b.seatLayoutOpen(ctx, chatID, &msgID, id, jwt, event, session, name)
	case data == "sk":
		if dlg.Cur < 0 || dlg.Cur >= len(dlg.Items) || !canSeatLayout(id) || dlg.Items[dlg.Cur].cancelled() {
			return
		}
		session, event, name := dlg.Items[dlg.Cur].ID, dlg.EventID, dlg.EventName
		b.sessions.drop(ctx, from.ID, dlg)
		b.seatCloseOpen(ctx, chatID, &msgID, id, jwt, event, session, name)
	case data == "gl":
		if dlg.Cur < 0 || dlg.Cur >= len(dlg.Items) || !canViewSales(id) || dlg.Items[dlg.Cur].cancelled() {
			return
		}
		b.sendGuestList(ctx, chatID, from, dlg.Items[dlg.Cur].ID)
	case data == "sm" || data == "csv":
		if dlg.Cur < 0 || dlg.Cur >= len(dlg.Items) || !canViewSales(id) {
			return
		}
		if data == "csv" {
			b.sendCSV(ctx, chatID, from, csvSessionSales, dlg.Items[dlg.Cur].ID)
			return
		}
		b.showSessionSummary(ctx, chatID, &msgID, from, dlg.Items[dlg.Cur].ID, "ses:card")
	case data == "mv":
		if !b.sesCurOpen(dlg) {
			return
		}
		if !b.sesZoneReady(ctx, jwt, dlg) {
			b.sesNoZone(ctx, chatID, &msgID, loc, dlg, data)
			return
		}
		it := dlg.Items[dlg.Cur]
		dlg.Mode, dlg.Step, dlg.Impact, dlg.MessageSet = sesModeMove, sesStepDate, nil, false
		dlg.Cal = &Draft{Version: draftSchemaVersion, Step: stSDate, Sessions: []DraftSession{{Timezone: it.Tz}}}
		b.sesShow(ctx, chatID, &msgID, id, jwt, from, dlg, "")
	case data == "exiton" || data == "exitoff":
		if !b.sesCurOpen(dlg) || dlg.Step != sesStepCard {
			return
		}
		it := &dlg.Items[dlg.Cur]
		if it.Raw.SalesMode == "external" {
			return
		}
		enabled := data == "exiton"
		var out openapi.SessionEnvelope
		err := b.arena.do(ctx, http.MethodPatch, sessionPath(dlg.OrgID, dlg.EventID, it.ID), jwt, map[string]any{"scan_exit_enabled": enabled}, &out)
		if err != nil {
			b.sesFail(ctx, chatID, &msgID, id, dlg, err)
			return
		}
		it.Raw.ScanExitEnabled = &enabled
		note := "bot.ses.exit_off"
		if enabled {
			note = "bot.ses.exit_on"
		}
		b.sesShow(ctx, chatID, &msgID, id, jwt, from, dlg, b.sesT(loc, note, nil))
	case data == "se" || data == "dr":
		if !b.sesCurOpen(dlg) {
			return
		}
		if !b.sesZoneReady(ctx, jwt, dlg) {
			b.sesNoZone(ctx, chatID, &msgID, loc, dlg, data)
			return
		}
		dlg.Mode, dlg.Impact, dlg.Step = "", nil, sesStepSalesEnd
		if data == "dr" {
			dlg.Step = sesStepDoors
		}
		b.sesShow(ctx, chatID, &msgID, id, jwt, from, dlg, "")
	case (strings.HasPrefix(data, "se:") && dlg.Step == sesStepSalesEnd) || (strings.HasPrefix(data, "dr:") && dlg.Step == sesStepDoors):
		b.sesSaleTimesInput(ctx, chatID, &msgID, id, jwt, from, dlg, "", data)
	case strings.HasPrefix(data, "ss:"):
		to := strings.TrimPrefix(data, "ss:")
		if !b.sesCurOpen(dlg) || (to != salesstate.Open && to != salesstate.Soon && to != salesstate.SoldOut) {
			return
		}
		dlg.Mode, dlg.Impact, dlg.Step, dlg.SalesTo = "", nil, sesStepSalesState, to
		b.sesShow(ctx, chatID, &msgID, id, jwt, from, dlg, "")
	case data == "ssgo":
		b.sesSalesStateGo(ctx, chatID, &msgID, id, jwt, dlg)
	case data == "ssck":
		b.sesSalesStateCheck(ctx, chatID, &msgID, id, jwt, dlg)
	case data == "cx":
		if !b.sesCurOpen(dlg) {
			return
		}
		dlg.Mode, dlg.MessageSet = sesModeCancel, false
		b.sesToConfirm(ctx, chatID, &msgID, id, jwt, from, dlg, "")
	case data == "cxall":
		dlg.Mode, dlg.MessageSet = sesModeCancelAll, false
		b.sesToConfirm(ctx, chatID, &msgID, id, jwt, from, dlg, "")
	case data == "confirm":
		dlg.Step = sesStepConfirm
		b.sesShow(ctx, chatID, &msgID, id, jwt, from, dlg, "")
	case strings.HasPrefix(data, "t:") && dlg.Step == sesStepTime:
		b.sesTimeInput(ctx, chatID, &msgID, id, jwt, from, dlg, strings.TrimPrefix(data, "t:"))
	case data == "msg":
		dlg.Step = sesStepMsg
		b.sesShow(ctx, chatID, &msgID, id, jwt, from, dlg, "")
	case data == "nomsg":
		dlg.Message, dlg.MessageSet, dlg.Step = "", true, sesStepConfirm
		b.sesShow(ctx, chatID, &msgID, id, jwt, from, dlg, "")
	case data == "defmsg":
		dlg.Message, dlg.MessageSet, dlg.Step = "", false, sesStepConfirm
		if dlg.Impact != nil {
			dlg.Message = dlg.Impact.Default
		}
		b.sesShow(ctx, chatID, &msgID, id, jwt, from, dlg, "")
	case data == "nophone":
		dlg.Phone = ""
		b.sesSaveContact(ctx, chatID, &msgID, id, jwt, from, dlg, false)
	case strings.HasPrefix(data, "hide:") && dlg.Step == sesStepHide:
		b.sesSaveContact(ctx, chatID, &msgID, id, jwt, from, dlg, data == "hide:1")
	case data == "go":
		switch sesGoVerdict(dlg) {
		case sesGoAskWord:
			dlg.Step = sesStepType
			b.sesShow(ctx, chatID, &msgID, id, jwt, from, dlg, "")
		case sesGoRun:
			b.sesGo(ctx, chatID, &msgID, id, jwt, from, dlg)
		default:
			// A second press, or a button of an older screen: the screen the
			// dialog is on is shown again and nothing is cancelled.
			b.sesShow(ctx, chatID, &msgID, id, jwt, from, dlg, "")
		}
	}
}

// The verdicts on the confirm screen's "go" press.
const (
	sesGoRun     = "run"      // a move: one press carries it out
	sesGoAskWord = "ask_word" // a cancellation: ask for the typed word
	sesGoNothing = "nothing"  // a cancellation is never carried out by a press
)

// sesGoVerdict decides the "go" press. A cancellation is never one button:
// the press only opens the step that asks for the cancel word, and only
// sessionsText carries it out once the word is typed. A press at any other
// step (a double press, an older screen's button) cancels nothing.
func sesGoVerdict(dlg *sessionDialog) string {
	switch dlg.Mode {
	case sesModeMove:
		return sesGoRun
	case sesModeCancel, sesModeCancelAll:
		if dlg.Step == sesStepConfirm && dlg.Impact != nil {
			return sesGoAskWord
		}
	}
	return sesGoNothing
}

func (b *Bot) sesCurOpen(dlg *sessionDialog) bool {
	return dlg.Cur >= 0 && dlg.Cur < len(dlg.Items) && !dlg.Items[dlg.Cur].cancelled()
}

// sesDateInput feeds a typed date or a calendar press to the wizard's date
// machinery and moves on once a date is settled.
func (b *Bot) sesDateInput(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, from *models.User, dlg *sessionDialog, text, data string) {
	loc := id.Locale()
	if b.sesMoveBlocked(ctx, chatID, msgID, loc, dlg) {
		return
	}
	out, handled, note := b.wizard.dateInput(loc, dlg.Cal, text, data)
	if handled {
		b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, note)
		return
	}
	iso, ok := ParseDate(out)
	if !ok {
		b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, b.sesT(loc, "bot.wz.err_date", nil))
		return
	}
	dlg.Date, dlg.Step = iso, sesStepTime
	b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, "")
}

func (b *Bot) sesTimeInput(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, from *models.User, dlg *sessionDialog, raw string) {
	loc := id.Locale()
	hhmm, ok := ParseTime(raw)
	if !ok {
		b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, b.sesT(loc, "bot.wz.err_time", nil))
		return
	}
	dlg.Time = hhmm
	b.sesToConfirm(ctx, chatID, msgID, id, jwt, from, dlg, "")
}

// sesSaveContact writes the contact the organizer typed and returns to the
// dry run.
func (b *Bot) sesSaveContact(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, from *models.User, dlg *sessionDialog, hidePhone bool) {
	loc := id.Locale()
	if _, err := b.arena.SetEventContact(ctx, jwt, dlg.OrgID, dlg.EventID, dlg.Email, dlg.Phone, hidePhone); err != nil {
		if APIErrorCode(err) == "contact.invalid_email" {
			dlg.Step = sesStepEmail
			b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, b.sesT(loc, "bot.ses.contact_bad_email", nil))
			return
		}
		b.sesFail(ctx, chatID, msgID, id, dlg, err)
		return
	}
	dlg.Email, dlg.Phone = "", ""
	b.sesToConfirm(ctx, chatID, msgID, id, jwt, from, dlg, b.sesT(loc, "bot.ses.contact_saved", nil))
}

// sesGo applies the move or the cancellation.
func (b *Bot) sesGo(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, from *models.User, dlg *sessionDialog) {
	loc := id.Locale()
	if dlg.Impact == nil || dlg.Step != sesStepConfirm {
		return
	}
	if b.sesMoveBlocked(ctx, chatID, msgID, loc, dlg) {
		return
	}
	message := dlg.Message
	letters := 0
	var done int
	var err error
	switch dlg.Mode {
	case sesModeMove:
		it := dlg.Items[dlg.Cur]
		var start time.Time
		start, err = sesStart(dlg.Date, dlg.Time, it.Tz)
		if err == nil {
			var env openapi.SessionEnvelope
			env, err = b.arena.MoveSession(ctx, jwt, dlg.OrgID, dlg.EventID, it.ID, start, message)
			if err == nil {
				done = 1
				if env.Change != nil {
					letters = env.Change.Queued
				}
			}
		}
	case sesModeCancel:
		var env openapi.SessionEnvelope
		env, err = b.arena.CancelSession(ctx, jwt, dlg.OrgID, dlg.EventID, dlg.Items[dlg.Cur].ID, message)
		if err == nil {
			done = 1
			if env.Change != nil {
				letters = env.Change.Queued
			}
		}
	case sesModeCancelAll:
		for _, it := range dlg.Items {
			if it.cancelled() {
				continue
			}
			var env openapi.SessionEnvelope
			env, err = b.arena.CancelSession(ctx, jwt, dlg.OrgID, dlg.EventID, it.ID, message)
			if err != nil {
				break
			}
			done++
			if env.Change != nil {
				letters += env.Change.Queued
			}
		}
	}
	if err != nil {
		b.sesGoFailed(ctx, chatID, msgID, id, jwt, from, dlg, err, done)
		return
	}

	lettersText := ""
	if letters > 0 {
		lettersText = " " + b.sesT(loc, "bot.ses.letters", map[string]any{"N": letters})
	}
	switch dlg.Mode {
	case sesModeMove:
		dlg.Result = b.sesT(loc, "bot.ses.done_move", map[string]any{"New": Esc(dlg.Impact.New), "Letters": lettersText})
	case sesModeCancel:
		dlg.Result = b.sesT(loc, "bot.ses.done_cancel", map[string]any{"Letters": lettersText})
	default:
		dlg.Result = b.sesT(loc, "bot.ses.done_cancel_all", map[string]any{"N": done, "Letters": lettersText})
	}
	// A cancellation emails the buyers and moves no money: say so again once it
	// is done, so the organizer does not assume the refunds went out.
	if dlg.Mode != sesModeMove && letters > 0 {
		dlg.Result += "\n\n" + b.sesT(loc, "bot.ses.done_refund_note", nil)
	}
	// Refresh the list so the next screen shows the new date or the cancellation.
	if items, lerr := b.loadSesItems(ctx, jwt, dlg.OrgID, dlg.EventID); lerr == nil {
		dlg.Items = items
	}
	dlg.Step, dlg.Mode, dlg.Impact, dlg.MessageSet, dlg.Cur = sesStepDone, "", nil, false, -1
	b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, "")
}

// sesGoFailed explains a refused write. Everything the server can refuse
// leaves the session as it was, so the person is sent back to the right
// question rather than to an error page.
func (b *Bot) sesGoFailed(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, from *models.User, dlg *sessionDialog, err error, done int) {
	loc := id.Locale()
	switch APIErrorCode(err) {
	case "organization.contact_missing":
		dlg.Step = sesStepEmail
		if dlg.Impact == nil {
			dlg.Impact = &sesImpact{}
		}
		b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, "")
		return
	case "session.change_site_unsupported":
		b.sesReply(ctx, chatID, msgID, dlg, b.sesT(loc, "bot.ses.site_blocked", map[string]any{"N": 1}), [][]Button{b.sesNav(loc, "card"), b.sesHomeRow(loc)})
		return
	case "session.change_message_too_long":
		dlg.Step = sesStepMsg
		b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, b.sesT(loc, "bot.ses.msg_too_long", map[string]any{"N": utf8.RuneCountInString(dlg.Message)}))
		return
	case "session.change_message_invalid":
		// The server refused the text for something other than its length: the
		// person is sent back to the message step, not to the generic error.
		dlg.Step = sesStepMsg
		b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, b.sesT(loc, "bot.ses.msg_invalid", nil))
		return
	}
	if done > 0 {
		// Part of a cancel-all went through before the failure.
		dlg.Result = b.sesT(loc, "bot.ses.partial", map[string]any{"N": done})
		dlg.Step = sesStepDone
		if items, lerr := b.loadSesItems(ctx, jwt, dlg.OrgID, dlg.EventID); lerr == nil {
			dlg.Items = items
		}
		b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, "")
		return
	}
	b.sesFail(ctx, chatID, msgID, id, dlg, err)
}

// ─── typed text ───────────────────────────────────────────────────────────────

// sessionsText consumes a typed answer of the dialog: a date, a time, the
// message to buyers, the organizer's e-mail or phone. It reports whether the
// text was taken.
func (b *Bot) sessionsText(ctx context.Context, chatID int64, from *models.User, text string) bool {
	dlg, ok, expired := b.sessions.get(ctx, from.ID)
	if expired {
		// Said once, instead of the typed answer falling through to whatever
		// handles stray text.
		if id, _, err := b.resolveIdentity(ctx, from.ID); err == nil {
			b.reply(ctx, chatID, nil, b.sesT(id.Locale(), "bot.ses.expired", nil), nil)
			return true
		}
		return false
	}
	if !ok {
		return false
	}
	// Judged BEFORE the dialog is saved back: a stray text on a card or a
	// list must not slide the dialog's expiry forward.
	if !sesWaitsForText(dlg.Step) {
		return false
	}
	if (dlg.Step == sesStepHandoverSearch || dlg.Step == sesStepHandoverReason) && chatID != from.ID {
		return false
	}
	defer b.sessions.save(ctx, from.ID, dlg)
	ctx = b.sessions.saveBeforeReply(ctx, from.ID, dlg)
	id, jwt, err := b.resolveIdentity(ctx, from.ID)
	if err != nil || id.Current == nil || id.Current.OrgID != dlg.OrgID {
		b.sessions.drop(ctx, from.ID, dlg)
		return false
	}
	loc := id.Locale()
	var msgID *int
	if dlg.MsgID != 0 {
		m := dlg.MsgID
		msgID = &m
	}
	text = strings.TrimSpace(text)
	switch dlg.Step {
	case sesStepHandoverSearch, sesStepHandoverReason:
		b.handoverText(ctx, chatID, msgID, id, jwt, dlg, text)
	case sesStepType:
		if !b.sesIsCancelWord(loc, text) {
			b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, b.sesT(loc, "bot.ses.type_wrong", map[string]any{"Word": b.sesCancelWord(loc)}))
			return true
		}
		dlg.Step = sesStepConfirm
		b.sesGo(ctx, chatID, msgID, id, jwt, from, dlg)
	case sesStepDate:
		b.sesDateInput(ctx, chatID, msgID, id, jwt, from, dlg, text, "")
	case sesStepTime:
		b.sesTimeInput(ctx, chatID, msgID, id, jwt, from, dlg, text)
	case sesStepSalesEnd, sesStepDoors:
		b.sesSaleTimesInput(ctx, chatID, msgID, id, jwt, from, dlg, text, "")
	case sesStepMsg:
		msg, err := sessionchange.NormalizeMessage(text)
		if err != nil {
			b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, b.sesT(loc, "bot.ses.msg_too_long", map[string]any{"N": utf8.RuneCountInString(text)}))
			return true
		}
		dlg.Message, dlg.MessageSet, dlg.Step = msg, true, sesStepConfirm
		b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, "")
	case sesStepEmail:
		email := strings.ToLower(text)
		if !looksLikeEmail(email) {
			b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, b.sesT(loc, "bot.ses.contact_bad_email", nil))
			return true
		}
		dlg.Email, dlg.Step = email, sesStepPhone
		b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, "")
	case sesStepPhone:
		dlg.Phone, dlg.Step = text, sesStepHide
		b.sesShow(ctx, chatID, msgID, id, jwt, from, dlg, "")
	}
	return true
}
