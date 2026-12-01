package eventbot

// seat_close.go — the "Closed seats" screens of a seated date: the organizer
// takes a whole row or some seats of it off sale and puts them back, from the
// chat, without the web seat map (docs/plans/bot_seat_management_menu_2026-11-29_ru.md).
//
//  1. The date's card ("Closed seats") opens the start screen: how many seats
//     are closed, free and sold or held, the closed seats by row, and "Undo
//     last" when the newest close or open can be taken back.
//  2. A section (only when the hall has more than one), then a row (24 a
//     page, each marked with how many of its seats are closed).
//  3. The row's card: close the whole row, open the whole row, or type seat
//     numbers ("12", "5-8", "1, 3, 9-11").
//  4. The confirmation tells how many seats change, how many already are so
//     and how many are sold or held (never touched). One press applies it: a
//     close or an open is a seat batch and can be undone, so no word is typed.
//  5. The result carries "Undo" (the batch is reverted). "Undo last" on the
//     start screen asks first: the newest batch may be another person's or
//     the web seat map's.
//
// The state lives in ONE bot_dialogs row of kind "seatclose". It keeps the
// INDEXES of the section and the row in natural order, never their names (a
// press is at most 64 bytes); the seats are read again on every screen. It
// also keeps the id of the message with the dialog's live keyboard: a press
// on any other message is an old button and changes nothing.
// Presses are "sk:<kind>:<arg>":
//
//	sk:st          the start screen    sk:cl / sk:op   choose a row (all / with closed seats)
//	sk:sec         the sections        sk:s:<i>        section i
//	sk:p:<n>       rows page n         sk:r:<i>        row i of the section
//	sk:rw          the row's card      sk:w:<c|o>      the whole row: close or open
//	sk:n           type seat numbers   sk:go:<c|o>     apply the confirmation shown
//	sk:rq:<batch>  ask to undo a batch sk:rv:<batch>   undo the batch asked or just applied
//	sk:back        up to the date      sk:home         the main menu

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

const seatCloseDialogKind = "seatclose"

// The dialog's steps.
const (
	skStepStart    = "start"
	skStepSections = "sections"
	skStepRows     = "rows"
	skStepRow      = "row"
	skStepPick     = "pick"
	skStepConfirm  = "confirm"
	skStepDone     = "done"
	skStepUndo     = "undo"
	skStepDates    = "dates"
)

// skDatesPerPage is how many date buttons one page of the date choice shows.
const skDatesPerPage = 24

// Where the dialog was entered from: "Back" of the start screen leads there.
const (
	skFromCard  = "card"  // the event card, straight to the only seated date
	skFromDates = "dates" // the event card, through the date choice
)

// skRowsPerPage is how many row buttons one page of a section shows.
const skRowsPerPage = 24

// skMaxClosedLines is how many rows with closed seats the start screen lists.
const skMaxClosedLines = 30

// seatCloseDialog is the screens' state, stored as the bot_dialogs row's JSON.
type seatCloseDialog struct {
	OrgID     uuid.UUID `json:"org_id"`
	EventID   uuid.UUID `json:"event_id"`
	SessionID uuid.UUID `json:"session_id"`
	EventName string    `json:"event_name"`
	When      string    `json:"when"`
	Tz        string    `json:"tz,omitempty"`
	MsgID     int       `json:"msg_id,omitempty"`
	// From is where the dialog was entered (skFromCard, skFromDates; "" is the
	// event's dates list).
	From      string `json:"from,omitempty"`
	DatesPage int    `json:"dates_page,omitempty"`
	// OnlyClosed shows only the sections and rows with closed seats ("Open
	// closed seats").
	OnlyClosed bool `json:"only_closed,omitempty"`
	// Sec and Row are indexes in skGroup's natural order; Page the rows page.
	Sec  int `json:"sec"`
	Row  int `json:"row"`
	Page int `json:"page,omitempty"`
	// Whole is a confirmation of the whole row for Act; otherwise Pick holds
	// the typed seat numbers and both actions are offered.
	Whole bool   `json:"whole,omitempty"`
	Act   string `json:"act,omitempty"`
	Pick  []int  `json:"pick,omitempty"`
	// KeysC and KeysO name the SET of seats the confirmation showed for a
	// close and an open (skKeysHash): a press applies only that set.
	KeysC string `json:"keys_c,omitempty"`
	KeysO string `json:"keys_o,omitempty"`
	// Batch is the batch just applied (the result's "Undo") or the batch the
	// undo question asks about.
	Batch string `json:"batch,omitempty"`
}

