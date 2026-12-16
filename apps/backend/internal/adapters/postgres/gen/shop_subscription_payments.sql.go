// Hand-maintained typed query wrappers; follow sqlc output conventions.
// source: payment attempts, saved cards and card requests of a shop
// subscription (migrations 0246-0247; spec
// 08_architecture/73_shop_subscription_execution_ru.md sections 3.3, 3.9,
// stage S2). No query here reads or writes a card token in the clear: only
// token_sealed (secretbox) and token_fingerprint (HMAC) are stored.

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ─────────────────────────────────────────────────────────────────────────────
// Payment attempts (shop_subscription_charges)
// ─────────────────────────────────────────────────────────────────────────────

// ShopSubscriptionChargeRow is one shop_subscription_charges row. Its ID is
// the order reference the provider knows the attempt by.
type ShopSubscriptionChargeRow struct {
	ID                uuid.UUID  `json:"id"`
	CycleID           uuid.UUID  `json:"cycle_id"`
	AttemptNo         int16      `json:"attempt_no"`
	LifecycleNo       int32      `json:"lifecycle_no"`
	Kind              string     `json:"kind"`
	CardID            *uuid.UUID `json:"card_id"`
	PaymentIntentID   uuid.UUID  `json:"payment_intent_id"`
	ShopOrderID       uuid.UUID  `json:"shop_order_id"`
	State             string     `json:"state"`
	DispatchDeadline  *time.Time `json:"dispatch_deadline"`
	DispatchedAt      *time.Time `json:"dispatched_at"`
	RevokeRequestedAt *time.Time `json:"revoke_requested_at"`
	ErrorCode         *int32     `json:"error_code"`
	DeclineCode       *string    `json:"decline_code"`
	DeclineReason     *string    `json:"decline_reason"`
	Retryable         *bool      `json:"retryable"`
	CardInvalid       bool       `json:"card_invalid"`
	NextCheckAt       *time.Time `json:"next_check_at"`
	WatchUntil        *time.Time `json:"watch_until"`
	CreatedAt         time.Time  `json:"created_at"`
	FinishedAt        *time.Time `json:"finished_at"`
}

const shopSubscriptionChargeColumns = `id, cycle_id, attempt_no, lifecycle_no, kind, card_id, payment_intent_id,
       shop_order_id, state, dispatch_deadline, dispatched_at, revoke_requested_at, error_code, decline_code,
       decline_reason, retryable, card_invalid, next_check_at, watch_until, created_at, finished_at`

func scanShopSubscriptionChargeRow(row interface{ Scan(dest ...any) error }) (ShopSubscriptionChargeRow, error) {
	var c ShopSubscriptionChargeRow
	err := row.Scan(&c.ID, &c.CycleID, &c.AttemptNo, &c.LifecycleNo, &c.Kind, &c.CardID, &c.PaymentIntentID,
		&c.ShopOrderID, &c.State, &c.DispatchDeadline, &c.DispatchedAt, &c.RevokeRequestedAt, &c.ErrorCode,
		&c.DeclineCode, &c.DeclineReason, &c.Retryable, &c.CardInvalid, &c.NextCheckAt, &c.WatchUntil,
		&c.CreatedAt, &c.FinishedAt)
	return c, err
}

// InsertShopSubscriptionChargeParams is a new attempt. ID is chosen by the
// caller: it is also the payment intent's provider_payment_id, written first.
type InsertShopSubscriptionChargeParams struct {
	ID              uuid.UUID
	CycleID         uuid.UUID
	LifecycleNo     int32
	Kind            string
	CardID          *uuid.UUID
	PaymentIntentID uuid.UUID
	ShopOrderID     uuid.UUID
	State           string
}

const insertShopSubscriptionCharge = `-- name: InsertShopSubscriptionCharge :one
INSERT INTO shop_subscription_charges (id, cycle_id, attempt_no, lifecycle_no, kind, card_id,
                                       payment_intent_id, shop_order_id, state)
VALUES ($1, $2,
        (SELECT COALESCE(max(attempt_no), 0) + 1 FROM shop_subscription_charges WHERE cycle_id = $2),
        $3, $4, $5, $6, $7, $8)
RETURNING ` + shopSubscriptionChargeColumns

