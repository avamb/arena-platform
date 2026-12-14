package eventbot

import (
	"net/http"
	"strings"
	"testing"
)

// A refund that keeps an order's goods on the shelf has its own sentence in
// every bot language, both for a delivery step or ship (shopActionError) and
// for resolve fulfil (shopMoneyErrorText), never "the order changed" or "we
// did not refund anything".
func TestShopRefundHold_RefusalsHaveTheirOwnTexts(t *testing.T) {
	t.Parallel()
	b := ecTestBot(t)
	cases := map[string]string{
		"shop.refund_in_progress":    "bot.sh.err_refund_in_progress",
		"shop.shipping_refunded":     "bot.sh.err_shipping_refunded",
		"shop.partial_refund_review": "bot.sh.err_partial_refund_review",
	}
	for code, want := range cases {
		ae := &APIError{Status: http.StatusConflict, Code: code}
		if key, _, known := shopActionErrorKey(ae); key != want || !known {
			t.Errorf("action refusal %s -> %q (known %v); want %q", code, key, known, want)
		}
		for _, loc := range SupportedLocales {
			text := b.texts.T(loc, want, nil)
			if text == "" || strings.HasPrefix(text, "bot.sh.") {
				t.Errorf("%s: %s has no text (%q)", loc, want, text)
			}
			if got := b.shopMoneyErrorText(loc, shopRefundDialog{Num: 1042}, ae); got != text {
				t.Errorf("%s: resolve refusal %s -> %q; want %q", loc, code, got, text)
			}
		}
	}
	if b.texts.T("en", "bot.sh.err_refund_in_progress", nil) == b.texts.T("en", "bot.sh.err_partial_refund_review", nil) {
		t.Error("the two refusals say the same thing")
	}
}
