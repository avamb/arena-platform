package eventbot

// event_offers.go — "Shop at the event" on the sales group of the event card
// (spec 71 section 5): the shop products the event offers next to its tickets.
// The organizer sees the list, adds a product of the shop, removes one, and
// sets how many units one order may hold and how long before the start the
// product stops selling.
//
// The screen keeps no state. Every change reads the list (its version), builds
// the whole new list and sends it with If-Match; a list changed elsewhere in
// the meantime answers 409 and the screen is drawn again from the server.
//
// Presses are "eo:<kind>:<event>[:<arg>]" (a product is its first eight
// characters, found again in the list read at the press):
//
//	eo:o:<event>                 the list
//	eo:a:<event>:<page>          the shop's products to add, one page
//	eo:p:<event>:<product>       add this product
//	eo:r:<event>:<product>       remove this product
//	eo:l:<event>:<product>       the choice of the limit per order
//	eo:L:<event>:<product>:<n>   set the limit
//	eo:c:<event>:<product>       the choice of the cutoff
//	eo:C:<event>:<product>:<m>   set the cutoff, minutes before the start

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

const (
	eoPrefix = "eo"

	// eoShortLen is how many characters of a product id travel in a press.
	eoShortLen = 8
	// eoPageSize is how many products one page of the picker holds.
	eoPageSize = 8
	// eoTitleRunes bounds a product title on a button.
	eoTitleRunes = 40
)

// eoLimits are the choices of the limit per order.
var eoLimits = []int{1, 2, 3, 4, 6, 10, 12, 24}

// eoCutoffs are the choices of the cutoff, in minutes before the start.
var eoCutoffs = []int{120, 360, 720, 1440, 2880, 4320, 10080}

var eoKeys = []string{
	"bot.eo.btn", "bot.eo.title", "bot.eo.about", "bot.eo.empty", "bot.eo.offer",
	"bot.eo.price_from", "bot.eo.limit_line", "bot.eo.cutoff_line", "bot.eo.offer_label",
	"bot.eo.dur_min", "bot.eo.dur_h", "bot.eo.dur_d",
	"bot.eo.r_module_closed", "bot.eo.r_shop_disabled", "bot.eo.r_currency_mismatch", "bot.eo.r_product_archived",
	"bot.eo.r_product_not_physical", "bot.eo.r_out_of_stock", "bot.eo.r_other",
	"bot.eo.add_btn", "bot.eo.limit_btn", "bot.eo.cutoff_btn", "bot.eo.remove_btn",
	"bot.eo.add_title", "bot.eo.add_none", "bot.eo.next_btn", "bot.eo.prev_btn",
	"bot.eo.limit_ask", "bot.eo.cutoff_ask", "bot.eo.to_list_btn",
	"bot.eo.added", "bot.eo.removed", "bot.eo.limit_set", "bot.eo.cutoff_set",
	"bot.eo.changed", "bot.eo.not_allowed", "bot.eo.currency_mismatch", "bot.eo.too_many", "bot.eo.gone",
	"bot.eo.no_module", "bot.eo.save_failed",
}

func init() { MessageKeys = append(MessageKeys, eoKeys...) }

func eoData(kind string, eventID uuid.UUID, rest ...string) string {
	return strings.Join(append([]string{eoPrefix, kind, eventID.String()}, rest...), ":")
}

// eoShort is the part of a product id a press carries.
func eoShort(id uuid.UUID) string { return id.String()[:eoShortLen] }

// canEventOffers reports whether the person may use the screen: the shop
// module is connected and the role edits events and reads the shop. The API
// decides every call as well.
func canEventOffers(id *Identity) bool {
	return shopMode(id) == shopModeFull && canViewSales(id) && canEditEvent(id)
}

// eoFormatMinutes writes minutes as days, hours or minutes, whichever is whole.
func (b *Bot) eoFormatMinutes(loc string, minutes int) string {
	switch {
	case minutes > 0 && minutes%1440 == 0:
		return b.texts.T(loc, "bot.eo.dur_d", map[string]any{"N": minutes / 1440})
	case minutes > 0 && minutes%60 == 0:
		return b.texts.T(loc, "bot.eo.dur_h", map[string]any{"N": minutes / 60})
	}
	return b.texts.T(loc, "bot.eo.dur_min", map[string]any{"N": minutes})
}