func (b *Bot) loadSeatCloseState(ctx context.Context, tg int64, orgID uuid.UUID) (st seatCloseDialog, step string, found, expired bool) {
	step, found, expired, err := b.dialogs.Load(ctx, tg, seatCloseDialogKind, &st)
	if err != nil {
		b.logger.Error("eventbot: seat close dialog load failed", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
		return seatCloseDialog{}, "", false, false
	}
	if found && st.OrgID != orgID {
		return seatCloseDialog{}, "", false, false
	}
	return st, step, found, expired
}

func (b *Bot) saveSeatCloseState(ctx context.Context, tg int64, st seatCloseDialog, step string) {
	orgID := st.OrgID
	if err := b.dialogs.Save(ctx, tg, &orgID, seatCloseDialogKind, step, st, dialogTTL); err != nil {
		b.logger.Error("eventbot: seat close dialog save failed", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
	}
}

// leaveSeatClose ends the dialog.
func (b *Bot) leaveSeatClose(ctx context.Context, tg int64) {
	if err := b.dialogs.Delete(ctx, tg, seatCloseDialogKind); err != nil {
		b.logger.Warn("eventbot: seat close dialog clear failed", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
	}
}

// skKeyboard turns buttons into inline buttons whose callbacks carry "sk:".
func skKeyboard(rows [][]Button) *models.InlineKeyboardMarkup {
	out := make([][]models.InlineKeyboardButton, 0, len(rows))
	for _, r := range rows {
		line := make([]models.InlineKeyboardButton, 0, len(r))
		for _, bt := range r {
			line = append(line, models.InlineKeyboardButton{Text: bt.Label, CallbackData: "sk:" + bt.Data})
		}
		out = append(out, line)
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: out}
}

func (b *Bot) skNav(loc, back string) [][]Button {
	return [][]Button{
		{{Label: "« " + b.texts.T(loc, "bot.btn_back", nil), Data: back}},
		{{Label: b.texts.T(loc, "bot.btn_home", nil), Data: "home"}},
	}
}

// skShow saves the state at step and draws the screen. The state is saved
// before the screen goes out (a quick press must find it) with no message id,
// then again with the id of the message that carries the new keyboard: from
// then on a press on any other message is an old button.
func (b *Bot) skShow(ctx context.Context, chatID int64, msgID *int, id *Identity, st seatCloseDialog, step, text string, rows [][]Button) {
	st.MsgID = 0
	b.saveSeatCloseState(ctx, id.Link.TelegramUserID, st, step)
	if sent := b.skReply(ctx, chatID, msgID, clipMessage(text, maxMessageRunes), skKeyboard(rows)); sent != 0 {
		st.MsgID = sent
		b.saveSeatCloseState(ctx, id.Link.TelegramUserID, st, step)
	}
}

// skReply is reply (replyChecked) that also tells the id of the message the
// screen is now on: the pressed one when it was redrawn in place, else the
// new message. 0 means the screen did not go out.
func (b *Bot) skReply(ctx context.Context, chatID int64, editMsgID *int, text string, kb *models.InlineKeyboardMarkup) int {
	replaced := 0
	if editMsgID != nil {
		replaced = *editMsgID
		a := actionIn(ctx, chatID)
		if target, ok := editTarget(a, replaced); ok {
			if err := b.edit(ctx, chatID, target, text, kb); err == nil {
				if target != a.pressed && hasCallbacks(kb) {
					b.takeOver(ctx, chatID, a, replaced)
				}
				return target
			}
		}
	}
	sent, err := b.post(ctx, chatID, replaced, text, kb)
	if err != nil {
		b.logger.Warn("eventbot: sendMessage failed", slog.Int64("chat_id", chatID), slog.String("error", err.Error()))
		return 0
	}
	return sent
}

// ─── names ───────────────────────────────────────────────────────────────────

func (b *Bot) skHead(loc string, st seatCloseDialog) string {
	return b.texts.T(loc, "bot.sk.head", map[string]any{"Name": Esc(st.EventName), "When": Esc(st.When)})
}

// skSectionName is a section's name for a person (escaped).
func (b *Bot) skSectionName(loc, name string) string {
	if strings.TrimSpace(name) == "" {
		return b.texts.T(loc, "bot.sk.no_sector", nil)
	}
	return Esc(name)
}

// skRowTitle is a row's name for a person (escaped): a bare number reads
// "Row 5", a name of its own stays as it is.
func (b *Bot) skRowTitle(loc, name string) string {
	n := strings.TrimSpace(name)
	if n == "" || skIsDigit(n[0]) {
		if n == "" {
			n = "—"
		}
		return b.texts.T(loc, "bot.sk.row_word", map[string]any{"Label": Esc(n)})
	}
	return Esc(n)
}

// skPlace names a row with its section (escaped).
func (b *Bot) skPlace(loc, sec, row string) string {
	return b.texts.T(loc, "bot.sk.row_place", map[string]any{"Name": b.skSectionName(loc, sec), "Label": b.skRowTitle(loc, row)})
}

// ─── entry ────────────────────────────────────────────────────────────────────

// seatCloseOpen starts the dialog on one date and shows the start screen.
// The date is looked up in the event's own list, so a session that is not the
// event's (or the organization's) reads as not found.
func (b *Bot) seatCloseOpen(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, eventID, sessionID uuid.UUID, eventName string) {
	b.skOpenDate(ctx, chatID, editMsgID, id, jwt, eventID, sessionID, eventName, "", 0)
}

// skOpenDate is seatCloseOpen that remembers where the person came from
// (skFromCard, skFromDates with the page of the date choice, or "" for the
// dates list): "Back" of the start screen leads there.
func (b *Bot) skOpenDate(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, eventID, sessionID uuid.UUID, eventName, from string, datesPage int) {
	loc := id.Locale()
	orgID := id.Current.OrgID
	sessions, err := b.arena.ListSessions(ctx, jwt, orgID, eventID)
	if err != nil {
		b.ecError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	var found *openapi.SessionItem
	for i := range sessions {
		if sessions[i].Id == sessionID {
			found = &sessions[i]
		}
	}
	if found == nil || !isSeatedSession(*found) || string(found.Status) == "cancelled" {
		// No dialog is left behind: "Back" goes to the event's card.
		b.leaveSeatClose(ctx, id.Link.TelegramUserID)
		b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.sk.not_seated", nil), b.cardKeyboard(loc, "ec:o:"+eventID.String()))
		return
	}
	st := seatCloseDialog{OrgID: orgID, EventID: eventID, SessionID: sessionID, EventName: eventName, From: from, DatesPage: datesPage}
	if sum, err := b.arena.SessionSummary(ctx, jwt, orgID, sessionID); err == nil && sum.Session.VenueTimezone != nil {
		st.Tz = *sum.Session.VenueTimezone
	}
	st.When = FormatWhen(found.StartAt, st.Tz)
	b.skShowStart(ctx, chatID, editMsgID, id, jwt, st, "")
}

// skPickDate is the way in from the event card ("sk:e:<event>"): an event
// with one live seated date (isSeatedSession, the same test as the dialog's
// own) opens its start screen at once, one with several asks for the date
// first ("sk:d:<session>", skDatesPerPage a page, "sk:dp:<page>"), one with
// none says there is nothing to close.
func (b *Bot) skPickDate(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, eventID uuid.UUID, page int) {
	loc := id.Locale()
	orgID := id.Current.OrgID
	sum, err := b.arena.EventSummary(ctx, jwt, orgID, eventID)
	if err != nil {
		b.ecError(ctx, chatID, msgID, id, err, "home")
		return
	}
	sessions, err := b.arena.ListSessions(ctx, jwt, orgID, eventID)
	if err != nil {
		b.ecError(ctx, chatID, msgID, id, err, "home")
		return
	}
	dates := skSeatedSessions(sessions)
	name := sum.Event.Name
	switch {
	case len(dates) == 0:
		b.leaveSeatClose(ctx, id.Link.TelegramUserID)
		b.reply(ctx, chatID, msgID, b.texts.T(loc, "bot.sk.not_seated", nil), b.cardKeyboard(loc, "ec:o:"+eventID.String()))
		return
	case len(dates) == 1:
		b.skOpenDate(ctx, chatID, msgID, id, jwt, eventID, dates[0].Id, name, skFromCard, 0)
		return
	}
	// The venue's time zone and name come from the summary.
	type place struct{ tz, venue string }
	places := map[uuid.UUID]place{}
	for _, s := range sum.Sessions {
		var p place
		if s.VenueTimezone != nil {
			p.tz = *s.VenueTimezone
		}
		if s.VenueName != nil {
			p.venue = strings.TrimSpace(*s.VenueName)
		}
		places[s.Id] = p
	}
	pages := (len(dates) + skDatesPerPage - 1) / skDatesPerPage
	page = max(1, min(page, pages))
	from := (page - 1) * skDatesPerPage
	var rows [][]Button
	for _, d := range dates[from:min(from+skDatesPerPage, len(dates))] {
		p := places[d.Id]
		label := FormatWhen(d.StartAt, p.tz)
		if p.venue != "" {
			label += " · " + p.venue
		}
		rows = append(rows, []Button{{Label: label, Data: "d:" + d.Id.String()}})
	}
	if pages > 1 {
		var pg []Button
		if page > 1 {
			pg = append(pg, Button{Label: "‹", Data: "dp:" + strconv.Itoa(page-1)})
		}
		if page < pages {
			pg = append(pg, Button{Label: "›", Data: "dp:" + strconv.Itoa(page+1)})
		}
		rows = append(rows, pg)
	}
	rows = append(rows, b.skNav(loc, "back")...)
	st := seatCloseDialog{OrgID: orgID, EventID: eventID, EventName: name, Page: page}
	text := b.texts.T(loc, "bot.sk.pick_date", map[string]any{"Name": Esc(name), "Page": page, "Pages": pages})
	b.skShow(ctx, chatID, msgID, id, st, skStepDates, text, rows)
}

// skLoad reads the date's seats and groups them.
func (b *Bot) skLoad(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, st seatCloseDialog) ([]skSection, bool) {
	res, err := b.arena.SessionSeatsAdmin(ctx, jwt, st.SessionID)
	if err != nil {
		b.ecError(ctx, chatID, msgID, id, err, "home")
		return nil, false
	}
	return skGroup(res.Seats), true
}

// ─── the start screen ─────────────────────────────────────────────────────────

func (b *Bot) skShowStart(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, st seatCloseDialog, note string) {
	loc := id.Locale()
	secs, ok := b.skLoad(ctx, chatID, msgID, id, jwt, st)
	if !ok {
		return
	}
	st.OnlyClosed, st.Whole, st.Act, st.Pick, st.KeysC, st.KeysO, st.Batch = false, false, "", nil, "", "", ""
	var sb strings.Builder
	sb.WriteString(note + b.skHead(loc, st))
	tot := skTotals(secs)
	var rows [][]Button
	if tot.total() == 0 {
		sb.WriteString("\n\n" + b.texts.T(loc, "bot.sk.not_seated", nil))
	} else {
		sb.WriteString("\n\n" + b.texts.T(loc, "bot.sk.totals", map[string]any{"Closed": tot.Closed, "Free": tot.Free, "Held": tot.Taken}))
		if tot.Closed == 0 {
			sb.WriteString("\n\n" + b.texts.T(loc, "bot.sk.none_closed", nil))
		} else {
			sb.WriteString("\n\n" + b.texts.T(loc, "bot.sk.closed_title", nil))
			lines, more := 0, 0
			for _, s := range secs {
				for _, r := range s.Rows {
					if r.Closed == 0 {
						continue
					}
					if lines >= skMaxClosedLines {
						more++
						continue
					}
					lines++
					sb.WriteString("\n" + b.texts.T(loc, "bot.sk.closed_line", map[string]any{
						"Name": b.skPlace(loc, s.Name, r.Name), "Value": Esc(skSeatList(r.closedNumbers())),
					}))
				}
			}
			if more > 0 {
				sb.WriteString("\n" + b.texts.TN(loc, "bot.sk.closed_more", more, map[string]any{"Count": more}))
			}
		}
		rows = append(rows, []Button{{Label: b.texts.T(loc, "bot.sk.close_btn", nil), Data: "cl"}})
		if tot.Closed > 0 {
			rows = append(rows, []Button{{Label: b.texts.T(loc, "bot.sk.open_btn", nil), Data: "op"}})
		}
	}
	// The newest batch, when it is a close or an open that can still be undone.
	// The button only asks (skAskUndo): the batch may not be this person's.
	if last, err := b.arena.LastSeatBatch(ctx, jwt, st.OrgID, st.SessionID); err == nil && skUndoable(last) {
		sb.WriteString("\n\n" + b.texts.TN(loc, "bot.sk.last_batch", int(last.ChangedCount), map[string]any{
			"When": Esc(FormatWhen(last.AppliedAt, st.Tz)), "Count": last.ChangedCount,
		}))
		rows = append(rows, []Button{{Label: b.texts.T(loc, "bot.sk.undo_last_btn", nil), Data: "rq:" + last.Id.String()}})
	}
	rows = append(rows, b.skNav(loc, "back")...)
	b.skShow(ctx, chatID, msgID, id, st, skStepStart, sb.String(), rows)
}

// ─── callbacks ────────────────────────────────────────────────────────────────

// seatCloseCallback handles every "sk:<data>" press.
func (b *Bot) seatCloseCallback(ctx context.Context, chatID int64, msgID int, from *models.User, data string) {
	id, jwt, ok := b.ecIdentity(ctx, chatID, &msgID, from)
	if !ok {
		return
	}
	b.seatClosePress(ctx, chatID, msgID, from, id, jwt, data)
}

// seatClosePress is a press of a person already known.
func (b *Bot) seatClosePress(ctx context.Context, chatID int64, msgID int, from *models.User, id *Identity, jwt, data string) {
	loc := id.Locale()
	if !canSeatLayout(id) {
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.ec.no_rights", nil), b.backKeyboard(loc, "home"))
		return
	}
	kind, arg, _ := strings.Cut(data, ":")
	if kind == "home" {
		b.leaveSeatClose(ctx, from.ID)
		b.showHome(ctx, chatID, &msgID, from, "")
		return
	}
	if kind == "e" {
		// "🔒 Seats" of the event card starts the dialog afresh.
		eventID, err := uuid.Parse(arg)
		if err != nil {
			return
		}
		b.skPickDate(ctx, chatID, &msgID, id, jwt, eventID, 1)
		return
	}
	st, step, found, expired := b.loadSeatCloseState(ctx, from.ID, id.Current.OrgID)
	if !found {
		key := "bot.sk.gone"
		if expired {
			key = "bot.dialog_expired"
		}
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, key, nil), b.backKeyboard(loc, "events:1"))
		return
	}
	// A button of an older screen of this dialog changes nothing; only "to the
	// start screen" is taken from it (that is the way out it offers). A stored
	// 0 is a screen whose message is not known (it did not go out).
	if st.MsgID != 0 && msgID != st.MsgID && kind != "st" {
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.sk.stale_button", nil), skKeyboard([][]Button{
			{{Label: b.texts.T(loc, "bot.sk.to_start_btn", nil), Data: "st"}},
			{{Label: b.texts.T(loc, "bot.btn_home", nil), Data: "home"}},
		}))
		return
	}
	m := &msgID

	switch kind {
	case "back":
		// Up to where the person came from: the event card (straight or from
		// the date choice), the date choice, or the event's dates list.
		switch {
		case step == skStepDates || st.From == skFromCard:
			b.leaveSeatClose(ctx, from.ID)
			b.showEvent(ctx, chatID, m, from, st.EventID, 0)
		case st.From == skFromDates:
			b.skPickDate(ctx, chatID, m, id, jwt, st.EventID, st.DatesPage)
		default:
			b.leaveSeatClose(ctx, from.ID)
			b.sessionsOpen(ctx, chatID, m, from, st.EventID)
		}
	case "st":
		if st.SessionID == uuid.Nil {
			b.skPickDate(ctx, chatID, m, id, jwt, st.EventID, st.Page)
			return
		}
		b.skShowStart(ctx, chatID, m, id, jwt, st, "")
	case "dp":
		b.skPickDate(ctx, chatID, m, id, jwt, st.EventID, ParsePage(arg))
	case "d":
		sessionID, err := uuid.Parse(arg)
		if err != nil || step != skStepDates {
			b.skPickDate(ctx, chatID, m, id, jwt, st.EventID, st.Page)
			return
		}
		b.skOpenDate(ctx, chatID, m, id, jwt, st.EventID, sessionID, st.EventName, skFromDates, st.Page)
	case "cl", "op":
		st.OnlyClosed = kind == "op"
		b.skShowSections(ctx, chatID, m, id, jwt, st)
	case "sec":
		b.skShowSections(ctx, chatID, m, id, jwt, st)
	case "s":
		n, err := strconv.Atoi(arg)
		if err != nil || n < 0 {
			b.skShowStart(ctx, chatID, m, id, jwt, st, "")
			return
		}
		st.Sec, st.Page = n, 1
		b.skShowRows(ctx, chatID, m, id, jwt, st)
	case "p":
		st.Page = ParsePage(arg)
		b.skShowRows(ctx, chatID, m, id, jwt, st)
	case "r":
		n, err := strconv.Atoi(arg)
		if err != nil || n < 0 {
			b.skShowStart(ctx, chatID, m, id, jwt, st, "")
			return
		}
		st.Row = n
		b.skShowRow(ctx, chatID, m, id, jwt, st, "")
	case "rw":
		b.skShowRow(ctx, chatID, m, id, jwt, st, "")
	case "w":
		if arg != skActClose && arg != skActOpen {
			b.skShowRow(ctx, chatID, m, id, jwt, st, "")
			return
		}
		st.Whole, st.Act, st.Pick = true, arg, nil
		b.skShowConfirm(ctx, chatID, m, id, jwt, st, "")
	case "n":
		b.skAskSeats(ctx, chatID, m, id, jwt, st, "")
	case "go":
		b.skApply(ctx, chatID, m, id, jwt, st, step, arg)
	case "rq":
		b.skAskUndo(ctx, chatID, m, id, jwt, st, arg)
	case "rv":
		b.skRevert(ctx, chatID, m, id, jwt, st, step, arg)
	default:
		b.skShowStart(ctx, chatID, m, id, jwt, st, "")
	}
}

