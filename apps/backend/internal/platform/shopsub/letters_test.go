package shopsub

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func TestLetterKey_SeparatesKindPurposeAndEvent(t *testing.T) {
	a := LetterKey(LetterPayload{Kind: EmailKindPayLink, EventID: "c1"})
	b := LetterKey(LetterPayload{Kind: EmailKindPayLink, Purpose: PurposeReminder, EventID: "c1"})
	c := LetterKey(LetterPayload{Kind: EmailKindPaid, EventID: "c1"})
	if a == b || a == c || b == c {
		t.Fatalf("keys collide: %q %q %q", a, b, c)
	}
	if got := LetterKey(LetterPayload{Kind: EmailKindUpcoming, EventID: "cy"}); got != "sub_upcoming//cy" {
		t.Fatalf("the reminder key must match the sweep's SQL: %q", got)
	}
	if got := LetterKey(LetterPayload{Kind: EmailKindCode, CodeID: "x"}); got != "sub_code//code:x" {
		t.Fatalf("code key: %q", got)
	}
}

func TestLetterPayload_CarriesIdsOnly(t *testing.T) {
	raw, err := json.Marshal(LetterPayload{Kind: EmailKindPaid, SubscriptionID: "s", OrgID: "o", EventID: "e"})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"token", "code\"", "card", "email", "address"} {
		if strings.Contains(string(raw), bad) {
			t.Fatalf("payload names %q: %s", bad, raw)
		}
	}
}

func TestLoginLinkURL(t *testing.T) {
	if got := LoginLinkURL("https://shop.example/vino", "", "abc"); got != "https://shop.example/vino/subscription?login=abc" {
		t.Fatalf("default page: %q", got)
	}
	if got := LoginLinkURL("https://shop.example/vino", "https://vino.example/my?x=1#f", "abc"); got != "https://vino.example/my?login=abc&x=1" {
		t.Fatalf("requested page: %q", got)
	}
	if got := LoginLinkURL("", "", "abc"); got != "" {
		t.Fatalf("no storefront: %q", got)
	}
}

func TestLetterKeys_MatchTheSweepSQL(t *testing.T) {
	if got := LetterKey(LetterPayload{Kind: EmailKindCardExpiring, EventID: "card"}); got != "sub_card_expiring//card" ||
		!strings.Contains(listExpiringCards, "'sub_card_expiring/' || '/' || c.id::text") {
		t.Fatalf("card-expiry key %q does not match the selection", got)
	}
	if !strings.Contains(listUpcomingReminders, "'sub_upcoming/' || '/' || c.id::text") {
		t.Fatal("reminder key does not match the selection")
	}
	// A blocked letter is keyed on the cycle and the reason: the hourly
	// re-block of the same reason is the same letter, another reason is not.
	a := LetterKey(LetterPayload{Kind: EmailKindBlocked, EventID: "cy", Purpose: BlockOutOfStock})
	b := LetterKey(LetterPayload{Kind: EmailKindBlocked, EventID: "cy", Purpose: BlockCountryNotAllowed})
	if a == b {
		t.Fatal("two block reasons share a key")
	}
}

func TestBuyerBlockReason(t *testing.T) {
	for _, r := range []string{BlockOutOfStock, BlockCountryNotAllowed, BlockAgeReconfirm, BlockInvalidAddress} {
		if !BuyerBlockReason(r) {
			t.Errorf("%s should reach the buyer", r)
		}
	}
	for _, r := range []string{BlockMerchantConfig, BlockModuleClosed, BlockShopDisabled, BlockNoCard, BlockOverLimit, BlockCurrencyChanged} {
		if BuyerBlockReason(r) {
			t.Errorf("%s is not the buyer's to fix", r)
		}
	}
}

func TestLastRefusal(t *testing.T) {
	a := gen.ShopSubscriptionChargeRow{ID: uuid.New(), Kind: ChargeToken, State: ChargeDeclined}
	b := gen.ShopSubscriptionChargeRow{ID: uuid.New(), Kind: ChargeLink, State: ChargeLinkClosed}
	c := gen.ShopSubscriptionChargeRow{ID: uuid.New(), Kind: ChargeToken, State: ChargeCancelledUnsent}
	if id, ok := lastRefusal([]gen.ShopSubscriptionChargeRow{a, b, c}); !ok || id != a.ID {
		t.Fatalf("lastRefusal = %v %v", id, ok)
	}
	if _, ok := lastRefusal([]gen.ShopSubscriptionChargeRow{b, c}); ok {
		t.Fatal("no refusal among link and unsent attempts")
	}
}

// The MMYY cast runs only for a value of that shape (a WHERE filter alone does
// not order the evaluation), and a pending card stops the letter.
func TestCardExpirySQL_GuardsTheCastAndSkipsPendingCards(t *testing.T) {
	for _, want := range []string{"CASE WHEN c.card_exp ~ '^(0[1-9]|1[0-2])[0-9]{2}$'", "p.state = 'pending'"} {
		if !strings.Contains(listExpiringCards, want) {
			t.Errorf("listExpiringCards lacks %q", want)
		}
	}
}
