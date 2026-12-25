package eventbot

// refund_dialog.go — "Refund" on the order card (EC-21 and EC-22, spec 35 §8,
// spec 36 §9). The bot computes nothing: it reads GET .../refund-options and
// shows what the server says is refundable. The dialog, kind "refund" in
// bot_dialogs, has these steps:
//
//	pick     tick the tickets to return money for (none ticked to start)
//	amount   a typed part of ONE ticket's amount, only when the provider can
//	reason   a quick reason or a typed one — required
//	word     the summary and the typed word; nothing is sent before it
//
// The route decides what the person sees first: arena_provider opens the
// dialog; seller_site, unsupported and none only explain (EC-22) — the money
// goes back at the site or in the provider's dashboard, never from here.
//
// A refund cannot be undone, so the last press is a typed word (REFUND /
// ВЕРНУТЬ / DEVOLVER, English accepted in any language), exactly like a
// session cancellation. The Idempotency-Key is minted when the summary is
// first shown and kept in the dialog, so a repeated word, a double press or a
// bot restart replays the first answer instead of refunding twice; changing
// the choice mints a new key.
//
//	or:f:s:<order>  open for that order   or:f:t:<i>  toggle ticket i
//	or:f:all        all tickets           or:f:go     continue to the reason
//	or:f:p          part of the amount    or:f:r:<i>  quick reason i
//	or:f:ro         another reason        or:f:nt     toggle the buyer letter
//	or:f:b          back to the tickets

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

const (
	refundDialogKind = "refund"
	refStepPick      = "pick"
	refStepAmount    = "amount"
	refStepReason    = "reason"
	refStepReasonTxt = "reason_text"
	refStepWord      = "word"
	refStepFinal     = "final"
	// refStepSending: the confirmed operation is with the server. Nothing in
	// the dialog changes until the answer is in (or refundSendWindow passed,
	// after a restart that lost the call).
	refStepSending = "sending"

	maxRefundReasonLen = 300
	refundQuickReasons = 3

	// Routes (spec 36 section 6.2) and the API codes that have their own text.
	refundRouteArena   = "arena_provider"
	refundRouteSite    = "seller_site"
	codeRefundProgress = "refund.in_progress"
	codeRefundSite     = "refund.seller_site_order"
	codeRefundScanned  = "refund.ticket_scanned"
	codeRefundNotFit   = "refund.ticket_not_refundable"
	codeRefundUnsupp   = "refund.provider_not_supported"
	codeRefundUnavail  = "refund.engine_unavailable"

	// refundReplayAttempts is how many times the bot repeats a create call
	// that got no answer (the same Idempotency-Key, so the server answers the
	// operation it already started instead of starting another).
	refundReplayAttempts = 3
)

// refundReplayPause separates two repeats of a create call with no answer.
var refundReplayPause = 3 * time.Second

// refundSendWindow bounds the whole send: every attempt (refundCallTimeout
// each) and the pauses between them. A dialog still "sending" after it was
// lost (a bot restart) and may be confirmed again with the same key.
const refundSendWindow = (refundReplayAttempts+1)*refundCallTimeout + refundReplayAttempts*5*time.Second

// refundKeyTag is the part of the operation's key the "yes" button carries,
// so a button of an older final screen never confirms the current one.
func refundKeyTag(key string) string {
	k := strings.TrimPrefix(key, "tg-")
	if len(k) > 12 {
		k = k[:12]
	}
	return k
}

type refundTicket struct {
	ID         uuid.UUID `json:"id"`
	Refundable int64     `json:"refundable"`
	Amount     int64     `json:"amount"` // 0 = everything that is refundable
	Sel        bool      `json:"sel"`
	Number     int64     `json:"number,omitempty"` // the number printed on the ticket
	Seat       string    `json:"seat,omitempty"`
}

// label names the ticket the way the buyer's PDF does: its number and, for a
// seat, the place. The position is the fallback for a ticket without a number.
func (t refundTicket) label(pos int) string {
	out := "№" + strconv.Itoa(pos+1)
	if t.Number > 0 {
		out = "№" + strconv.FormatInt(t.Number, 10)
	}
	if t.Seat != "" {
		out += " (" + t.Seat + ")"
	}
	return out
}

// refundDialog is the state between two messages.
type refundDialog struct {
	OrgID    uuid.UUID      `json:"org_id"`
	OrderID  uuid.UUID      `json:"order_id"`
	Num      int64          `json:"num"`
	Provider string         `json:"provider"`
	Currency string         `json:"currency"`
	Partial  bool           `json:"partial"`
	Tickets  []refundTicket `json:"tickets"`
	Reason   string         `json:"reason"`
	NoLetter bool           `json:"no_letter"`
	Key      string         `json:"key"`
	MsgID    int            `json:"msg_id,omitempty"`
	// SendingAt is when the confirmed operation went to the server.
	SendingAt time.Time `json:"sending_at,omitempty"`
	// RunID names the bot process that sent it: after a restart nothing is
	// with the server for this dialog any more, whatever the clock says.
	RunID string `json:"run_id,omitempty"`
	// RestartNoticed: the person was already told that a restart cut this
	// send off (recoverLostRefundSends), so a later start does not repeat it.
	RestartNoticed bool `json:"restart_noticed,omitempty"`
	// Scanned are the tickets not offered because they were already scanned
	// at the gate; a platform superadmin sees a button to allow one refund
	// of each (refund_scan_exception.go).
	Scanned []scanExcTicket `json:"scanned,omitempty"`
	// Attempted: this operation (its Key) went to the server and no answer
	// came back (a timeout, a server error, a restart). The refund may have
	// started, so the dialog and its key are kept until the person decides:
	// sending again with the same key replays, it never refunds twice.
	Attempted bool `json:"attempted,omitempty"`
	// Parked: the person left an attempted operation for another screen
	// (menu_keyboard.go). It keeps its key but takes no typed text until a
	// refund button of THAT order brings it back.
	Parked bool `json:"parked,omitempty"`
}

// mayHaveStarted reports a dialog whose operation may already be with the
// payment provider although the bot has no answer: its key must survive.
func (d refundDialog) mayHaveStarted(step string) bool {
	// A dialog stored in "sending" went to the server (or was about to) even
	// when it predates the Attempted flag.
	return step == refStepSending || (d.Attempted && step == refStepFinal)
}

// sendingNow reports a dialog whose operation is with the server right now:
// sent by THIS process, within the send window.
func (b *Bot) sendingNow(step string, st refundDialog) bool {
	return step == refStepSending && st.RunID == b.runID && time.Since(st.SendingAt) < refundSendWindow
}

