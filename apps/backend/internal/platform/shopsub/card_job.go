package shopsub

// card_job.go — shop_subscription.capture_card: reading the card of a paid
// link attempt and saving it (spec 73 §8.1 step 6, stage S2).
//
// The job is queued on the payment webhook's transaction when a link attempt
// of a subscription in token mode is paid. It asks the provider for the
// token of that payment (gettoken). No token (AllPay error 13), a card whose
// test mode does not fit the configuration, the card key switched off, the
// configuration the payment was made on gone: the subscription is paid by
// link from now on. A network failure is retried by the worker; when the
// LAST attempt fails too, the subscription is switched to link rather than
// left in token mode without a card. The payload carries ids only, never a
// token; the token lives in this process only between the provider's answer
// and the sealed column.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// JobCaptureCard is the worker job type.
const JobCaptureCard = "shop_subscription.capture_card"

// captureCardMaxAttempts bounds the retries of a provider that does not
// answer; the link mode is the fallback once they are spent (an operator
// sees the dead letter).
const captureCardMaxAttempts = 8

// CaptureCardPayload names the paid attempt whose card is read.
type CaptureCardPayload struct {
	OrgID          uuid.UUID `json:"org_id"`
	SubscriptionID uuid.UUID `json:"subscription_id"`
	ChargeID       uuid.UUID `json:"charge_id"`
	// ConfigID is the payment configuration whose webhook confirmed the
	// payment: the token is read with THAT integration, never with whatever
	// configuration is current when the job runs. Absent (an operator's
	// manual settlement) means no card is read: the subscription goes to link.
	ConfigID *uuid.UUID `json:"config_id,omitempty"`
}

const captureCardQueued = `SELECT EXISTS (SELECT 1 FROM worker_jobs
WHERE job_type = $1 AND payload->>'charge_id' = $2)`

// EnqueueCaptureCardTx queues the job on the caller's transaction, once per
// attempt: worker_jobs has no unique key, so the key (job type, charge_id) is
// checked on the same transaction, which holds the attempt's row lock (spec 73
// §5.6).
func EnqueueCaptureCardTx(ctx context.Context, tx pgx.Tx, p CaptureCardPayload) error {
	var queued bool
	if err := tx.QueryRow(ctx, captureCardQueued, JobCaptureCard, p.ChargeID.String()).Scan(&queued); err != nil {
		return fmt.Errorf("shopsub: check the card capture: %w", err)
	}
	if queued {
		return nil
	}
	if _, err := worker.EnqueueInTx(ctx, tx, JobCaptureCard, p, captureCardMaxAttempts); err != nil {
		return fmt.Errorf("shopsub: queue the card capture: %w", err)
	}
	return nil
}

// TokenModule is the organization's card-saving payment module and the
// configuration it was built from.
type TokenModule struct {
	Charger  payments.TokenCharger
	ConfigID uuid.UUID
	// Live: the configuration is filed as live (test cards are refused).
	Live bool
}

// configRef names the module's payment configuration on a payment.
func (m TokenModule) configRef() gen.PaymentConfigRef {
	if m.Live {
		return gen.PaymentConfigRef{ID: m.ConfigID, Mode: "live"}
	}
	return gen.PaymentConfigRef{ID: m.ConfigID, Mode: "test"}
}

// TokenModules builds the organization's card-saving module from ONE named
// payment configuration (the one the payment was made on). An error wrapping
// ErrNoTokenModule means that configuration cannot save cards (gone, another
// provider, inactive).
type TokenModules interface {
	TokenModule(ctx context.Context, orgID, configID uuid.UUID) (TokenModule, error)
}

// ErrNoTokenModule: the configuration cannot save cards.
var ErrNoTokenModule = errors.New("shopsub: the organization has no payment configuration that can save cards")

// CardJobOptions wires the job.
type CardJobOptions struct {
	DB      DB
	Vault   *CardVault
	Modules TokenModules
	Logger  *slog.Logger
}

// NewCaptureCardHandler is the shop_subscription.capture_card handler.
func NewCaptureCardHandler(o CardJobOptions) worker.HandlerFunc {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return func(ctx context.Context, payload []byte) error {
		var p CaptureCardPayload
		if err := json.Unmarshal(payload, &p); err != nil || p.OrgID == uuid.Nil || p.ChargeID == uuid.Nil {
			o.Logger.Error("shop subscription: capture_card payload is unreadable; dropped")
			return nil
		}
		return captureCard(ctx, o, p)
	}
}

