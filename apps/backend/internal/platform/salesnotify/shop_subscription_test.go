package salesnotify

import (
	"strings"
	"testing"
)

func TestFormatShopSubscriptionUnpaid_OrgLanguageAndEscaping(t *testing.T) {
	ru := FormatShopSubscriptionUnpaid("ru", "Vino & Co", 42, "A <b>", "a@example.test", "+972 5")
	for _, want := range []string{"Подписка №42", "Vino &amp; Co", "A &lt;b&gt;", "a@example.test", "+972 5", "Возобновить"} {
		if !strings.Contains(ru, want) {
			t.Errorf("missing %q in %q", want, ru)
		}
	}
	en := FormatShopSubscriptionUnpaid("", "Org", 7, "", "", "")
	if !strings.Contains(en, "Subscription #7") || strings.Contains(en, "salesnotify.") {
		t.Errorf("English fallback: %q", en)
	}
}
