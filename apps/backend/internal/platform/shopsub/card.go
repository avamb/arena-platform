package shopsub

// card.go — the saved card of a subscription (spec 73 §3.3, stage S2).
//
// The provider's card token is a secret that can charge the buyer without
// them. It is stored only sealed (secretbox, AES-256-GCM) with the AAD
// org_id ‖ subscription_id, so a sealed value copied into another row does
// not open, and as an HMAC fingerprint that tells whether two cards share a
// token (deletetoken is called only when no other card of the organization
// holds it). Both keys derive from SHOP_CARD_TOKEN_ENC_KEY. Without that key
// the token mode is off: no card is ever saved and every subscription is
// paid by link.
//
// This file and card_job.go are the only files of the package that touch
// the token in the clear (CardToken.Reveal); a static test enforces it
// (tests/staticanalysis, TestNoAllPayTokenOutsideAllowedFiles).

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/secretbox"
)

// Card states (shop_subscription_cards.state).
const (
	CardPending  = "pending"
	CardActive   = "active"
	CardInvalid  = "invalid"
	CardReplaced = "replaced"
	CardDeleted  = "deleted"
)

// Card sources (shop_subscription_cards.source).
const (
	CardFromFirstPayment = "first_payment"
	CardFromLinkPayment  = "link_payment"
	CardFromCapture      = "capture"
)

// Card request states (shop_subscription_card_requests.state).
const (
	CardRequestOpen     = "open"
	CardRequestCaptured = "captured"
	CardRequestExpired  = "expired"
)

// Journal event kinds of cards.
const (
	EventCardSaved    = "card_saved"
	EventCardNotSaved = "card_not_saved"
)

// CardProvider is the only provider a card is saved with (CHECK on
// shop_subscription_cards.provider).
const CardProvider = "allpay"

// ErrCardVaultDisabled: SHOP_CARD_TOKEN_ENC_KEY is not set, no card can be
// sealed or opened (the token mode is off).
var ErrCardVaultDisabled = errors.New("shopsub: the card token key is not configured")

// ErrCardModeMismatch refuses a card whose test mode does not fit the
// configuration it would be charged with (spec 73 §4.1).
var ErrCardModeMismatch = newErr(http.StatusUnprocessableEntity, "shop_subscription.card_mode_mismatch",
	"the saved card does not match the payment configuration's mode")

// Derivation labels: the two keys a vault entry yields. Changing them makes
// every stored card unreadable.
const (
	cardSealLabel        = "arena/shop-subscription-card/seal/v1"
	cardFingerprintLabel = "arena/shop-subscription-card/fingerprint/v1"
)

var cardKeyIDPattern = regexp.MustCompile(`^v[0-9]+$`)

// cardFPKey is one fingerprint key with the id of the entry it came from.
type cardFPKey struct {
	id  string
	key []byte
}

// CardVault seals card tokens and fingerprints them. A nil vault is a
// disabled one.
type CardVault struct {
	box *secretbox.Box
	// fp lists the fingerprint keys, the current one first.
	fp []cardFPKey
}

