package shopsub

// token_cleanup.go — removing the saved cards of a subscription that no
// longer charges (spec 73 §3.3, stage S5): at once when it ended, and
// token_keep_days after a cancellation was recorded (a resume in between
// keeps them).
//
// The provider's token (deletetoken) is deleted only when no OTHER pending or
// active card of the organization holds the same token — a buyer with two
// subscriptions may have saved one card for both; the fingerprint (HMAC)
// tells, under every key version. Otherwise only arena's copy is wiped. A
// card whose payment configuration is gone cannot be deleted at the provider:
// arena's copy is wiped and the journal says so. A provider that fails is
// asked again on the next run.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// Why a card's provider token was or was not deleted (journal).
const (
	CardRemovedAtProvider = "removed_at_provider"
	CardRemovedShared     = "shared_with_another_card"
	CardRemovedConfigGone = "configuration_gone"
	CardRemovedUnreadable = "unreadable"
)

// runTokenCleanup is the token removal step of the sweep.
func (w *Sweeper) runTokenCleanup(ctx context.Context, st *SweepStats) error {
	if w.o.Modules == nil || !w.o.Service.o.Vault.Enabled() {
		return nil // nothing can be opened or deleted by this worker
	}
	refs, err := gen.New(w.db()).ListShopSubscriptionCardsToDelete(ctx, w.o.Batch)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if err := w.deleteCard(ctx, ref); err != nil {
			st.Failed++
			w.o.Logger.Error("shop subscription: removing a saved card failed",
				slog.String("card_id", ref.CardID.String()), slog.String("error", err.Error()))
			continue
		}
		st.CardsDeleted++
	}
	return nil
}

// deleteCard removes one card: the provider's token when nobody else holds
// it, then arena's copy.
func (w *Sweeper) deleteCard(ctx context.Context, ref gen.ShopSubscriptionCardRef) error {
	q := gen.New(w.db())
	card, err := q.GetShopSubscriptionCard(ctx, ref.CardID, ref.SubscriptionID)
	if err != nil {
		return err
	}
	if card.State == CardDeleted {
		return nil
	}
	outcome := CardRemovedUnreadable
	tok, oerr := w.o.Service.o.Vault.Open(card)
	if oerr == nil {
		outcome, err = w.deleteProviderToken(ctx, q, card, tok)
		if err != nil {
			return err
		}
	} else {
		w.o.Logger.Error("shop subscription: a saved card cannot be opened; only arena's copy is removed",
			slog.String("card_id", card.ID.String()))
	}
	return w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
		tq := gen.New(tx)
		if _, err := lockSubscription(ctx, tq, ref.SubscriptionID, ref.OrgID); err != nil {
			return err
		}
		locked, err := tq.GetShopSubscriptionCardForUpdate(ctx, card.ID, ref.SubscriptionID)
		if err != nil {
			return err
		}
		if locked.State == CardDeleted {
			return nil
		}
		if _, err := tq.MarkShopSubscriptionCardDeleted(ctx, card.ID); err != nil {
			return err
		}
		return Append(ctx, tq, Event{SubscriptionID: ref.SubscriptionID, Kind: EventCardDeleted, Actor: Actor{Type: ActorSystem},
			Data: map[string]any{"card_id": card.ID.String(), "previous_state": locked.State, "outcome": outcome,
				"card_mask": card.CardMask}})
	})
}

// deleteProviderToken deletes the provider's token unless another live card
// of the organization holds it.
func (w *Sweeper) deleteProviderToken(ctx context.Context, q *gen.Queries, card gen.ShopSubscriptionCardRow, tok payments.CardToken) (string, error) {
	fps := append(w.o.Service.o.Vault.Fingerprints(tok), card.TokenFingerprint)
	shared, err := q.CountShopSubscriptionCardsSharingToken(ctx, card.OrgID, card.ID, fps)
	if err != nil {
		return "", err
	}
	if shared > 0 {
		return CardRemovedShared, nil
	}
	mod, err := w.o.Modules.TokenModule(ctx, card.OrgID, card.ProviderConfigID)
	if errors.Is(err, ErrNoTokenModule) {
		return CardRemovedConfigGone, nil
	}
	if err != nil {
		return "", err
	}
	if err := mod.Charger.DeleteToken(ctx, tok); err != nil {
		return "", fmt.Errorf("shopsub: delete the provider token of card %s: %w", card.ID, err)
	}
	return CardRemovedAtProvider, nil
}
