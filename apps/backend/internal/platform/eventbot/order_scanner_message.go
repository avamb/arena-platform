package eventbot

// order_scanner_message.go — the message for the controller (spec 69, MA-1C) on
// the order card. The organizer sets it for the whole order or for one ticket;
// a ticket message wins over the order message, and removing it brings the
// order message back (arena-api decides this, the bot only stores and reads).
//
// Presses (all under "or:", so they share the Orders dialog):
//
//	or:m:<order>            where to put the message (order or one ticket)
//	or:me:o:<order>         edit the order's message; the next typed text is it
//	or:me:t:<ticket>        edit one ticket's message, same
//	or:md:o:<order>         remove the order's message
//	or:md:t:<ticket>        remove one ticket's message
//
// A ticket press carries no order, so it is accepted only for a ticket of the
// order whose card the dialog holds. The text is private: it is shown only in
// the private chat, and it is never logged.

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

const (
	// maxScannerMessageRunes is the server's limit.
	maxScannerMessageRunes = 500
	// scannerMessageLineRunes is how much of one ticket's message the card shows.
	scannerMessageLineRunes = 100

	noteOfOrder  = "orders"
	noteOfTicket = "tickets"
)

var scannerMessageKeys = []string{
	"bot.ord.note_line", "bot.ord.note_ticket_line", "bot.ord.note_btn", "bot.ord.note_menu",
	"bot.ord.note_whole_btn", "bot.ord.note_ticket_btn", "bot.ord.note_edit_order", "bot.ord.note_edit_ticket",
	"bot.ord.note_current", "bot.ord.note_none", "bot.ord.note_remove_btn", "bot.ord.note_saved",
	"bot.ord.note_removed", "bot.ord.note_err_empty", "bot.ord.note_err_long",
	"bot.ord.note_not_saved", "bot.ord.note_retry_btn",
}

func init() { MessageKeys = append(MessageKeys, scannerMessageKeys...) }

// ─── client ───────────────────────────────────────────────────────────────────

func scannerMessagePath(orgID uuid.UUID, of string, id uuid.UUID) string {
	return "/v1/organizations/" + orgID.String() + "/" + of + "/" + id.String() + "/scanner-message"
}

// ScannerMessage reads the stored message of an order or a ticket (of is
// noteOfOrder or noteOfTicket); "" means there is none.
func (c *ArenaClient) ScannerMessage(ctx context.Context, jwt string, orgID uuid.UUID, of string, id uuid.UUID) (string, error) {
	var out struct {
		Message *string `json:"message"`
	}
	if err := c.do(ctx, http.MethodGet, scannerMessagePath(orgID, of, id), jwt, nil, &out); err != nil {
		return "", err
	}
	return deref(out.Message), nil
}

// SetScannerMessage stores the message; nil removes it.
func (c *ArenaClient) SetScannerMessage(ctx context.Context, jwt string, orgID uuid.UUID, of string, id uuid.UUID, message *string) error {
	return c.do(ctx, http.MethodPut, scannerMessagePath(orgID, of, id), jwt, map[string]*string{"message": message}, nil)
}

// ─── input ────────────────────────────────────────────────────────────────────

// parseScannerMessage cleans a typed message: line ends become "\n", outer
// space and NUL characters go, inner line breaks stay. errKey names the text
// of the refusal; msg is then empty.
func parseScannerMessage(raw string) (msg, errKey string) {
	msg = strings.ReplaceAll(raw, "\x00", "")
	msg = strings.ReplaceAll(msg, "\r\n", "\n")
	msg = strings.TrimSpace(strings.ReplaceAll(msg, "\r", "\n"))
	switch {
	case msg == "":
		return "", "bot.ord.note_err_empty"
	case utf8.RuneCountInString(msg) > maxScannerMessageRunes:
		return "", "bot.ord.note_err_long"
	}
	return msg, ""
}

// scannerMessageShort is a ticket's message as one line of the card.
func scannerMessageShort(msg string) string {
	line := strings.Join(strings.Fields(msg), " ")
	if utf8.RuneCountInString(line) <= scannerMessageLineRunes {
		return line
	}
	return cutRunes(line, scannerMessageLineRunes) + "…"
}