// skLocate finds the dialog's section and row in a fresh grouping. A hall
// that changed meanwhile sends the person to the start screen.
func (b *Bot) skLocate(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, st seatCloseDialog, needRow bool) (skSection, skRow, int, bool) {
	secs, ok := b.skLoad(ctx, chatID, msgID, id, jwt, st)
	if !ok {
		return skSection{}, skRow{}, 0, false
	}
	if st.Sec < 0 || st.Sec >= len(secs) || (needRow && (st.Row < 0 || st.Row >= len(secs[st.Sec].Rows))) {
		b.skShowStart(ctx, chatID, msgID, id, jwt, st, b.texts.T(id.Locale(), "bot.sk.row_gone", nil)+"\n\n")
		return skSection{}, skRow{}, 0, false
	}
	sec := secs[st.Sec]
	if !needRow {
		return sec, skRow{}, len(secs), true
	}
	return sec, sec.Rows[st.Row], len(secs), true
}

// ─── sections and rows ────────────────────────────────────────────────────────

func skCountMark(closed int) string {
	if closed == 0 {
		return ""
	}
	return " · 🔒" + strconv.Itoa(closed)
}

// skShowSections lists the sections; a hall with one goes straight to its rows.
func (b *Bot) skShowSections(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, st seatCloseDialog) {
	loc := id.Locale()
	secs, ok := b.skLoad(ctx, chatID, msgID, id, jwt, st)
	if !ok {
		return
	}
	var shown []int
	for i, s := range secs {
		if !st.OnlyClosed || s.Closed > 0 {
			shown = append(shown, i)
		}
	}
	if len(shown) == 0 {
		b.skShowStart(ctx, chatID, msgID, id, jwt, st, "")
		return
	}
	if len(secs) == 1 || len(shown) == 1 {
		st.Sec, st.Page = shown[0], 1
		b.skShowRows(ctx, chatID, msgID, id, jwt, st)
		return
	}
	var rows [][]Button
	for _, i := range shown {
		s := secs[i]
		label := s.Name
		if strings.TrimSpace(label) == "" {
			label = b.texts.T(loc, "bot.sk.no_sector", nil)
		}
		rows = append(rows, []Button{{Label: label + skCountMark(s.Closed), Data: "s:" + strconv.Itoa(i)}})
	}
	rows = append(rows, b.skNav(loc, "st")...)
	text := b.skHead(loc, st) + "\n\n" + b.texts.T(loc, "bot.sk.pick_sector", nil)
	b.skShow(ctx, chatID, msgID, id, st, skStepSections, text, rows)
}