// eoPrice is the price line of an offer: one price, or the lowest one with "from".
func (b *Bot) eoPrice(loc, currency string, vs []openapi.EventShopOfferVariant) string {
	if len(vs) == 0 {
		return ""
	}
	lo, hi := vs[0].PriceMinor, vs[0].PriceMinor
	for _, v := range vs {
		if v.PriceMinor < lo {
			lo = v.PriceMinor
		}
		if v.PriceMinor > hi {
			hi = v.PriceMinor
		}
	}
	price := FormatMoney(lo, currency, loc)
	if lo != hi {
		return b.texts.T(loc, "bot.eo.price_from", map[string]any{"Price": price})
	}
	return price
}

func eoReasonKey(reason openapi.EventShopOfferUnsellableReason) string {
	switch reason {
	case openapi.ModuleClosed:
		return "bot.eo.r_module_closed"
	case openapi.ShopDisabled:
		return "bot.eo.r_shop_disabled"
	case openapi.CurrencyMismatch:
		return "bot.eo.r_currency_mismatch"
	case openapi.ProductArchived:
		return "bot.eo.r_product_archived"
	case openapi.ProductNotPhysical:
		return "bot.eo.r_product_not_physical"
	case openapi.OutOfStock:
		return "bot.eo.r_out_of_stock"
	}
	return "bot.eo.r_other"
}

// eoOfferText is the card of one offer in the list.
func (b *Bot) eoOfferText(loc string, n int, currency string, o openapi.EventShopOffer) string {
	var sb strings.Builder
	sb.WriteString(b.texts.T(loc, "bot.eo.offer", map[string]any{
		"N": n, "Title": Esc(o.Product.Title), "Price": Esc(b.eoPrice(loc, currency, o.Variants)),
	}))
	sb.WriteString("\n" + b.texts.T(loc, "bot.eo.limit_line", map[string]any{"Limit": o.MaxPerOrder}))
	sb.WriteString("\n" + b.texts.T(loc, "bot.eo.cutoff_line", map[string]any{"Value": b.eoFormatMinutes(loc, int(o.CutoffMinutes))}))
	if !o.Sellable && o.UnsellableReason != nil {
		sb.WriteString("\n" + b.texts.T(loc, eoReasonKey(*o.UnsellableReason), nil))
	}
	return sb.String()
}

// eoItems is the list of controls of the screen: the keyboard and the help are
// both made from it.
func (b *Bot) eoItems(loc string, eventID uuid.UUID, offers []openapi.EventShopOffer) screenItems {
	var items screenItems
	items.add("eo.add", b.mnBtn(loc, "bot.eo.add_btn", eoData("a", eventID, "1")))
	var rows [][]button
	for i, o := range offers {
		n := map[string]any{"N": i + 1}
		short := eoShort(o.ProductId)
		rows = append(rows, []button{
			{Text: b.texts.T(loc, "bot.eo.limit_btn", n), CallbackData: eoData("l", eventID, short)},
			{Text: b.texts.T(loc, "bot.eo.cutoff_btn", n), CallbackData: eoData("c", eventID, short)},
			{Text: b.texts.T(loc, "bot.eo.remove_btn", n), CallbackData: eoData("r", eventID, short)},
		})
	}
	if len(rows) > 0 {
		items = append(items, screenItem{ID: "eo.offer", Rows: rows, Label: b.texts.T(loc, "bot.eo.offer_label", nil)})
	}
	return items
}

func eoBack(eventID uuid.UUID) string { return "ec:g:" + eventID.String() + ":" + cardGroupSales }

