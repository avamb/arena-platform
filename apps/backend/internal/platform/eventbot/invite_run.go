package eventbot

// invite_run.go: an invitation operation whose first request has left the bot.
//
// From that moment a guest may hold a ticket the bot has not heard about, and
// only the operation's own request ids make a repeat safe. The operation
// therefore moves out of the "invite" dialog, which ends with any other screen
// and after 30 minutes, into a dialog of its own (kind "invite_run"). It ends
// when every guest is issued, when the server gives a definite refusal and no
// guest's result is unknown, or when the person finishes it after a warning.
//
// It holds the guests' addresses, so it is not kept longer than it can be of
// use: 30 days after the last action on it, or until the Telegram account is
// found unlinked (resolveIdentity). The sweep of bot_dialogs (sweepDialogs)
// deletes the rows that ran out.
//
// Until then every way into "Invitations" shows it, except the lists of issued
// invitations. Presses: iv:go sends the missing invitations, iv:fin asks
// whether to finish, iv:fy finishes.
//
// The step says whether the operation is the screen the person is on ("open",
// "finish": it takes any typed text) or another button was pressed since
// ("away": it takes a text only when nothing else does).

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"
)

const (
	inviteRunDialogKind = "invite_run"

	invRunOpen   = "open"
	invRunFinish = "finish"
	invRunAway   = "away"

	// inviteRunTTL is how long a started operation waits for the next action.
	inviteRunTTL = 30 * 24 * time.Hour
)

// errInviteNotSaved: the operation was not stored, so its request was not sent.
var errInviteNotSaved = errors.New("eventbot: the invitation operation was not stored")

// inviteRunOwns lists the presses of the operation's own screens.
func inviteRunOwns(data string) bool {
	return data == "iv:go" || data == "iv:fin" || data == "iv:fy"
}

// inviteStarted reports whether a request of the operation has left the bot.
func inviteStarted(st inviteDialog) bool { return !vipChangeable(st) }

// ─── state in bot_dialogs ─────────────────────────────────────────────────────