func captureCard(ctx context.Context, o CardJobOptions, p CaptureCardPayload) error {
	if o.DB == nil {
		return errors.New("shopsub: capture_card has no database")
	}
	log := o.Logger.With(slog.String("charge_id", p.ChargeID.String()), slog.String("org_id", p.OrgID.String()))
	// transient is a failure that says nothing (a database or provider
	// error): the worker retries it, and on the last attempt the subscription
	// goes to link instead of the dead letter leaving it in token mode
	// without a card.
	transient := func(err error) error {
		if worker.IsLastAttempt(ctx) && p.SubscriptionID != uuid.Nil {
			log.Error("shop subscription: the card could not be read after the last attempt; paid by link from now on",
				slog.String("error", err.Error()))
			return switchToLink(ctx, o, p.SubscriptionID, p.OrgID, "card_read_failed")
		}
		return err
	}
	q := gen.New(o.DB)
	ref, err := q.GetShopSubscriptionChargeRef(ctx, p.ChargeID, p.OrgID)
	if isNoRows(err) {
		log.Warn("shop subscription: capture_card names no attempt of this organization; dropped")
		return nil
	}
	if err != nil {
		return transient(err)
	}
	if ref.SubscriptionID != p.SubscriptionID {
		log.Error("shop subscription: capture_card names an attempt of another subscription; dropped")
		return nil
	}
	sub, err := q.GetShopSubscription(ctx, ref.SubscriptionID, p.OrgID)
	if err != nil {
		return transient(err)
	}
	if sub.PaymentMode != PaymentToken || sub.Status == StatusCancelled || sub.Status == StatusEnded {
		return nil
	}
	dup, err := q.ShopSubscriptionCardFromSource(ctx, sub.ID, p.ChargeID.String())
	if err != nil {
		return transient(err)
	}
	if dup {
		return nil
	}
	if !o.Vault.Enabled() {
		return switchToLink(ctx, o, sub.ID, p.OrgID, "card_key_not_configured")
	}
	if p.ConfigID == nil {
		return switchToLink(ctx, o, sub.ID, p.OrgID, "payment_config_unknown")
	}
	if o.Modules == nil {
		return transient(errors.New("shopsub: capture_card has no payment modules"))
	}
	mod, err := o.Modules.TokenModule(ctx, p.OrgID, *p.ConfigID)
	if errors.Is(err, ErrNoTokenModule) {
		return switchToLink(ctx, o, sub.ID, p.OrgID, "no_token_provider")
	}
	if err != nil {
		return transient(err)
	}
	card, err := mod.Charger.GetToken(ctx, p.ChargeID.String())
	switch {
	case errors.Is(err, payments.ErrTokenNotIssued):
		return switchToLink(ctx, o, sub.ID, p.OrgID, "token_not_issued")
	case errors.Is(err, payments.ErrCardModeMismatch):
		return switchToLink(ctx, o, sub.ID, p.OrgID, "card_mode_mismatch")
	case err != nil:
		// Nothing is known: the worker asks again later. The error names the
		// method and the code only (the adapter never puts a token in it).
		return transient(fmt.Errorf("shopsub: read the card of attempt %s: %w", p.ChargeID, err))
	}
	if err := saveCapturedCard(ctx, o, ref, mod, card); err != nil {
		return transient(err)
	}
	return nil
}

// saveCapturedCard stores the card of a paid attempt: active when the
// subscription has no active card (its first payment), pending otherwise (a
// payment link with "save card" replaces the active card at the next
// successful charge, spec 73 §3.3).
func saveCapturedCard(ctx context.Context, o CardJobOptions, ref gen.ShopSubscriptionChargeRef, mod TokenModule, card payments.SavedCard) error {
	tx, err := o.DB.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	q := gen.New(tx)
	sub, err := lockSubscription(ctx, q, ref.SubscriptionID, ref.OrgID)
	if err != nil {
		return err
	}
	if sub.PaymentMode != PaymentToken || sub.Status == StatusCancelled || sub.Status == StatusEnded {
		return tx.Commit(ctx)
	}
	cycle, err := q.GetShopSubscriptionCycleForUpdate(ctx, ref.CycleID, sub.ID)
	if err != nil {
		return err
	}
	state, source := CardActive, CardFromFirstPayment
	if cycle.CycleNo > 1 {
		source = CardFromLinkPayment
	}
	if _, err := q.GetShopSubscriptionCardInStateForUpdate(ctx, sub.ID, CardActive); err == nil {
		state = CardPending
	} else if !isNoRows(err) {
		return err
	}
	_, _, err = SaveCardTx(ctx, tx, o.Vault, SaveCardInput{
		OrgID: ref.OrgID, SubscriptionID: sub.ID, ConfigID: mod.ConfigID, ConfigLive: mod.Live, Card: card,
		State: state, Source: source, SourceOrderRef: ref.ChargeID.String(), Actor: Actor{Type: ActorSystem},
	})
	if errors.Is(err, ErrCardModeMismatch) {
		if err := linkModeTx(ctx, q, sub.ID, "card_mode_mismatch"); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// switchToLink records that no card could be saved: the subscription is paid
// by link from now on (spec 73 §8.1: "token missing → link mode").
func switchToLink(ctx context.Context, o CardJobOptions, subscriptionID, orgID uuid.UUID, reason string) error {
	tx, err := o.DB.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	q := gen.New(tx)
	if _, err := lockSubscription(ctx, q, subscriptionID, orgID); err != nil {
		return err
	}
	if err := linkModeTx(ctx, q, subscriptionID, reason); err != nil {
		return err
	}
	o.Logger.Warn("shop subscription: no card was saved; the subscription is paid by link",
		slog.String("subscription_id", subscriptionID.String()), slog.String("reason", reason))
	return tx.Commit(ctx)
}

func linkModeTx(ctx context.Context, q *gen.Queries, subscriptionID uuid.UUID, reason string) error {
	changed, err := q.SetShopSubscriptionPaymentMode(ctx, subscriptionID, PaymentLink)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	return Append(ctx, q, Event{SubscriptionID: subscriptionID, Kind: EventCardNotSaved, Actor: Actor{Type: ActorSystem},
		Data: map[string]any{"reason": reason, "payment_mode": PaymentLink}})
}
