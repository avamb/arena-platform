package shopsub

// cards.go — the card rules of a running subscription (spec 73 §3.3, §4.1,
// stage S5):
//
//   - a card the provider declined as dead (card_invalid) becomes invalid; a
//     new (pending) card declined that way leaves the old active card in
//     place, and the cycle's retries go to it;
//   - a card of another payment configuration, or a test card under a live
//     configuration, can never be charged: it becomes invalid before any call
//     and the cycle is paid by link instead (a link payment with "save card"
//     brings a new one);
//   - a buyer's new card without a payment: a capture page (capturetoken)
//     whose webhook saves the card as pending (AttachCapturedCardTx).
//
// No token is touched here: the card store (card.go) is the only place that
// opens one.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// Journal event kinds of the card rules.
const (
	EventCardInvalid = "card_invalid"
	EventCardDeleted = "card_deleted"
)

// Why a card became invalid (journal).
const (
	CardInvalidDeclined    = "declined_as_invalid"
	CardInvalidOtherConfig = "other_payment_configuration"
	CardInvalidTestOnLive  = "test_card_on_live_configuration"
	// CardInvalidDeletedAtProvider: the provider's token was deleted while
	// the subscription was being resumed (token_cleanup.go).
	CardInvalidDeletedAtProvider = "deleted_at_provider"
	CardCaptureTitle             = "Save payment method"
	DefaultCardCaptureTTL        = 2 * time.Hour
	cardCaptureFailedReason      = "card capture page could not be created"
)

// CardUsable tells whether a saved card may still be offered for a charge
// whatever the configuration: pending or active and not expired.
func CardUsable(c gen.ShopSubscriptionCardRow, now time.Time) bool {
	return (c.State == CardPending || c.State == CardActive) && !CardExpired(c.CardExp, now)
}

// CardFitsConfig tells why a card cannot be charged under a configuration
// ("" when it can): it belongs to another configuration, or a test card meets
// a live configuration (and a live card a test one).
func CardFitsConfig(c gen.ShopSubscriptionCardRow, configID uuid.UUID, configLive bool) string {
	switch {
	case c.ProviderConfigID != configID:
		return CardInvalidOtherConfig
	case c.TestMode == configLive:
		return CardInvalidTestOnLive
	}
	return ""
}

// invalidateCardTx makes a pending or active card invalid and journals why.
// The caller holds the subscription's lock (cards come after the cycle and
// its attempts, spec 73 §5.1). false: the card was not live any more.
func invalidateCardTx(ctx context.Context, q *gen.Queries, subscriptionID, cardID uuid.UUID, reason string, actor Actor) (bool, error) {
	card, err := q.GetShopSubscriptionCardForUpdate(ctx, cardID, subscriptionID)
	if isNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if card.State != CardPending && card.State != CardActive {
		return false, nil
	}
	if err := q.SetShopSubscriptionCardState(ctx, card.ID, CardInvalid); err != nil {
		return false, err
	}
	return true, Append(ctx, q, Event{SubscriptionID: subscriptionID, Kind: EventCardInvalid, Actor: actor, Data: map[string]any{
		"card_id": card.ID.String(), "previous_state": card.State, "reason": reason, "card_mask": card.CardMask,
	}})
}

// liveCardsTx locks the pending and the active card of a subscription (either
// may be missing).
func liveCardsTx(ctx context.Context, q *gen.Queries, subscriptionID uuid.UUID) (pending, active *gen.ShopSubscriptionCardRow, err error) {
	if c, err := q.GetShopSubscriptionCardInStateForUpdate(ctx, subscriptionID, CardPending); err == nil {
		pending = &c
	} else if !isNoRows(err) {
		return nil, nil, err
	}
	if c, err := q.GetShopSubscriptionCardInStateForUpdate(ctx, subscriptionID, CardActive); err == nil {
		active = &c
	} else if !isNoRows(err) {
		return nil, nil, err
	}
	return pending, active, nil
}

