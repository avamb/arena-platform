package shopsub

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func TestLinkSigner_RoundTripAndForgery(t *testing.T) {
	s := NewLinkSigner("a-test-key-that-is-long-enough-for-hmac-0001")
	id := uuid.New()
	v := s.Value(id, 3)
	if !strings.HasPrefix(v, "s="+id.String()+"&e=3&m=") {
		t.Fatalf("value = %q", v)
	}
	got, err := s.Parse("#" + v)
	if err != nil || got.SubscriptionID != id || got.Epoch != 3 {
		t.Fatalf("Parse = %+v, %v", got, err)
	}
	if u := s.URL("https://shop.example.test/", id, 3); u != "https://shop.example.test/subscription#"+v {
		t.Fatalf("URL = %q", u)
	}

	last := "0"
	if strings.HasSuffix(v, "0") {
		last = "1"
	}
	forged := []string{
		strings.Replace(v, "&e=3&", "&e=4&", 1),              // epoch changed
		strings.Replace(v, id.String(), uuid.NewString(), 1), // another subscription
		v[:len(v)-1] + last,                                  // signature changed
		"s=" + id.String() + "&e=3",                          // no signature
		"",
		"garbage",
	}
	for _, f := range forged {
		if _, err := s.Parse(f); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("Parse(%q) = %v; want ErrUnauthorized", f, err)
		}
	}
	other := NewLinkSigner("another-key-that-is-long-enough-for-hmac-0002")
	if _, err := other.Parse(v); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("a link signed with another key parsed: %v", err)
	}
}

func TestLinkSigner_NoKeyRefuses(t *testing.T) {
	s := NewLinkSigner("  ")
	if s.Enabled() || s.Value(uuid.New(), 1) != "" {
		t.Fatal("a signer without a key must sign nothing")
	}
	if _, err := s.Parse("s=" + uuid.NewString() + "&e=1&m=00"); !errors.Is(err, ErrLinksUnavailable) {
		t.Fatalf("Parse without a key = %v; want ErrLinksUnavailable", err)
	}
}

func TestCodeHashAndDigits(t *testing.T) {
	id := uuid.New()
	if CodeHash(id, "123456") != CodeHash(id, " 123456 ") {
		t.Fatal("the hash must ignore surrounding spaces")
	}
	if CodeHash(id, "123456") == CodeHash(uuid.New(), "123456") {
		t.Fatal("the hash must bind the subscription")
	}
	six := regexp.MustCompile(`^[0-9]{6}$`)
	for i := 0; i < 50; i++ {
		c, err := sixDigits()
		if err != nil || !six.MatchString(c) {
			t.Fatalf("sixDigits = %q, %v", c, err)
		}
	}
}

func TestAccessLetterPayload_CarriesNoSecret(t *testing.T) {
	raw, err := json.Marshal(AccessLetterPayload{Kind: EmailKindCode, SubscriptionID: uuid.NewString(), CodeID: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"code"`) || strings.Contains(string(raw), "token") {
		t.Fatalf("the payload must name ids only: %s", raw)
	}
	if EmailKindCode != "sub_code" || EmailKindLogin != "sub_login" || JobEmail != "shop_subscription.email" {
		t.Fatal("letter kinds or job type changed; the letter job (S7b) reads them")
	}
}

func TestReceiptOf_OnlyHTTPS(t *testing.T) {
	paid := time.Now()
	for raw, want := range map[string]string{
		`{"receipt_status":"available","receipt_url":"https://r.example.test/1"}`: "https://r.example.test/1",
		`{"receipt_status":"available","receipt_url":"http://r.example.test/1"}`:  "",
		`{"receipt_status":"available","receipt_url":"javascript:alert(1)"}`:      "",
		`{"receipt_status":"available","receipt_url":"https:///nohost"}`:          "",
	} {
		if _, got := receiptOf(gen.ShopOrderRow{Metadata: json.RawMessage(raw), PaidAt: &paid}); got != want {
			t.Errorf("receiptOf(%s) url = %q; want %q", raw, got, want)
		}
	}
}