// eoListScreen draws the list. prefix is a line about the action that led here.
func (b *Bot) eoListScreen(ctx context.Context, chatID int64, editMsgID *int, id *Identity, eventID uuid.UUID, v openapi.EventShopOffers, prefix string) {
	loc := id.Locale()
	text := prefix + b.texts.T(loc, "bot.eo.title", nil) + "\n\n" + b.texts.T(loc, "bot.eo.about", nil)
	if len(v.Offers) == 0 {
		text += "\n\n" + b.texts.T(loc, "bot.eo.empty", nil)
	}
	for i, o := range v.Offers {
		text += "\n\n" + b.eoOfferText(loc, i+1, v.Currency, o)
	}
	rows := b.eoItems(loc, eventID, v.Offers).rows()
	rows = append(rows, b.helpRow(loc, hpOffers, eventID.String()))
	rows = append(rows, []button{
		{Text: "« " + b.texts.T(loc, "bot.btn_back", nil), CallbackData: eoBack(eventID)},
		{Text: b.texts.T(loc, "bot.btn_home", nil), CallbackData: "home"},
	})
	b.reply(ctx, chatID, editMsgID, clipMessage(text, maxMessageRunes), &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}

// ─── presses ──────────────────────────────────────────────────────────────────

// eoCallback handles every "eo:<data>" press.
func (b *Bot) eoCallback(ctx context.Context, chatID int64, msgID int, from *models.User, data string) {
	id, jwt, ok := b.ecIdentity(ctx, chatID, &msgID, from)
	if !ok {
		return
	}
	b.eoPress(ctx, chatID, msgID, id, jwt, strings.Split(data, ":"))
}

// eoPress is eoCallback for a known person.
func (b *Bot) eoPress(ctx context.Context, chatID int64, msgID int, id *Identity, jwt string, parts []string) {
	loc := id.Locale()
	if len(parts) < 2 {
		return
	}
	eventID, err := uuid.Parse(parts[1])
	if err != nil {
		return
	}
	if !canViewSales(id) || !canEditEvent(id) {
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.ec.no_rights", nil), b.backKeyboard(loc, "home"))
		return
	}
	if shopMode(id) != shopModeFull {
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.eo.no_module", nil), b.backKeyboard(loc, eoBack(eventID)))
		return
	}
	arg := ""
	if len(parts) > 2 {
		arg = parts[2]
	}
	num := -1
	if len(parts) > 3 {
		if n, err := strconv.Atoi(parts[3]); err == nil {
			num = n
		}
	}
	switch parts[0] {
	case "o":
		b.eoShow(ctx, chatID, &msgID, id, jwt, eventID, "")
	case "a":
		page := 1
		if n, err := strconv.Atoi(arg); err == nil && n > 0 {
			page = n
		}
		b.eoPicker(ctx, chatID, &msgID, id, jwt, eventID, page)
	case "p":
		b.eoAdd(ctx, chatID, &msgID, id, jwt, eventID, arg)
	case "r":
		b.eoRemove(ctx, chatID, &msgID, id, jwt, eventID, arg)
	case "l":
		b.eoChoice(ctx, chatID, &msgID, id, jwt, eventID, arg, false)
	case "c":
		b.eoChoice(ctx, chatID, &msgID, id, jwt, eventID, arg, true)
	case "L":
		if eoIntIn(eoLimits, num) {
			b.eoSet(ctx, chatID, &msgID, id, jwt, eventID, arg, num, false)
		}
	case "C":
		if eoIntIn(eoCutoffs, num) {
			b.eoSet(ctx, chatID, &msgID, id, jwt, eventID, arg, num, true)
		}
	}
}

func eoIntIn(list []int, n int) bool {
	for _, x := range list {
		if x == n {
			return true
		}
	}
	return false
}

// eoError answers a failed call. A shop module that went away since the
// person's rights were read is said as it is.
func (b *Bot) eoError(ctx context.Context, chatID int64, editMsgID *int, id *Identity, err error, eventID uuid.UUID) {
	loc := id.Locale()
	if APIErrorCode(err) == "shop.module_not_enabled" {
		b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.eo.no_module", nil), b.backKeyboard(loc, eoBack(eventID)))
		return
	}
	b.ecError(ctx, chatID, editMsgID, id, err, eoBack(eventID))
}

// eoShow reads the list and draws it.
func (b *Bot) eoShow(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, eventID uuid.UUID, prefix string) {
	v, err := b.arena.EventShopOffers(ctx, jwt, id.Current.OrgID, eventID)
	if err != nil {
		b.eoError(ctx, chatID, editMsgID, id, err, eventID)
		return
	}
	b.eoListScreen(ctx, chatID, editMsgID, id, eventID, v, prefix)
}

// eoFind is the offer whose product id starts with short; ok is false when
// none does, or when two do.
func eoFind(offers []openapi.EventShopOffer, short string) (int, bool) {
	at := -1
	for i, o := range offers {
		if eoShort(o.ProductId) == short {
			if at >= 0 {
				return -1, false
			}
			at = i
		}
	}
	return at, at >= 0
}

// eoInputs turns the list into the request that keeps it as it is.
func eoInputs(offers []openapi.EventShopOffer) []openapi.EventShopOfferInput {
	out := make([]openapi.EventShopOfferInput, 0, len(offers)+1)
	for _, o := range offers {
		max, cut := int(o.MaxPerOrder), int(o.CutoffMinutes)
		out = append(out, openapi.EventShopOfferInput{ProductId: o.ProductId, MaxPerOrder: &max, CutoffMinutes: &cut})
	}
	return out
}

// eoChange is every change of the list: read it, let mutate build the whole new
// list from it, send that with the version that was read. mutate returns the
// new list and the key of the line that says what was done, or ok = false when
// what the press named is no longer there.
func (b *Bot) eoChange(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, eventID uuid.UUID,
	mutate func(cur openapi.EventShopOffers) (next []openapi.EventShopOfferInput, doneKey string, ok bool)) {
	loc := id.Locale()
	orgID := id.Current.OrgID
	cur, err := b.arena.EventShopOffers(ctx, jwt, orgID, eventID)
	if err != nil {
		b.eoError(ctx, chatID, editMsgID, id, err, eventID)
		return
	}
	next, doneKey, ok := mutate(cur)
	if !ok {
		b.eoListScreen(ctx, chatID, editMsgID, id, eventID, cur, b.texts.T(loc, "bot.eo.gone", nil)+"\n\n")
		return
	}
	out, err := b.arena.ReplaceEventShopOffers(ctx, jwt, orgID, eventID, cur.Version, next)
	if err != nil {
		var api *APIError
		if !errors.As(err, &api) {
			b.logger.Error("eventbot: event offers save failed", slog.String("error", routeOnly(err)))
			b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.eo.save_failed", nil), &models.InlineKeyboardMarkup{InlineKeyboard: [][]button{
				{{Text: b.texts.T(loc, "bot.eo.to_list_btn", nil), CallbackData: eoData("o", eventID)}},
			}})
			return
		}
		switch {
		case api.Status == http.StatusConflict:
			b.eoShow(ctx, chatID, editMsgID, id, jwt, eventID, b.texts.T(loc, "bot.eo.changed", nil)+"\n\n")
		case api.Status == http.StatusUnprocessableEntity:
			b.eoListScreen(ctx, chatID, editMsgID, id, eventID, cur, b.texts.T(loc, eoRefusalKey(api.Code), nil)+"\n\n")
		default:
			b.eoError(ctx, chatID, editMsgID, id, err, eventID)
		}
		return
	}
	b.eoListScreen(ctx, chatID, editMsgID, id, eventID, out, b.texts.T(loc, doneKey, nil)+"\n\n")
}