// retireUnfitCardsTx makes every live card that can never be charged under
// the organization's current configuration invalid (spec 73 §3.3, §4.1) and
// tells whether a chargeable card is left. mod nil: the configuration is not
// known, nothing is retired and only the expiry is looked at.
func retireUnfitCardsTx(ctx context.Context, q *gen.Queries, subscriptionID uuid.UUID, mod *TokenModule, now time.Time) (bool, error) {
	pending, active, err := liveCardsTx(ctx, q, subscriptionID)
	if err != nil {
		return false, err
	}
	left := false
	for _, c := range []*gen.ShopSubscriptionCardRow{pending, active} {
		if c == nil {
			continue
		}
		if mod != nil {
			if why := CardFitsConfig(*c, mod.ConfigID, mod.Live); why != "" {
				if _, err := invalidateCardTx(ctx, q, subscriptionID, c.ID, why, Actor{Type: ActorSystem}); err != nil {
					return false, err
				}
				continue
			}
		}
		if CardUsable(*c, now) {
			left = true
		}
	}
	return left, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// A new card without a payment (Capture Token)
// ─────────────────────────────────────────────────────────────────────────────

// Card capture refusals.
var (
	ErrCardCaptureUnavailable = newErr(http.StatusServiceUnavailable, "shop_subscription.card_capture_unavailable",
		"a new card cannot be saved right now; try again in a minute or pay by link")
	ErrCardCaptureRefused = newErr(http.StatusConflict, "shop_subscription.card_capture_refused",
		"a new card cannot be saved for this subscription in its current state")
)

// currentModules is the part of ChargeModules a capture page needs: the
// configuration the organization takes payments on now.
type currentModules interface {
	CurrentTokenModule(ctx context.Context, orgID uuid.UUID) (TokenModule, error)
}

// CardCaptureRequest asks for a page where the buyer saves a new card.
type CardCaptureRequest struct {
	OrgID          uuid.UUID
	SubscriptionID uuid.UUID
	// ReturnURL is where the buyer comes back to (already checked by the
	// caller against the allowed origins).
	ReturnURL string
}

// CardCapture is the opened page.
type CardCapture struct {
	RequestID uuid.UUID
	URL       string
	ExpiresAt time.Time
}

// StartCardCapture opens a capture page for a new card (spec 73 §3.3, §4.1
// capturetoken). The request row is written first (its id is the page's
// reference); the provider is called after the commit. The card arrives by
// the Capture Token webhook (AttachCapturedCardTx) and becomes pending: it is
// charged first at the next payment, and becomes active once that succeeds.
func (s *Service) StartCardCapture(ctx context.Context, req CardCaptureRequest) (CardCapture, error) {
	if s == nil || s.o.DB == nil || !s.o.Vault.Enabled() {
		return CardCapture{}, ErrCardCaptureUnavailable
	}
	cm, ok := s.o.Modules.(currentModules)
	if !ok || cm == nil {
		return CardCapture{}, ErrCardCaptureUnavailable
	}
	mod, err := cm.CurrentTokenModule(ctx, req.OrgID)
	if err != nil {
		if errors.Is(err, ErrNoTokenModule) {
			return CardCapture{}, ErrPaymentNotSupported
		}
		return CardCapture{}, err
	}
	var sub gen.ShopSubscriptionRow
	var row gen.ShopSubscriptionCardRequestRow
	ttl := s.o.CardCaptureTTL
	if ttl <= 0 {
		ttl = DefaultCardCaptureTTL
	}
	if err := s.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		var err error
		if sub, err = lockSubscription(ctx, q, req.SubscriptionID, req.OrgID); err != nil {
			return err
		}
		switch sub.Status {
		case StatusActive, StatusPastDue, StatusPaused:
		default:
			return ErrCardCaptureRefused
		}
		row, err = q.InsertShopSubscriptionCardRequest(ctx, sub.OrgID, sub.ID, s.o.Now().Add(ttl))
		return err
	}); err != nil {
		return CardCapture{}, err
	}
	callback := ""
	if s.o.WebhookURL != nil {
		callback = s.o.WebhookURL(mod.ConfigID)
	}
	resp, err := mod.Charger.CaptureToken(ctx, payments.CaptureTokenRequest{
		OrderRef: row.ID.String(), Title: CardCaptureTitle, CallbackURL: callback,
		SuccessURL: req.ReturnURL, CancelURL: req.ReturnURL,
		CustomerEmail: sub.BuyerEmail, CustomerName: sub.BuyerName, CustomerPhone: sub.BuyerPhone, Locale: sub.Locale,
		ExpiresAtUnix: row.ExpiresAt.Unix(),
	})
	if err != nil || resp == nil || strings.TrimSpace(resp.URL) == "" {
		if err == nil {
			err = errors.New("no page address")
		}
		s.o.Logger.Warn("shop subscription: "+cardCaptureFailedReason,
			"request_id", row.ID.String(), "error", fmt.Sprint(err))
		return CardCapture{}, ErrCardCaptureUnavailable
	}
	return CardCapture{RequestID: row.ID, URL: resp.URL, ExpiresAt: row.ExpiresAt}, nil
}