// ─── the card ─────────────────────────────────────────────────────────────────

// scannerMessageCard is what the order card says about the messages and
// whether it offers the button: in a private chat, to a role that holds
// ticket.update, for an order with an active ticket or a stored order message.
// A message that cannot be read is left out; the card still shows.
func (b *Bot) scannerMessageCard(ctx context.Context, id *Identity, jwt string, d openapi.OrderDetail, private bool) (text string, offer bool) {
	if !private || !vipOffered(id) {
		return "", false
	}
	loc := id.Locale()
	read := func(of string, target uuid.UUID) string {
		msg, err := b.arena.ScannerMessage(ctx, jwt, id.Current.OrgID, of, target)
		if err != nil {
			b.logger.Warn("eventbot: controller message not read", slog.String("of", of),
				slog.String("id", target.String()), slog.String("error", routeOnly(err)))
			return ""
		}
		return msg
	}
	orderMsg := read(noteOfOrder, d.Id)
	if orderMsg == "" && activeTickets(d) == 0 {
		return "", false
	}
	var sb strings.Builder
	if orderMsg != "" {
		sb.WriteString("\n" + b.texts.T(loc, "bot.ord.note_line", map[string]any{"Text": Esc(orderMsg)}))
	}
	n := 0
	for _, t := range d.Tickets {
		if t.Status != "active" || n >= maxOrderTickets {
			continue
		}
		n++
		if msg := read(noteOfTicket, t.Id); msg != "" {
			sb.WriteString("\n" + b.texts.T(loc, "bot.ord.note_ticket_line", map[string]any{
				"Num": invNum(t.SystemTicketId), "Text": Esc(scannerMessageShort(msg)),
			}))
		}
	}
	if sb.Len() == 0 {
		return "", true
	}
	return "\n" + sb.String(), true
}

