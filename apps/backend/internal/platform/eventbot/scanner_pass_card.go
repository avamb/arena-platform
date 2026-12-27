package eventbot

// scanner_pass_card.go — one controller: the screen, its settings, turning it
// off and its phones (spec 75, section 6). A pass made before spec 75 (a label,
// many phones) is shown on the same screens. The presses are listed in
// scanner_passes.go.

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// ─── the screen ───────────────────────────────────────────────────────────────

func (b *Bot) spCardText(loc string, p ScannerPass, tz, entrance string) string {
	status := spStatus(p, time.Now())
	standing := p.Kind == spKindStanding
	text := b.texts.T(loc, "bot.scan.line", map[string]any{"Label": Esc(spName(p)), "State": b.spStateText(loc, status)})
	if standing {
		text += "\n" + b.texts.T(loc, "bot.scan.cfg_standing", nil)
		if p.ValidUntil == nil {
			text += "\n" + b.texts.T(loc, "bot.scan.line_noterm", nil)
		} else {
			text += "\n" + b.texts.T(loc, "bot.scan.line_term", map[string]any{"Until": FormatWhen(*p.ValidUntil, tz)})
		}
	} else {
		text += "\n" + b.texts.T(loc, "bot.scan.line_dates", map[string]any{"Count": len(p.Sessions)})
		if w := b.spWindow(loc, p, tz); w != "" {
			text += "\n" + w
		}
		text += "\n" + entrance
	}
	text += "\n" + b.texts.T(loc, "bot.scan.line_phones", map[string]any{"N": p.Accepted, "Total": p.MaxDevices})
	var seen *time.Time
	for _, d := range p.Devices {
		if d.LastSeenAt != nil && (seen == nil || d.LastSeenAt.After(*seen)) {
			seen = d.LastSeenAt
		}
	}
	if seen != nil {
		text += "\n" + b.texts.T(loc, "bot.scan.phone_seen", map[string]any{"When": FormatWhen(*seen, tz)})
	}
	switch status {
	case "off":
		text += "\n\n" + b.texts.T(loc, "bot.scan.note_off", nil)
	case "closed":
		text += "\n\n" + b.texts.T(loc, "bot.scan.note_closed", nil)
	}
	return text
}

// spPassEvent is the event the pass's first date belongs to: where the screen goes back to.
func spPassEvent(p ScannerPass) (uuid.UUID, bool) {
	if len(p.Sessions) == 0 {
		return uuid.Nil, false
	}
	return p.Sessions[0].EventId, true
}

func (b *Bot) spCardKeyboard(loc string, p ScannerPass) [][]models.InlineKeyboardButton {
	pid := p.Id.String()
	status := spStatus(p, time.Now())
	btn := func(key, data string) models.InlineKeyboardButton {
		return models.InlineKeyboardButton{Text: b.texts.T(loc, key, nil), CallbackData: data}
	}
	var rows [][]models.InlineKeyboardButton
	if status == "on" {
		rows = append(rows, []models.InlineKeyboardButton{btn("bot.scan.send_btn", "sp:snd:"+pid), btn("bot.scan.link_btn", "sp:ln:"+pid)})
		rows = append(rows, []models.InlineKeyboardButton{btn("bot.scan.cfg_btn", "sp:cfg:"+pid), btn("bot.scan.off_btn", "sp:off:"+pid)})
	} else {
		if status == "off" {
			rows = append(rows, []models.InlineKeyboardButton{btn("bot.scan.on_btn", "sp:on:"+pid)})
		}
		rows = append(rows, []models.InlineKeyboardButton{btn("bot.scan.cfg_btn", "sp:cfg:"+pid)})
	}
	rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.devs_btn", map[string]any{"N": p.Accepted}), "sp:dv:"+pid))
	back := "sp:h"
	if p.Kind == spKindStanding {
		back = "sp:st"
	} else if ev, ok := spPassEvent(p); ok {
		back = "sp:l:" + ev.String()
	}
	rows = append(rows, spBtn("« "+b.texts.T(loc, "bot.scan.list_btn", nil), back), b.spHomeRow(loc))
	return rows
}

// spShowCard reads the pass afresh and draws its screen.
func (b *Bot) spShowCard(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, passID uuid.UUID, note string) {
	pass, err := b.arena.GetScannerPass(ctx, jwt, id.Current.OrgID, passID)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	b.spReplyCard(ctx, chatID, editMsgID, id, jwt, pass, note)
}