// skShowRows lists one page of the section's rows.
func (b *Bot) skShowRows(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, st seatCloseDialog) {
	loc := id.Locale()
	sec, _, nSecs, ok := b.skLocate(ctx, chatID, msgID, id, jwt, st, false)
	if !ok {
		return
	}
	var shown []int
	for i, r := range sec.Rows {
		if !st.OnlyClosed || r.Closed > 0 {
			shown = append(shown, i)
		}
	}
	if len(shown) == 0 {
		b.skShowStart(ctx, chatID, msgID, id, jwt, st, "")
		return
	}
	pages := (len(shown) + skRowsPerPage - 1) / skRowsPerPage
	if st.Page < 1 {
		st.Page = 1
	}
	if st.Page > pages {
		st.Page = pages
	}
	from := (st.Page - 1) * skRowsPerPage
	to := min(from+skRowsPerPage, len(shown))
	var rows [][]Button
	var line []Button
	for _, i := range shown[from:to] {
		r := sec.Rows[i]
		name := r.Name
		if strings.TrimSpace(name) == "" {
			name = "—"
		}
		line = append(line, Button{Label: name + skCountMark(r.Closed), Data: "r:" + strconv.Itoa(i)})
		if len(line) == 4 {
			rows, line = append(rows, line), nil
		}
	}
	if len(line) > 0 {
		rows = append(rows, line)
	}
	if pages > 1 {
		var pg []Button
		if st.Page > 1 {
			pg = append(pg, Button{Label: "‹", Data: "p:" + strconv.Itoa(st.Page-1)})
		}
		if st.Page < pages {
			pg = append(pg, Button{Label: "›", Data: "p:" + strconv.Itoa(st.Page+1)})
		}
		rows = append(rows, pg)
	}
	back := "st"
	if nSecs > 1 {
		back = "sec"
	}
	rows = append(rows, b.skNav(loc, back)...)
	text := b.skHead(loc, st) + "\n\n" + b.texts.T(loc, "bot.sk.pick_row", map[string]any{
		"Name": b.skSectionName(loc, sec.Name), "Page": st.Page, "Pages": pages,
	})
	b.skShow(ctx, chatID, msgID, id, st, skStepRows, text, rows)
}