func (b *Bot) saveInviteRun(ctx context.Context, tg int64, st inviteDialog, step string) error {
	orgID := st.OrgID
	err := b.dialogs.Save(ctx, tg, &orgID, inviteRunDialogKind, step, st, inviteRunTTL)
	if err != nil {
		b.logger.Error("eventbot: invitation operation save failed", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
	}
	return err
}

// loadInviteRun reads the person's started operation. An error is not "none":
// the caller stops, or a second operation could start beside the first. lapsed
// reports that the "invite" dialog ran out: the store says so only once, so
// whoever loads that dialog next has to be told.
func (b *Bot) loadInviteRun(ctx context.Context, tg int64) (st inviteDialog, step string, found, lapsed bool, err error) {
	step, found, _, err = b.dialogs.Load(ctx, tg, inviteRunDialogKind, &st)
	if err != nil || found {
		return st, step, found, false, err
	}
	return b.adoptInviteRun(ctx, tg)
}

// adoptInviteRun moves a started operation out of the "invite" dialog, where
// earlier versions of the bot kept it. A guest without a number may have been
// asked for, so each of them counts as asked. lapsed is as in loadInviteRun.
func (b *Bot) adoptInviteRun(ctx context.Context, tg int64) (st inviteDialog, step string, found, lapsed bool, err error) {
	_, found, lapsed, err = b.dialogs.Load(ctx, tg, inviteDialogKind, &st)
	if err != nil || !found || !inviteStarted(st) {
		return inviteDialog{}, "", false, lapsed, err
	}
	st.sizeResults()
	for i := range st.Rcpt {
		st.Asked[i] = true
	}
	st.Tried = true
	if err := b.saveInviteRun(ctx, tg, st, invRunOpen); err != nil {
		return st, "", false, false, err
	}
	b.dropInviteDialog(ctx, tg)
	return st, invRunOpen, true, false, nil
}

// parkInviteRun notes that the person went to another screen. It never ends a
// started operation; a row that is not one is removed.
func (b *Bot) parkInviteRun(ctx context.Context, tg int64) {
	var st inviteDialog
	step, found, _, err := b.dialogs.Load(ctx, tg, inviteRunDialogKind, &st)
	switch {
	case err != nil || !found || step == invRunAway:
	case !inviteStarted(st):
		err = b.dialogs.Delete(ctx, tg, inviteRunDialogKind)
	default:
		orgID := st.OrgID
		_, err = b.dialogs.SaveQuiet(ctx, tg, &orgID, inviteRunDialogKind, invRunAway, st, inviteRunTTL)
	}
	if err != nil {
		b.logger.Warn("eventbot: invitation operation not parked", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
	}
}

// sizeResults gives every guest a result, whatever the stored state had.
func (st *inviteDialog) sizeResults() {
	if len(st.Done) != len(st.Rcpt) {
		st.Done = append(st.Done, make([]int64, len(st.Rcpt))...)[:len(st.Rcpt)]
	}
	if len(st.Asked) != len(st.Rcpt) {
		st.Asked = append(st.Asked, make([]bool, len(st.Rcpt))...)[:len(st.Rcpt)]
	}
}

// inviteOpenGuests splits the guests without a number: those a request was sent
// for and whose result is unknown, and those nothing was issued to.
func inviteOpenGuests(st inviteDialog) (unknown, left []InviteRecipient) {
	st.sizeResults()
	for i, r := range st.Rcpt {
		switch {
		case st.Done[i] != 0:
		case st.Asked[i]:
			unknown = append(unknown, r)
		default:
			left = append(left, r)
		}
	}
	return unknown, left
}

// ─── the screens ──────────────────────────────────────────────────────────────

// inviteRunPress handles a press of "Invitations" while an operation is started.
func (b *Bot) inviteRunPress(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, st inviteDialog, step, kind string) {
	switch {
	case kind == "go" && st.OrgID == id.Current.OrgID:
		b.sendInvitations(ctx, chatID, msgID, id.Link.TelegramUserID, id, jwt, st)
	case kind == "fin":
		b.askInviteFinish(ctx, chatID, msgID, id, st)
	case kind == "fy" && step == invRunFinish:
		b.finishInviteRun(ctx, chatID, msgID, id)
	default:
		b.showInviteRun(ctx, chatID, msgID, id, st, "")
	}
}

// inviteRunOrgRows is the button that opens the operation's organization, while
// the person still belongs to it.
func inviteRunOrgRows(id *Identity, st inviteDialog) [][]models.InlineKeyboardButton {
	for _, m := range id.Memberships {
		if m.OrgID == st.OrgID {
			return [][]models.InlineKeyboardButton{{{Text: "🏢 " + truncate(m.OrgName, 40), CallbackData: "org:" + m.OrgID.String()}}}
		}
	}
	return nil
}

// inviteRunMenuRow is the main menu's way back to an operation started in the
// current organization, nil when there is none. It reads one row, and a failed
// read never changes the menu.
func (b *Bot) inviteRunMenuRow(ctx context.Context, id *Identity) []button {
	if b.dialogs == nil || !canInvite(id) {
		return nil
	}
	var st inviteDialog
	_, found, _, err := b.dialogs.Load(ctx, id.Link.TelegramUserID, inviteRunDialogKind, &st)
	if err != nil {
		b.logger.Warn("eventbot: invitation operation not read for the menu", slog.String("error", err.Error()))
		return nil
	}
	if !found || !inviteStarted(st) || st.OrgID != id.Current.OrgID {
		return nil
	}
	return b.mnBtn(id.Locale(), "bot.mn.invite_run_btn", "iv:new")
}

// showInviteRun shows where the operation stands and the ways on: repeat, look
// at the issued invitations, finish. head replaces the opening text. In another
// organization it names the event only: the guests belong to the operation's own.
func (b *Bot) showInviteRun(ctx context.Context, chatID int64, msgID *int, id *Identity, st inviteDialog, head string) {
	loc := id.Locale()
	_ = b.saveInviteRun(ctx, id.Link.TelegramUserID, st, invRunOpen) // logged; the stored operation stays as it was
	finish := []models.InlineKeyboardButton{b.invButton(loc, "bot.inv.finish_btn", "iv:fin")}
	home := []models.InlineKeyboardButton{b.invButton(loc, "bot.btn_home", "home")}
	vars := map[string]any{"Name": Esc(st.EventName), "When": Esc(st.When), "Tier": Esc(st.TierName)}
	if st.OrgID != id.Current.OrgID {
		rows := append(inviteRunOrgRows(id, st), finish, home)
		b.reply(ctx, chatID, msgID, b.texts.T(loc, "bot.inv.started_other_org", vars), b.invMarkup(rows...))
		return
	}
	if head == "" {
		head = b.texts.T(loc, "bot.inv.started", vars)
	}
	b.reply(ctx, chatID, msgID, clipMessage(head+b.allGuestsText(loc, st), maxMessageRunes), b.invMarkup(
		[]models.InlineKeyboardButton{b.invButton(loc, "bot.inv.retry_btn", "iv:go")},
		[]models.InlineKeyboardButton{b.invButton(loc, "bot.inv.list_btn", "iv:l")},
		finish, home,
	))
}

// allGuestsText lists every guest by result, the issued ones first.
func (b *Bot) allGuestsText(loc string, st inviteDialog) string {
	text := ""
	if issued, _ := inviteOutcome(st); len(issued) > 0 {
		text = "\n\n" + b.texts.T(loc, "bot.inv.partial_done", map[string]any{"List": b.issuedLines(issued)})
	}
	return text + b.openGuestsText(loc, st)
}

// openGuestsText lists the guests with an unknown result apart from those
// nothing was issued to.
func (b *Bot) openGuestsText(loc string, st inviteDialog) string {
	text := ""
	unknown, left := inviteOpenGuests(st)
	if len(unknown) > 0 {
		text += "\n\n" + b.texts.T(loc, "bot.inv.partial_unknown", map[string]any{"List": guestLines(unknown)})
	}
	if len(left) > 0 {
		text += "\n\n" + b.texts.T(loc, "bot.inv.partial_left", map[string]any{"List": guestLines(left)})
	}
	return text
}

func (b *Bot) askInviteFinish(ctx context.Context, chatID int64, msgID *int, id *Identity, st inviteDialog) {
	loc := id.Locale()
	if b.saveInviteRun(ctx, id.Link.TelegramUserID, st, invRunFinish) != nil {
		b.reply(ctx, chatID, msgID, b.texts.T(loc, "bot.error_generic", nil), b.backKeyboard(loc, "iv:new"))
		return
	}
	text := b.texts.T(loc, "bot.inv.finish_ask", nil)
	rows := inviteRunOrgRows(id, st)
	if st.OrgID == id.Current.OrgID { // the guests and the list are this organization's
		text += b.openGuestsText(loc, st)
		rows = [][]models.InlineKeyboardButton{{b.invButton(loc, "bot.inv.list_btn", "iv:l")}}
	}
	rows = append(rows,
		[]models.InlineKeyboardButton{b.invButton(loc, "bot.inv.finish_yes_btn", "iv:fy")},
		b.invNav(loc, "iv:new"))
	b.reply(ctx, chatID, msgID, clipMessage(text, maxMessageRunes), b.invMarkup(rows...))
}

func (b *Bot) finishInviteRun(ctx context.Context, chatID int64, msgID *int, id *Identity) {
	loc := id.Locale()
	if !b.dropInviteRun(ctx, id.Link.TelegramUserID) {
		b.reply(ctx, chatID, msgID, b.texts.T(loc, "bot.error_generic", nil), b.backKeyboard(loc, "iv:new"))
		return
	}
	b.reply(ctx, chatID, msgID, b.texts.T(loc, "bot.inv.finished", nil), b.inviteAfterMarkup(loc))
}

func (b *Bot) dropInviteRun(ctx context.Context, tg int64) bool {
	if err := b.dialogs.Delete(ctx, tg, inviteRunDialogKind); err != nil {
		b.logger.Error("eventbot: invitation operation not ended", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
		return false
	}
	return true
}

// inviteAfterMarkup is the keyboard after an operation that is over.
func (b *Bot) inviteAfterMarkup(loc string) *models.InlineKeyboardMarkup {
	return b.invMarkup(
		[]models.InlineKeyboardButton{b.invButton(loc, "bot.inv.list_btn", "iv:l")},
		[]models.InlineKeyboardButton{b.invButton(loc, "bot.inv.issue_btn", "iv:i")},
		[]models.InlineKeyboardButton{b.invButton(loc, "bot.btn_home", "home")},
	)
}

// ─── typed text ───────────────────────────────────────────────────────────────

// inviteRunText takes any text typed while the operation is the person's
// screen: nothing about it can be typed, so the screen is shown again.
func (b *Bot) inviteRunText(ctx context.Context, chatID int64, from *models.User, _ string) bool {
	return b.offerInviteRun(ctx, chatID, from, false)
}

// offerInviteRun shows the started operation, if there is one the person may
// manage. away: also when they went to another screen since.
func (b *Bot) offerInviteRun(ctx context.Context, chatID int64, from *models.User, away bool) bool {
	st, step, found, _, err := b.loadInviteRun(ctx, from.ID)
	if err != nil {
		b.logger.Error("eventbot: invitation operation load failed", slog.Int64("telegram_user_id", from.ID), slog.String("error", err.Error()))
		return false
	}
	if !found || !inviteStarted(st) || (step == invRunAway && !away) || chatID != from.ID {
		return false
	}
	id, _, err := b.resolveIdentity(ctx, from.ID)
	if err != nil || id.Current == nil || !canInvite(id) {
		return false
	}
	b.showInviteRun(ctx, chatID, nil, id, st, "")
	return true
}

// ─── issuing ──────────────────────────────────────────────────────────────────

// sendInvitations issues one invitation per guest that has none yet and shows
// the outcome. The operation is stored before EVERY request, with the results
// so far and the guest now asked for: a bot that stops half way finds it again,
// and a request whose operation could not be stored is not sent.
func (b *Bot) sendInvitations(ctx context.Context, chatID int64, editMsgID *int, tg int64, id *Identity, jwt string, st inviteDialog) {
	loc := id.Locale()
	st.sizeResults()
	st.MsgID = msgOf(editMsgID)
	first := !inviteStarted(st)
	var failure error
	for i, r := range st.Rcpt {
		if st.Done[i] != 0 {
			continue
		}
		asked := st.Asked[i]
		st.Tried, st.Asked[i] = true, true
		if b.saveInviteRun(ctx, tg, st, invRunOpen) != nil {
			if first {
				// Nothing was sent: the "invite" dialog still waits at its confirmation.
				b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.inv.not_saved", nil), b.invMarkup(
					[]models.InlineKeyboardButton{b.invButton(loc, "bot.inv.retry_btn", "iv:go")},
					[]models.InlineKeyboardButton{b.invButton(loc, "bot.btn_home", "home")},
				))
				return
			}
			st.Asked[i], failure = asked, errInviteNotSaved
			break
		}
		if first {
			b.dropInviteDialog(ctx, tg)
			first = false
		}
		// One order per guest. The request id is derived from the operation
		// and the guest's index, so a retry after a timeout, a double press
		// or a bot restart replays the order already issued.
		res, err := b.arena.IssueStaffInvitation(ctx, jwt, st.OrgID, StaffInvitationInput{
			SessionID: st.SessionID, TierID: st.TierID, Qty: 1, Email: r.Email,
			Name: staffGuestName(r), VIP: st.VIP,
			RequestID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("tg-"+st.Batch+"-"+invNum(int64(i)))),
		})
		if err != nil {
			st.Asked[i], failure = !inviteRefused(err, asked), err
			break
		}
		st.Done[i] = -1 // issued, number not reported
		if res.SystemID > 0 {
			st.Done[i] = res.SystemID
		}
	}
	issued, _ := inviteOutcome(st)
	if failure == nil {
		b.dropInviteRun(ctx, tg)
		b.reply(ctx, chatID, editMsgID, clipMessage(b.texts.T(loc, "bot.inv.done", map[string]any{
			"N": len(issued), "List": b.issuedLines(issued),
		}), maxMessageRunes), b.inviteAfterMarkup(loc))
		return
	}

	why, final := b.inviteFailureWhy(loc, failure, id)
	head := b.texts.T(loc, "bot.inv.partial", map[string]any{
		"Done": len(issued), "N": len(st.Rcpt), "Why": why,
	})
	if unknown, _ := inviteOpenGuests(st); final && len(unknown) == 0 {
		// A definite refusal, and it is known who has a ticket and who has none:
		// the answer names both, and a new operation is free to start.
		b.dropInviteRun(ctx, tg)
		b.reply(ctx, chatID, editMsgID, clipMessage(head+b.allGuestsText(loc, st), maxMessageRunes), b.inviteAfterMarkup(loc))
		return
	}
	b.showInviteRun(ctx, chatID, editMsgID, id, st, head)
}

// inviteRefused reports whether err proves that the guest has no invitation.
// Every 4xx proves it for a guest never asked for before. When an earlier answer
// was lost, only a refusal of the invitation itself does: the server looks for
// the earlier order first, while a refused login or right comes before that.
func inviteRefused(err error, askedBefore bool) bool {
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status < 400 || ae.Status > 499 || ae.Status == http.StatusRequestTimeout || ae.Code == invCodeRequestReused {
		return false
	}
	return !askedBefore || ae.Code == invCodeSoldExternally || strings.HasPrefix(ae.Code, "invitation.")
}
