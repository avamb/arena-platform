package shopsub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

func testCardKey(b byte) string {
	k := make([]byte, 32)
	for i := range k {
		k[i] = b + byte(i)
	}
	return base64.StdEncoding.EncodeToString(k)
}

func TestCardVault_SealOpenBindsTheSubscription(t *testing.T) {
	v, err := NewCardVault("v1:" + testCardKey(1))
	if err != nil || !v.Enabled() {
		t.Fatalf("vault: %v", err)
	}
	org, sub := uuid.New(), uuid.New()
	const tok = "tok_4111_secret_value"
	sealed, fp, err := v.seal(org, sub, payments.CardToken(tok))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, tok) || strings.Contains(fp, tok) || !strings.HasPrefix(sealed, "v1:") || !strings.HasPrefix(fp, "v1:") {
		t.Fatalf("sealed %q / fingerprint %q leak the token or lack the key id", sealed, fp)
	}
	got, err := v.Open(gen.ShopSubscriptionCardRow{OrgID: org, SubscriptionID: sub, TokenSealed: sealed})
	if err != nil || got.Reveal() != tok {
		t.Fatalf("open: %v", err)
	}
	// Copied to another subscription the value does not open.
	if _, err := v.Open(gen.ShopSubscriptionCardRow{OrgID: org, SubscriptionID: uuid.New(), TokenSealed: sealed}); err == nil {
		t.Fatal("a sealed token opened under another subscription")
	}
	if _, err := v.Open(gen.ShopSubscriptionCardRow{OrgID: uuid.New(), SubscriptionID: sub, TokenSealed: sealed}); err == nil {
		t.Fatal("a sealed token opened under another organization")
	}
}

func TestCardVault_FingerprintSurvivesRotation(t *testing.T) {
	old, err := NewCardVault("v1:" + testCardKey(1))
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := NewCardVault("v2:" + testCardKey(9) + ",v1:" + testCardKey(1))
	if err != nil {
		t.Fatal(err)
	}
	tok := payments.CardToken("same-token")
	_, oldFP, err := old.seal(uuid.New(), uuid.New(), tok)
	if err != nil {
		t.Fatal(err)
	}
	fps := rotated.Fingerprints(tok)
	if len(fps) != 2 || fps[1] != oldFP || !strings.HasPrefix(fps[0], "v2:") {
		t.Fatalf("fingerprints after rotation %v, old %s", fps, oldFP)
	}
	if other := rotated.Fingerprints("other-token"); other[1] == oldFP {
		t.Fatal("two tokens share a fingerprint")
	}
	// The rotated vault opens a value the old key sealed.
	org, sub := uuid.New(), uuid.New()
	sealed, _, err := old.seal(org, sub, tok)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := rotated.Open(gen.ShopSubscriptionCardRow{OrgID: org, SubscriptionID: sub, TokenSealed: sealed}); err != nil || got.Reveal() != "same-token" {
		t.Fatalf("rotated open: %v", err)
	}
}

func TestCardVault_KeySpec(t *testing.T) {
	v, err := NewCardVault("  ")
	if err != nil || v != nil || v.Enabled() {
		t.Fatalf("empty spec: %v %v", v, err)
	}
	if _, _, err := v.seal(uuid.New(), uuid.New(), "x"); err != ErrCardVaultDisabled {
		t.Fatalf("a disabled vault sealed: %v", err)
	}
	secret := testCardKey(3)
	for _, bad := range []string{"v1", "x1:" + secret, "v1:" + base64.StdEncoding.EncodeToString([]byte("short")),
		"v1:" + secret + ",v1:" + secret, "v1:not base64!"} {
		_, err := NewCardVault(bad)
		if err == nil {
			t.Errorf("%q accepted", bad)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error carries the key: %v", err)
		}
	}
}

func TestCardModeFits(t *testing.T) {
	for _, c := range []struct {
		card payments.SavedCard
		live bool
		want bool
	}{
		{payments.SavedCard{TestMode: false, TestModeKnown: true}, true, true},
		{payments.SavedCard{TestMode: true, TestModeKnown: true}, true, false},
		{payments.SavedCard{TestModeKnown: false}, true, false},
		{payments.SavedCard{TestMode: true, TestModeKnown: true}, false, true},
		{payments.SavedCard{TestMode: false, TestModeKnown: true}, false, false},
		{payments.SavedCard{TestModeKnown: false}, false, false},
	} {
		if got := CardModeFits(c.card, c.live); got != c.want {
			t.Errorf("card %+v live=%v: %v, want %v", c.card, c.live, got, c.want)
		}
	}
}

func TestAttachCapturedCard_UnknownReferenceIsNotOurs(t *testing.T) {
	// An order id that cannot be a card request is refused before any read.
	for _, in := range []CapturedCard{
		{OrgID: uuid.New(), ConfigID: uuid.New(), RequestRef: "not-a-uuid"},
		{OrgID: uuid.Nil, ConfigID: uuid.New(), RequestRef: uuid.NewString()},
		{OrgID: uuid.New(), ConfigID: uuid.Nil, RequestRef: uuid.NewString()},
	} {
		got, err := AttachCapturedCardTx(context.Background(), nil, nil, in)
		if err != nil || got != CaptureNotOurs {
			t.Errorf("%+v: %q %v", in, got, err)
		}
	}
}

func TestCaptureCardPayload_CarriesNoToken(t *testing.T) {
	b, err := json.Marshal(CaptureCardPayload{OrgID: uuid.New(), SubscriptionID: uuid.New(), ChargeID: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for k := range m {
		if strings.Contains(strings.ToLower(k), "token") {
			t.Fatalf("payload key %q", k)
		}
	}
	if len(m) != 3 {
		t.Fatalf("payload %s", b)
	}
}

func TestCardRow_JSONHidesSealedToken(t *testing.T) {
	b, err := json.Marshal(gen.ShopSubscriptionCardRow{TokenSealed: "v1:SEALED", TokenFingerprint: "v1:FP"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "SEALED") || strings.Contains(string(b), "FP") {
		t.Fatalf("card row JSON carries the sealed token: %s", b)
	}
}
