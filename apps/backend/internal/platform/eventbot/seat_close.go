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
//  5. The result carries "Undo" (the batch is reverted).
//
// The state lives in ONE bot_dialogs row of kind "seatclose". It keeps the
// INDEXES of the section and the row in natural order, never their names (a
// press is at most 64 bytes); the seats are read again on every screen.
// Presses are "sk:<kind>:<arg>":
//
//	sk:st          the start screen    sk:cl / sk:op   choose a row (all / with closed seats)
//	sk:sec         the sections        sk:s:<i>        section i
//	sk:p:<n>       rows page n         sk:r:<i>        row i of the section
//	sk:rw          the row's card      sk:w:<c|o>      the whole row: close or open
//	sk:n           type seat numbers   sk:go:<c|o>     apply the confirmation shown
//	sk:rv:<batch>  undo a batch        sk:back         up to the date
//	sk:home        the main menu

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
	// ShownC and ShownO are the seat counts the confirmation showed.
	ShownC int `json:"shown_c,omitempty"`
	ShownO int `json:"shown_o,omitempty"`
	// Batch is the batch just applied, for the result's "Undo".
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

// skShow saves the state at step and draws the screen.
func (b *Bot) skShow(ctx context.Context, chatID int64, msgID *int, id *Identity, st seatCloseDialog, step, text string, rows [][]Button) {
	if msgID != nil {
		st.MsgID = *msgID
	}
	b.saveSeatCloseState(ctx, id.Link.TelegramUserID, st, step)
	b.reply(ctx, chatID, msgID, clipMessage(text, maxMessageRunes), skKeyboard(rows))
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
		b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.sk.not_seated", nil), skKeyboard(b.skNav(loc, "back")))
		return
	}
	st := seatCloseDialog{OrgID: orgID, EventID: eventID, SessionID: sessionID, EventName: eventName}
	if sum, err := b.arena.SessionSummary(ctx, jwt, orgID, sessionID); err == nil && sum.Session.VenueTimezone != nil {
		st.Tz = *sum.Session.VenueTimezone
	}
	st.When = FormatWhen(found.StartAt, st.Tz)
	b.skShowStart(ctx, chatID, editMsgID, id, jwt, st, "")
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
	st.OnlyClosed, st.Whole, st.Act, st.Pick, st.ShownC, st.ShownO, st.Batch = false, false, "", nil, 0, 0, ""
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
				sb.WriteString("\n" + b.texts.T(loc, "bot.sk.closed_more", map[string]any{"Count": more}))
			}
		}
		rows = append(rows, []Button{{Label: b.texts.T(loc, "bot.sk.close_btn", nil), Data: "cl"}})
		if tot.Closed > 0 {
			rows = append(rows, []Button{{Label: b.texts.T(loc, "bot.sk.open_btn", nil), Data: "op"}})
		}
	}
	// The newest batch, when it is a close or an open that can still be undone.
	if last, err := b.arena.LastSeatBatch(ctx, jwt, st.OrgID, st.SessionID); err == nil && last != nil &&
		last.RevertedAt == nil && (last.Kind == "close" || last.Kind == "open") && last.ChangedCount > 0 {
		sb.WriteString("\n\n" + b.texts.T(loc, "bot.sk.last_batch", map[string]any{
			"When": Esc(FormatWhen(last.AppliedAt, st.Tz)), "Count": last.ChangedCount,
		}))
		rows = append(rows, []Button{{Label: b.texts.T(loc, "bot.sk.undo_last_btn", nil), Data: "rv:" + last.Id.String()}})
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
	st, step, found, expired := b.loadSeatCloseState(ctx, from.ID, id.Current.OrgID)
	if !found {
		key := "bot.sk.gone"
		if expired {
			key = "bot.dialog_expired"
		}
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, key, nil), b.backKeyboard(loc, "events:1"))
		return
	}
	st.MsgID = msgID
	m := &msgID

	switch kind {
	case "back":
		b.leaveSeatClose(ctx, from.ID)
		b.sessionsOpen(ctx, chatID, m, from, st.EventID)
	case "st":
		b.skShowStart(ctx, chatID, m, id, jwt, st, "")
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
	case "rv":
		b.skRevert(ctx, chatID, m, id, jwt, st, arg)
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
	st.Whole, st.Act, st.Pick, st.ShownC, st.ShownO = false, "", nil, 0, 0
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
	if err != nil || id.Current == nil || id.Current.OrgID != st.OrgID || !canSeatLayout(id) {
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
	place := b.skPlace(loc, sec.Name, row.Name)
	label := Esc(skRanges(st.Pick))
	var sb strings.Builder
	sb.WriteString(note + b.skHead(loc, st) + "\n")
	var rows [][]Button
	st.ShownC, st.ShownO = 0, 0
	for _, a := range st.skActs() {
		p := plans[a]
		vals := map[string]any{"Name": place, "Label": label, "Count": len(p.Keys), "Held": p.Taken}
		var key, btn string
		if a == skActClose {
			key, btn = "bot.sk.confirm_close", "bot.sk.do_close_btn"
			vals["Unavailable"] = p.Already
			st.ShownC = len(p.Keys)
		} else {
			key, btn = "bot.sk.confirm_open", "bot.sk.do_open_btn"
			vals["Free"] = p.Already
			st.ShownO = len(p.Keys)
		}
		if st.Whole {
			key += "_row"
		}
		sb.WriteString("\n" + b.texts.T(loc, key, vals))
		if len(p.Keys) > 0 {
			rows = append(rows, []Button{{Label: b.texts.T(loc, btn, map[string]any{"Count": len(p.Keys)}), Data: "go:" + a}})
		}
	}
	if p := plans[st.skActs()[0]]; len(p.Missing) > 0 {
		sb.WriteString("\n\n" + b.texts.T(loc, "bot.sk.missing", map[string]any{"Value": Esc(skRanges(p.Missing))}))
	}
	if len(rows) == 0 {
		sb.WriteString("\n\n" + b.texts.T(loc, "bot.sk.nothing", nil))
	}
	if !st.Whole {
		rows = append(rows, []Button{{Label: b.texts.T(loc, "bot.sk.seats_again_btn", nil), Data: "n"}})
	}
	rows = append(rows, b.skNav(loc, "rw")...)
	b.skShow(ctx, chatID, msgID, id, st, skStepConfirm, sb.String(), rows)
}

// ─── apply and undo ───────────────────────────────────────────────────────────

// skApply applies the confirmation shown, and only that one: the row is read
// again and a different count of seats to change shows the new confirmation
// without writing anything.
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
	shown := st.ShownC
	if act == skActOpen {
		shown = st.ShownO
	}
	if len(p.Keys) == 0 || len(p.Keys) != shown {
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
	st.Batch, st.ShownC, st.ShownO = batch.Id.String(), 0, 0
	b.skShow(ctx, chatID, msgID, id, st, skStepDone, text, rows)
}

// skRevert puts a batch back. The press names the batch, so an old message
// keeps meaning THAT batch; the API refuses one that was already undone.
func (b *Bot) skRevert(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, st seatCloseDialog, arg string) {
	loc := id.Locale()
	batchID, err := uuid.Parse(arg)
	if err != nil {
		b.skShowStart(ctx, chatID, msgID, id, jwt, st, "")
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