// NewCardVault builds the vault from SHOP_CARD_TOKEN_ENC_KEY
// ("v2:<base64 32 bytes>,v1:<base64 32 bytes>", first = current). An empty
// spec answers (nil, nil): the token mode is off. Errors never carry key
// material.
func NewCardVault(spec string) (*CardVault, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	var sealSpec []string
	v := &CardVault{}
	seen := map[string]bool{}
	for i, part := range strings.Split(spec, ",") {
		id, enc, ok := strings.Cut(strings.TrimSpace(part), ":")
		id = strings.TrimSpace(id)
		if !ok || !cardKeyIDPattern.MatchString(id) {
			return nil, fmt.Errorf("shopsub: SHOP_CARD_TOKEN_ENC_KEY entry %d is not <v<n>>:<base64>", i+1)
		}
		if seen[id] {
			return nil, fmt.Errorf("shopsub: SHOP_CARD_TOKEN_ENC_KEY lists key %s twice", id)
		}
		seen[id] = true
		raw, err := decodeCardKey(strings.TrimSpace(enc))
		if err != nil || len(raw) != secretbox.KeySize {
			return nil, fmt.Errorf("shopsub: SHOP_CARD_TOKEN_ENC_KEY key %s must be %d bytes of base64", id, secretbox.KeySize)
		}
		sealSpec = append(sealSpec, id+":"+base64.StdEncoding.EncodeToString(deriveCardKey(raw, cardSealLabel)))
		v.fp = append(v.fp, cardFPKey{id: id, key: deriveCardKey(raw, cardFingerprintLabel)})
	}
	box, err := secretbox.ParseKeys(strings.Join(sealSpec, ","))
	if err != nil {
		return nil, fmt.Errorf("shopsub: SHOP_CARD_TOKEN_ENC_KEY: %w", err)
	}
	v.box = box
	return v, nil
}

func decodeCardKey(s string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if k, err := enc.DecodeString(s); err == nil {
			return k, nil
		}
	}
	return nil, errors.New("invalid base64")
}

func deriveCardKey(raw []byte, label string) []byte {
	m := hmac.New(sha256.New, raw)
	m.Write([]byte(label))
	return m.Sum(nil)
}

// Enabled reports whether cards can be saved.
func (v *CardVault) Enabled() bool { return v != nil && v.box != nil && len(v.fp) > 0 }

// cardAAD binds a sealed token to its organization and subscription.
func cardAAD(orgID, subscriptionID uuid.UUID) []byte {
	b := make([]byte, 0, 32)
	b = append(b, orgID[:]...)
	return append(b, subscriptionID[:]...)
}

// seal encrypts a token for one subscription and fingerprints it with the
// current key.
func (v *CardVault) seal(orgID, subscriptionID uuid.UUID, token payments.CardToken) (sealed, fingerprint string, err error) {
	if !v.Enabled() {
		return "", "", ErrCardVaultDisabled
	}
	if token.IsZero() {
		return "", "", errors.New("shopsub: an empty card token cannot be saved")
	}
	sealed, err = v.box.Seal([]byte(token.Reveal()), cardAAD(orgID, subscriptionID))
	if err != nil {
		return "", "", fmt.Errorf("shopsub: seal the card token: %w", err)
	}
	return sealed, v.fingerprintWith(v.fp[0], token), nil
}

// Open returns the token of a saved card. Only the charging path (stage S4)
// may call it, to hand the token to the provider module.
func (v *CardVault) Open(card gen.ShopSubscriptionCardRow) (payments.CardToken, error) {
	if !v.Enabled() {
		return "", ErrCardVaultDisabled
	}
	pt, err := v.box.Open(card.TokenSealed, cardAAD(card.OrgID, card.SubscriptionID))
	if err != nil {
		return "", fmt.Errorf("shopsub: open the card token: %w", err)
	}
	return payments.CardToken(pt), nil
}

// Fingerprints lists the token's fingerprint under every key of the vault
// (the current one first), so a card saved before a key rotation is still
// recognised as the same token.
func (v *CardVault) Fingerprints(token payments.CardToken) []string {
	if !v.Enabled() || token.IsZero() {
		return nil
	}
	out := make([]string, 0, len(v.fp))
	for _, k := range v.fp {
		out = append(out, v.fingerprintWith(k, token))
	}
	return out
}

func (v *CardVault) fingerprintWith(k cardFPKey, token payments.CardToken) string {
	m := hmac.New(sha256.New, k.key)
	m.Write([]byte(token.Reveal()))
	return k.id + ":" + hex.EncodeToString(m.Sum(nil))
}

// SaveCardInput is a card the provider issued for a subscription.
type SaveCardInput struct {
	OrgID          uuid.UUID
	SubscriptionID uuid.UUID
	// ConfigID is the payment configuration the card will be charged with;
	// ConfigLive tells whether it is a live one.
	ConfigID   uuid.UUID
	ConfigLive bool
	Card       payments.SavedCard
	// State is CardActive (the first payment) or CardPending (a new card that
	// replaces the active one at its first successful charge).
	State          string
	Source         string
	SourceOrderRef string
	Actor          Actor
}