// maxLostSendNotices bounds the notices one start sends.
const maxLostSendNotices = 100

// recoverLostRefundSends runs once when the bot starts. A refund dialog that
// an earlier process left in the sending step lost its answer: the message
// the person was looking at says "sending" and has no buttons, and nothing
// would ever change it. Each such person gets a NEW message with a button
// that opens the final check again (refundCallback's send_lost branch); the
// same key replays the operation, so no money goes back twice.
func (b *Bot) recoverLostRefundSends(ctx context.Context) {
	if b.queries == nil {
		return
	}
	rows, err := b.queries.ListLiveBotDialogsByStep(ctx, refundDialogKind, refStepSending, maxLostSendNotices)
	if err != nil {
		b.logger.Error("eventbot: reading refunds lost to a restart failed", slog.String("error", err.Error()))
		return
	}
	for _, row := range rows {
		var st refundDialog
		if json.Unmarshal(row.State, &st) != nil || st.RunID == b.runID || st.RestartNoticed {
			continue
		}
		// Marked before the message, in the person's turn: told at most once,
		// even when the bot restarts again before they answer.
		tg := row.TelegramUserID
		marked := false
		mark := func(c context.Context) {
			var cur refundDialog
			step, found, _, err := b.dialogs.Load(c, tg, refundDialogKind, &cur)
			if err != nil || !found || step != refStepSending || cur.Key != st.Key || cur.RunID == b.runID || cur.RestartNoticed {
				return
			}
			cur.RestartNoticed = true
			marked = b.saveRefundQuiet(c, tg, cur, refStepSending)
		}
		if b.serial == nil {
			mark(ctx)
		} else {
			mctx, cancel := context.WithTimeout(ctx, refundTurnWait)
			err := b.serial.do(mctx, tg, mark)
			cancel()
			if err != nil {
				continue
			}
		}
		if !marked {
			continue
		}
		loc := "en"
		if id, _, err := b.resolveIdentity(ctx, row.TelegramUserID); err == nil && id != nil {
			loc = id.Locale()
		}
		b.reply(ctx, row.TelegramUserID, nil, b.texts.T(loc, "bot.ref.restart_notice", map[string]any{"Num": st.Num}),
			&models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
				{{Text: b.texts.T(loc, "bot.ref.check_btn", nil), CallbackData: "or:f:b"}},
			}})
	}
}

// ─── who sees the button ──────────────────────────────────────────────────────

// canRefund: owner and manager hold refund.create and refund.approve (0129).
func canRefund(id *Identity) bool { return canViewSales(id) }

// refundOffered reports whether the card carries the button: a paid order, a
// role that may refund, in the private chat.
func refundOffered(id *Identity, d openapi.OrderDetail, private bool) bool {
	return private && canRefund(id) && (d.Status == orderStatusPaid || d.Status == orderStatusPartRefund)
}

