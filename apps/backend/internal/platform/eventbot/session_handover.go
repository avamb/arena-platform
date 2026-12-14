package eventbot

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

const (
	sesStepHandover       = "handover"
	sesStepHandoverHelp   = "handover_help"
	sesStepHandoverSearch = "handover_search"
	sesStepHandoverReason = "handover_reason"
	handoverPageSize      = 4
	handoverSearchLimit   = 200
	handoverReasonLimit   = 500
)

type handoverTarget struct {
	Source     openapi.SessionHandoverEntrySource
	ID         uuid.UUID
	HandedOver bool
}

func (t handoverTarget) valid() bool {
	return t.ID != uuid.Nil && (t.Source == openapi.SessionHandoverEntrySourceShopOrder ||
		t.Source == openapi.SessionHandoverEntrySourceGoodsTicket)
}

func (t handoverTarget) path() string { return "/" + string(t.Source) + "/" + t.ID.String() }

// Keep only the action targets and search needed to return to the same page.
// The buyer's contact fields and the reason are never saved in the dialog.
type handoverDialog struct {
	Query    string
	Offset   int
	HasNext  bool
	ViewID   string
	Targets  []handoverTarget
	Selected handoverTarget
}

func (b *Bot) handoverCallback(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, dlg *sessionDialog, action string) {
	loc := id.Locale()
	if action == "open" && dlg.Step == sesStepCard {
		dlg.Handover = &handoverDialog{}
		b.showHandovers(ctx, chatID, msgID, id, jwt, dlg, "")
		return
	}
	st := dlg.Handover
	if st == nil {
		return
	}
	if action == "back" {
		b.showHandovers(ctx, chatID, msgID, id, jwt, dlg, "")
		return
	}
	if dlg.Step != sesStepHandover {
		return
	}
	switch {
	case action == "search":
		dlg.Step = sesStepHandoverSearch
		b.handoverPrompt(ctx, chatID, msgID, loc, dlg, "bot.handover.search_prompt", "")
	case action == "clear":
		st.Query, st.Offset = "", 0
		b.showHandovers(ctx, chatID, msgID, id, jwt, dlg, "")
	case action == "help":
		dlg.Step = sesStepHandoverHelp
		b.handoverPrompt(ctx, chatID, msgID, loc, dlg, "bot.handover.help", "")
	case action == "prev" && st.Offset >= handoverPageSize:
		st.Offset -= handoverPageSize
		b.showHandovers(ctx, chatID, msgID, id, jwt, dlg, "")
	case action == "next" && st.HasNext:
		st.Offset += handoverPageSize
		b.showHandovers(ctx, chatID, msgID, id, jwt, dlg, "")
	case st.ViewID != "" && strings.HasPrefix(action, st.ViewID+":"):
		index, ok := ParseIndex(strings.TrimPrefix(action, st.ViewID+":"), len(st.Targets))
		if !ok || !st.Targets[index].valid() {
			return
		}
		target := st.Targets[index]
		if target.HandedOver {
			st.Selected = target
			dlg.Step = sesStepHandoverReason
			b.handoverPrompt(ctx, chatID, msgID, loc, dlg, handoverReasonPrompt(target), "")
			return
		}
		note := ""
		if err := b.arena.markSessionHandover(ctx, jwt, dlg.handoverScope(), target); err != nil {
			note = b.handoverError(loc, err, "bot.handover.save_failed")
		}
		b.showHandovers(ctx, chatID, msgID, id, jwt, dlg, note)
	}
}

func (dlg *sessionDialog) handoverScope() handoverScope {
	return handoverScope{org: dlg.OrgID, event: dlg.EventID, session: dlg.Items[dlg.Cur].ID}
}