// CardModeFits tells whether a card may be charged under a configuration: a
// live configuration takes only a card stated live, a test one only a card
// stated test (spec 73 §4.1).
func CardModeFits(card payments.SavedCard, configLive bool) bool {
	if !card.TestModeKnown {
		return false
	}
	return card.TestMode != configLive
}

// SaveCardTx seals and stores a card on the caller's transaction, which must
// hold the subscription's lock (lock order spec 73 §5.1: subscription, then
// cards). A card saved before from the same reference is not saved twice
// (saved=false). An earlier card in the same state is retired as replaced.
func SaveCardTx(ctx context.Context, tx pgx.Tx, vault *CardVault, in SaveCardInput) (card gen.ShopSubscriptionCardRow, saved bool, err error) {
	if !vault.Enabled() {
		return gen.ShopSubscriptionCardRow{}, false, ErrCardVaultDisabled
	}
	if in.State != CardActive && in.State != CardPending {
		return gen.ShopSubscriptionCardRow{}, false, fmt.Errorf("shopsub: a card is saved active or pending, not %q", in.State)
	}
	if !CardModeFits(in.Card, in.ConfigLive) {
		return gen.ShopSubscriptionCardRow{}, false, ErrCardModeMismatch
	}
	q := gen.New(tx)
	dup, err := q.ShopSubscriptionCardFromSource(ctx, in.SubscriptionID, in.SourceOrderRef)
	if err != nil {
		return gen.ShopSubscriptionCardRow{}, false, err
	}
	if dup {
		return gen.ShopSubscriptionCardRow{}, false, nil
	}
	sealed, fp, err := vault.seal(in.OrgID, in.SubscriptionID, in.Card.Token)
	if err != nil {
		return gen.ShopSubscriptionCardRow{}, false, err
	}
	prev, err := q.GetShopSubscriptionCardInStateForUpdate(ctx, in.SubscriptionID, in.State)
	switch {
	case err == nil:
		if err := q.SetShopSubscriptionCardState(ctx, prev.ID, CardReplaced); err != nil {
			return gen.ShopSubscriptionCardRow{}, false, err
		}
	case !isNoRows(err):
		return gen.ShopSubscriptionCardRow{}, false, err
	}
	card, err = q.InsertShopSubscriptionCard(ctx, gen.InsertShopSubscriptionCardParams{
		OrgID: in.OrgID, SubscriptionID: in.SubscriptionID, Provider: CardProvider, ProviderConfigID: in.ConfigID,
		TokenSealed: sealed, TokenFingerprint: fp, CardMask: in.Card.Mask, CardBrand: in.Card.Brand,
		CardExp: in.Card.ExpMMYY, ForeignCard: in.Card.Foreign, TestMode: in.Card.TestMode,
		State: in.State, Source: in.Source, SourceOrderRef: in.SourceOrderRef,
	})
	if err != nil {
		return gen.ShopSubscriptionCardRow{}, false, fmt.Errorf("shopsub: save card: %w", err)
	}
	data := map[string]any{
		"card_id": card.ID.String(), "state": card.State, "source": card.Source,
		"card_mask": card.CardMask, "card_brand": card.CardBrand, "card_exp": card.CardExp,
		"foreign_card": card.ForeignCard,
	}
	if prev.ID != uuid.Nil {
		data["replaced_card_id"] = prev.ID.String()
	}
	eventID, err := appendID(ctx, q, Event{SubscriptionID: in.SubscriptionID, Kind: EventCardSaved, Actor: in.Actor, Data: data})
	if err != nil {
		return gen.ShopSubscriptionCardRow{}, false, err
	}
	if card.State == CardPending {
		// "This card will be used at the next charge" (spec 73 §7).
		queueEventLetterTx(ctx, tx, gen.ShopSubscriptionRow{ID: in.SubscriptionID, OrgID: in.OrgID}, EmailKindCardChanged, eventID)
	}
	return card, true, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Capture Token (a new card without a payment)
// ─────────────────────────────────────────────────────────────────────────────

// CapturedCard is a verified Capture Token webhook: the configuration whose
// key verified it (and its organization) and the card it carries.
type CapturedCard struct {
	// OrgID and ConfigID are the configuration the webhook arrived on; the
	// request must belong to that organization.
	OrgID      uuid.UUID
	ConfigID   uuid.UUID
	ConfigLive bool
	// RequestRef is the webhook's order_id: the card request id.
	RequestRef string
	Card       payments.SavedCard
	// Now is the clock (tests); zero is time.Now.
	Now time.Time
}

func (c CapturedCard) now() time.Time {
	if c.Now.IsZero() {
		return time.Now()
	}
	return c.Now
}

// Capture outcomes.
const (
	// CaptureAttached: the card was saved as the subscription's pending card.
	CaptureAttached = "attached"
	// CaptureNotOurs: no open request of this organization has that id;
	// nothing was written.
	CaptureNotOurs = "not_ours"
	// CaptureIgnored: the request is already captured or expired, or the
	// subscription takes no more cards; nothing was written.
	CaptureIgnored = "ignored"
)

// AttachCapturedCardTx saves the card of a Capture Token webhook (spec 73
// §4.4). It runs BEFORE any payment intent is looked up: a capture page has
// no intent. The request is matched by its id AND the organization of the
// configuration that verified the webhook, so another organization's
// integration can never attach a card to this one's subscription. Lock order:
// the subscription, then the request, then its cards.
func AttachCapturedCardTx(ctx context.Context, tx pgx.Tx, vault *CardVault, in CapturedCard) (string, error) {
	reqID, err := uuid.Parse(strings.TrimSpace(in.RequestRef))
	if err != nil || in.OrgID == uuid.Nil || in.ConfigID == uuid.Nil {
		return CaptureNotOurs, nil
	}
	q := gen.New(tx)
	req, err := q.GetShopSubscriptionCardRequest(ctx, reqID, in.OrgID)
	if isNoRows(err) {
		return CaptureNotOurs, nil
	}
	if err != nil {
		return "", err
	}
	if !vault.Enabled() {
		return "", ErrCardVaultDisabled
	}
	sub, err := lockSubscription(ctx, q, req.SubscriptionID, in.OrgID)
	if err != nil {
		return "", err
	}
	req, err = q.GetShopSubscriptionCardRequestForUpdate(ctx, reqID, in.OrgID, sub.ID)
	if err != nil {
		return "", err
	}
	switch {
	case req.State != CardRequestOpen:
		return CaptureIgnored, nil
	case !in.now().Before(req.ExpiresAt):
		// The capture page's time is over: a card saved on it after that is
		// not attached (the buyer asks for a new page).
		return CaptureIgnored, nil
	case sub.Status == StatusCancelled || sub.Status == StatusEnded:
		return CaptureIgnored, nil
	}
	_, saved, err := SaveCardTx(ctx, tx, vault, SaveCardInput{
		OrgID: in.OrgID, SubscriptionID: sub.ID, ConfigID: in.ConfigID, ConfigLive: in.ConfigLive, Card: in.Card,
		State: CardPending, Source: CardFromCapture, SourceOrderRef: req.ID.String(), Actor: Actor{Type: ActorBuyer},
	})
	if errors.Is(err, ErrCardModeMismatch) {
		// A card of the other mode is never saved; retrying cannot help.
		return CaptureIgnored, nil
	}
	if err != nil {
		return "", err
	}
	if !saved {
		return CaptureIgnored, nil
	}
	if err := q.SetShopSubscriptionCardRequestState(ctx, req.ID, CardRequestCaptured); err != nil {
		return "", err
	}
	return CaptureAttached, nil
}