// withRefundButton adds the "Refund" row next to the resend row.
func (b *Bot) withRefundButton(kb *models.InlineKeyboardMarkup, id *Identity, d openapi.OrderDetail, private bool) *models.InlineKeyboardMarkup {
	if kb == nil || !refundOffered(id, d, private) || len(kb.InlineKeyboard) == 0 {
		return kb
	}
	row := []models.InlineKeyboardButton{{
		Text: b.texts.T(id.Locale(), "bot.ref.btn", nil), CallbackData: "or:f:s:" + d.Id.String(),
	}}
	last := len(kb.InlineKeyboard) - 1
	rows := append([][]models.InlineKeyboardButton{}, kb.InlineKeyboard[:last]...)
	rows = append(rows, row, kb.InlineKeyboard[last])
	return &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// ─── pure helpers ─────────────────────────────────────────────────────────────

func (d refundDialog) selected() []int {
	var out []int
	for i, t := range d.Tickets {
		if t.Sel {
			out = append(out, i)
		}
	}
	return out
}

// amountOf is what one ticket would be refunded for.
func (t refundTicket) amountOf() int64 {
	if t.Amount > 0 && t.Amount < t.Refundable {
		return t.Amount
	}
	return t.Refundable
}

func (d refundDialog) total() int64 {
	var sum int64
	for _, i := range d.selected() {
		sum += d.Tickets[i].amountOf()
	}
	return sum
}

// providerName turns the registry name into a label ("stripe" -> "Stripe").
func providerName(p string) string {
	if p == "" {
		return ""
	}
	return strings.ToUpper(p[:1]) + p[1:]
}

// newRefundDialog builds the state from the server's options: every
// refundable ticket, none ticked. The person ticks what goes back (owner
// decision 2026-10-13: a ticked list invites one press too many); "Select
// all" is one press away.
func newRefundDialog(orgID uuid.UUID, num int64, opts openapi.OrderRefundOptions) refundDialog {
	d := refundDialog{
		OrgID: orgID, OrderID: opts.OrderId, Num: num, Provider: opts.Provider,
		Currency: opts.Currency, Partial: opts.PartialRefund,
	}
	for _, t := range opts.Tickets {
		if t.Refundable > 0 && !t.InProgress {
			rt := refundTicket{ID: t.TicketId, Refundable: t.Refundable, Seat: deref(t.SeatLabel)}
			if t.TicketNumber != nil {
				rt.Number = *t.TicketNumber
			}
			d.Tickets = append(d.Tickets, rt)
		}
	}
	return d
}

// ─── state in bot_dialogs ─────────────────────────────────────────────────────

func (b *Bot) saveRefund(ctx context.Context, tg int64, st refundDialog, step string) bool {
	orgID := st.OrgID
	if err := b.dialogs.Save(ctx, tg, &orgID, refundDialogKind, step, st, refundTTL(st)); err != nil {
		b.logger.Error("eventbot: refund dialog save failed", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
		return false
	}
	return true
}

// saveRefundQuiet rewrites the refund dialog without making it the newest
// dialog (DialogStore.SaveQuiet): a background answer, a restart notice or
// parking on the way out must not take a text the person types for the
// dialog they opened meanwhile. A dialog that is gone stays gone.
func (b *Bot) saveRefundQuiet(ctx context.Context, tg int64, st refundDialog, step string) bool {
	orgID := st.OrgID
	found, err := b.dialogs.SaveQuiet(ctx, tg, &orgID, refundDialogKind, step, st, refundTTL(st))
	if err != nil {
		b.logger.Error("eventbot: refund dialog save failed", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
		return false
	}
	return found
}

// refundAttemptedTTL keeps the key of an operation that may have started:
// sending it again with the same key replays it, so losing the key after the
// usual 30 minutes would turn the next attempt into a second refund.
const refundAttemptedTTL = 7 * 24 * time.Hour

func refundTTL(st refundDialog) time.Duration {
	if st.Attempted {
		return refundAttemptedTTL
	}
	return dialogTTL
}

// leaveIdleRefund ends the dialog when the person goes elsewhere, but never
// one whose operation is with the server: its answer still needs it.
func (b *Bot) leaveIdleRefund(ctx context.Context, tg int64) {
	var st refundDialog
	step, found, _, err := b.dialogs.Load(ctx, tg, refundDialogKind, &st)
	if err == nil && found && b.sendingNow(step, st) {
		return
	}
	if err == nil && found && st.mayHaveStarted(step) {
		// The operation may have started: its key stays, the dialog only
		// stops taking typed text.
		if !st.Parked {
			st.Parked = true
			b.saveRefundQuiet(ctx, tg, st, step)
		}
		return
	}
	b.leaveRefund(ctx, tg)
}

func (b *Bot) leaveRefund(ctx context.Context, tg int64) {
	if err := b.dialogs.Delete(ctx, tg, refundDialogKind); err != nil {
		b.logger.Warn("eventbot: refund dialog clear failed", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
	}
}

// ─── presses ──────────────────────────────────────────────────────────────────

// refundCallback handles every "or:f:<data>" press.
func (b *Bot) refundCallback(ctx context.Context, chatID int64, msgID int, from *models.User, data string) {
	id, jwt, ok := b.ecIdentity(ctx, chatID, &msgID, from)
	if !ok {
		return
	}
	loc := id.Locale()
	if !canRefund(id) {
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.ec.no_rights", nil), b.backKeyboard(loc, "home"))
		return
	}
	kind, arg, _ := strings.Cut(data, ":")
	if kind == "x" || kind == "xn" {
		// The operator's "allow a refund of this scanned ticket": its own
		// dialog, whatever the refund dialog is doing.
		b.scanExcCallback(ctx, chatID, msgID, from, id, kind, arg)
		return
	}
	var st refundDialog
	step, found, expired, err := b.dialogs.Load(ctx, from.ID, refundDialogKind, &st)
	if err != nil {
		b.logger.Error("eventbot: refund dialog load failed", slog.Int64("telegram_user_id", from.ID), slog.String("error", err.Error()))
		return
	}
	if found && b.sendingNow(step, st) {
		// The operation is with the server: nothing here may change it or
		// start another one until its answer is in.
		b.reply(ctx, chatID, nil, b.texts.T(loc, "bot.ref.still_sending", map[string]any{"Num": st.Num}), nil)
		return
	}
	if kind == "s" {
		target, err := uuid.Parse(arg)
		if err != nil {
			return
		}
		if found && st.OrderID == target && st.OrgID == id.Current.OrgID && st.mayHaveStarted(step) {
			// This order's refund may have started: the same operation
			// (same key) comes back instead of a new one.
			st.Parked = false
			b.showRefundFinal(ctx, chatID, &msgID, id, st, b.texts.T(loc, "bot.ref.maybe_started", nil)+"\n\n")
			return
		}
		if found && st.mayHaveStarted(step) {
			// Another order's refund may have started: its dialog holds the
			// only key that replays it, so it is never overwritten. The
			// person settles that order first.
			b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.ref.other_maybe_started", map[string]any{"Num": st.Num}),
				b.otherRefundKeyboard(loc, st, id))
			return
		}
		b.startRefund(ctx, chatID, &msgID, from, id, jwt, target)
		return
	}
	if !found || st.OrgID != id.Current.OrgID {
		b.resendGone(ctx, chatID, &msgID, loc, expired)
		return
	}
	st.Parked = false // a refund button brings a left operation back
	if step == refStepSending {
		// A send lost to a restart: confirm again; the same key replays the
		// operation the server may already have started.
		b.showRefundFinal(ctx, chatID, &msgID, id, st, b.texts.T(loc, "bot.ref.send_lost", nil)+"\n\n")
		return
	}
	if refundPressLocked(st, kind) {
		// The operation may have started: no press may change it or mint
		// another one. The final screen comes back with the same key.
		b.showRefundFinal(ctx, chatID, &msgID, id, st, b.texts.T(loc, "bot.ref.maybe_started", nil)+"\n\n")
		return
	}
	idx, _ := strconv.Atoi(arg)
	switch kind {
	case "t":
		if idx >= 0 && idx < len(st.Tickets) {
			st.Tickets[idx].Sel = !st.Tickets[idx].Sel
			st.Tickets[idx].Amount = 0
		}
		b.showRefundPick(ctx, chatID, &msgID, id, st, "")
	case "all":
		for i := range st.Tickets {
			st.Tickets[i].Sel, st.Tickets[i].Amount = true, 0
		}
		b.showRefundPick(ctx, chatID, &msgID, id, st, "")
	case "b":
		b.showRefundPick(ctx, chatID, &msgID, id, st, "")
	case "cur":
		// "Back to the refund" of the menu's leave question
		// (menu_keyboard.go): the screen the dialog stopped at, same key.
		switch step {
		case refStepWord:
			b.showRefundWord(ctx, chatID, &msgID, id, st, "")
		case refStepFinal:
			b.showRefundFinal(ctx, chatID, &msgID, id, st, "")
		default:
			b.showRefundPick(ctx, chatID, &msgID, id, st, "")
		}
	case "p":
		if sel := st.selected(); st.Partial && len(sel) == 1 {
			st.MsgID = msgID
			b.saveRefund(ctx, from.ID, st, refStepAmount)
			t := st.Tickets[sel[0]]
			b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.ref.partial_ask", map[string]any{
				"Amount": FormatMoney(t.Refundable, st.Currency, loc),
			}), b.refundBackKeyboard(loc))
		}
	case "go":
		if len(st.selected()) == 0 {
			b.showRefundPick(ctx, chatID, &msgID, id, st, b.texts.T(loc, "bot.ref.none_selected", nil)+"\n\n")
			return
		}
		b.showRefundReason(ctx, chatID, &msgID, id, st)
	case "r":
		if idx >= 1 && idx <= refundQuickReasons {
			st.Reason = b.texts.T(loc, "bot.ref.reason"+arg, nil)
			b.showRefundWord(ctx, chatID, &msgID, id, st, "")
		}
	case "ro":
		st.MsgID = msgID
		b.saveRefund(ctx, from.ID, st, refStepReasonTxt)
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.ref.reason_text_ask", nil), b.refundBackKeyboard(loc))
	case "nt":
		if st.Attempted {
			return // refundPressLocked already answered; never mint a new key here
		}
		st.NoLetter = !st.NoLetter
		st.Key, st.Attempted = "", false // the summary changed: a new operation
		b.showRefundWord(ctx, chatID, &msgID, id, st, "")
	case "ok":
		// The one press that sends money back. Only valid on the final
		// screen, and only the button of THAT screen (it carries the key's
		// tag): a stale button of an earlier screen sends nothing.
		stale := b.texts.T(loc, "bot.ref.stale_btn", nil) + "\n\n"
		switch refundYesVerdict(step, st, arg) {
		case refundYesSend:
			b.startSendRefund(ctx, chatID, msgID, from, id, st)
		case refundYesStaleFinal:
			b.showRefundFinal(ctx, chatID, &msgID, id, st, stale)
		default:
			b.showRefundPick(ctx, chatID, &msgID, id, st, stale)
		}
	case "no":
		key := b.cancelRefund(ctx, from.ID, st, step)
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, key, map[string]any{"Num": st.Num}), b.resendResultKeyboard(loc, st.OrderID))
	}
}