// InsertShopSubscriptionCharge records an attempt with the next attempt
// number of its cycle. The caller holds the cycle's lock, so the number is
// not raced; a second live attempt of the cycle is refused by
// shop_subscription_charges_live_uq (23505).
func (q *Queries) InsertShopSubscriptionCharge(ctx context.Context, p InsertShopSubscriptionChargeParams) (ShopSubscriptionChargeRow, error) {
	return scanShopSubscriptionChargeRow(q.db.QueryRow(ctx, insertShopSubscriptionCharge, p.ID, p.CycleID,
		p.LifecycleNo, p.Kind, p.CardID, p.PaymentIntentID, p.ShopOrderID, p.State))
}

// ShopSubscriptionLiveChargeStates are the states shop_subscription_charges_live_uq
// covers: at most one such attempt per cycle.
var ShopSubscriptionLiveChargeStates = []string{"prepared", "dispatched", "unknown", "succeeded", "link_creating",
	"link_open", "link_revoking", "refunded_before_confirm"}

const getLiveShopSubscriptionChargeOfCycleForUpdate = `-- name: GetLiveShopSubscriptionChargeOfCycleForUpdate :one
SELECT ` + shopSubscriptionChargeColumns + `
FROM   shop_subscription_charges
WHERE  cycle_id = $1
  AND  state IN ('prepared','dispatched','unknown','succeeded','link_creating','link_open','link_revoking',
                 'refunded_before_confirm')
FOR UPDATE`

// GetLiveShopSubscriptionChargeOfCycleForUpdate locks the one live (or
// succeeded) attempt of a cycle; pgx.ErrNoRows when there is none.
func (q *Queries) GetLiveShopSubscriptionChargeOfCycleForUpdate(ctx context.Context, cycleID uuid.UUID) (ShopSubscriptionChargeRow, error) {
	return scanShopSubscriptionChargeRow(q.db.QueryRow(ctx, getLiveShopSubscriptionChargeOfCycleForUpdate, cycleID))
}

const getShopSubscriptionChargeForUpdate = `-- name: GetShopSubscriptionChargeForUpdate :one
SELECT ` + shopSubscriptionChargeColumns + `
FROM   shop_subscription_charges
WHERE  id = $1 AND cycle_id = $2
FOR UPDATE`

// GetShopSubscriptionChargeForUpdate locks one attempt of a cycle.
func (q *Queries) GetShopSubscriptionChargeForUpdate(ctx context.Context, id, cycleID uuid.UUID) (ShopSubscriptionChargeRow, error) {
	return scanShopSubscriptionChargeRow(q.db.QueryRow(ctx, getShopSubscriptionChargeForUpdate, id, cycleID))
}

// ShopSubscriptionChargeRef names the cycle, subscription and organization
// of an attempt, read WITHOUT a lock so a caller can take the locks in the
// order of spec 73 §5.1.
type ShopSubscriptionChargeRef struct {
	ChargeID        uuid.UUID
	CycleID         uuid.UUID
	SubscriptionID  uuid.UUID
	OrgID           uuid.UUID
	PaymentIntentID uuid.UUID
	ShopOrderID     uuid.UUID
	Kind            string
}

const shopSubscriptionChargeRefColumns = `c.id, c.cycle_id, cy.subscription_id, s.org_id, c.payment_intent_id, c.shop_order_id, c.kind`

func scanShopSubscriptionChargeRef(row interface{ Scan(dest ...any) error }) (ShopSubscriptionChargeRef, error) {
	var r ShopSubscriptionChargeRef
	err := row.Scan(&r.ChargeID, &r.CycleID, &r.SubscriptionID, &r.OrgID, &r.PaymentIntentID, &r.ShopOrderID, &r.Kind)
	return r, err
}

const getShopSubscriptionChargeRefByIntent = `-- name: GetShopSubscriptionChargeRefByIntent :one
SELECT ` + shopSubscriptionChargeRefColumns + `
FROM   shop_subscription_charges c
JOIN   shop_subscription_cycles cy ON cy.id = c.cycle_id
JOIN   shop_subscriptions s ON s.id = cy.subscription_id
WHERE  c.payment_intent_id = $1`