func (b *Bot) spReplyCard(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, pass ScannerPass, note string) {
	loc := id.Locale()
	tz := b.spTimezone(ctx, jwt, id, pass)
	entrance := ""
	if pass.Kind != spKindStanding {
		entrance = b.spCardEntrance(ctx, jwt, id, pass)
	}
	b.spShow(ctx, chatID, editMsgID, note+b.spCardText(loc, pass, tz, entrance), b.spCardKeyboard(loc, pass))
}

func (b *Bot) spTurnOff(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, passID uuid.UUID) {
	if err := b.arena.RevokeScannerPass(ctx, jwt, id.Current.OrgID, passID); err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	b.spShowCard(ctx, chatID, editMsgID, id, jwt, passID, b.texts.T(id.Locale(), "bot.scan.off_done", nil)+"\n\n")
}

// ─── settings ─────────────────────────────────────────────────────────────────

// spSettings draws the settings, each with a line that says what it does.
func (b *Bot) spSettings(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, passID uuid.UUID, note string) {
	loc := id.Locale()
	pass, err := b.arena.GetScannerPass(ctx, jwt, id.Current.OrgID, passID)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	pid := passID.String()
	tz := b.spTimezone(ctx, jwt, id, pass)
	status := spStatus(pass, time.Now())
	standing := pass.Kind == spKindStanding
	btn := func(key, data string) []models.InlineKeyboardButton { return spBtn(b.texts.T(loc, key, nil), data) }
	line := func(key string, vals map[string]any) string { return "\n\n" + b.texts.T(loc, key, vals) }
	text := note + b.texts.T(loc, "bot.scan.cfg_text", map[string]any{"Name": Esc(spName(pass))})
	var rows [][]models.InlineKeyboardButton

	if standing {
		text += line("bot.scan.cfg_standing", nil)
		if status != "off" {
			text += line("bot.scan.cfg_term", nil)
			rows = append(rows, btn("bot.scan.cfg_term_btn", "sp:tm:"+pid))
		}
	} else {
		if status != "off" {
			text += line("bot.scan.cfg_dates", nil) + line("bot.scan.cfg_entry", nil)
			rows = append(rows, btn("bot.scan.cfg_dates_btn", "sp:dt:"+pid), btn("bot.scan.entry_btn", "sp:en:"+pid))
		}
		if pass.ValidUntil == nil {
			text += line("bot.scan.cfg_noext", nil)
		} else if status != "off" || !pass.ValidUntil.After(time.Now()) {
			base := spExtendBase(*pass.ValidUntil, time.Now())
			text += line("bot.scan.cfg_ext", map[string]any{
				"Now":    FormatWhen(*pass.ValidUntil, tz),
				"Until":  FormatWhen(base.Add(time.Duration(spExtendHours[0])*time.Hour), tz),
				"Until6": FormatWhen(base.Add(time.Duration(spExtendHours[1])*time.Hour), tz),
			})
			for _, h := range spExtendHours {
				hours := strconv.Itoa(h)
				rows = append(rows, btn("bot.scan.ext"+hours+"_btn", "sp:ex:"+pid+":"+hours))
			}
		}
	}
	if status != "off" {
		text += line("bot.scan.cfg_names", nil)
		if pass.ShowGuestNames {
			rows = append(rows, btn("bot.scan.cfg_names_off_btn", "sp:gn:"+pid+":0"))
		} else {
			rows = append(rows, btn("bot.scan.cfg_names_on_btn", "sp:gn:"+pid+":1"))
		}
	}
	rows = append(rows, b.spBackRow(loc, "sp:v:"+pid), b.spHomeRow(loc))
	b.spShow(ctx, chatID, editMsgID, text, rows)
}

// spExtendBase is what an extension is counted from: the end of the window, or
// now for a window that is over.
func spExtendBase(until, now time.Time) time.Time {
	if until.Before(now) {
		return now
	}
	return until
}

func (b *Bot) spExtend(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, passID uuid.UUID, hours int) {
	loc := id.Locale()
	orgID := id.Current.OrgID
	pass, err := b.arena.GetScannerPass(ctx, jwt, orgID, passID)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	if pass.ValidUntil == nil {
		b.spReplyCard(ctx, chatID, editMsgID, id, jwt, pass, b.texts.T(loc, "bot.scan.ext_none", nil)+"\n\n")
		return
	}
	base := spExtendBase(*pass.ValidUntil, time.Now())
	updated, err := b.arena.ExtendScannerPass(ctx, jwt, orgID, passID, base.Add(time.Duration(hours)*time.Hour))
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "sp:v:"+passID.String())
		return
	}
	until := ""
	if updated.ValidUntil != nil {
		until = FormatWhen(*updated.ValidUntil, b.spTimezone(ctx, jwt, id, updated))
	}
	b.spReplyCard(ctx, chatID, editMsgID, id, jwt, updated, b.texts.T(loc, "bot.scan.ext_done", map[string]any{"Until": until})+"\n\n")
}