// cancelRefund handles "Cancel" on a refund screen and answers the text to
// show. An operation that may have started is parked with its key, like the
// menu parks it, because the server may already be returning the money and a
// new attempt with a new key would be a second refund: the order's refund
// button brings the same key back. Anything else ends: nothing was sent.
func (b *Bot) cancelRefund(ctx context.Context, tg int64, st refundDialog, step string) string {
	if st.mayHaveStarted(step) {
		st.Parked = true
		b.saveRefund(ctx, tg, st, step)
		return "bot.ref.cancel_maybe_started"
	}
	b.leaveRefund(ctx, tg)
	return "bot.ref.cancelled"
}

// otherRefundKeyboard leads back to the order whose refund may have started:
// its refund (the same operation) when it belongs to the organization the
// person works in now, and the main menu.
func (b *Bot) otherRefundKeyboard(loc string, st refundDialog, id *Identity) *models.InlineKeyboardMarkup {
	var rows [][]models.InlineKeyboardButton
	if id.Current != nil && id.Current.OrgID == st.OrgID {
		rows = append(rows, []models.InlineKeyboardButton{{
			Text: b.texts.T(loc, "bot.ref.other_open_btn", map[string]any{"Num": st.Num}), CallbackData: "or:f:s:" + st.OrderID.String(),
		}})
	}
	rows = append(rows, []models.InlineKeyboardButton{{Text: b.texts.T(loc, "bot.btn_home", nil), CallbackData: "home"}})
	return &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// refundPressLocked reports a press that would change an operation which may
// have started (it went to the server and no answer came): a ticket tick,
// "select all", the buyer-letter toggle, a partial amount, another reason or
// going back to the pick. Each of them would mint a new key, and a new key is
// a second refund. Only "Yes" (the same key), "Cancel" (parks it) and "back to
// the refund" stay open.
func refundPressLocked(st refundDialog, kind string) bool {
	if !st.Attempted {
		return false
	}
	switch kind {
	case "ok", "no", "cur":
		return false
	}
	return true
}

// The verdicts on a "Yes, refund" press.
const (
	refundYesSend       = "send"
	refundYesStaleFinal = "stale_final" // a button of an earlier final screen
	refundYesStalePick  = "stale_pick"  // no final screen is open
)

// refundYesVerdict decides the one press that sends money back: only the
// button of the final screen open now (it carries that operation's key tag)
// sends; any other one only redraws a screen.
func refundYesVerdict(step string, st refundDialog, tag string) string {
	if step != refStepFinal || st.Key == "" {
		return refundYesStalePick
	}
	if tag != refundKeyTag(st.Key) {
		return refundYesStaleFinal
	}
	return refundYesSend
}

// refundRouteKey is the explanation for a route the bot cannot refund
// through ("" for arena_provider, which opens the dialog).
func refundRouteKey(route string) string {
	switch route {
	case refundRouteArena:
		return ""
	case refundRouteSite:
		return "bot.ref.site"
	case "unsupported":
		return "bot.ref.unsupported"
	case "none":
		// Arena took no money for this order (free, invitation).
		return "bot.ref.no_payment"
	}
	// unknown_provider, or a route this bot does not know yet: never claim
	// that everything was already refunded.
	return "bot.ref.unknown_provider"
}

// startRefund opens the dialog after reading the options afresh.
func (b *Bot) startRefund(ctx context.Context, chatID int64, editMsgID *int, from *models.User, id *Identity, jwt string, orderID uuid.UUID) {
	loc := id.Locale()
	back := b.resendResultKeyboard(loc, orderID)
	if chatID != from.ID {
		b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.ref.private_only", nil), back)
		return
	}
	detail, err := b.arena.GetOrder(ctx, jwt, id.Current.OrgID, orderID)
	if err != nil {
		b.ecError(ctx, chatID, editMsgID, id, err, "or:b")
		return
	}
	opts, err := b.arena.RefundOptions(ctx, jwt, id.Current.OrgID, orderID)
	if err != nil {
		b.ecError(ctx, chatID, editMsgID, id, err, "or:v:"+orderID.String())
		return
	}
	num := map[string]any{"Num": detail.SystemId, "Provider": providerName(opts.Provider)}
	if key := refundRouteKey(opts.Route); key != "" {
		b.reply(ctx, chatID, editMsgID, b.texts.T(loc, key, num), back)
		return
	}
	st := newRefundDialog(id.Current.OrgID, detail.SystemId, opts)
	st.Scanned = scannedTickets(opts)
	scanned := scannedTicketsLine(opts)
	if key := disputedOptionsKey(opts); key != "" && len(st.Tickets) == 0 {
		// A dispute at the buyer's bank: no refund goes out (refunds/disputed.go).
		b.reply(ctx, chatID, editMsgID, b.texts.T(loc, key, num), back)
		return
	}
	if len(st.Tickets) == 0 {
		key := "bot.ref.nothing"
		if scanned != "" {
			key = "bot.ref.scanned_all"
		}
		text := b.texts.T(loc, key, num)
		if scanned != "" {
			text += "\n\n" + b.texts.T(loc, b.scannedNextKey(id), nil)
		}
		b.reply(ctx, chatID, editMsgID, text,
			b.withScanExcRows(ctx, back, id, id.Current.OrgID, orderID, detail.SystemId, st.Scanned))
		return
	}
	note := ""
	if scanned != "" {
		note = b.texts.T(loc, "bot.ref.scanned_note", map[string]any{"Tickets": Esc(scanned)}) + " " +
			b.texts.T(loc, b.scannedNextKey(id), nil) + "\n\n"
	}
	b.showRefundPick(ctx, chatID, editMsgID, id, st, note)
}

// ─── screens ──────────────────────────────────────────────────────────────────

func (b *Bot) refundBackKeyboard(loc string) *models.InlineKeyboardMarkup {
	return &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
		{{Text: "« " + b.texts.T(loc, "bot.btn_back", nil), CallbackData: "or:f:b"}},
		{{Text: b.texts.T(loc, "bot.btn_home", nil), CallbackData: "home"}},
	}}
}