// GetShopSubscriptionChargeRefByIntent finds the attempt a payment intent
// pays; pgx.ErrNoRows when the intent is not a subscription attempt's.
func (q *Queries) GetShopSubscriptionChargeRefByIntent(ctx context.Context, paymentIntentID uuid.UUID) (ShopSubscriptionChargeRef, error) {
	return scanShopSubscriptionChargeRef(q.db.QueryRow(ctx, getShopSubscriptionChargeRefByIntent, paymentIntentID))
}

const getShopSubscriptionChargeRef = `-- name: GetShopSubscriptionChargeRef :one
SELECT ` + shopSubscriptionChargeRefColumns + `
FROM   shop_subscription_charges c
JOIN   shop_subscription_cycles cy ON cy.id = c.cycle_id
JOIN   shop_subscriptions s ON s.id = cy.subscription_id
WHERE  c.id = $1 AND s.org_id = $2`

// GetShopSubscriptionChargeRef finds an attempt of an organization by id.
func (q *Queries) GetShopSubscriptionChargeRef(ctx context.Context, id, orgID uuid.UUID) (ShopSubscriptionChargeRef, error) {
	return scanShopSubscriptionChargeRef(q.db.QueryRow(ctx, getShopSubscriptionChargeRef, id, orgID))
}

const setShopSubscriptionChargeState = `-- name: SetShopSubscriptionChargeState :one
UPDATE shop_subscription_charges
SET    state = $3,
       finished_at = CASE WHEN $4::boolean THEN COALESCE(finished_at, now()) ELSE finished_at END
WHERE  id = $1 AND state = $2
RETURNING ` + shopSubscriptionChargeColumns

// SetShopSubscriptionChargeState moves an attempt from one state to another;
// pgx.ErrNoRows when it is no longer in `from`. finished stamps finished_at.
func (q *Queries) SetShopSubscriptionChargeState(ctx context.Context, id uuid.UUID, from, to string, finished bool) (ShopSubscriptionChargeRow, error) {
	return scanShopSubscriptionChargeRow(q.db.QueryRow(ctx, setShopSubscriptionChargeState, id, from, to, finished))
}

// shopSubscriptionMoneyInSQL is the one rule "money arrived for this attempt
// and is still in" over an attempt aliased x: paid, paid and refunded at the
// provider before arena confirmed it (waiting for the operator), or paid
// late — unless that late money was given back (the operator's refund keyed
// sub_late:<attempt>, or sub_late:<attempt>:<n> for a refund made again after
// one that moved no money, not rejected or failed, or the attempt's order refunded
// in full). Refunded late money no longer holds its month (S5 delta review).
const shopSubscriptionMoneyInSQL = `(x.state IN ('succeeded','refunded_before_confirm')
     OR (x.state = 'late_success'
         AND NOT EXISTS (SELECT 1 FROM refunds r
                         WHERE (r.idempotency_key = 'sub_late:' || x.id::text OR starts_with(r.idempotency_key, 'sub_late:' || x.id::text || ':'))
                           AND r.state NOT IN ('rejected','failed'))
         AND NOT EXISTS (SELECT 1 FROM shop_orders lo WHERE lo.id = x.shop_order_id AND lo.status = 'refunded')))`

const shopSubscriptionCycleHasPaidCharge = `-- name: ShopSubscriptionCycleHasPaidCharge :one
SELECT EXISTS (SELECT 1 FROM shop_subscription_charges x
               WHERE x.cycle_id = $1 AND ` + shopSubscriptionMoneyInSQL + `)`

// ShopSubscriptionCycleHasPaidCharge tells whether money arrived for any
// attempt of a cycle and is still in (shopSubscriptionMoneyInSQL): paid,
// paid late and not given back, paid and refunded before confirmed.
func (q *Queries) ShopSubscriptionCycleHasPaidCharge(ctx context.Context, cycleID uuid.UUID) (bool, error) {
	var b bool
	err := q.db.QueryRow(ctx, shopSubscriptionCycleHasPaidCharge, cycleID).Scan(&b)
	return b, err
}

const creditShopSubscriptionCycle = `-- name: CreditShopSubscriptionCycle :execrows
UPDATE shop_subscription_cycles SET credited_charge_id = $2, updated_at = now()
WHERE  id = $1 AND credited_charge_id IS NULL`