// ─── the row ──────────────────────────────────────────────────────────────────

func (b *Bot) skShowRow(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, st seatCloseDialog, note string) {
	loc := id.Locale()
	sec, row, _, ok := b.skLocate(ctx, chatID, msgID, id, jwt, st, true)
	if !ok {
		return
	}
	st.Whole, st.Act, st.Pick, st.KeysC, st.KeysO = false, "", nil, "", ""
	text := note + b.skHead(loc, st) + "\n\n" + b.texts.T(loc, "bot.sk.row_card", map[string]any{
		"Name": b.skPlace(loc, sec.Name, row.Name), "Seats": row.total(),
		"Free": row.Free, "Unavailable": row.Closed, "Held": row.Taken,
	})
	if row.Closed > 0 {
		text += "\n" + b.texts.T(loc, "bot.sk.row_closed", map[string]any{"Value": Esc(skSeatList(row.closedNumbers()))})
	}
	var rows [][]Button
	if row.Free > 0 {
		rows = append(rows, []Button{{Label: b.texts.T(loc, "bot.sk.close_row_btn", map[string]any{"Count": row.Free}), Data: "w:" + skActClose}})
	}
	if row.Closed > 0 {
		rows = append(rows, []Button{{Label: b.texts.T(loc, "bot.sk.open_row_btn", map[string]any{"Count": row.Closed}), Data: "w:" + skActOpen}})
	}
	if row.Free+row.Closed > 0 {
		rows = append(rows, []Button{{Label: b.texts.T(loc, "bot.sk.seats_btn", nil), Data: "n"}})
	}
	page := st.Page
	if page < 1 {
		page = 1
	}
	rows = append(rows, b.skNav(loc, "p:"+strconv.Itoa(page))...)
	b.skShow(ctx, chatID, msgID, id, st, skStepRow, text, rows)
}