func (b *Bot) showRefundPick(ctx context.Context, chatID int64, editMsgID *int, id *Identity, st refundDialog, note string) {
	loc := id.Locale()
	if st.Attempted {
		// Never drop the key of an operation that may have started.
		b.showRefundFinal(ctx, chatID, editMsgID, id, st, b.texts.T(loc, "bot.ref.maybe_started", nil)+"\n\n")
		return
	}
	if editMsgID != nil {
		st.MsgID = *editMsgID
	}
	st.Key, st.Attempted = "", false // a new pick is a new operation
	b.saveRefund(ctx, id.Link.TelegramUserID, st, refStepPick)
	var rows [][]models.InlineKeyboardButton
	var row []models.InlineKeyboardButton
	for i, t := range st.Tickets {
		mark := "☐"
		if t.Sel {
			mark = "☑"
		}
		label := mark + " " + t.label(i) + " · " + FormatMoney(t.amountOf(), st.Currency, loc)
		row = append(row, models.InlineKeyboardButton{Text: label, CallbackData: "or:f:t:" + strconv.Itoa(i)})
		if len(row) == 2 {
			rows, row = append(rows, row), nil
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	ctl := []models.InlineKeyboardButton{{Text: b.texts.T(loc, "bot.ref.select_all", nil), CallbackData: "or:f:all"}}
	if sel := st.selected(); st.Partial && len(sel) == 1 {
		ctl = append(ctl, models.InlineKeyboardButton{Text: b.texts.T(loc, "bot.ref.partial_btn", nil), CallbackData: "or:f:p"})
	}
	rows = append(rows, ctl,
		[]models.InlineKeyboardButton{{Text: b.texts.T(loc, "bot.ref.continue", map[string]any{
			"Amount": FormatMoney(st.total(), st.Currency, loc)}), CallbackData: "or:f:go"}},
		[]models.InlineKeyboardButton{
			{Text: "« " + b.texts.T(loc, "bot.btn_back", nil), CallbackData: "or:v:" + st.OrderID.String()},
			{Text: b.texts.T(loc, "bot.btn_home", nil), CallbackData: "home"},
		})
	text := note + b.texts.T(loc, "bot.ref.pick", map[string]any{"Num": st.Num, "Provider": Esc(providerName(st.Provider))})
	kb := b.withScanExcRows(ctx, &models.InlineKeyboardMarkup{InlineKeyboard: rows}, id, st.OrgID, st.OrderID, st.Num, st.Scanned)
	b.reply(ctx, chatID, editMsgID, text, kb)
}

func (b *Bot) showRefundReason(ctx context.Context, chatID int64, editMsgID *int, id *Identity, st refundDialog) {
	loc := id.Locale()
	if editMsgID != nil {
		st.MsgID = *editMsgID
	}
	b.saveRefund(ctx, id.Link.TelegramUserID, st, refStepReason)
	var rows [][]models.InlineKeyboardButton
	for i := 1; i <= refundQuickReasons; i++ {
		n := strconv.Itoa(i)
		rows = append(rows, []models.InlineKeyboardButton{{Text: b.texts.T(loc, "bot.ref.reason"+n, nil), CallbackData: "or:f:r:" + n}})
	}
	rows = append(rows,
		[]models.InlineKeyboardButton{{Text: b.texts.T(loc, "bot.ref.reason_other_btn", nil), CallbackData: "or:f:ro"}},
		[]models.InlineKeyboardButton{
			{Text: "« " + b.texts.T(loc, "bot.btn_back", nil), CallbackData: "or:f:b"},
			{Text: b.texts.T(loc, "bot.btn_home", nil), CallbackData: "home"},
		})
	b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.ref.reason_ask", nil), &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (b *Bot) refundWord(loc string) string { return b.texts.T(loc, "bot.ref.word", nil) }

// isRefundWord accepts the localized word or the English one, in any language.
func (b *Bot) isRefundWord(loc, text string) bool {
	text = strings.TrimSpace(strings.Trim(strings.TrimSpace(text), "\"'«».!"))
	return strings.EqualFold(text, b.refundWord(loc)) || strings.EqualFold(text, "refund")
}

func (b *Bot) showRefundWord(ctx context.Context, chatID int64, editMsgID *int, id *Identity, st refundDialog, note string) {
	loc := id.Locale()
	if editMsgID != nil {
		st.MsgID = *editMsgID
	}
	if st.Key == "" {
		st.Key = "tg-" + uuid.NewString()
	}
	b.saveRefund(ctx, id.Link.TelegramUserID, st, refStepWord)
	// The letter button is a checkbox that says what WILL happen ("☑ Send
	// the buyer a letter" / "☐ Do not send..."), never a state the press
	// flips; the text repeats the outcome and says how to change it.
	letterKey := "bot.ref.letter_on_btn"
	if st.NoLetter {
		letterKey = "bot.ref.letter_off_btn"
	}
	text := note + b.texts.T(loc, "bot.ref.confirm", map[string]any{
		"Num": st.Num, "N": len(st.selected()), "Amount": FormatMoney(st.total(), st.Currency, loc),
		"Provider": Esc(providerName(st.Provider)), "Reason": Esc(st.Reason), "Word": b.refundWord(loc),
	}) + "\n\n" + b.texts.T(loc, refundLetterOutcome(st), nil) + "\n" + b.texts.T(loc, "bot.ref.letter_hint", nil)
	b.reply(ctx, chatID, editMsgID, text, &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
		{{Text: b.texts.T(loc, letterKey, nil), CallbackData: "or:f:nt"}},
		{{Text: "« " + b.texts.T(loc, "bot.btn_back", nil), CallbackData: "or:f:b"}, {Text: b.texts.T(loc, "bot.btn_home", nil), CallbackData: "home"}},
	}})
}

// refundLetterOutcome is the sentence that says whether the buyer gets a
// letter about the refund.
func refundLetterOutcome(st refundDialog) string {
	if st.NoLetter {
		return "bot.ref.letter_no"
	}
	return "bot.ref.letter_yes"
}

// ticketsLine names the selected tickets for the final screen (at most 10).
func (d refundDialog) ticketsLine() string {
	var parts []string
	for n, i := range d.selected() {
		if n == 10 {
			parts = append(parts, "…")
			break
		}
		parts = append(parts, d.Tickets[i].label(i))
	}
	return strings.Join(parts, ", ")
}

// showRefundFinal is the screen after the typed word: the whole operation in
// one place and two buttons. Money moves only on the "yes" press.
func (b *Bot) showRefundFinal(ctx context.Context, chatID int64, editMsgID *int, id *Identity, st refundDialog, note string) {
	loc := id.Locale()
	if editMsgID != nil {
		st.MsgID = *editMsgID
	}
	if st.Key == "" {
		st.Key = "tg-" + uuid.NewString()
	}
	b.saveRefund(ctx, id.Link.TelegramUserID, st, refStepFinal)
	letter := refundLetterOutcome(st)
	amount := FormatMoney(st.total(), st.Currency, loc)
	text := note + b.texts.T(loc, "bot.ref.final", map[string]any{
		"Num": st.Num, "N": len(st.selected()), "Tickets": Esc(st.ticketsLine()), "Amount": amount,
		"Provider": Esc(providerName(st.Provider)), "Letter": b.texts.T(loc, letter, nil),
	})
	b.reply(ctx, chatID, editMsgID, text, &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
		{{Text: b.texts.T(loc, "bot.ref.yes_btn", map[string]any{"Amount": amount}), CallbackData: "or:f:ok:" + refundKeyTag(st.Key)}},
		{{Text: b.texts.T(loc, "bot.ref.no_btn", nil), CallbackData: "or:f:no"}},
	}})
}