func (b *Bot) spGuestNames(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, passID uuid.UUID, on bool) {
	if _, err := b.arena.PatchScannerPass(ctx, jwt, id.Current.OrgID, passID, map[string]any{"show_guest_names": on}); err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "sp:cfg:"+passID.String())
		return
	}
	b.spSettings(ctx, chatID, editMsgID, id, jwt, passID, b.texts.T(id.Locale(), "bot.scan.saved", nil)+"\n\n")
}

// spTermOfPass asks the new term of a permanent controller.
func (b *Bot) spTermOfPass(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, passID uuid.UUID) {
	pass, err := b.arena.GetScannerPass(ctx, jwt, id.Current.OrgID, passID)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	if pass.Kind != spKindStanding || spStatus(pass, time.Now()) == "off" {
		b.spReplyCard(ctx, chatID, editMsgID, id, jwt, pass, "")
		return
	}
	b.spAskTerm(ctx, chatID, editMsgID, id, scannerPassDialog{
		OrgID: id.Current.OrgID, PassID: &passID, Standing: true, Name: spName(pass), Tz: b.spTimezone(ctx, jwt, id, pass),
	}, "")
}

// ─── the dates of a pass ──────────────────────────────────────────────────────

// spOpenDates offers the upcoming dates of the pass's events, the dates of the
// pass marked.
func (b *Bot) spOpenDates(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, passID uuid.UUID) {
	orgID := id.Current.OrgID
	back := "sp:cfg:" + passID.String()
	pass, err := b.arena.GetScannerPass(ctx, jwt, orgID, passID)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	if pass.Kind == spKindStanding || spStatus(pass, time.Now()) == "off" {
		b.spReplyCard(ctx, chatID, editMsgID, id, jwt, pass, "")
		return
	}
	on := map[uuid.UUID]bool{}
	var events []uuid.UUID
	seen := map[uuid.UUID]bool{}
	for _, s := range pass.Sessions {
		on[s.SessionId] = true
		if !seen[s.EventId] {
			seen[s.EventId] = true
			events = append(events, s.EventId)
		}
	}
	tz := b.spTimezone(ctx, jwt, id, pass)
	now := time.Now()
	st := scannerPassDialog{OrgID: orgID, PassID: &passID, Name: spName(pass)}
	for _, eventID := range events {
		sessions, err := b.arena.ListSessions(ctx, jwt, orgID, eventID)
		if err != nil {
			b.spError(ctx, chatID, editMsgID, id, err, back)
			return
		}
		name := ""
		if len(events) > 1 {
			if event, err := b.cardEvent(ctx, jwt, orgID, eventID); err == nil {
				name = " · " + truncate(event.Name, 20)
			}
		}
		for _, s := range sessions {
			// A date of the pass stays on offer even when it is over: saving must
			// not drop it silently.
			coming := s.SalesMode != "external" && string(s.Status) != "cancelled" && s.EndAt.After(now)
			if on[s.Id] || (coming && len(st.Sessions) < spMaxDates) {
				st.Sessions = append(st.Sessions, spSess{ID: s.Id, Label: FormatWhen(s.StartAt, tz) + name, On: on[s.Id]})
			}
		}
	}
	b.spRenderDates(ctx, chatID, editMsgID, id, st, "")
}

func (b *Bot) spRenderDates(ctx context.Context, chatID int64, editMsgID *int, id *Identity, st scannerPassDialog, note string) {
	loc := id.Locale()
	if editMsgID != nil {
		st.MsgID = *editMsgID
	}
	b.saveScannerPassState(ctx, id.Link.TelegramUserID, st, spStepDates)
	on := 0
	var rows [][]models.InlineKeyboardButton
	for i, s := range st.Sessions {
		mark := "⬜ "
		if s.On {
			mark = "✅ "
			on++
		}
		rows = append(rows, spBtn(mark+s.Label, "sp:t:"+strconv.Itoa(i)))
	}
	rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.dates_save_btn", nil), "sp:ds"),
		b.spBackRow(loc, "sp:cfg:"+st.PassID.String()))
	b.spShow(ctx, chatID, editMsgID, note+b.texts.T(loc, "bot.scan.dates_q", map[string]any{"Name": Esc(st.Name), "Count": on}), rows)
}