// skAskSeats asks for the seat numbers (a typed answer, seatCloseText).
func (b *Bot) skAskSeats(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, st seatCloseDialog, note string) {
	loc := id.Locale()
	sec, row, _, ok := b.skLocate(ctx, chatID, msgID, id, jwt, st, true)
	if !ok {
		return
	}
	text := note + b.skHead(loc, st) + "\n\n" + b.texts.T(loc, "bot.sk.ask_seats", map[string]any{
		"Name": b.skPlace(loc, sec.Name, row.Name), "Value": Esc(skSeatList(row.numbers())),
	})
	b.skShow(ctx, chatID, msgID, id, st, skStepPick, text, b.skNav(loc, "rw"))
}

// seatCloseText takes the typed seat numbers. It reports whether the text was
// taken.
func (b *Bot) seatCloseText(ctx context.Context, chatID int64, from *models.User, text string) bool {
	var st seatCloseDialog
	step, found, expired, err := b.dialogs.Load(ctx, from.ID, seatCloseDialogKind, &st)
	if err != nil {
		b.logger.Error("eventbot: seat close dialog load failed", slog.Int64("telegram_user_id", from.ID), slog.String("error", err.Error()))
		return false
	}
	if expired {
		loc := NormalizeLocale(from.LanguageCode)
		if id, _, err := b.resolveIdentity(ctx, from.ID); err == nil {
			loc = id.Locale()
		}
		b.send(ctx, chatID, b.texts.T(loc, "bot.dialog_expired", nil), &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
			{{Text: b.texts.T(loc, "bot.btn_events", nil), CallbackData: "el:new"}},
			{{Text: b.texts.T(loc, "bot.btn_home", nil), CallbackData: "home"}},
		}})
		return true
	}
	if !found || step != skStepPick {
		return false
	}
	id, jwt, err := b.resolveIdentity(ctx, from.ID)
	if err != nil {
		b.leaveSeatClose(ctx, from.ID)
		return false
	}
	return b.seatCloseTyped(ctx, chatID, from, id, jwt, st, text)
}

// seatCloseTyped takes the typed seat numbers of a person already known. A
// person of another organization now, or one who may not close seats, ends
// the dialog and the text is not taken.
func (b *Bot) seatCloseTyped(ctx context.Context, chatID int64, from *models.User, id *Identity, jwt string, st seatCloseDialog, text string) bool {
	if id == nil || id.Current == nil || id.Current.OrgID != st.OrgID || !canSeatLayout(id) {
		b.leaveSeatClose(ctx, from.ID)
		return false
	}
	loc := id.Locale()
	var edit *int
	if st.MsgID != 0 {
		edit = &st.MsgID
	}
	nums, perr := skParseNumbers(text)
	switch {
	case errors.Is(perr, errSkTooMany):
		b.skAskSeats(ctx, chatID, edit, id, jwt, st, b.texts.T(loc, "bot.sk.err_seats_many", map[string]any{"Total": skMaxPick})+"\n\n")
	case perr != nil:
		b.skAskSeats(ctx, chatID, edit, id, jwt, st, b.texts.T(loc, "bot.sk.err_seats", nil)+"\n\n")
	default:
		st.Whole, st.Act, st.Pick = false, "", nums
		b.skShowConfirm(ctx, chatID, edit, id, jwt, st, "")
	}
	return true
}