// ─── the call ─────────────────────────────────────────────────────────────────

// startSendRefund hands the confirmed operation to the server OFF the update
// worker: the call may wait minutes for the payment provider, and the bot
// must keep answering everyone meanwhile. The dialog is "sending" until the
// answer is in, so no press can change or repeat it.
func (b *Bot) startSendRefund(ctx context.Context, chatID int64, msgID int, from *models.User, id *Identity, st refundDialog) {
	loc := id.Locale()
	attempted := st.Attempted
	st.SendingAt = time.Now().UTC()
	st.RunID = b.runID
	st.Attempted, st.Parked = true, false
	st.RestartNoticed = false
	st.MsgID = msgID
	if !b.saveRefund(ctx, from.ID, st, refStepSending) {
		// Without the record of the send, a second press could start
		// another one: nothing is sent, the person is told to try again.
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.ref.err_unavailable", nil), b.resendResultKeyboard(loc, st.OrderID))
		return
	}
	// The buttons go away while the server works: a second press cannot start
	// anything, and the person knows it is under way.
	b.consumePress(ctx, chatID) // the "yes" can never be pressed twice (feed.go)
	b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.ref.sending", nil), nil)
	tg := from.ID
	started := b.goBackground("refund send", func() {
		wctx, cancel := context.WithTimeout(detached(ctx), refundSendWindow)
		defer cancel()
		b.sendRefund(wctx, chatID, msgID, tg, id, st)
	}, func() {
		// Whether the call went out is unknown: the dialog goes back to the
		// final screen with the same key, which replays rather than repeats.
		b.finishRefundSend(detached(ctx), chatID, msgID, tg, st, true,
			b.texts.T(id.Locale(), "bot.ref.err_timeout", nil), b.resendResultKeyboard(id.Locale(), st.OrderID))
	})
	if !started {
		// The bot is shutting down: nothing was sent. The dialog goes back to
		// the final screen with the same key (this handler holds the turn).
		st.SendingAt, st.Attempted = time.Time{}, attempted
		b.saveRefund(ctx, from.ID, st, refStepFinal)
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.ref.err_unavailable", nil), b.resendResultKeyboard(loc, st.OrderID))
	}
}

// refundTurnWait bounds how long a background send waits for the person's
// turn before it tells them the answer anyway (a variable for tests).
var refundTurnWait = 30 * time.Second

// refundTurnRetryPause is the pause between two attempts to write a send's
// answer into the dialog when the person's lane refused it (a variable for
// tests).
var refundTurnRetryPause = 2 * time.Second