// withScannerMessageButton adds the button above the card's last row.
func (b *Bot) withScannerMessageButton(kb *models.InlineKeyboardMarkup, loc string, orderID uuid.UUID, offer bool) *models.InlineKeyboardMarkup {
	if !offer || kb == nil || len(kb.InlineKeyboard) == 0 {
		return kb
	}
	last := len(kb.InlineKeyboard) - 1
	rows := append([][]models.InlineKeyboardButton{}, kb.InlineKeyboard[:last]...)
	rows = append(rows, []models.InlineKeyboardButton{{
		Text: b.texts.T(loc, "bot.ord.note_btn", nil), CallbackData: "or:m:" + orderID.String(),
	}})
	rows = append(rows, kb.InlineKeyboard[last])
	return &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// ─── screens ──────────────────────────────────────────────────────────────────

// scannerMessageMenuKeyboard offers the whole order and each active ticket.
func (b *Bot) scannerMessageMenuKeyboard(loc string, d openapi.OrderDetail) *models.InlineKeyboardMarkup {
	rows := [][]models.InlineKeyboardButton{{{
		Text: b.texts.T(loc, "bot.ord.note_whole_btn", nil), CallbackData: "or:me:o:" + d.Id.String(),
	}}}
	n := 0
	for _, t := range d.Tickets {
		if t.Status != "active" || n >= maxOrderTickets {
			continue
		}
		n++
		rows = append(rows, []models.InlineKeyboardButton{{
			Text:         b.texts.T(loc, "bot.ord.note_ticket_btn", map[string]any{"Num": invNum(t.SystemTicketId)}),
			CallbackData: "or:me:t:" + t.Id.String(),
		}})
	}
	rows = append(rows, []models.InlineKeyboardButton{
		{Text: "« " + b.texts.T(loc, "bot.btn_back", nil), CallbackData: "or:v:" + d.Id.String()},
		{Text: b.texts.T(loc, "bot.btn_home", nil), CallbackData: "home"},
	})
	return &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

func (b *Bot) showScannerMessageMenu(ctx context.Context, chatID int64, editMsgID *int, from *models.User, id *Identity, jwt string, st ordersDialog, orderID uuid.UUID) {
	loc := id.Locale()
	d, err := b.arena.GetOrder(ctx, jwt, id.Current.OrgID, orderID)
	if err != nil {
		b.ecError(ctx, chatID, editMsgID, id, err, "or:b")
		return
	}
	st.CardID, st.NoteTicket = &orderID, nil
	if editMsgID != nil {
		st.MsgID = *editMsgID
	}
	b.saveOrdersState(ctx, from.ID, st, ordStepCard)
	b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.ord.note_menu", map[string]any{"Num": d.SystemId}),
		b.scannerMessageMenuKeyboard(loc, d))
}

// showScannerMessageEdit shows the current message and waits for the new one.
// ticket is nil for the whole order.
func (b *Bot) showScannerMessageEdit(ctx context.Context, chatID int64, editMsgID *int, from *models.User, id *Identity, jwt string, st ordersDialog, d openapi.OrderDetail, ticket *openapi.OrderTicketSummary, note string) {
	loc := id.Locale()
	of, target, key, num, scope := noteOfOrder, d.Id, "bot.ord.note_edit_order", any(d.SystemId), "o"
	if ticket != nil {
		of, target, key, num, scope = noteOfTicket, ticket.Id, "bot.ord.note_edit_ticket", any(invNum(ticket.SystemTicketId)), "t"
	}
	current, err := b.arena.ScannerMessage(ctx, jwt, id.Current.OrgID, of, target)
	if err != nil {
		b.ecError(ctx, chatID, editMsgID, id, err, "or:b")
		return
	}
	orderID := d.Id
	st.CardID, st.NoteTicket = &orderID, nil
	if ticket != nil {
		ticketID := ticket.Id
		st.NoteTicket = &ticketID
	}
	if editMsgID != nil {
		st.MsgID = *editMsgID
	}
	b.saveOrdersState(ctx, from.ID, st, ordStepNote)

	now := b.texts.T(loc, "bot.ord.note_none", nil)
	var rows [][]models.InlineKeyboardButton
	if current != "" {
		now = b.texts.T(loc, "bot.ord.note_current", map[string]any{"Text": Esc(current)})
		rows = append(rows, []models.InlineKeyboardButton{{
			Text: b.texts.T(loc, "bot.ord.note_remove_btn", nil), CallbackData: "or:md:" + scope + ":" + target.String(),
		}})
	}
	rows = append(rows, []models.InlineKeyboardButton{
		{Text: "« " + b.texts.T(loc, "bot.btn_back", nil), CallbackData: "or:m:" + orderID.String()},
		{Text: b.texts.T(loc, "bot.btn_home", nil), CallbackData: "home"},
	})
	b.reply(ctx, chatID, editMsgID, note+b.texts.T(loc, key, map[string]any{
		"Num": num, "Now": now, "Limit": maxScannerMessageRunes,
	}), &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func orderTicket(d openapi.OrderDetail, ticketID uuid.UUID) *openapi.OrderTicketSummary {
	for i := range d.Tickets {
		if d.Tickets[i].Id == ticketID {
			return &d.Tickets[i]
		}
	}
	return nil
}

// ─── presses ──────────────────────────────────────────────────────────────────

// scannerMessagePress handles "or:m:", "or:me:" and "or:md:".
func (b *Bot) scannerMessagePress(ctx context.Context, chatID int64, msgID int, from *models.User, id *Identity, jwt, kind, arg string) {
	if chatID != from.ID {
		return
	}
	scope := "o"
	if kind != "m" {
		var ok bool
		if scope, arg, ok = strings.Cut(arg, ":"); !ok || (scope != "o" && scope != "t") {
			return
		}
	}
	target, err := uuid.Parse(arg)
	if err != nil {
		return
	}
	if !vipOffered(id) {
		b.ecError(ctx, chatID, &msgID, id, &APIError{Status: http.StatusForbidden}, "or:b")
		return
	}
	loc := id.Locale()
	orgID := id.Current.OrgID
	st, _, expired := b.loadOrdersState(ctx, from.ID, orgID)
	if kind == "m" {
		b.showScannerMessageMenu(ctx, chatID, &msgID, from, id, jwt, st, target)
		return
	}
	stale := func() {
		b.renderOrders(ctx, chatID, &msgID, id, jwt, newOrdersDialog(orgID), b.texts.T(loc, "bot.dialog_expired", nil)+"\n\n")
	}
	of, orderID := noteOfOrder, target
	if scope == "t" {
		if expired || st.CardID == nil {
			stale()
			return
		}
		of, orderID = noteOfTicket, *st.CardID
	}
	var d openapi.OrderDetail
	var ticket *openapi.OrderTicketSummary
	if scope == "t" || kind == "me" {
		if d, err = b.arena.GetOrder(ctx, jwt, orgID, orderID); err != nil {
			b.ecError(ctx, chatID, &msgID, id, err, "or:b")
			return
		}
		if scope == "t" {
			if ticket = orderTicket(d, target); ticket == nil {
				stale()
				return
			}
		}
	}
	if kind == "me" {
		b.showScannerMessageEdit(ctx, chatID, &msgID, from, id, jwt, st, d, ticket, "")
		return
	}
	if err := b.arena.SetScannerMessage(ctx, jwt, orgID, of, target, nil); err != nil {
		b.ecError(ctx, chatID, &msgID, id, err, "or:b")
		return
	}
	b.showOrderCard(ctx, chatID, &msgID, from, id, jwt, st, orderID, b.texts.T(loc, "bot.ord.note_removed", nil)+"\n\n")
}

// scannerMessageTyped handles the text typed while a message is awaited. A
// refused text stores nothing and asks again. The typed step ends before any
// call: whatever the write or the re-read of the order does, the next text is
// not a message. Only a question that is drawn again opens the step again.
func (b *Bot) scannerMessageTyped(ctx context.Context, chatID int64, editMsgID *int, from *models.User, id *Identity, jwt string, st ordersDialog, text string) {
	if st.CardID == nil || !vipOffered(id) {
		b.leaveOrders(ctx, from.ID)
		return
	}
	loc := id.Locale()
	orgID := id.Current.OrgID
	orderID := *st.CardID
	noteTicket := st.NoteTicket
	st.NoteTicket = nil
	b.saveOrdersState(ctx, from.ID, st, ordStepCard)
	msg, errKey := parseScannerMessage(text)
	if errKey != "" {
		d, err := b.arena.GetOrder(ctx, jwt, orgID, orderID)
		if err != nil {
			b.ecError(ctx, chatID, editMsgID, id, err, "or:b")
			return
		}
		var ticket *openapi.OrderTicketSummary
		if noteTicket != nil {
			if ticket = orderTicket(d, *noteTicket); ticket == nil {
				b.leaveOrders(ctx, from.ID)
				return
			}
		}
		b.showScannerMessageEdit(ctx, chatID, editMsgID, from, id, jwt, st, d, ticket,
			b.texts.T(loc, errKey, map[string]any{"Limit": maxScannerMessageRunes})+"\n\n")
		return
	}
	of, target, scope := noteOfOrder, orderID, "o"
	if noteTicket != nil {
		of, target, scope = noteOfTicket, *noteTicket, "t"
	}
	if err := b.arena.SetScannerMessage(ctx, jwt, orgID, of, target, &msg); err != nil {
		b.logger.Error("eventbot: controller message not saved", slog.String("of", of),
			slog.String("id", target.String()), slog.String("error", routeOnly(err)))
		b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.ord.note_not_saved", nil),
			&models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{
				{Text: b.texts.T(loc, "bot.ord.note_retry_btn", nil), CallbackData: "or:me:" + scope + ":" + target.String()},
				{Text: "« " + b.texts.T(loc, "bot.btn_back", nil), CallbackData: "or:v:" + orderID.String()},
			}}})
		return
	}
	b.showOrderCard(ctx, chatID, editMsgID, from, id, jwt, st, orderID, b.texts.T(loc, "bot.ord.note_saved", nil)+"\n\n")
}
