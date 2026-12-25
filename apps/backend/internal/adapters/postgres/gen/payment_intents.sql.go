// Hand-maintained typed query wrapper; follows sqlc output conventions.
// Run `make sqlc-generate` (requires sqlc >= v1.26) to regenerate from source.
// source: payment_intents.sql

package gen

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// ─────────────────────────────────────────────────────────────────────────────
// PaymentIntentRow — shared result type for all payment_intents queries
// ─────────────────────────────────────────────────────────────────────────────

// PaymentIntentRow is the result type returned by all payment_intents queries.
//
// State machine: created → requires_action|processing → authorized|succeeded|failed|manual_review.
// Terminal states are succeeded and failed.
//
// SCA fields (sca_redirect_url, client_secret) are non-nil only when the state
// is requires_action and the provider uses a redirect-based 3DS flow.
type PaymentIntentRow struct {
	ID                uuid.UUID  `json:"id"`
	CheckoutSessionID *uuid.UUID `json:"checkout_session_id"`
	OrgID             uuid.UUID  `json:"org_id"`
	Provider          string     `json:"provider"`
	ProviderPaymentID *string    `json:"provider_payment_id"`
	Amount            int64      `json:"amount"`
	ShopAmount        int64      `json:"shop_amount"`
	Currency          string     `json:"currency"`
	State             string     `json:"state"`
	ScaRedirectURL    *string    `json:"sca_redirect_url"`
	ClientSecret      *string    `json:"client_secret"`
	FailureCode       *string    `json:"failure_code"`
	FailureMessage    *string    `json:"failure_message"`
	AuthorizedAt      *time.Time `json:"authorized_at"`
	SucceededAt       *time.Time `json:"succeeded_at"`
	FailedAt          *time.Time `json:"failed_at"`
	// HostedCheckoutURL is the buyer-facing provider-hosted payment page
	// (Stripe Checkout Session `url`, migration 0103). NULL for flows that do
	// not use a hosted page.
	HostedCheckoutURL *string `json:"hosted_checkout_url"`
	// ProviderChargeRef is the provider's charge/payment identifier behind a
	// hosted checkout session (Stripe pi_…), learned from the webhook. Refunds
	// are driven through this id, never through the cs_… session id.
	ProviderChargeRef *string   `json:"provider_charge_ref"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// TicketAmount is the part of the payment allocated to tickets.
func (r PaymentIntentRow) TicketAmount() int64 { return r.Amount - r.ShopAmount }

// scanPaymentIntentRow scans a single payment_intents row into a PaymentIntentRow.
func scanPaymentIntentRow(row interface {
	Scan(dest ...any) error
}) (PaymentIntentRow, error) {
	var r PaymentIntentRow
	err := row.Scan(
		&r.ID,
		&r.CheckoutSessionID,
		&r.OrgID,
		&r.Provider,
		&r.ProviderPaymentID,
		&r.Amount,
		&r.ShopAmount,
		&r.Currency,
		&r.State,
		&r.ScaRedirectURL,
		&r.ClientSecret,
		&r.FailureCode,
		&r.FailureMessage,
		&r.AuthorizedAt,
		&r.SucceededAt,
		&r.FailedAt,
		&r.HostedCheckoutURL,
		&r.ProviderChargeRef,
		&r.CreatedAt,
		&r.UpdatedAt,
	)
	return r, err
}

// ─────────────────────────────────────────────────────────────────────────────
// PaymentIntentEventRow — result type for payment_intent_events queries
// ─────────────────────────────────────────────────────────────────────────────

// PaymentIntentEventRow represents a processed provider webhook event.
// The UNIQUE constraint on (provider_payment_id, event_type) ensures each
// event is recorded and processed exactly once.
type PaymentIntentEventRow struct {
	ID                uuid.UUID       `json:"id"`
	PaymentIntentID   uuid.UUID       `json:"payment_intent_id"`
	ProviderPaymentID string          `json:"provider_payment_id"`
	EventType         string          `json:"event_type"`
	EventPayload      json.RawMessage `json:"event_payload"`
	ResultingState    *string         `json:"resulting_state"`
	ProcessedAt       time.Time       `json:"processed_at"`
}

// scanPaymentIntentEventRow scans a single payment_intent_events row.
func scanPaymentIntentEventRow(row interface {
	Scan(dest ...any) error
}) (PaymentIntentEventRow, error) {
	var r PaymentIntentEventRow
	err := row.Scan(
		&r.ID,
		&r.PaymentIntentID,
		&r.ProviderPaymentID,
		&r.EventType,
		&r.EventPayload,
		&r.ResultingState,
		&r.ProcessedAt,
	)
	return r, err
}

// ─────────────────────────────────────────────────────────────────────────────
// InsertPaymentIntent
// ─────────────────────────────────────────────────────────────────────────────

const insertPaymentIntent = `-- name: InsertPaymentIntent :one
INSERT INTO payment_intents (
    checkout_session_id, org_id, provider, provider_payment_id, amount, currency,
    state, sca_redirect_url, client_secret, provider_config_id, provider_mode
)
VALUES (
    $1, $2, $3, $4, $5, $6,
    COALESCE(NULLIF($7, ''), 'created'), $8, $9, $10, $11
)
RETURNING id, checkout_session_id, org_id, provider, provider_payment_id, amount, shop_amount, currency,
          state, sca_redirect_url, client_secret, failure_code, failure_message,
          authorized_at, succeeded_at, failed_at, hosted_checkout_url, provider_charge_ref,
          created_at, updated_at`

// InsertPaymentIntent creates a new payment intent linked to an optional checkout session.
//
// Pass checkoutSessionID = nil when creating a standalone payment intent not
// associated with a specific checkout session.
// Pass providerPaymentID = nil when the provider ID is not yet known (it can
// be set later via UpdatePaymentIntentState).
// initialState defaults to 'created' when the empty string is passed.
// scaRedirectURL and clientSecret are optional; pass nil when not applicable.
// A payment taken with a payment configuration is inserted with
// InsertPaymentIntentWithConfig.
func (q *Queries) InsertPaymentIntent(
	ctx context.Context,
	checkoutSessionID *uuid.UUID,
	orgID uuid.UUID,
	provider string,
	providerPaymentID *string,
	amount int64,
	currency string,
	initialState string,
	scaRedirectURL *string,
	clientSecret *string,
) (PaymentIntentRow, error) {
	return q.InsertPaymentIntentWithConfig(ctx, checkoutSessionID, orgID, provider, providerPaymentID,
		amount, currency, initialState, scaRedirectURL, clientSecret, PaymentConfigRef{})
}

// InsertPaymentIntentWithConfig is InsertPaymentIntent with the payment
// configuration the payment was started with.
func (q *Queries) InsertPaymentIntentWithConfig(
	ctx context.Context,
	checkoutSessionID *uuid.UUID,
	orgID uuid.UUID,
	provider string,
	providerPaymentID *string,
	amount int64,
	currency string,
	initialState string,
	scaRedirectURL *string,
	clientSecret *string,
	cfg PaymentConfigRef,
) (PaymentIntentRow, error) {
	row := q.db.QueryRow(ctx, insertPaymentIntent,
		checkoutSessionID, orgID, provider, providerPaymentID, amount, currency,
		initialState, scaRedirectURL, clientSecret, cfg.id(), cfg.mode(),
	)
	return scanPaymentIntentRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// InsertHostedPaymentIntent
// ─────────────────────────────────────────────────────────────────────────────

const insertHostedPaymentIntent = `-- name: InsertHostedPaymentIntent :one
INSERT INTO payment_intents (
    checkout_session_id, org_id, provider, provider_payment_id, amount, currency,
    state, hosted_checkout_url, provider_config_id, provider_mode
)
VALUES ($1, $2, $3, $4, $5, $6, 'created', $7, $8, $9)
RETURNING id, checkout_session_id, org_id, provider, provider_payment_id, amount, shop_amount, currency,
          state, sca_redirect_url, client_secret, failure_code, failure_message,
          authorized_at, succeeded_at, failed_at, hosted_checkout_url, provider_charge_ref,
          created_at, updated_at`

// InsertHostedPaymentIntent creates a payment intent for a provider-hosted
// checkout page (migration 0103).
//
// providerPaymentID is the HOSTED SESSION id (Stripe cs_…), not the pi_… —
// that is what every checkout.session.* webhook event identifies the payment
// by, and it is what GetPaymentIntentByProviderID must find when the webhook
// arrives. The pi_… is learned later from the webhook and lands in
// provider_charge_ref via UpdatePaymentIntentState.
//
// The row is born in the 'created' state; the hosted page has not been paid
// yet when this returns.
func (q *Queries) InsertHostedPaymentIntent(
	ctx context.Context,
	checkoutSessionID *uuid.UUID,
	orgID uuid.UUID,
	provider string,
	providerPaymentID string,
	amount int64,
	currency string,
	hostedCheckoutURL string,
	cfg PaymentConfigRef,
) (PaymentIntentRow, error) {
	row := q.db.QueryRow(ctx, insertHostedPaymentIntent,
		checkoutSessionID, orgID, provider, providerPaymentID, amount, currency,
		hostedCheckoutURL, cfg.id(), cfg.mode(),
	)
	return scanPaymentIntentRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// GetPaymentIntentByID
// ─────────────────────────────────────────────────────────────────────────────

const getPaymentIntentByID = `-- name: GetPaymentIntentByID :one
SELECT id, checkout_session_id, org_id, provider, provider_payment_id, amount, shop_amount, currency,
       state, sca_redirect_url, client_secret, failure_code, failure_message,
       authorized_at, succeeded_at, failed_at, hosted_checkout_url, provider_charge_ref,
       created_at, updated_at
FROM   payment_intents
WHERE  id = $1`

// GetPaymentIntentByID fetches a payment intent by its UUID primary key.
// Returns pgx.ErrNoRows when not found.
func (q *Queries) GetPaymentIntentByID(ctx context.Context, id uuid.UUID) (PaymentIntentRow, error) {
	row := q.db.QueryRow(ctx, getPaymentIntentByID, id)
	return scanPaymentIntentRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// GetPaymentIntentByIDForUpdate
// ─────────────────────────────────────────────────────────────────────────────

const getPaymentIntentByIDForUpdate = `-- name: GetPaymentIntentByIDForUpdate :one
SELECT id, checkout_session_id, org_id, provider, provider_payment_id, amount, shop_amount, currency,
       state, sca_redirect_url, client_secret, failure_code, failure_message,
       authorized_at, succeeded_at, failed_at, hosted_checkout_url, provider_charge_ref,
       created_at, updated_at
FROM   payment_intents
WHERE  id = $1
FOR UPDATE`

// GetPaymentIntentByIDForUpdate is the row-locking variant of GetPaymentIntentByID.
// It acquires a FOR UPDATE lock on the payment_intents row so that concurrent
// refund creation and approval transactions are serialized against one another.
// This prevents the double-refund and over-refund race conditions described in
// feature #361. MUST be called inside a transaction; the lock releases on
// commit or rollback.
func (q *Queries) GetPaymentIntentByIDForUpdate(ctx context.Context, id uuid.UUID) (PaymentIntentRow, error) {
	row := q.db.QueryRow(ctx, getPaymentIntentByIDForUpdate, id)
	return scanPaymentIntentRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// GetPaymentIntentByProviderID
// ─────────────────────────────────────────────────────────────────────────────

const getPaymentIntentByProviderID = `-- name: GetPaymentIntentByProviderID :one
SELECT id, checkout_session_id, org_id, provider, provider_payment_id, amount, shop_amount, currency,
       state, sca_redirect_url, client_secret, failure_code, failure_message,
       authorized_at, succeeded_at, failed_at, hosted_checkout_url, provider_charge_ref,
       created_at, updated_at
FROM   payment_intents
WHERE  provider_payment_id = $1`

// GetPaymentIntentByProviderID fetches a payment intent by the provider's
// own payment identifier (e.g. Stripe's pi_… string).
// Used by webhook handlers that receive events keyed by provider ID.
// Returns pgx.ErrNoRows when not found.
func (q *Queries) GetPaymentIntentByProviderID(ctx context.Context, providerPaymentID string) (PaymentIntentRow, error) {
	row := q.db.QueryRow(ctx, getPaymentIntentByProviderID, providerPaymentID)
	return scanPaymentIntentRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// ListPaymentIntentsByCheckout
// ─────────────────────────────────────────────────────────────────────────────

const listPaymentIntentsByCheckout = `-- name: ListPaymentIntentsByCheckout :many
SELECT id, checkout_session_id, org_id, provider, provider_payment_id, amount, shop_amount, currency,
       state, sca_redirect_url, client_secret, failure_code, failure_message,
       authorized_at, succeeded_at, failed_at, hosted_checkout_url, provider_charge_ref,
       created_at, updated_at
FROM   payment_intents
WHERE  checkout_session_id = $1
ORDER BY created_at DESC, id DESC`

// ListPaymentIntentsByCheckout returns all payment intents linked to the given
// checkout session, newest first. A single checkout session may have multiple
// payment intents when the customer retries after a failure.
func (q *Queries) ListPaymentIntentsByCheckout(ctx context.Context, checkoutSessionID uuid.UUID) ([]PaymentIntentRow, error) {
	rows, err := q.db.Query(ctx, listPaymentIntentsByCheckout, checkoutSessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var intents []PaymentIntentRow
	for rows.Next() {
		r, err := scanPaymentIntentRow(rows)
		if err != nil {
			return nil, err
		}
		intents = append(intents, r)
	}
	return intents, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// UpdatePaymentIntentState
// ─────────────────────────────────────────────────────────────────────────────

const updatePaymentIntentState = `-- name: UpdatePaymentIntentState :one
UPDATE payment_intents
SET    state               = $2,
       updated_at          = now(),
       sca_redirect_url    = COALESCE($3, sca_redirect_url),
       client_secret       = COALESCE($4, client_secret),
       authorized_at       = CASE WHEN $2 = 'authorized' THEN now() ELSE authorized_at END,
       succeeded_at        = CASE WHEN $2 = 'succeeded'  THEN now() ELSE succeeded_at  END,
       failed_at           = CASE WHEN $2 = 'failed'     THEN now() ELSE failed_at     END,
       failure_code        = CASE WHEN $2 IN ('failed', 'manual_review') THEN COALESCE($5, failure_code)    ELSE failure_code    END,
       failure_message     = CASE WHEN $2 IN ('failed', 'manual_review') THEN COALESCE($6, failure_message) ELSE failure_message END,
       provider_payment_id = COALESCE(provider_payment_id, $7),
       provider_charge_ref = COALESCE(provider_charge_ref, $8)
WHERE  id = $1 AND ($9::text IS NULL OR state = $9)
RETURNING id, checkout_session_id, org_id, provider, provider_payment_id, amount, shop_amount, currency,
          state, sca_redirect_url, client_secret, failure_code, failure_message,
          authorized_at, succeeded_at, failed_at, hosted_checkout_url, provider_charge_ref,
          created_at, updated_at`

// UpdatePaymentIntentState advances a payment intent to a new state.
//
// Optional parameters:
//   - scaRedirectURL: set when transitioning to requires_action to supply the 3DS URL
//   - clientSecret:   set when transitioning to requires_action to supply the SDK secret
//   - failureCode:    set when transitioning to failed or manual_review (the reason)
//   - failureMessage: set with failureCode, human-readable
//   - providerPaymentID: set on first provider callback if not supplied at creation time
//   - providerChargeRef: the pi_… behind a hosted checkout session (migration
//     0103), learned from the webhook; the first non-NULL value wins
//
// Nil values for optional parameters preserve the existing column values.
// Returns pgx.ErrNoRows when the payment intent does not exist.
func (q *Queries) UpdatePaymentIntentState(
	ctx context.Context,
	id uuid.UUID,
	newState string,
	scaRedirectURL *string,
	clientSecret *string,
	failureCode *string,
	failureMessage *string,
	providerPaymentID *string,
	providerChargeRef *string,
) (PaymentIntentRow, error) {
	row := q.db.QueryRow(ctx, updatePaymentIntentState,
		id, newState, scaRedirectURL, clientSecret, failureCode, failureMessage,
		providerPaymentID, providerChargeRef, nil,
	)
	return scanPaymentIntentRow(row)
}

// UpdatePaymentIntentStateGuarded returns pgx.ErrNoRows if the state changed
// since the operator's transition was validated.
func (q *Queries) UpdatePaymentIntentStateGuarded(ctx context.Context, id uuid.UUID, expected, target string,
	scaRedirectURL, clientSecret, failureCode, failureMessage, providerPaymentID, providerChargeRef *string,
) (PaymentIntentRow, error) {
	return scanPaymentIntentRow(q.db.QueryRow(ctx, updatePaymentIntentState, id, target,
		scaRedirectURL, clientSecret, failureCode, failureMessage, providerPaymentID, providerChargeRef, expected))
}

// ─────────────────────────────────────────────────────────────────────────────
// InsertPaymentIntentEvent
// ─────────────────────────────────────────────────────────────────────────────

const insertPaymentIntentEvent = `-- name: InsertPaymentIntentEvent :one
INSERT INTO payment_intent_events (
    payment_intent_id, provider_payment_id, event_type, event_payload, resulting_state
)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (provider_payment_id, event_type) DO NOTHING
RETURNING id, payment_intent_id, provider_payment_id, event_type, event_payload,
          resulting_state, processed_at`

// InsertPaymentIntentEvent records a processed provider webhook event for
// idempotency. Returns pgx.ErrNoRows (and nil event) when the
// (provider_payment_id, event_type) pair already exists in the table — the
// caller should treat this as a duplicate delivery and return 200/204 without
// reprocessing the event.
//
// Pass eventPayload = nil when no raw payload needs to be stored.
// Pass resultingState = nil when the event does not trigger a state transition.
func (q *Queries) InsertPaymentIntentEvent(
	ctx context.Context,
	paymentIntentID uuid.UUID,
	providerPaymentID string,
	eventType string,
	eventPayload []byte,
	resultingState *string,
) (PaymentIntentEventRow, error) {
	row := q.db.QueryRow(ctx, insertPaymentIntentEvent,
		paymentIntentID, providerPaymentID, eventType, eventPayload, resultingState,
	)
	return scanPaymentIntentEventRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// GetPaymentIntentEvent
// ─────────────────────────────────────────────────────────────────────────────

const getPaymentIntentEvent = `-- name: GetPaymentIntentEvent :one
SELECT id, payment_intent_id, provider_payment_id, event_type, event_payload,
       resulting_state, processed_at
FROM   payment_intent_events
WHERE  provider_payment_id = $1
  AND  event_type          = $2`

// GetPaymentIntentEvent fetches a previously processed webhook event by
// (provider_payment_id, event_type). Returns pgx.ErrNoRows when not found —
// i.e. the event has not been processed yet.
func (q *Queries) GetPaymentIntentEvent(
	ctx context.Context,
	providerPaymentID string,
	eventType string,
) (PaymentIntentEventRow, error) {
	row := q.db.QueryRow(ctx, getPaymentIntentEvent, providerPaymentID, eventType)
	return scanPaymentIntentEventRow(row)
}