// sleepCtx waits d, or less when ctx ends; it reports whether the full pause
// passed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// finishRefundSend writes the end of a background send into the dialog and
// tells the person. The write runs in the person's turn (serial.go), so it
// cannot interleave with their next update, and only while the stored dialog
// is still this send (ownsSending): toFinal puts it back on the final screen
// with the same key, otherwise the dialog ends. When the turn does not come
// within refundTurnWait (their lane is busy: a poster being read, a long
// save), the person is told at once, outside the turn, and the write is tried
// again until refundSendWindow is spent, so the dialog is not left in
// sending.
//
// keyboard, when given, builds the answer's keyboard in the person's turn (it
// may store a dialog of its own, like the operator's scan exception offer);
// kb is used when it is nil or when the turn never comes.
func (b *Bot) finishRefundSend(ctx context.Context, chatID int64, msgID int, tg int64, st refundDialog, toFinal bool,
	text string, kb *models.InlineKeyboardMarkup, keyboard ...func(context.Context) *models.InlineKeyboardMarkup) {
	inTurn := func(c context.Context) *models.InlineKeyboardMarkup {
		for _, f := range keyboard {
			if f != nil {
				return f(c)
			}
		}
		return kb
	}
	write := func(c context.Context) {
		if !b.ownsSending(c, tg, st.Key) {
			return
		}
		if toFinal {
			st.SendingAt = time.Time{}
			b.saveRefundQuiet(c, tg, st, refStepFinal)
			return
		}
		b.leaveRefund(c, tg)
	}
	edit := msgID
	if b.serial == nil {
		write(ctx)
		b.reply(ctx, chatID, &edit, text, inTurn(ctx))
		return
	}
	wctx, cancel := context.WithTimeout(ctx, refundTurnWait)
	err := b.serial.do(wctx, tg, func(c context.Context) {
		write(c)
		b.reply(c, chatID, &edit, text, inTurn(c))
	})
	cancel()
	if err == nil {
		return
	}
	b.logger.Warn("eventbot: refund answer waited too long for the person's turn",
		slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
	rctx, rcancel := context.WithTimeout(ctx, 30*time.Second)
	b.reply(rctx, chatID, &edit, text, kb)
	rcancel()
	for deadline := time.Now().Add(refundSendWindow); time.Now().Before(deadline); {
		wctx, cancel := context.WithTimeout(ctx, refundTurnWait)
		err = b.serial.do(wctx, tg, write)
		cancel()
		if err == nil {
			return
		}
		// A full lane answers at once: wait before asking again, and stop
		// when the bot shuts down, instead of spinning until the deadline.
		if !sleepCtx(ctx, refundTurnRetryPause) {
			break
		}
	}
	b.logger.Error("eventbot: refund dialog left in sending", slog.Int64("telegram_user_id", tg))
}

// ownsSending reports whether the stored dialog is still the operation this
// send is for (the person may have opened another refund after a restart).
func (b *Bot) ownsSending(ctx context.Context, tg int64, key string) bool {
	var cur refundDialog
	step, found, _, err := b.dialogs.Load(ctx, tg, refundDialogKind, &cur)
	return err == nil && found && step == refStepSending && cur.Key == key
}

func (b *Bot) sendRefund(ctx context.Context, chatID int64, msgID int, tg int64, id *Identity, st refundDialog) {
	req := openapi.CreateOrderRefundsRequest{Reason: st.Reason}
	notify := !st.NoLetter
	req.NotifyBuyer = &notify
	for _, i := range st.selected() {
		t := st.Tickets[i]
		// The amount on the screen is the amount sent, always. Left out, the
		// server would refund whatever is left at that moment, which may
		// differ from what the person confirmed.
		amount := t.amountOf()
		item := struct {
			Amount   *int64             `json:"amount"`
			TicketId openapi_types.UUID `json:"ticket_id"`
		}{TicketId: t.ID, Amount: &amount}
		req.Items = append(req.Items, item)
	}
	var (
		res openapi.CreateOrderRefundsResponse
		err error
	)
	// A call with no answer (the bot's wait ended, the connection dropped) is
	// repeated with the SAME key: the server answers the operation it already
	// started, it never starts a second one. Every attempt carries a freshly
	// minted token, so a long wait never ends on an expired one.
	for attempt := 0; attempt <= refundReplayAttempts; attempt++ {
		jwt, merr := b.minter.Mint(id.Link.UserID)
		if merr != nil {
			err = merr
			break
		}
		res, err = b.arena.CreateRefunds(ctx, jwt, st.OrgID, st.OrderID, st.Key, req)
		var ae *APIError
		if err == nil || errors.As(err, &ae) {
			break
		}
		if ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(refundReplayPause):
		}
	}
	// The answer is recorded on a context of its own: the send's window may
	// be spent. It is written in the person's turn, never beside a press of
	// theirs that reads the same dialog.
	loc := id.Locale()
	back := b.resendResultKeyboard(loc, st.OrderID)
	var ae *APIError
	switch {
	case err == nil:
		b.finishRefundSend(detached(ctx), chatID, msgID, tg, st, false, b.refundResultText(loc, st, res), back)
	case errors.As(err, &ae):
		// The server ANSWERED: nothing was refunded by this call. 5xx other
		// than the documented 503 is an unknown state, so the dialog goes
		// back to the final screen and the same key may be pressed again.
		key := b.refundErrorKey(ae)
		if key == "" {
			b.finishRefundSend(detached(ctx), chatID, msgID, tg, st, true, b.texts.T(loc, "bot.ref.err_timeout", nil), back)
			return
		}
		vars := map[string]any{"Num": st.Num, "Provider": Esc(providerName(st.Provider)), "Ticket": ""}
		var offer func(context.Context) *models.InlineKeyboardMarkup
		if ae.Code == codeRefundScanned {
			// The refusal names the scanned ticket and says what to do next;
			// a platform superadmin also gets the button that allows one
			// refund of it, offered in the person's turn.
			sc := st.scannedTicket(ae.TicketID)
			vars["Ticket"] = Esc(sc.Label)
			vars["Next"] = b.texts.T(loc, b.scannedNextKey(id), nil)
			if id.Superadmin && sc.ID != uuid.Nil {
				offer = func(c context.Context) *models.InlineKeyboardMarkup {
					return b.withScanExcRows(c, back, id, st.OrgID, st.OrderID, st.Num, []scanExcTicket{sc})
				}
			}
		}
		b.finishRefundSend(detached(ctx), chatID, msgID, tg, st, false,
			b.texts.T(loc, key, vars), back, offer)
	default:
		// No answer at all after the repeats: the refund may well be under
		// way. Keep the dialog (and its key) and say so; never "failed".
		b.logger.Warn("eventbot: refund call got no answer", slog.Int64("telegram_user_id", tg), slog.String("error", err.Error()))
		b.finishRefundSend(detached(ctx), chatID, msgID, tg, st, true, b.texts.T(loc, "bot.ref.err_timeout", nil), back)
	}
}

// Refusal and options reason of a payment with a dispute at the buyer's bank.
const (
	codeRefundDisputed   = "refund.payment_disputed"
	reasonRefundDisputed = "payment_disputed"
	disputedLost         = "lost"
)

// disputedErrorKey is the text of a refund.payment_disputed refusal: an open
// dispute, or a lost one that already returned the money.
func disputedErrorKey(ae *APIError) string {
	if ae.Reason == disputedLost {
		return "bot.ref.err_disputed_lost"
	}
	return "bot.ref.err_disputed"
}

// disputedOptionsKey is the text of a refund screen whose tickets are held
// back by a dispute, "" when none is. An open dispute leaves money on the
// payment; a lost one took what was left.
func disputedOptionsKey(opts openapi.OrderRefundOptions) string {
	for _, t := range opts.Tickets {
		if t.NotRefundableReason != nil && *t.NotRefundableReason == reasonRefundDisputed {
			if opts.PaymentLeft > 0 {
				return "bot.ref.err_disputed"
			}
			return "bot.ref.err_disputed_lost"
		}
	}
	return ""
}

// scannedErrorKey says the owners were told only when the server says so.
func scannedErrorKey(ae *APIError) string {
	switch ae.OwnersNotice {
	case "queued", "throttled":
		return "bot.ref.err_scanned_notified"
	case "no_recipient":
		return "bot.ref.err_scanned_nobody"
	}
	return "bot.ref.err_scanned"
}