// spDatesPress handles a date switch and "Save"; the caller holds the person's
// lock.
func (b *Bot) spDatesPress(ctx context.Context, chatID int64, msgID int, from *models.User, id *Identity, jwt, kind, arg string) {
	loc := id.Locale()
	st, step, found := b.loadScannerPassState(ctx, from.ID, id.Current.OrgID)
	if !found || step != spStepDates || st.PassID == nil {
		b.spExpired(ctx, chatID, &msgID, loc)
		return
	}
	if kind == "t" {
		if i, err := strconv.Atoi(arg); err == nil && i >= 0 && i < len(st.Sessions) {
			st.Sessions[i].On = !st.Sessions[i].On
		}
		b.spRenderDates(ctx, chatID, &msgID, id, st, "")
		return
	}
	var chosen []uuid.UUID
	for _, s := range st.Sessions {
		if s.On {
			chosen = append(chosen, s.ID)
		}
	}
	if len(chosen) == 0 {
		b.spRenderDates(ctx, chatID, &msgID, id, st, b.texts.T(loc, "bot.scan.err_dates_none", nil)+"\n\n")
		return
	}
	passID := *st.PassID
	pass, err := b.arena.GetScannerPass(ctx, jwt, id.Current.OrgID, passID)
	if err != nil {
		b.spError(ctx, chatID, &msgID, id, err, "home")
		return
	}
	body, ok, err := b.spNewDatesBody(ctx, jwt, id, pass, chosen)
	if err != nil {
		b.spError(ctx, chatID, &msgID, id, err, "sp:cfg:"+passID.String())
		return
	}
	if !ok {
		b.spRenderDates(ctx, chatID, &msgID, id, st, b.texts.T(loc, "bot.scan.err_dates_entry", nil)+"\n\n")
		return
	}
	b.leaveScannerPass(ctx, from.ID)
	updated, err := b.arena.SetScannerPassDates(ctx, jwt, id.Current.OrgID, passID, body)
	if err != nil {
		b.spError(ctx, chatID, &msgID, id, err, "sp:cfg:"+passID.String())
		return
	}
	b.spReplyCard(ctx, chatID, &msgID, id, jwt, updated, b.texts.T(loc, "bot.scan.saved", nil)+"\n\n")
}

// spNewDatesBody is the request for the chosen dates. A date the pass already
// has keeps its stored limit; a new date takes the pass's marks. ok is false
// when that cannot be done without opening a date wider than the pass is: an
// empty list would mean every category.
func (b *Bot) spNewDatesBody(ctx context.Context, jwt string, id *Identity, pass ScannerPass, chosen []uuid.UUID) ([]ScannerPassDate, bool, error) {
	stored := map[uuid.UUID]openapi.ScannerAppPassSession{}
	limited := false
	for _, s := range pass.Sessions {
		stored[s.SessionId] = s
		limited = limited || spDateLimited(s)
	}
	body := make([]ScannerPassDate, 0, len(chosen))
	var added []uuid.UUID
	for _, sid := range chosen {
		s, had := stored[sid]
		if !had {
			added = append(added, sid)
			continue
		}
		out := ScannerPassDate{SessionID: sid}
		switch {
		case spDateBySector(s):
			keys := spStoredRefs(s, true)
			if s.PlanVersionId == nil || len(keys) == 0 {
				return nil, false, nil
			}
			out.PlanVersionID, out.SectorKeys = s.PlanVersionId, keys
		case !s.AllTiers:
			if len(s.TierIds) == 0 {
				return nil, false, nil
			}
			out.TierIDs = s.TierIds
		}
		body = append(body, out)
	}
	if len(added) == 0 {
		return body, true, nil
	}
	if !limited {
		for _, sid := range added {
			body = append(body, ScannerPassDate{SessionID: sid})
		}
		return body, true, nil
	}
	have, err := b.spPassDates(ctx, jwt, id, pass)
	if err != nil {
		return nil, false, err
	}
	marks, nothing, mixed, hidden := spStored(have, pass.Sessions, true)
	if nothing || mixed || hidden || len(marks.Names) == 0 {
		return nil, false, nil
	}
	events := make([]uuid.UUID, 0, len(pass.Sessions))
	for _, s := range pass.Sessions {
		events = append(events, s.EventId)
	}
	items, err := b.spSessionItems(ctx, jwt, id.Current.OrgID, added, events)
	if err != nil {
		return nil, false, err
	}
	dates, err := b.spReadDates(ctx, jwt, id.Current.OrgID, items, make([]string, len(items)), marks.Sectors)
	if err != nil {
		return nil, false, err
	}
	more, bad := spPassDatesBody(dates, marks)
	if bad >= 0 {
		return nil, false, nil
	}
	return append(body, more...), true, nil
}