func (b *Bot) showHandovers(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, dlg *sessionDialog, note string) {
	st := dlg.Handover
	dlg.Step = sesStepHandover
	st.ViewID, st.Targets, st.HasNext, st.Selected = "", nil, false, handoverTarget{}
	scope := dlg.handoverScope()
	page, err := b.arena.sessionHandovers(ctx, jwt, scope, st.Query, handoverPageSize+1, st.Offset)
	if err == nil && len(page.Items) == 0 && st.Offset > 0 {
		st.Offset = 0
		page, err = b.arena.sessionHandovers(ctx, jwt, scope, st.Query, handoverPageSize+1, st.Offset)
	}
	loc := id.Locale()
	if err != nil {
		if note == "" {
			note = b.handoverError(loc, err, "bot.handover.load_failed")
		}
		rows := [][]Button{b.sesNav(loc, "card")}
		if !IsAPIError(err, http.StatusForbidden) && !IsAPIError(err, http.StatusNotFound) {
			rows = append([][]Button{{b.sesBtn(loc, "bot.handover.retry", "h:back", nil)}}, rows...)
		}
		b.sesReply(ctx, chatID, msgID, dlg, note, rows)
		return
	}
	st.HasNext = len(page.Items) > handoverPageSize
	st.ViewID = uuid.NewString()
	it := dlg.Items[dlg.Cur]
	var body strings.Builder
	if note != "" {
		body.WriteString(note + "\n\n")
	}
	fmt.Fprintf(&body, "<b>%s</b>\n%s\n%s", b.sesT(loc, "bot.handover.title", nil),
		Esc(clipRunes(dlg.EventName, 100)), Esc(FormatWhen(it.Start, it.Tz)))
	if st.Query != "" {
		body.WriteString("\n" + b.sesT(loc, "bot.handover.results", map[string]any{"Query": Esc(st.Query)}))
	}
	if len(page.Items) == 0 {
		key := "bot.handover.empty"
		if st.Query != "" {
			key = "bot.handover.no_results"
		}
		body.WriteString("\n\n" + b.sesT(loc, key, nil))
	}
	var rows [][]Button
	for i, entry := range page.Items[:min(len(page.Items), handoverPageSize)] {
		target := handoverTarget{Source: entry.Source, ID: entry.TargetId, HandedOver: entry.HandedOver}
		st.Targets = append(st.Targets, target)
		fmt.Fprintf(&body, "\n\n%d. %s", i+1, b.handoverLine(loc, it.Tz, entry))
		if target.valid() {
			label := fmt.Sprintf("%d. %s", i+1, b.sesT(loc, handoverActionLabel(target), nil))
			rows = append(rows, []Button{{Label: label, Data: ItemCallback("h:"+st.ViewID, i)}})
		}
	}
	if st.Offset > 0 || st.HasNext {
		var nav []Button
		if st.Offset > 0 {
			nav = append(nav, b.sesBtn(loc, "bot.btn_prev", "h:prev", nil))
		}
		if st.HasNext {
			nav = append(nav, b.sesBtn(loc, "bot.btn_next", "h:next", nil))
		}
		rows = append(rows, nav)
	}
	search := []Button{b.sesBtn(loc, "bot.handover.search", "h:search", nil)}
	if st.Query != "" {
		search = append(search, b.sesBtn(loc, "bot.handover.clear", "h:clear", nil))
	}
	rows = append(rows, search, []Button{b.sesBtn(loc, "bot.hp.btn", "h:help", nil)}, b.sesNav(loc, "card"), b.sesHomeRow(loc))
	b.sesReply(ctx, chatID, msgID, dlg, body.String(), rows)
}

