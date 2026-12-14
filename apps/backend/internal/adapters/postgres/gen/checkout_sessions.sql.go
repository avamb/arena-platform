// Hand-maintained typed query wrapper; follows sqlc output conventions.
// Run `make sqlc-generate` (requires sqlc >= v1.26) to regenerate from source.
// source: checkout_sessions.sql

package gen

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// ─────────────────────────────────────────────────────────────────────────────
// CheckoutSessionRow — shared result type for all checkout_sessions queries
// ─────────────────────────────────────────────────────────────────────────────

// CheckoutSessionRow is the result type returned by all checkout_sessions queries.
//
// State machine: created → pricing_confirmed → completed | abandoned | expired
// payment_started and manual_review are intermediate states.
//
// Pricing snapshot columns (Subtotal … Total, Currency) are nil until the
// pricing_confirmed transition fires.  PromoCodeID is nil when no promo was used.
// PaymentIntentID / PaymentProvider are nil until the payment_started transition.
//
// Terminal-state timestamp columns are nil until the respective state is entered.
type CheckoutSessionRow struct {
	ID              uuid.UUID  `json:"id"`
	OrgID           uuid.UUID  `json:"org_id"`
	ChannelID       uuid.UUID  `json:"channel_id"`
	ReservationID   uuid.UUID  `json:"reservation_id"`
	UserID          *uuid.UUID `json:"user_id"`
	State           string     `json:"state"`
	Subtotal        *int64     `json:"subtotal"`          // nil until pricing_confirmed
	Discount        *int64     `json:"discount"`          // nil until pricing_confirmed
	PlatformFee     *int64     `json:"platform_fee"`      // nil until pricing_confirmed
	ProviderFee     *int64     `json:"provider_fee"`      // nil until pricing_confirmed
	Tax             *int64     `json:"tax"`               // nil until pricing_confirmed
	Total           *int64     `json:"total"`             // nil until pricing_confirmed
	Currency        *string    `json:"currency"`          // nil until pricing_confirmed
	PromoCodeID     *uuid.UUID `json:"promo_code_id"`     // nil when no promo applied
	PaymentIntentID *string    `json:"payment_intent_id"` // nil until payment_started
	PaymentProvider *string    `json:"payment_provider"`  // nil until payment_started
	CompletedAt     *time.Time `json:"completed_at"`
	AbandonedAt     *time.Time `json:"abandoned_at"`
	ExpiredAt       *time.Time `json:"expired_at"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	CheckoutToken   string     `json:"checkout_token"`
	// BuyerLocale is the language the buyer used at checkout (migration
	// 0105), validated against templates.SupportedLocales before it was
	// stored. NULL means not stated — a gateway sale, or a caller that sent
	// nothing — and ticket delivery then falls back to English.
	BuyerLocale *string `json:"buyer_locale"`
	// Attribution is the cleaned touch json (migration 0167, spec 43 section 3):
	// the sales-link ref and utm fields the buyer arrived with. '{}' when none.
	Attribution json.RawMessage `json:"attribution"`
}

// scanCheckoutSessionRow scans a single checkout_sessions row.
func scanCheckoutSessionRow(row interface {
	Scan(dest ...any) error
}) (CheckoutSessionRow, error) {
	var cs CheckoutSessionRow
	err := row.Scan(
		&cs.ID,
		&cs.OrgID,
		&cs.ChannelID,
		&cs.ReservationID,
		&cs.UserID,
		&cs.State,
		&cs.Subtotal,
		&cs.Discount,
		&cs.PlatformFee,
		&cs.ProviderFee,
		&cs.Tax,
		&cs.Total,
		&cs.Currency,
		&cs.PromoCodeID,
		&cs.PaymentIntentID,
		&cs.PaymentProvider,
		&cs.CompletedAt,
		&cs.AbandonedAt,
		&cs.ExpiredAt,
		&cs.CreatedAt,
		&cs.UpdatedAt,
		&cs.CheckoutToken,
		&cs.BuyerLocale,
		&cs.Attribution,
	)
	return cs, err
}

const selectCheckoutSessionColumns = `id, org_id, channel_id, reservation_id, user_id,
       state, subtotal, discount, platform_fee, provider_fee, tax, total, currency,
       promo_code_id, payment_intent_id, payment_provider,
       completed_at, abandoned_at, expired_at, created_at, updated_at,
       checkout_token, buyer_locale, attribution`

// ─────────────────────────────────────────────────────────────────────────────
// InsertCheckoutSession
// ─────────────────────────────────────────────────────────────────────────────

const insertCheckoutSession = `-- name: InsertCheckoutSession :one
INSERT INTO checkout_sessions (org_id, channel_id, reservation_id, user_id)
VALUES ($1, $2, $3, $4)
RETURNING ` + selectCheckoutSessionColumns

// InsertCheckoutSession creates a new checkout session in state 'created'.
// Pricing snapshot and payment fields are nil until later transitions.
// Returns the created row including the uuidv7 PK assigned by the database.
func (q *Queries) InsertCheckoutSession(
	ctx context.Context,
	orgID, channelID, reservationID uuid.UUID,
	userID *uuid.UUID,
) (CheckoutSessionRow, error) {
	row := q.db.QueryRow(ctx, insertCheckoutSession, orgID, channelID, reservationID, userID)
	return scanCheckoutSessionRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// InsertCheckoutSessionWithToken
// ─────────────────────────────────────────────────────────────────────────────

const insertCheckoutSessionWithToken = `-- name: InsertCheckoutSessionWithToken :one
INSERT INTO checkout_sessions (org_id, channel_id, reservation_id, user_id, checkout_token, buyer_locale, attribution)
VALUES ($1, $2, $3, $4, $5, $6, COALESCE($7::jsonb, '{}'::jsonb))
RETURNING ` + selectCheckoutSessionColumns

// InsertCheckoutSessionWithToken creates a new checkout session in state 'created'
// with an explicitly supplied checkout_token (minted by the caller via crypto/rand).
// This is used by the public feed checkout start endpoint (feature #318, WID-0a) so
// the token is known before the DB round-trip and can be returned to the widget.
//
// buyerLocale (migration 0105) is the language the buyer is checking out in,
// already validated against the shipped template locales. Pass nil when the
// caller has none — a Bil24 gateway sale, for instance — and ticket delivery
// falls back to English.
//
// attribution (migration 0167, spec 43 section 4.4) is the cleaned
// attribution object of the buyer (attribution.Attribution.JSON()). Pass nil
// or an empty slice when there is none: the column then holds '{}'.
func (q *Queries) InsertCheckoutSessionWithToken(
	ctx context.Context,
	orgID, channelID, reservationID uuid.UUID,
	userID *uuid.UUID,
	checkoutToken string,
	buyerLocale *string,
	attribution []byte,
) (CheckoutSessionRow, error) {
	var attr any
	if len(attribution) > 0 {
		attr = attribution
	}
	row := q.db.QueryRow(ctx, insertCheckoutSessionWithToken,
		orgID, channelID, reservationID, userID, checkoutToken, buyerLocale, attr)
	return scanCheckoutSessionRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// SetCheckoutSessionAttribution
// ─────────────────────────────────────────────────────────────────────────────

const setCheckoutSessionAttribution = `-- name: SetCheckoutSessionAttribution :exec
UPDATE checkout_sessions
SET    attribution = COALESCE($2::jsonb, '{}'::jsonb),
       updated_at  = now()
WHERE  id = $1`

// SetCheckoutSessionAttribution rewrites the attribution of one checkout
// session (spec 43 section 4.4). The Bil24 gateway calls it on a same-cart
// CREATE_ORDER_EXT re-send so the new checkout session carries the order's
// final, merged attribution. An empty attribution stores '{}'.
func (q *Queries) SetCheckoutSessionAttribution(ctx context.Context, id uuid.UUID, attribution []byte) error {
	var attr any
	if len(attribution) > 0 {
		attr = attribution
	}
	_, err := q.db.Exec(ctx, setCheckoutSessionAttribution, id, attr)
	return err
}

// ─────────────────────────────────────────────────────────────────────────────
// GetCheckoutBuyerLocaleByTicketID
// ─────────────────────────────────────────────────────────────────────────────

const getCheckoutBuyerLocaleByTicketID = `-- name: GetCheckoutBuyerLocaleByTicketID :one
SELECT cs.buyer_locale
FROM   tickets cs_t
JOIN   checkout_sessions cs ON cs.id = cs_t.checkout_session_id
WHERE  cs_t.id = $1`

// GetCheckoutBuyerLocaleByTicketID returns the language the buyer checked out
// in for the purchase that issued this ticket (migration 0105), or a nil
// pointer when the purchase never stated one.
//
// It exists for the delivery paths that hold a ticket id but not its checkout
// session — the complimentary enqueue and the admin resend — so both render
// the e-mail in the same language as the original ticket e-mail.
//
// Returns pgx.ErrNoRows when the ticket does not exist.
func (q *Queries) GetCheckoutBuyerLocaleByTicketID(ctx context.Context, ticketID uuid.UUID) (*string, error) {
	var locale *string
	err := q.db.QueryRow(ctx, getCheckoutBuyerLocaleByTicketID, ticketID).Scan(&locale)
	return locale, err
}

// ─────────────────────────────────────────────────────────────────────────────
// GetCheckoutSessionByID
// ─────────────────────────────────────────────────────────────────────────────

const getCheckoutSessionByID = `-- name: GetCheckoutSessionByID :one
SELECT ` + selectCheckoutSessionColumns + `
FROM   checkout_sessions
WHERE  id = $1`

// GetCheckoutSessionByID fetches a checkout session by its UUID.
// Returns pgx.ErrNoRows when not found.
func (q *Queries) GetCheckoutSessionByID(ctx context.Context, id uuid.UUID) (CheckoutSessionRow, error) {
	row := q.db.QueryRow(ctx, getCheckoutSessionByID, id)
	return scanCheckoutSessionRow(row)
}

// LockCheckoutSessionForPayment takes the checkout lock after payment intents.
func (q *Queries) LockCheckoutSessionForPayment(ctx context.Context, id uuid.UUID) (CheckoutSessionRow, error) {
	return scanCheckoutSessionRow(q.db.QueryRow(ctx, getCheckoutSessionByID+` FOR UPDATE`, id))
}

// ─────────────────────────────────────────────────────────────────────────────
// ConfirmCheckoutSession — created → pricing_confirmed
// ─────────────────────────────────────────────────────────────────────────────

const confirmCheckoutSession = `-- name: ConfirmCheckoutSession :one
UPDATE checkout_sessions
SET    state        = 'pricing_confirmed',
       subtotal     = $2,
       discount     = $3,
       platform_fee = $4,
       provider_fee = $5,
       tax          = $6,
       total        = $7,
       currency     = $8,
       promo_code_id = $9,
       updated_at   = now()
WHERE  id    = $1
  AND  state = 'created'
RETURNING ` + selectCheckoutSessionColumns

// ConfirmCheckoutSession transitions created → pricing_confirmed and stores
// the pricing snapshot.  Returns pgx.ErrNoRows when the session does not exist
// or is not in the 'created' state (transition guard).
func (q *Queries) ConfirmCheckoutSession(
	ctx context.Context,
	id uuid.UUID,
	subtotal, discount, platformFee, providerFee, tax, total int64,
	currency string,
	promoCodeID *uuid.UUID,
) (CheckoutSessionRow, error) {
	row := q.db.QueryRow(ctx, confirmCheckoutSession,
		id, subtotal, discount, platformFee, providerFee, tax, total, currency, promoCodeID,
	)
	return scanCheckoutSessionRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// CompleteCheckoutSession — pricing_confirmed → completed
// ─────────────────────────────────────────────────────────────────────────────

const completeCheckoutSession = `-- name: CompleteCheckoutSession :one
UPDATE checkout_sessions
SET    state             = 'completed',
       payment_intent_id = $2,
       payment_provider  = $3,
       completed_at      = now(),
       updated_at        = now()
WHERE  id    = $1
  AND  state = 'pricing_confirmed'
RETURNING ` + selectCheckoutSessionColumns

// CompleteCheckoutSession transitions pricing_confirmed → completed and records
// the payment intent reference.  Returns pgx.ErrNoRows when the session does not
// exist or is not in the 'pricing_confirmed' state.
func (q *Queries) CompleteCheckoutSession(
	ctx context.Context,
	id uuid.UUID,
	paymentIntentID, paymentProvider string,
) (CheckoutSessionRow, error) {
	row := q.db.QueryRow(ctx, completeCheckoutSession, id, paymentIntentID, paymentProvider)
	return scanCheckoutSessionRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// CompleteFreeCheckoutSession — pricing_confirmed (total=0) → completed
// ─────────────────────────────────────────────────────────────────────────────

const completeFreeCheckoutSession = `-- name: CompleteFreeCheckoutSession :one
UPDATE checkout_sessions
SET    state        = 'completed',
       completed_at = now(),
       updated_at   = now()
WHERE  id    = $1
  AND  state = 'pricing_confirmed'
  AND  total = 0
RETURNING ` + selectCheckoutSessionColumns

// CompleteFreeCheckoutSession transitions pricing_confirmed → completed for
// sessions with total = 0 (free tier or 100 %-off promo).
// No payment intent is required.
// Returns pgx.ErrNoRows when the session does not exist, is not
// 'pricing_confirmed', or has a non-zero total.
func (q *Queries) CompleteFreeCheckoutSession(ctx context.Context, id uuid.UUID) (CheckoutSessionRow, error) {
	row := q.db.QueryRow(ctx, completeFreeCheckoutSession, id)
	return scanCheckoutSessionRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// AbandonCheckoutSession — any non-terminal → abandoned
// ─────────────────────────────────────────────────────────────────────────────

const abandonCheckoutSession = `-- name: AbandonCheckoutSession :one
UPDATE checkout_sessions
SET    state        = 'abandoned',
       abandoned_at = now(),
       updated_at   = now()
WHERE  id    = $1
  AND  state NOT IN ('completed', 'abandoned', 'expired')
RETURNING ` + selectCheckoutSessionColumns

// AbandonCheckoutSession transitions any non-terminal state → abandoned.
// Returns pgx.ErrNoRows when the session does not exist or is already terminal.
func (q *Queries) AbandonCheckoutSession(ctx context.Context, id uuid.UUID) (CheckoutSessionRow, error) {
	row := q.db.QueryRow(ctx, abandonCheckoutSession, id)
	return scanCheckoutSessionRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// ExpireCheckoutSession — any non-terminal → expired
// ─────────────────────────────────────────────────────────────────────────────

const expireCheckoutSession = `-- name: ExpireCheckoutSession :one
UPDATE checkout_sessions
SET    state      = 'expired',
       expired_at = now(),
       updated_at = now()
WHERE  id    = $1
  AND  state NOT IN ('completed', 'abandoned', 'expired')
RETURNING ` + selectCheckoutSessionColumns

// ExpireCheckoutSession transitions any non-terminal state → expired.
// Called by the reservation TTL worker when it expires a reservation that
// has an associated checkout session.
// Returns pgx.ErrNoRows when the session does not exist or is already terminal.
func (q *Queries) ExpireCheckoutSession(ctx context.Context, id uuid.UUID) (CheckoutSessionRow, error) {
	row := q.db.QueryRow(ctx, expireCheckoutSession, id)
	return scanCheckoutSessionRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// MarkCheckoutSessionManualReview — any non-terminal → manual_review
// ─────────────────────────────────────────────────────────────────────────────

const markCheckoutSessionManualReview = `-- name: MarkCheckoutSessionManualReview :one
UPDATE checkout_sessions
SET    state      = 'manual_review',
       updated_at = now()
WHERE  id    = $1
  AND  state NOT IN ('completed', 'abandoned', 'expired')
RETURNING ` + selectCheckoutSessionColumns

// MarkCheckoutSessionManualReview parks a session for operator attention
// (spec §7.9: the Bil24 compat gateway's PAY_ORDER could not reacquire the
// expired hold, so money was taken on the site but the seats are gone).
// Returns pgx.ErrNoRows when the session does not exist or is already terminal.
func (q *Queries) MarkCheckoutSessionManualReview(ctx context.Context, id uuid.UUID) (CheckoutSessionRow, error) {
	row := q.db.QueryRow(ctx, markCheckoutSessionManualReview, id)
	return scanCheckoutSessionRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// ListCheckoutSessionsByReservation
// ─────────────────────────────────────────────────────────────────────────────

const listCheckoutSessionsByReservation = `-- name: ListCheckoutSessionsByReservation :many
SELECT ` + selectCheckoutSessionColumns + `
FROM   checkout_sessions
WHERE  reservation_id = $1
ORDER BY created_at DESC`

// ListCheckoutSessionsByReservation returns all checkout sessions linked to a
// given reservation, ordered by created_at DESC (most recent first).
// Used by the reservation expiry hook to cascade expiry to open sessions.
func (q *Queries) ListCheckoutSessionsByReservation(ctx context.Context, reservationID uuid.UUID) ([]CheckoutSessionRow, error) {
	rows, err := q.db.Query(ctx, listCheckoutSessionsByReservation, reservationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []CheckoutSessionRow
	for rows.Next() {
		cs, err := scanCheckoutSessionRow(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, cs)
	}
	return result, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// GetCheckoutSessionByToken
// ─────────────────────────────────────────────────────────────────────────────

const getCheckoutSessionByToken = `-- name: GetCheckoutSessionByToken :one
SELECT ` + selectCheckoutSessionColumns + `
FROM   checkout_sessions
WHERE  checkout_token = $1`

// GetCheckoutSessionByToken looks up a checkout session by its opaque checkout_token.
// Returns pgx.ErrNoRows when the token is not found.
func (q *Queries) GetCheckoutSessionByToken(ctx context.Context, token string) (CheckoutSessionRow, error) {
	row := q.db.QueryRow(ctx, getCheckoutSessionByToken, token)
	return scanCheckoutSessionRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// UpdateCheckoutSessionReservationAndReset (WID-0c #320)
// ─────────────────────────────────────────────────────────────────────────────

const updateCheckoutSessionReservationAndReset = `-- name: UpdateCheckoutSessionReservationAndReset :one
UPDATE checkout_sessions
SET    reservation_id = $2,
       state          = 'created',
       subtotal       = NULL,
       discount       = NULL,
       platform_fee   = NULL,
       provider_fee   = NULL,
       tax            = NULL,
       total          = NULL,
       currency       = NULL,
       promo_code_id  = NULL,
       updated_at     = now()
WHERE  id = $1
RETURNING ` + selectCheckoutSessionColumns

// UpdateCheckoutSessionReservationAndReset replaces the reservation pointer on a
// checkout session and resets all pricing snapshot columns back to NULL so the
// session can be re-confirmed against the new reservation.  Used by the
// WID-0c hold-expiry recovery endpoint (feature #320).
func (q *Queries) UpdateCheckoutSessionReservationAndReset(
	ctx context.Context,
	id uuid.UUID,
	reservationID uuid.UUID,
) (CheckoutSessionRow, error) {
	row := q.db.QueryRow(ctx, updateCheckoutSessionReservationAndReset, id, reservationID)
	return scanCheckoutSessionRow(row)
}