// ─── the confirmation ─────────────────────────────────────────────────────────

// skActs are the actions the confirmation offers.
func (st seatCloseDialog) skActs() []string {
	if st.Whole {
		return []string{st.Act}
	}
	return []string{skActClose, skActOpen}
}

// skPlans works out the confirmation's actions on a fresh row.
func (st seatCloseDialog) skPlans(row skRow) map[string]skPlan {
	out := map[string]skPlan{}
	var pick []int
	if !st.Whole {
		pick = st.Pick
		if pick == nil {
			pick = []int{}
		}
	}
	for _, a := range st.skActs() {
		out[a] = skMakePlan(row.Seats, a, pick)
	}
	return out
}

func (b *Bot) skShowConfirm(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, st seatCloseDialog, note string) {
	loc := id.Locale()
	sec, row, _, ok := b.skLocate(ctx, chatID, msgID, id, jwt, st, true)
	if !ok {
		return
	}
	if !st.Whole && len(st.Pick) == 0 {
		b.skShowRow(ctx, chatID, msgID, id, jwt, st, "")
		return
	}
	plans := st.skPlans(row)
	first := plans[st.skActs()[0]]
	// What the seats are now, read from either plan: a close changes the free
	// seats and finds the closed ones already so, an open the other way round.
	free, closed := len(first.Keys), first.Already
	if st.skActs()[0] == skActOpen {
		free, closed = first.Already, len(first.Keys)
	}
	counts := map[string]any{
		"Name": b.skPlace(loc, sec.Name, row.Name), "Label": Esc(skRanges(st.Pick)),
		"Free": free, "Closed": closed, "Held": first.Taken, "Seats": free + closed + first.Taken,
	}
	sumKey := "bot.sk.pick_summary"
	if st.Whole {
		sumKey = "bot.sk.row_summary"
	}
	var sb strings.Builder
	sb.WriteString(note + b.skHead(loc, st) + "\n\n" + b.texts.T(loc, sumKey, counts))
	if len(first.Missing) > 0 {
		sb.WriteString("\n" + b.texts.T(loc, "bot.sk.missing", map[string]any{"Value": Esc(skRanges(first.Missing))}))
	}
	// One sentence and one button per action that changes something; an
	// action that changes nothing is not mentioned at all.
	var rows [][]Button
	st.KeysC, st.KeysO = "", ""
	for _, a := range st.skActs() {
		p := plans[a]
		if len(p.Keys) == 0 {
			continue
		}
		c := len(p.Keys)
		n := map[string]any{"Count": c}
		if a == skActClose {
			st.KeysC = skKeysHash(p.Keys)
			sb.WriteString("\n\n" + b.texts.TN(loc, "bot.sk.will_close", c, n))
			rows = append(rows, []Button{{Label: b.texts.TN(loc, "bot.sk.do_close_btn", c, n), Data: "go:" + a}})
			continue
		}
		st.KeysO = skKeysHash(p.Keys)
		warn := "bot.sk.open_warn_pick"
		if st.Whole {
			warn = "bot.sk.open_warn_row"
		}
		sb.WriteString("\n\n" + b.texts.TN(loc, "bot.sk.will_open", c, n) + "\n" + b.texts.T(loc, warn, nil))
		rows = append(rows, []Button{{Label: b.texts.TN(loc, "bot.sk.do_open_btn", c, n), Data: "go:" + a}})
	}
	if len(rows) == 0 {
		sb.WriteString("\n\n" + b.texts.T(loc, "bot.sk.nothing", nil))
	} else {
		sb.WriteString("\n\n" + b.texts.T(loc, "bot.sk.confirm_footer", nil))
	}
	if !st.Whole {
		rows = append(rows, []Button{{Label: b.texts.T(loc, "bot.sk.seats_again_btn", nil), Data: "n"}})
	}
	rows = append(rows, b.skNav(loc, "rw")...)
	b.skShow(ctx, chatID, msgID, id, st, skStepConfirm, sb.String(), rows)
}

// ─── apply and undo ───────────────────────────────────────────────────────────