func (b *Bot) handoverLine(loc, tz string, item openapi.SessionHandoverEntry) string {
	product := handoverField(item.ProductName)
	if item.VariantName != "" {
		product += " · " + handoverField(item.VariantName)
	}
	lines := []string{fmt.Sprintf("<b>%s × %d</b>", product, item.Quantity)}
	if item.OrderNumber != nil {
		lines = append(lines, b.sesT(loc, "bot.handover.order", map[string]any{"Num": strconv.FormatInt(*item.OrderNumber, 10)}))
	}
	var contacts []string
	for _, field := range []string{item.BuyerName, item.BuyerEmail, deref(item.BuyerPhone)} {
		if field != "" {
			contacts = append(contacts, handoverField(field))
		}
	}
	if len(contacts) > 0 {
		lines = append(lines, strings.Join(contacts, " · "))
	}
	key := "bot.handover.pending"
	if item.HandedOver {
		key = "bot.handover.handed"
	}
	status := b.sesT(loc, key, nil)
	if item.HandedOver && item.HandedByName != nil {
		status += " · " + handoverField(*item.HandedByName)
	}
	if item.HandedOver && item.HandedAt != nil {
		status += " · " + Esc(FormatWhen(*item.HandedAt, tz))
	}
	return strings.Join(append(lines, status), "\n")
}

func handoverField(s string) string { return Esc(clipRunes(strings.Join(strings.Fields(s), " "), 65)) }

func handoverActionLabel(target handoverTarget) string {
	if target.Source == openapi.SessionHandoverEntrySourceShopOrder {
		if target.HandedOver {
			return "bot.handover.unmark_order"
		}
		return "bot.handover.mark_order"
	}
	if target.HandedOver {
		return "bot.handover.unmark"
	}
	return "bot.handover.mark"
}

func handoverReasonPrompt(target handoverTarget) string {
	if target.Source == openapi.SessionHandoverEntrySourceShopOrder {
		return "bot.handover.order_reason_prompt"
	}
	return "bot.handover.reason_prompt"
}

func (b *Bot) handoverPrompt(ctx context.Context, chatID int64, msgID *int, loc string, dlg *sessionDialog, key, note string) {
	if note != "" {
		note += "\n\n"
	}
	b.sesReply(ctx, chatID, msgID, dlg, note+b.sesT(loc, key, nil), [][]Button{b.sesNav(loc, "h:back")})
}

func (b *Bot) handoverText(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, dlg *sessionDialog, text string) {
	st := dlg.Handover
	if st == nil || dlg.Cur < 0 || dlg.Cur >= len(dlg.Items) {
		return
	}
	loc := id.Locale()
	if dlg.Step == sesStepHandoverSearch {
		if !validHandoverText(text, handoverSearchLimit) {
			b.handoverPrompt(ctx, chatID, msgID, loc, dlg, "bot.handover.search_invalid", "")
			return
		}
		st.Query, st.Offset = text, 0
		b.showHandovers(ctx, chatID, msgID, id, jwt, dlg, "")
		return
	}
	if !st.Selected.valid() || !st.Selected.HandedOver {
		return
	}
	if !validHandoverText(text, handoverReasonLimit) {
		b.handoverPrompt(ctx, chatID, msgID, loc, dlg, "bot.handover.reason_invalid", "")
		return
	}
	note := ""
	if err := b.arena.unmarkSessionHandover(ctx, jwt, dlg.handoverScope(), st.Selected, text); err != nil {
		if APIErrorCode(err) == "handover.reason_required" {
			b.handoverPrompt(ctx, chatID, msgID, loc, dlg, "bot.handover.reason_invalid", "")
			return
		}
		note = b.handoverError(loc, err, "bot.handover.save_failed")
	}
	b.showHandovers(ctx, chatID, msgID, id, jwt, dlg, note)
}

func validHandoverText(text string, limit int) bool {
	return text != "" && utf8.ValidString(text) && utf8.RuneCountInString(text) <= limit && !strings.ContainsRune(text, 0)
}

func (b *Bot) handoverError(loc string, err error, fallback string) string {
	key := fallback
	switch {
	case IsAPIError(err, http.StatusForbidden):
		key = "bot.ec.no_rights"
	case IsAPIError(err, http.StatusNotFound):
		key = "bot.ec.not_found"
	}
	return b.sesT(loc, key, nil)
}