// eoRefusalKey is the plain sentence of a refused list.
func eoRefusalKey(code string) string {
	switch code {
	case "event_shop.product_not_allowed":
		return "bot.eo.not_allowed"
	case "event_shop.currency_mismatch":
		return "bot.eo.currency_mismatch"
	case "event_shop.too_many_offers":
		return "bot.eo.too_many"
	}
	return "bot.eo.save_failed"
}

// eoPicker shows the shop's active physical products that are not offered yet.
func (b *Bot) eoPicker(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, eventID uuid.UUID, page int) {
	loc := id.Locale()
	orgID := id.Current.OrgID
	cur, err := b.arena.EventShopOffers(ctx, jwt, orgID, eventID)
	if err != nil {
		b.eoError(ctx, chatID, editMsgID, id, err, eventID)
		return
	}
	list, err := b.arena.ActiveShopProducts(ctx, jwt, orgID)
	if err != nil {
		b.eoError(ctx, chatID, editMsgID, id, err, eventID)
		return
	}
	offered := map[uuid.UUID]bool{}
	for _, o := range cur.Offers {
		offered[o.ProductId] = true
	}
	var free []openapi.ShopProduct
	for _, p := range list.Products {
		if p.Kind == "physical" && p.Status == "active" && !offered[p.Id] {
			free = append(free, p)
		}
	}
	back := []button{{Text: "« " + b.texts.T(loc, "bot.eo.to_list_btn", nil), CallbackData: eoData("o", eventID)}}
	if len(free) == 0 {
		b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.eo.add_none", nil), &models.InlineKeyboardMarkup{InlineKeyboard: [][]button{back}})
		return
	}
	pages := (len(free) + eoPageSize - 1) / eoPageSize
	if page > pages {
		page = pages
	}
	var rows [][]button
	for _, p := range free[(page-1)*eoPageSize : min(page*eoPageSize, len(free))] {
		rows = append(rows, []button{{Text: truncate(p.Title, eoTitleRunes), CallbackData: eoData("p", eventID, eoShort(p.Id))}})
	}
	var nav []button
	if page > 1 {
		nav = append(nav, button{Text: "‹ " + b.texts.T(loc, "bot.eo.prev_btn", nil), CallbackData: eoData("a", eventID, strconv.Itoa(page-1))})
	}
	if page < pages {
		nav = append(nav, button{Text: b.texts.T(loc, "bot.eo.next_btn", nil) + " ›", CallbackData: eoData("a", eventID, strconv.Itoa(page+1))})
	}
	if len(nav) > 0 {
		rows = append(rows, nav)
	}
	rows = append(rows, back)
	b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.eo.add_title", map[string]any{"Page": page, "Pages": pages}), &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}

// eoAdd puts one product of the shop at the end of the list.
func (b *Bot) eoAdd(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, eventID uuid.UUID, short string) {
	list, err := b.arena.ActiveShopProducts(ctx, jwt, id.Current.OrgID)
	if err != nil {
		b.eoError(ctx, chatID, editMsgID, id, err, eventID)
		return
	}
	var picked *openapi.ShopProduct
	for i := range list.Products {
		p := &list.Products[i]
		if p.Kind == "physical" && p.Status == "active" && eoShort(p.Id) == short {
			if picked != nil { // two products share the start of their ids: no guess
				picked = nil
				break
			}
			picked = p
		}
	}
	b.eoChange(ctx, chatID, editMsgID, id, jwt, eventID, func(cur openapi.EventShopOffers) ([]openapi.EventShopOfferInput, string, bool) {
		if picked == nil {
			return nil, "", false
		}
		for _, o := range cur.Offers {
			if o.ProductId == picked.Id {
				return nil, "", false
			}
		}
		return append(eoInputs(cur.Offers), openapi.EventShopOfferInput{ProductId: picked.Id}), "bot.eo.added", true
	})
}

// eoRemove takes one product out of the list.
func (b *Bot) eoRemove(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, eventID uuid.UUID, short string) {
	b.eoChange(ctx, chatID, editMsgID, id, jwt, eventID, func(cur openapi.EventShopOffers) ([]openapi.EventShopOfferInput, string, bool) {
		at, ok := eoFind(cur.Offers, short)
		if !ok {
			return nil, "", false
		}
		in := eoInputs(cur.Offers)
		return append(in[:at], in[at+1:]...), "bot.eo.removed", true
	})
}

// eoSet changes the limit per order or the cutoff of one product.
func (b *Bot) eoSet(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, eventID uuid.UUID, short string, n int, cutoff bool) {
	b.eoChange(ctx, chatID, editMsgID, id, jwt, eventID, func(cur openapi.EventShopOffers) ([]openapi.EventShopOfferInput, string, bool) {
		at, ok := eoFind(cur.Offers, short)
		if !ok {
			return nil, "", false
		}
		in := eoInputs(cur.Offers)
		if cutoff {
			in[at].CutoffMinutes = &n
			return in, "bot.eo.cutoff_set", true
		}
		in[at].MaxPerOrder = &n
		return in, "bot.eo.limit_set", true
	})
}

// eoChoice asks for the limit (cutoff = false) or the cutoff of one product.
func (b *Bot) eoChoice(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, eventID uuid.UUID, short string, cutoff bool) {
	loc := id.Locale()
	cur, err := b.arena.EventShopOffers(ctx, jwt, id.Current.OrgID, eventID)
	if err != nil {
		b.eoError(ctx, chatID, editMsgID, id, err, eventID)
		return
	}
	at, ok := eoFind(cur.Offers, short)
	if !ok {
		b.eoListScreen(ctx, chatID, editMsgID, id, eventID, cur, b.texts.T(loc, "bot.eo.gone", nil)+"\n\n")
		return
	}
	o := cur.Offers[at]
	var (
		kind, key string
		values    []int
		current   int
		perRow    int
		label     func(int) string
	)
	if cutoff {
		kind, key, values, current, perRow = "C", "bot.eo.cutoff_ask", eoCutoffs, int(o.CutoffMinutes), 3
		label = func(n int) string { return b.eoFormatMinutes(loc, n) }
	} else {
		kind, key, values, current, perRow = "L", "bot.eo.limit_ask", eoLimits, int(o.MaxPerOrder), 4
		label = strconv.Itoa
	}
	var rows [][]button
	var row []button
	for _, n := range values {
		text := label(n)
		if n == current {
			text = "✓ " + text
		}
		row = append(row, button{Text: text, CallbackData: eoData(kind, eventID, short, strconv.Itoa(n))})
		if len(row) == perRow {
			rows, row = append(rows, row), nil
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	rows = append(rows, []button{{Text: "« " + b.texts.T(loc, "bot.eo.to_list_btn", nil), CallbackData: eoData("o", eventID)}})
	b.reply(ctx, chatID, editMsgID, b.texts.T(loc, key, map[string]any{"Title": Esc(o.Product.Title)}), &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}