// refundErrorKey picks the text for an answer of the create route; "" means
// the answer says nothing about the refund (an internal error), so the person
// is told to look at the order instead of that nothing happened.
func (b *Bot) refundErrorKey(ae *APIError) string {
	switch {
	case ae.Status == http.StatusConflict && ae.Code == codeRefundProgress:
		return "bot.ref.err_progress"
	case ae.Status == http.StatusConflict && ae.Code == codeRefundSite:
		return "bot.ref.site"
	case ae.Status == http.StatusConflict && ae.Code == codeRefundScanned:
		return scannedErrorKey(ae)
	case ae.Status == http.StatusConflict && ae.Code == codeRefundDisputed:
		return disputedErrorKey(ae)
	case ae.Status == http.StatusConflict && ae.Code == codeRefundNotFit:
		return "bot.ref.err_ticket"
	case ae.Status == http.StatusConflict:
		return "bot.ref.err_changed"
	case ae.Status == http.StatusUnprocessableEntity && ae.Code == codeRefundUnsupp:
		return "bot.ref.err_unsupported"
	case ae.Status == http.StatusUnprocessableEntity:
		return "bot.ref.err_unsupported"
	case ae.Status == http.StatusBadRequest:
		return "bot.ref.err_changed"
	case ae.Status == http.StatusServiceUnavailable && ae.Code == codeRefundUnavail:
		return "bot.ref.err_unavailable"
	case ae.Status == http.StatusNotFound:
		return "bot.ref.err_changed"
	case ae.Status == http.StatusForbidden || ae.Status == http.StatusUnauthorized:
		// Refused before anything was written: say so, never "taking longer".
		return "bot.ref.err_forbidden"
	}
	return ""
}

// refundResultText lists what each refund came to.
func (b *Bot) refundResultText(loc string, st refundDialog, res openapi.CreateOrderRefundsResponse) string {
	head := b.texts.T(loc, "bot.ref.done_head", map[string]any{"Num": st.Num})
	return head + b.refundLines(loc, Esc(providerName(st.Provider)), res.Refunds)
}

// refundLines is one line per refund with its state in words; provider is
// already escaped.
func (b *Bot) refundLines(loc, provider string, refunds []openapi.OrderRefundItem) string {
	var sb strings.Builder
	for i, rf := range refunds {
		var status string
		switch rf.State {
		case "succeeded":
			status = b.texts.T(loc, "bot.ref.st_succeeded", nil)
		case "provider_pending":
			if rf.ProviderRefundId == nil {
				// Not sent yet (the server queued it for the sweep): never
				// "accepted by the provider".
				status = b.texts.T(loc, "bot.ref.st_queued", nil)
			} else {
				status = b.texts.T(loc, "bot.ref.st_pending", map[string]any{"Provider": provider})
			}
		case "failed":
			status = b.texts.T(loc, "bot.ref.st_failed", map[string]any{"Why": Esc(deref(rf.FailureReason))})
		case "manual_review":
			status = b.texts.T(loc, "bot.ref.st_review", nil)
		default:
			status = b.texts.T(loc, "bot.ref.st_other", map[string]any{"State": Esc(rf.State)})
		}
		sb.WriteString("\n" + b.texts.T(loc, "bot.ref.line", map[string]any{
			"N": i + 1, "Amount": FormatMoney(rf.Amount, rf.Currency, loc), "Status": status,
		}))
	}
	return sb.String()
}

// ─── typed text ───────────────────────────────────────────────────────────────

// refundText takes the text typed while the dialog waits for a part-amount, a
// reason or the confirm word. It reports whether the text was taken.
func (b *Bot) refundText(ctx context.Context, chatID int64, from *models.User, text string) bool {
	if chatID != from.ID {
		return false // the dialog lives in the private chat only; a group's text is not an answer
	}
	var st refundDialog
	step, found, expired, err := b.dialogs.Load(ctx, from.ID, refundDialogKind, &st)
	if err != nil {
		b.logger.Error("eventbot: refund dialog load failed", slog.Int64("telegram_user_id", from.ID), slog.String("error", err.Error()))
		return false
	}
	if expired {
		loc := NormalizeLocale(from.LanguageCode)
		if id, _, err := b.resolveIdentity(ctx, from.ID); err == nil {
			loc = id.Locale()
		}
		b.resendGone(ctx, chatID, nil, loc, true)
		return true
	}
	// A refund with the server waits for buttons only: a typed text then
	// belongs to whatever other dialog asked for it.
	// The final screen takes no text either: only its buttons send money,
	// and a background answer may have left the dialog there while the
	// person typed for another one.
	if !found || st.Parked || (step != refStepAmount && step != refStepReasonTxt && step != refStepWord) {
		return false
	}
	id, _, err := b.resolveIdentity(ctx, from.ID)
	if err != nil {
		return false // a passing failure: the dialog and its key stay as they are
	}
	if id.Current == nil || id.Current.OrgID != st.OrgID || !canRefund(id) {
		b.leaveIdleRefund(ctx, from.ID) // keeps the key of an operation that may have started
		return false
	}
	loc := id.Locale()
	var edit *int
	if st.MsgID != 0 {
		edit = &st.MsgID
	}
	text = strings.TrimSpace(text)
	switch step {
	case refStepAmount:
		sel := st.selected()
		minor, ok := ParsePriceMinor(text)
		if len(sel) != 1 || !ok || minor <= 0 || minor > st.Tickets[sel[0]].Refundable {
			b.reply(ctx, chatID, edit, b.texts.T(loc, "bot.ref.partial_bad", nil), b.refundBackKeyboard(loc))
			return true
		}
		st.Tickets[sel[0]].Amount = minor
		b.showRefundPick(ctx, chatID, edit, id, st, "")
	case refStepReasonTxt:
		if text == "" || len([]rune(text)) > maxRefundReasonLen {
			b.reply(ctx, chatID, edit, b.texts.T(loc, "bot.ref.reason_bad", nil), b.refundBackKeyboard(loc))
			return true
		}
		st.Reason = text
		b.showRefundWord(ctx, chatID, edit, id, st, "")
	case refStepWord:
		if !b.isRefundWord(loc, text) {
			b.showRefundWord(ctx, chatID, edit, id, st, b.texts.T(loc, "bot.ref.word_wrong", map[string]any{"Word": b.refundWord(loc)})+"\n\n")
			return true
		}
		b.showRefundFinal(ctx, chatID, edit, id, st, "")
	}
	return true
}

// scannedTicket names the ticket of a refusal: the dialog's own label of it,
// or no ID and an empty label when the dialog does not hold it.
func (d refundDialog) scannedTicket(ticketID string) scanExcTicket {
	for i, t := range d.Tickets {
		if t.ID.String() == ticketID {
			return scanExcTicket{ID: t.ID, Label: t.label(i)}
		}
	}
	return scanExcTicket{}
}

// scannedNextKey is what to do about a scanned ticket: a platform operator
// may allow one refund (the button below), everybody else asks support.
func (b *Bot) scannedNextKey(id *Identity) string {
	if id != nil && id.Superadmin {
		return "bot.ref.scanned_next_operator"
	}
	return "bot.ref.scanned_next"
}
