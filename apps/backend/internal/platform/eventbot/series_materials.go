package eventbot

// series_materials.go - the photos and videos of a TOUR (event_series,
// migration 0255) in the bot. The tour screen of an event that is in a tour
// (series.go) has the button "sr:m:<event>"; it opens the Materials screens
// (materials.go) in the tour scope: a menu of two parts, photos (owner type
// event_series, up to 30) and video links (up to 10), then the same list,
// entry card, move, delete and Add flows under the same "mt:" presses. The
// routes are .../series/{series_id}/photos|videos; the rules are arena-api's.
//
//	sr:m:<event>   open the menu of the event's current tour (41 bytes)
//	mt:...         the Materials presses, unchanged
//	sr:e:<event>   the menu's Back: the tour screen of the event

import (
	"context"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"
)

// tourMaterialsData is the press of the tour screen's button.
func tourMaterialsData(eventID uuid.UUID) string { return "sr:m:" + eventID.String() }

// withTourMaterialsRow adds the "Photos & videos of the tour" button above
// the tour screen's Back when the event is in a tour.
func (b *Bot) withTourMaterialsRow(loc string, rows [][]models.InlineKeyboardButton, eventID uuid.UUID, curID string) [][]models.InlineKeyboardButton {
	if curID == "" {
		return rows
	}
	btn := []models.InlineKeyboardButton{{Text: b.texts.T(loc, "bot.mt.tr_btn", nil), CallbackData: tourMaterialsData(eventID)}}
	if len(rows) == 0 {
		return [][]models.InlineKeyboardButton{btn}
	}
	out := make([][]models.InlineKeyboardButton, 0, len(rows)+1)
	out = append(out, rows[:len(rows)-1]...)
	out = append(out, btn, rows[len(rows)-1])
	return out
}

// showTourMaterials opens the photos and videos of the event's current tour.
// The tour is read from the event afresh, so a press on a stale screen never
// opens the tour the event has left.
func (b *Bot) showTourMaterials(ctx context.Context, chatID int64, msgID *int, id *Identity, jwt string, eventID uuid.UUID) {
	loc := id.Locale()
	event, err := b.cardEvent(ctx, jwt, id.Current.OrgID, eventID)
	if err != nil {
		b.ecError(ctx, chatID, msgID, id, err, "events")
		return
	}
	curID, curName := eventSeries(event)
	seriesID, perr := uuid.Parse(curID)
	if curID == "" || perr != nil {
		b.reply(ctx, chatID, msgID, b.texts.T(loc, "bot.mt.tr_no_tour", nil), b.backKeyboard(loc, "ec:o:"+eventID.String()))
		return
	}
	st := materialsDialog{
		OrgID: id.Current.OrgID, EventID: eventID, EventName: event.Name,
		Scope: mtScopeTour, SeriesID: seriesID, SeriesName: curName,
	}
	if msgID != nil {
		st.MsgID = *msgID
	}
	b.materialsMenu(ctx, chatID, msgID, id, jwt, st, "")
}

// tourMaterialsKeys lists every bot.mt.tr_* key; the locale test checks them
// in every catalog together with MessageKeys.
var tourMaterialsKeys = []string{
	"bot.mt.tr_btn", "bot.mt.tr_menu", "bot.mt.tr_menu_btn", "bot.mt.tr_back_btn",
	"bot.mt.tr_gone_dialog", "bot.mt.tr_hint_g", "bot.mt.tr_hint_v",
	"bot.mt.tr_del_ask_g", "bot.mt.tr_del_ask_v", "bot.mt.tr_err_gone", "bot.mt.tr_no_tour",
}

func init() {
	MessageKeys = append(MessageKeys, tourMaterialsKeys...)
}
