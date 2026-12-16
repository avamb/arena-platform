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
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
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

// CardRemovable tells whether a subscription's saved cards may go (spec 73
// §3.3): it ended, or its cancellation was recorded token_keep_days ago.
func CardRemovable(sub gen.ShopSubscriptionRow, keepDays int16, now time.Time) bool {
	switch sub.Status {
	case StatusEnded:
		return true
	case StatusCancelled:
		return sub.CancelRecordedAt != nil && !now.Before(sub.CancelRecordedAt.Add(time.Duration(keepDays)*24*time.Hour))
	}
	return false
}

// deleteCard removes one card in three steps (S5 review): under the
// subscription's and the card's locks it re-checks that the card may go and
// that no other live card holds the token, and wipes arena's copy at once
// when the provider need not (or cannot) be asked; otherwise it commits and
// deletes the provider's token outside any transaction; then, under the locks
// again, it re-checks both before it wipes arena's copy. A subscription
// resumed during the call keeps no card that can be charged (the card becomes
// invalid), and a card that appeared with the same token meanwhile is
// reported.
func (w *Sweeper) deleteCard(ctx context.Context, ref gen.ShopSubscriptionCardRef) error {
	q := gen.New(w.db())
	card, err := q.GetShopSubscriptionCard(ctx, ref.CardID, ref.SubscriptionID)
	if err != nil {
		return err
	}
	if card.State == CardDeleted {
		return nil
	}
	fps := []string{card.TokenFingerprint}
	tok, oerr := w.o.Service.o.Vault.Open(card)
	var mod TokenModule
	configGone := false
	if oerr == nil {
		fps = append(fps, w.o.Service.o.Vault.Fingerprints(tok)...)
		// Resolved before the transaction: no pool read while rows are locked.
		m, err := w.o.Modules.TokenModule(ctx, card.OrgID, card.ProviderConfigID)
		switch {
		case errors.Is(err, ErrNoTokenModule):
			configGone = true
		case err != nil:
			return err
		default:
			mod = m
		}
	} else {
		w.o.Logger.Error("shop subscription: a saved card cannot be opened; only arena's copy is removed",
			slog.String("card_id", card.ID.String()))
	}

	callProvider := false
	if err := w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
		tq := gen.New(tx)
		locked, removable, err := w.lockRemovableCard(ctx, tq, ref)
		if err != nil || !removable || locked.State == CardDeleted {
			return err
		}
		shared, err := tq.CountShopSubscriptionCardsSharingToken(ctx, card.OrgID, card.ID, fps)
		if err != nil {
			return err
		}
		switch {
		case oerr != nil:
			return markCardRemovedTx(ctx, tq, ref, locked, CardRemovedUnreadable)
		case shared > 0:
			return markCardRemovedTx(ctx, tq, ref, locked, CardRemovedShared)
		case configGone:
			return markCardRemovedTx(ctx, tq, ref, locked, CardRemovedConfigGone)
		}
		callProvider = true
		return nil
	}); err != nil || !callProvider {
		return err
	}

	if err := mod.Charger.DeleteToken(ctx, tok); err != nil {
		return fmt.Errorf("shopsub: delete the provider token of card %s: %w", card.ID, err)
	}

	var others []gen.ShopSubscriptionCardRef
	resumed := false
	if err := w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
		tq := gen.New(tx)
		locked, removable, err := w.lockRemovableCard(ctx, tq, ref)
		if err != nil || locked.State == CardDeleted {
			return err
		}
		if others, err = tq.ListShopSubscriptionCardsSharingToken(ctx, card.OrgID, card.ID, fps); err != nil {
			return err
		}
		if !removable {
			// Resumed during the call: the token is gone at the provider, so
			// the card can never be charged again.
			resumed = true
			_, err := invalidateCardTx(ctx, tq, ref.SubscriptionID, card.ID, CardInvalidDeletedAtProvider, Actor{Type: ActorSystem})
			return err
		}
		return markCardRemovedTx(ctx, tq, ref, locked, CardRemovedAtProvider)
	}); err != nil {
		return err
	}
	if resumed {
		w.tokenGoneAlert(ctx, ref.SubscriptionID, card.ID, "the subscription was resumed while its card's token was being deleted at AllPay")
	}
	// A card saved with the same token while it was being deleted can never
	// be charged: it becomes invalid (the month then goes to a link) and the
	// operator is told (S5 delta review). Each in its own transaction, in the
	// lock order subscription, card.
	for _, o := range others {
		invalidated := false
		if err := w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
			tq := gen.New(tx)
			if _, err := lockSubscription(ctx, tq, o.SubscriptionID, o.OrgID); err != nil {
				return err
			}
			var err error
			invalidated, err = invalidateCardTx(ctx, tq, o.SubscriptionID, o.CardID, CardInvalidDeletedAtProvider, Actor{Type: ActorSystem})
			return err
		}); err != nil {
			return err
		}
		if invalidated {
			w.tokenGoneAlert(ctx, o.SubscriptionID, o.CardID, "a card with the same token was saved while the token was being deleted at AllPay")
		}
	}
	return nil
}

// tokenGoneAlert tells the operator that a live card lost its token at the
// provider (logged too; never the token, never the buyer).
func (w *Sweeper) tokenGoneAlert(ctx context.Context, subscriptionID, cardID uuid.UUID, why string) {
	w.o.Logger.Error("SHOP SUBSCRIPTION CARD TOKEN: "+why+"; the card is invalid",
		slog.String("card_id", cardID.String()), slog.String("subscription_id", subscriptionID.String()))
	if w.o.Alerts == nil {
		return
	}
	msg := opsalert.ShopSubscriptionAlert{Kind: opsalert.ShopSubTokenDeletedInUse, SubscriptionID: subscriptionID.String(), Ref: cardID.String()}
	if err := w.o.Alerts.Send(ctx, msg.Text()); err != nil {
		w.o.Logger.Error("shop subscription: an operator alert was not delivered",
			slog.String("card_id", cardID.String()), slog.String("error", err.Error()))
	}
}

// lockRemovableCard locks the subscription and the card (spec 73 §5.1) and
// tells whether the card may go now.
func (w *Sweeper) lockRemovableCard(ctx context.Context, q *gen.Queries, ref gen.ShopSubscriptionCardRef) (gen.ShopSubscriptionCardRow, bool, error) {
	sub, err := lockSubscription(ctx, q, ref.SubscriptionID, ref.OrgID)
	if err != nil {
		return gen.ShopSubscriptionCardRow{}, false, err
	}
	plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
	if err != nil {
		return gen.ShopSubscriptionCardRow{}, false, err
	}
	card, err := q.GetShopSubscriptionCardForUpdate(ctx, ref.CardID, ref.SubscriptionID)
	if err != nil {
		return gen.ShopSubscriptionCardRow{}, false, err
	}
	return card, CardRemovable(sub, plan.TokenKeepDays, w.o.Now()), nil
}

// markCardRemovedTx wipes arena's copy of a card and journals the outcome.
func markCardRemovedTx(ctx context.Context, q *gen.Queries, ref gen.ShopSubscriptionCardRef, card gen.ShopSubscriptionCardRow, outcome string) error {
	if _, err := q.MarkShopSubscriptionCardDeleted(ctx, card.ID); err != nil {
		return err
	}
	return Append(ctx, q, Event{SubscriptionID: ref.SubscriptionID, Kind: EventCardDeleted, Actor: Actor{Type: ActorSystem},
		Data: map[string]any{"card_id": card.ID.String(), "previous_state": card.State, "outcome": outcome,
			"card_mask": card.CardMask}})
}