// ─── the phones of a pass ─────────────────────────────────────────────────────

// spDeviceName is what a person calls a phone: the controller's name, else the
// phone's own name, else its platform.
func (b *Bot) spDeviceName(loc, controller, label, platform string) string {
	for _, s := range []string{controller, label} {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	if platform = strings.TrimSpace(platform); platform != "" {
		return platform
	}
	return b.texts.T(loc, "bot.scan.dev_unnamed", nil)
}

func (b *Bot) spLastSeen(loc string, t *time.Time, tz string) string {
	if t == nil {
		return b.texts.T(loc, "bot.scan.dev_never", nil)
	}
	return FormatWhen(*t, tz)
}

func (b *Bot) spShowPassDevices(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, passID uuid.UUID, note string) {
	loc := id.Locale()
	pass, err := b.arena.GetScannerPass(ctx, jwt, id.Current.OrgID, passID)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	tz := b.spTimezone(ctx, jwt, id, pass)
	text := note + b.texts.T(loc, "bot.scan.devs_head", map[string]any{"Label": Esc(spName(pass)), "N": len(pass.Devices), "Total": pass.MaxDevices})
	var rows [][]models.InlineKeyboardButton
	if len(pass.Devices) == 0 {
		text += "\n\n" + b.texts.T(loc, "bot.scan.devs_none", nil)
	}
	for _, d := range pass.Devices {
		name := b.spDeviceName(loc, d.ControllerName, d.Label, d.Platform)
		text += "\n" + b.texts.T(loc, "bot.scan.dev_line", map[string]any{"Name": Esc(name), "When": b.spLastSeen(loc, d.LastSeenAt, tz)})
		rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.dev_remove_btn", map[string]any{"Name": truncate(name, 30)}), "sp:rv:"+d.Id.String()))
	}
	rows = append(rows, spBtn("« "+b.texts.T(loc, "bot.scan.back_card_btn", nil), "sp:v:"+passID.String()), b.spHomeRow(loc))
	b.spShow(ctx, chatID, editMsgID, text, rows)
}

func (b *Bot) spConfirmChange(ctx context.Context, chatID int64, editMsgID *int, loc, question, yes, back string) {
	b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, question, nil), [][]models.InlineKeyboardButton{
		spBtn(b.texts.T(loc, "bot.scan.confirm_no", nil), back),
		spBtn(b.texts.T(loc, "bot.scan.confirm_yes", nil), yes),
	})
}

// spRemoveDevice removes one phone and goes back to where the press came from:
// the pass's phones, or the person's own.
func (b *Bot) spRemoveDevice(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, deviceID uuid.UUID, confirmed bool) {
	loc := id.Locale()
	orgID := id.Current.OrgID
	devices, err := b.arena.ListScannerDevices(ctx, jwt, orgID)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	var passID *uuid.UUID
	found := false
	for _, d := range devices {
		if d.Id == deviceID {
			found, passID = true, d.PassId
		}
	}
	if !found {
		b.spShow(ctx, chatID, editMsgID, b.texts.T(loc, "bot.scan.dev_gone", nil), [][]models.InlineKeyboardButton{b.spHomeRow(loc)})
		return
	}
	if !confirmed {
		back := "sp:md"
		if passID != nil {
			back = "sp:dv:" + passID.String()
		}
		b.spConfirmChange(ctx, chatID, editMsgID, loc, "bot.scan.confirm_remove", "sp:rvyes:"+deviceID.String(), back)
		return
	}
	if err := b.arena.RevokeScannerDevice(ctx, jwt, orgID, deviceID); err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	if passID != nil {
		b.spShowPassDevices(ctx, chatID, editMsgID, id, jwt, *passID, b.texts.T(loc, "bot.scan.dev_removed", nil)+"\n\n")
		return
	}
	b.spShowMyDevices(ctx, chatID, editMsgID, id, jwt, b.texts.T(loc, "bot.scan.mydev_removed", nil)+"\n\n")
}