// skApply applies the confirmation shown, and only that one: the row is read
// again and a different SET of seats to change (even of the same count) shows
// the new confirmation without writing anything.
func (b *Bot) skApply(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, st seatCloseDialog, step, act string) {
	loc := id.Locale()
	if step != skStepConfirm || (act != skActClose && act != skActOpen) || (st.Whole && act != st.Act) {
		// An old button, or a second press after the change was applied.
		b.skShowRow(ctx, chatID, msgID, id, jwt, st, b.texts.T(loc, "bot.sk.stale", nil)+"\n\n")
		return
	}
	_, row, _, ok := b.skLocate(ctx, chatID, msgID, id, jwt, st, true)
	if !ok {
		return
	}
	p := st.skPlans(row)[act]
	shown := st.KeysC
	if act == skActOpen {
		shown = st.KeysO
	}
	if len(p.Keys) == 0 || skKeysHash(p.Keys) != shown {
		b.skShowConfirm(ctx, chatID, msgID, id, jwt, st, b.texts.T(loc, "bot.sk.stale", nil)+"\n\n")
		return
	}
	batch, err := b.arena.CreateSeatBatch(ctx, jwt, st.OrgID, st.SessionID, skBatchRequest(act, p.Keys))
	if err != nil {
		if strings.HasPrefix(APIErrorCode(err), "seat_batch.") || IsAPIError(err, http.StatusUnprocessableEntity) || IsAPIError(err, http.StatusConflict) {
			b.skShowRow(ctx, chatID, msgID, id, jwt, st, b.texts.T(loc, "bot.sk.err_apply", nil)+"\n\n")
			return
		}
		b.ecError(ctx, chatID, msgID, id, err, "home")
		return
	}
	key := "bot.sk.done_close"
	if act == skActOpen {
		key = "bot.sk.done_open"
	}
	text := b.skHead(loc, st) + "\n\n" + b.texts.T(loc, key, map[string]any{"Count": len(batch.Changes)})
	if n := len(batch.Skipped); n > 0 {
		text += "\n" + b.texts.T(loc, "bot.sk.done_skipped", map[string]any{"Count": n})
	}
	var rows [][]Button
	if len(batch.Changes) > 0 {
		text += "\n\n" + b.texts.T(loc, "bot.sk.undo_hint", nil)
		rows = append(rows, []Button{{Label: b.texts.T(loc, "bot.sk.undo_btn", nil), Data: "rv:" + batch.Id.String()}})
	}
	rows = append(rows,
		[]Button{{Label: b.texts.T(loc, "bot.sk.to_row_btn", nil), Data: "rw"}},
		[]Button{{Label: b.texts.T(loc, "bot.sk.to_start_btn", nil), Data: "st"}},
		[]Button{{Label: b.texts.T(loc, "bot.btn_home", nil), Data: "home"}},
	)
	st.Batch, st.KeysC, st.KeysO = batch.Id.String(), "", ""
	b.skShow(ctx, chatID, msgID, id, st, skStepDone, text, rows)
}

// skUndoable reports whether a batch is a close or an open that can still be
// undone.
func skUndoable(last *openapi.SeatBatchSummary) bool {
	return last != nil && last.RevertedAt == nil && (last.Kind == "close" || last.Kind == "open") && last.ChangedCount > 0
}

// skAskUndo asks before the newest batch of the date is undone: it may have
// been made by another person or outside the bot, so the question tells what
// the undo does (a close opens again, an open closes again) and how many
// seats it touches. Only the answer's button undoes it.
func (b *Bot) skAskUndo(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, st seatCloseDialog, arg string) {
	loc := id.Locale()
	batchID, err := uuid.Parse(arg)
	if err != nil {
		b.skShowStart(ctx, chatID, msgID, id, jwt, st, "")
		return
	}
	last, err := b.arena.LastSeatBatch(ctx, jwt, st.OrgID, st.SessionID)
	if err != nil {
		b.ecError(ctx, chatID, msgID, id, err, "home")
		return
	}
	if !skUndoable(last) || last.Id != batchID {
		// Another change came since the start screen was drawn.
		b.skShowStart(ctx, chatID, msgID, id, jwt, st, b.texts.T(loc, "bot.sk.err_undo", nil)+"\n\n")
		return
	}
	key := "bot.sk.undo_ask_close"
	if last.Kind == "open" {
		key = "bot.sk.undo_ask_open"
	}
	text := b.skHead(loc, st) + "\n\n" + b.texts.TN(loc, key, int(last.ChangedCount), map[string]any{
		"When": Esc(FormatWhen(last.AppliedAt, st.Tz)), "Count": last.ChangedCount,
	}) + "\n\n" + b.texts.T(loc, "bot.sk.undo_ask_note", nil)
	rows := [][]Button{{{Label: b.texts.T(loc, "bot.sk.undo_do_btn", map[string]any{"Count": last.ChangedCount}), Data: "rv:" + batchID.String()}}}
	rows = append(rows, b.skNav(loc, "st")...)
	st.Batch, st.Whole, st.Act, st.Pick, st.KeysC, st.KeysO = batchID.String(), false, "", nil, "", ""
	b.skShow(ctx, chatID, msgID, id, st, skStepUndo, text, rows)
}

// skRevert puts a batch back: the one the undo question asked about, or the
// one the result screen just reported. Any other press (an old message, a
// second press after the undo) changes nothing; the API also refuses a batch
// that was already undone.
func (b *Bot) skRevert(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, st seatCloseDialog, step, arg string) {
	loc := id.Locale()
	batchID, err := uuid.Parse(arg)
	if err != nil {
		b.skShowStart(ctx, chatID, msgID, id, jwt, st, "")
		return
	}
	if (step != skStepDone && step != skStepUndo) || st.Batch != batchID.String() {
		b.skShowStart(ctx, chatID, msgID, id, jwt, st, b.texts.T(loc, "bot.sk.err_undo", nil)+"\n\n")
		return
	}
	batch, err := b.arena.RevertSeatBatch(ctx, jwt, st.OrgID, st.SessionID, batchID)
	if err != nil {
		if strings.HasPrefix(APIErrorCode(err), "seat_batch.") {
			b.skShowStart(ctx, chatID, msgID, id, jwt, st, b.texts.T(loc, "bot.sk.err_undo", nil)+"\n\n")
			return
		}
		b.ecError(ctx, chatID, msgID, id, err, "home")
		return
	}
	note := b.texts.T(loc, "bot.sk.undone", map[string]any{"Count": len(batch.Changes)})
	if n := len(batch.Skipped); n > 0 {
		note += "\n" + b.texts.T(loc, "bot.sk.undone_skipped", map[string]any{"Count": n})
	}
	b.skShowStart(ctx, chatID, msgID, id, jwt, st, note+"\n\n")
}
