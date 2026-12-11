package eventbot

// wizard_goods.go — an add-on category whose tickets do not admit (migration
// 0238, ticket_tiers.admits = false): goods sold as a category, such as a
// bottle of wine, handed over by the ticket's barcode. The add-on screen
// (stTCatAddon) marks them next to the add-on mark; a category that stops
// being an add-on stops being goods too, as the server requires.
//
// Marking an existing category with sold tickets changes what those tickets
// do at the gate, and the tickets already sent to MACS stay there until the
// MACS operator strikes them, so the screen says both before the change is
// saved.

import (
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// loadAdmits reads back whether an existing category's tickets admit and how
// many of its tickets were sold.
func loadAdmits(c *DraftCategory, t openapi.TicketTierItem) {
	c.Goods = t.Admits != nil && !*t.Admits
	if t.Sold != nil {
		c.Sold = int(*t.Sold)
	}
}

// goodsWarnings is one line per existing category with sold tickets whose
// goods mark the draft changes, for the add-on screen.
func goodsWarnings(t func(string, map[string]any) string, tk *DraftTickets) string {
	var b strings.Builder
	for _, c := range tk.Categories {
		if c.TierID == "" || c.Sold <= 0 || !c.Goods {
			continue
		}
		b.WriteString(t("bot.wz.goods_warning", map[string]any{"Name": Esc(c.Name), "Count": c.Sold}))
	}
	return b.String()
}
