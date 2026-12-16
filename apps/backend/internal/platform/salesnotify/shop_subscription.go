package salesnotify

// shop_subscription.go — the sales-chat message of a shop subscription paused
// because a month was not paid (spec 73 §6.1 step 5). Like the other shop
// announcements it speaks the organization's language (shop_text.go) and
// names the buyer so the organizer can reach them; never a card or a code.

import (
	"fmt"
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// FormatShopSubscriptionUnpaid renders the unpaid-pause message in locale.
func FormatShopSubscriptionUnpaid(locale, orgName string, number int64, buyerName, buyerEmail, buyerPhone string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n", say(locale, "salesnotify.shop.subscription_unpaid", map[string]any{"Org": esc(orgName), "Number": number}))
	writeShopBuyer(&b, gen.ShopOrderRow{BuyerName: buyerName, BuyerEmail: buyerEmail, BuyerPhone: buyerPhone})
	b.WriteString(say(locale, "salesnotify.shop.subscription_unpaid_hint", nil))
	return b.String()
}
