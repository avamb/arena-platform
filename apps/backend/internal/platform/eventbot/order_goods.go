package eventbot

// order_goods.go — the goods bought with the tickets on the order card and in
// the orders list (spec 71). The order's own amount is then named "Tickets";
// the goods carry their total, their refunds and the collection note, and the
// card ends with the total payment.

import (
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// maxGoodsLines caps the goods lines of one card, maxPickupRunes the
// organizer's collection note, so the message stays under Telegram's limit.
const (
	maxGoodsLines  = 12
	maxPickupRunes = 300
)

// orderGoodsOf is the goods of an order; nil when nothing was bought with it.
func orderGoodsOf(g *[]openapi.OrderGoods) []openapi.OrderGoods {
	if g == nil {
		return nil
	}
	return *g
}

// goodsSum is the amount of all goods of an order, minor units.
func goodsSum(goods []openapi.OrderGoods) int64 {
	var sum int64
	for _, g := range goods {
		sum += g.Total
	}
	return sum
}

// orderGoodsBlock is the goods part of the card; empty without goods.
func (b *Bot) orderGoodsBlock(loc string, d openapi.OrderDetail) string {
	goods := orderGoodsOf(d.Goods)
	if len(goods) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(b.texts.T(loc, "bot.ord.goods_head", nil))
	shown, hidden := 0, 0
	for _, g := range goods {
		status := ""
		// "paid" and "shipped" (handed over) need no word here.
		if g.Status != "paid" && g.Status != "shipped" {
			status = " · " + b.texts.T(loc, "bot.sh.st_"+g.Status, nil)
		}
		sb.WriteString("\n" + b.texts.T(loc, "bot.ord.goods_order", map[string]any{"Num": g.Number, "Status": status}))
		for _, it := range g.Items {
			if shown >= maxGoodsLines {
				hidden++
				continue
			}
			shown++
			title := it.ProductTitle
			if it.VariantTitle != "" {
				title += " · " + it.VariantTitle
			}
			sb.WriteString("\n" + b.texts.T(loc, "bot.ord.goods_line", map[string]any{
				"Title": Esc(title), "Qty": it.Qty, "Amount": FormatMoney(it.Total, g.Currency, loc),
			}))
		}
		if note := strings.TrimSpace(g.PickupText); note != "" {
			sb.WriteString("\n" + b.texts.T(loc, "bot.ord.goods_pickup", map[string]any{"Text": Esc(cutRunes(note, maxPickupRunes))}))
		}
		if g.RefundedMinor > 0 {
			sb.WriteString("\n" + b.texts.T(loc, "bot.ord.goods_refunded", map[string]any{"Amount": FormatMoney(g.RefundedMinor, g.Currency, loc)}))
		}
	}
	if hidden > 0 {
		sb.WriteString("\n" + b.texts.T(loc, "bot.ord.tickets_more", map[string]any{"N": hidden}))
	}
	sum := goodsSum(goods)
	sb.WriteString(b.texts.T(loc, "bot.ord.goods_totals", map[string]any{
		"Tickets": FormatMoney(int64(d.Total), d.Currency, loc),
		"Goods":   FormatMoney(sum, d.Currency, loc),
		"Total":   FormatMoney(int64(d.Total)+sum, d.Currency, loc),
	}))
	return sb.String()
}
