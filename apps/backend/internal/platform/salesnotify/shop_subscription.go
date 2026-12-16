package salesnotify

// shop_subscription.go — the sales-chat notice of a shop subscription paused
// because a month was not paid (spec 73 §6.1 step 5). It goes where the other
// shop notices for the organizer's attention go (RouteShop with
// TriggerShopOrderReview: the shop sales chats, by their on_order_paid
// switch, while the shop is on), speaks the organization's language
// (shop_text.go) and, like every sales-chat message, carries no buyer data.

import (
	"context"
	"fmt"
	"strings"
)

// FormatShopSubscriptionUnpaid renders the unpaid-pause notice in locale.
func FormatShopSubscriptionUnpaid(locale, orgName string, number int64) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n", say(locale, "salesnotify.shop.subscription_unpaid", map[string]any{"Org": esc(orgName), "Number": number}))
	b.WriteString(say(locale, "salesnotify.shop.subscription_unpaid_hint", nil))
	return b.String()
}

// AnnounceShopNotice posts text to the shop sales chats that hear a shop
// notice for orgID (the routing of the order-review notice). It answers how
// many chats were chosen and how many took the text; no chats when the
// organization's shop is off or the dispatcher has no bot.
func (d *Dispatcher) AnnounceShopNotice(ctx context.Context, orgID, text string) (chats, delivered int, err error) {
	if d == nil || d.sender == nil || orgID == "" {
		return 0, 0, nil
	}
	if ok, err := d.shopAllowed(ctx, orgID); err != nil {
		return 0, 0, err
	} else if !ok {
		return 0, 0, nil
	}
	subs, err := d.store.Subscriptions(ctx)
	if err != nil {
		return 0, 0, err
	}
	sale, _ := RouteShop(subs, orgID, TriggerShopOrderReview, false)
	for _, sub := range sale {
		chats++
		if d.deliver(ctx, sub, d.withFooter(text)) == nil {
			delivered++
		}
	}
	return chats, delivered, nil
}
