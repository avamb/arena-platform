package opsalert

// shop_subscription.go — the operator alert of a shop subscription's money
// path (spec 08_architecture/73_shop_subscription_execution_ru.md §5.3 Г,
// §5.5, stage S5): a payment arena cannot count by itself, a card charge
// without an outcome, a month blocked by the merchant's account. The text
// names the organization, the subscription number, the month and the
// attempt; never the buyer (no name, e-mail or phone) and never a card.

import (
	"fmt"
	"strings"
)

// Shop subscription alert kinds.
const (
	ShopSubLatePayment           = "late_payment"
	ShopSubRefundedBeforeConfirm = "refunded_before_confirm"
	ShopSubChargeUnknown         = "charge_unknown"
	ShopSubMerchantConfig        = "merchant_config"
	ShopSubLinkNotClosed         = "link_not_closed"
	ShopSubLinkPageMissing       = "link_page_missing"
	ShopSubTokenDeletedInUse     = "token_deleted_in_use"
)

// ShopSubscriptionAlert is one shop subscription condition for the operator.
type ShopSubscriptionAlert struct {
	Kind  string
	OrgID string
	// SubscriptionID names the subscription when its number is not at hand.
	SubscriptionID     string
	SubscriptionNumber int64
	CycleNo            int64
	// Ref is the attempt (or, for merchant_config, the month) it is about.
	Ref string
}

// shopSubAlertTexts is what each kind asks the operator to do.
var shopSubAlertTexts = map[string]string{
	ShopSubLatePayment: "Money arrived for a payment attempt that can no longer pay its month. " +
		"Nothing was shipped. Decide under \"Needs attention\": refund it or count it for the month.",
	ShopSubRefundedBeforeConfirm: "AllPay reports a charge paid and already refunded before arena confirmed it. " +
		"Nothing was shipped and no refund was made. Check the amount and press \"Refund noted\".",
	ShopSubChargeUnknown: "A card charge has had no outcome for more than 30 minutes. " +
		"The month stays closed for new payments until AllPay answers or an operator decides.",
	ShopSubMerchantConfig: "A month cannot be charged because of the shop's payment account " +
		"(AllPay refused for a merchant reason, or no card configuration). No link was sent to the buyer. " +
		"Fix the configuration, then unblock the month.",
	ShopSubLinkNotClosed: "A payment link should be closed but AllPay has not confirmed it for over an hour " +
		"(the buyer may be paying, the order is unknown, or the shop has no card configuration). " +
		"The month stays closed for new payments until it is confirmed; check the order in AllPay.",
	ShopSubTokenDeletedInUse: "A saved card's token was deleted at AllPay while a live subscription still held it " +
		"(a resume or a new card with the same token during the deletion). The card is now invalid; " +
		"its next month is paid by link.",
	ShopSubLinkPageMissing: "A payment page of a subscription month could not be created for 30 minutes. " +
		"It is retried with a growing pause; check the shop's AllPay configuration.",
}

// Text is the Telegram message (HTML parse mode, every value escaped).
func (a ShopSubscriptionAlert) Text() string {
	body, ok := shopSubAlertTexts[a.Kind]
	if !ok {
		body = "A shop subscription needs an operator."
	}
	var b strings.Builder
	b.WriteString("<b>Shop subscription: ")
	b.WriteString(EscapeHTML(strings.ReplaceAll(a.Kind, "_", " ")))
	b.WriteString("</b>\n")
	b.WriteString(EscapeHTML(body))
	b.WriteString("\n")
	if a.SubscriptionID != "" {
		b.WriteString(EscapeHTML(fmt.Sprintf("Subscription %s, ref %s", a.SubscriptionID, a.Ref)))
	} else {
		b.WriteString(EscapeHTML(fmt.Sprintf("Organization %s, subscription #%d, month #%d, ref %s",
			a.OrgID, a.SubscriptionNumber, a.CycleNo, a.Ref)))
	}
	return Truncate(ScrubEmails(b.String()), TelegramMaxMessageLength)
}