// CreditShopSubscriptionCycle names the attempt that paid a cycle; false when
// another attempt is already credited (a cycle is paid once).
func (q *Queries) CreditShopSubscriptionCycle(ctx context.Context, cycleID, chargeID uuid.UUID) (bool, error) {
	tag, err := q.db.Exec(ctx, creditShopSubscriptionCycle, cycleID, chargeID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

const getShopSubscriptionItemSetByID = `-- name: GetShopSubscriptionItemSetByID :one
SELECT ` + shopSubscriptionItemSetColumns + `
FROM   shop_subscription_item_sets
WHERE  id = $1 AND subscription_id = $2`

// GetShopSubscriptionItemSetByID reads a box version of a subscription (the
// one a cycle pinned).
func (q *Queries) GetShopSubscriptionItemSetByID(ctx context.Context, id, subscriptionID uuid.UUID) (ShopSubscriptionItemSetRow, error) {
	return scanShopSubscriptionItemSetRow(q.db.QueryRow(ctx, getShopSubscriptionItemSetByID, id, subscriptionID))
}

const getShopSubscriptionAddressByID = `-- name: GetShopSubscriptionAddressByID :one
SELECT ` + shopSubscriptionAddressColumns + `
FROM   shop_subscription_addresses
WHERE  id = $1 AND subscription_id = $2`

// GetShopSubscriptionAddressByID reads an address version of a subscription
// (the one a cycle pinned).
func (q *Queries) GetShopSubscriptionAddressByID(ctx context.Context, id, subscriptionID uuid.UUID) (ShopSubscriptionAddressRow, error) {
	return scanShopSubscriptionAddressRow(q.db.QueryRow(ctx, getShopSubscriptionAddressByID, id, subscriptionID))
}

const setShopSubscriptionPaymentMode = `-- name: SetShopSubscriptionPaymentMode :execrows
UPDATE shop_subscriptions SET payment_mode = $2, version = version + 1, updated_at = now()
WHERE  id = $1 AND payment_mode <> $2`

// SetShopSubscriptionPaymentMode switches how the next cycles are paid
// (token or link); false when the mode was already that. The caller holds
// the subscription's lock.
func (q *Queries) SetShopSubscriptionPaymentMode(ctx context.Context, id uuid.UUID, mode string) (bool, error) {
	tag, err := q.db.Exec(ctx, setShopSubscriptionPaymentMode, id, mode)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Saved cards (shop_subscription_cards)
// ─────────────────────────────────────────────────────────────────────────────

// ShopSubscriptionCardRow is one shop_subscription_cards row. TokenSealed is
// the secretbox value; it is never printed (see the String method).
type ShopSubscriptionCardRow struct {
	ID               uuid.UUID `json:"id"`
	OrgID            uuid.UUID `json:"org_id"`
	SubscriptionID   uuid.UUID `json:"subscription_id"`
	Provider         string    `json:"provider"`
	ProviderConfigID uuid.UUID `json:"provider_config_id"`
	TokenSealed      string    `json:"-"`
	TokenFingerprint string    `json:"-"`
	CardMask         string    `json:"card_mask"`
	CardBrand        string    `json:"card_brand"`
	CardExp          string    `json:"card_exp"`
	ForeignCard      bool      `json:"foreign_card"`
	TestMode         bool      `json:"test_mode"`
	State            string    `json:"state"`
	Source           string    `json:"source"`
	SourceOrderRef   string    `json:"source_order_ref"`
	CreatedAt        time.Time `json:"created_at"`
	StateChangedAt   time.Time `json:"state_changed_at"`
}

const shopSubscriptionCardColumns = `id, org_id, subscription_id, provider, provider_config_id, token_sealed,
       token_fingerprint, card_mask, card_brand, card_exp, foreign_card, test_mode, state, source,
       source_order_ref, created_at, state_changed_at`

func scanShopSubscriptionCardRow(row interface{ Scan(dest ...any) error }) (ShopSubscriptionCardRow, error) {
	var c ShopSubscriptionCardRow
	err := row.Scan(&c.ID, &c.OrgID, &c.SubscriptionID, &c.Provider, &c.ProviderConfigID, &c.TokenSealed,
		&c.TokenFingerprint, &c.CardMask, &c.CardBrand, &c.CardExp, &c.ForeignCard, &c.TestMode, &c.State,
		&c.Source, &c.SourceOrderRef, &c.CreatedAt, &c.StateChangedAt)
	return c, err
}

// InsertShopSubscriptionCardParams is a new saved card (sealed token only).
type InsertShopSubscriptionCardParams struct {
	OrgID            uuid.UUID
	SubscriptionID   uuid.UUID
	Provider         string
	ProviderConfigID uuid.UUID
	TokenSealed      string
	TokenFingerprint string
	CardMask         string
	CardBrand        string
	CardExp          string
	ForeignCard      bool
	TestMode         bool
	State            string
	Source           string
	SourceOrderRef   string
}

const insertShopSubscriptionCard = `-- name: InsertShopSubscriptionCard :one
INSERT INTO shop_subscription_cards (org_id, subscription_id, provider, provider_config_id, token_sealed,
                                     token_fingerprint, card_mask, card_brand, card_exp, foreign_card,
                                     test_mode, state, source, source_order_ref)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
RETURNING ` + shopSubscriptionCardColumns

// InsertShopSubscriptionCard saves a card. One active and one pending card per
// subscription at most (partial unique indexes); the caller retires the
// earlier one first.
func (q *Queries) InsertShopSubscriptionCard(ctx context.Context, p InsertShopSubscriptionCardParams) (ShopSubscriptionCardRow, error) {
	return scanShopSubscriptionCardRow(q.db.QueryRow(ctx, insertShopSubscriptionCard, p.OrgID, p.SubscriptionID,
		p.Provider, p.ProviderConfigID, p.TokenSealed, p.TokenFingerprint, p.CardMask, p.CardBrand, p.CardExp,
		p.ForeignCard, p.TestMode, p.State, p.Source, p.SourceOrderRef))
}

const getShopSubscriptionCardInStateForUpdate = `-- name: GetShopSubscriptionCardInStateForUpdate :one
SELECT ` + shopSubscriptionCardColumns + `
FROM   shop_subscription_cards
WHERE  subscription_id = $1 AND state = $2
FOR UPDATE`

// GetShopSubscriptionCardInStateForUpdate locks the active (or the pending)
// card of a subscription; pgx.ErrNoRows when there is none.
func (q *Queries) GetShopSubscriptionCardInStateForUpdate(ctx context.Context, subscriptionID uuid.UUID, state string) (ShopSubscriptionCardRow, error) {
	return scanShopSubscriptionCardRow(q.db.QueryRow(ctx, getShopSubscriptionCardInStateForUpdate, subscriptionID, state))
}

const getShopSubscriptionCardInState = `-- name: GetShopSubscriptionCardInState :one
SELECT ` + shopSubscriptionCardColumns + `
FROM   shop_subscription_cards
WHERE  subscription_id = $1 AND state = $2`

// GetShopSubscriptionCardInState reads the active (or the pending) card of a
// subscription without a lock (the buyer's page); pgx.ErrNoRows when there is
// none.
func (q *Queries) GetShopSubscriptionCardInState(ctx context.Context, subscriptionID uuid.UUID, state string) (ShopSubscriptionCardRow, error) {
	return scanShopSubscriptionCardRow(q.db.QueryRow(ctx, getShopSubscriptionCardInState, subscriptionID, state))
}

const shopSubscriptionCardFromSource = `-- name: ShopSubscriptionCardFromSource :one
SELECT EXISTS (SELECT 1 FROM shop_subscription_cards WHERE subscription_id = $1 AND source_order_ref = $2)`

// ShopSubscriptionCardFromSource tells whether a card was already saved from
// that payment or capture reference (a replayed job or webhook saves nothing).
func (q *Queries) ShopSubscriptionCardFromSource(ctx context.Context, subscriptionID uuid.UUID, sourceOrderRef string) (bool, error) {
	var b bool
	err := q.db.QueryRow(ctx, shopSubscriptionCardFromSource, subscriptionID, sourceOrderRef).Scan(&b)
	return b, err
}

const setShopSubscriptionCardState = `-- name: SetShopSubscriptionCardState :exec
UPDATE shop_subscription_cards SET state = $2, state_changed_at = now() WHERE id = $1`

// SetShopSubscriptionCardState moves a card (replaced, invalid, deleted,
// active); the caller holds its lock.
func (q *Queries) SetShopSubscriptionCardState(ctx context.Context, id uuid.UUID, state string) error {
	_, err := q.db.Exec(ctx, setShopSubscriptionCardState, id, state)
	return err
}

// ─────────────────────────────────────────────────────────────────────────────
// Card requests (shop_subscription_card_requests)
// ─────────────────────────────────────────────────────────────────────────────

// ShopSubscriptionCardRequestRow is one capture page opened for a new card.
// Its ID is the order reference of the capture page.
type ShopSubscriptionCardRequestRow struct {
	ID             uuid.UUID `json:"id"`
	OrgID          uuid.UUID `json:"org_id"`
	SubscriptionID uuid.UUID `json:"subscription_id"`
	State          string    `json:"state"`
	ExpiresAt      time.Time `json:"expires_at"`
	CreatedAt      time.Time `json:"created_at"`
}

const shopSubscriptionCardRequestColumns = `id, org_id, subscription_id, state, expires_at, created_at`

func scanShopSubscriptionCardRequestRow(row interface{ Scan(dest ...any) error }) (ShopSubscriptionCardRequestRow, error) {
	var r ShopSubscriptionCardRequestRow
	err := row.Scan(&r.ID, &r.OrgID, &r.SubscriptionID, &r.State, &r.ExpiresAt, &r.CreatedAt)
	return r, err
}

const insertShopSubscriptionCardRequest = `-- name: InsertShopSubscriptionCardRequest :one
INSERT INTO shop_subscription_card_requests (org_id, subscription_id, state, expires_at)
VALUES ($1, $2, 'open', $3)
RETURNING ` + shopSubscriptionCardRequestColumns

// InsertShopSubscriptionCardRequest opens a request for a new card; its id is
// the reference of the capture page.
func (q *Queries) InsertShopSubscriptionCardRequest(ctx context.Context, orgID, subscriptionID uuid.UUID, expiresAt time.Time) (ShopSubscriptionCardRequestRow, error) {
	return scanShopSubscriptionCardRequestRow(q.db.QueryRow(ctx, insertShopSubscriptionCardRequest, orgID, subscriptionID, expiresAt))
}

const getShopSubscriptionCardRequest = `-- name: GetShopSubscriptionCardRequest :one
SELECT ` + shopSubscriptionCardRequestColumns + `
FROM   shop_subscription_card_requests
WHERE  id = $1 AND org_id = $2`

// GetShopSubscriptionCardRequest reads a card request of an organization
// WITHOUT a lock; pgx.ErrNoRows for an unknown id or another organization's.
func (q *Queries) GetShopSubscriptionCardRequest(ctx context.Context, id, orgID uuid.UUID) (ShopSubscriptionCardRequestRow, error) {
	return scanShopSubscriptionCardRequestRow(q.db.QueryRow(ctx, getShopSubscriptionCardRequest, id, orgID))
}

const getShopSubscriptionCardRequestForUpdate = `-- name: GetShopSubscriptionCardRequestForUpdate :one
SELECT ` + shopSubscriptionCardRequestColumns + `
FROM   shop_subscription_card_requests
WHERE  id = $1 AND org_id = $2 AND subscription_id = $3
FOR UPDATE`

// GetShopSubscriptionCardRequestForUpdate locks a card request after its
// subscription.
func (q *Queries) GetShopSubscriptionCardRequestForUpdate(ctx context.Context, id, orgID, subscriptionID uuid.UUID) (ShopSubscriptionCardRequestRow, error) {
	return scanShopSubscriptionCardRequestRow(q.db.QueryRow(ctx, getShopSubscriptionCardRequestForUpdate, id, orgID, subscriptionID))
}

const setShopSubscriptionCardRequestState = `-- name: SetShopSubscriptionCardRequestState :exec
UPDATE shop_subscription_card_requests SET state = $2 WHERE id = $1`

// SetShopSubscriptionCardRequestState closes a card request (captured,
// expired); the caller holds its lock.
func (q *Queries) SetShopSubscriptionCardRequestState(ctx context.Context, id uuid.UUID, state string) error {
	_, err := q.db.Exec(ctx, setShopSubscriptionCardRequestState, id, state)
	return err
}
