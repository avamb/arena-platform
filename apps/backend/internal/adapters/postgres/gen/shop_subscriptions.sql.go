// Hand-maintained typed query wrappers; follow sqlc output conventions.
// source: shop subscriptions of migrations 0246-0248 (spec
// 08_architecture/73_shop_subscription_execution_ru.md section 3)

package gen

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ─────────────────────────────────────────────────────────────────────────────
// Plans
// ─────────────────────────────────────────────────────────────────────────────

// ShopSubscriptionPlanRow is one shop_subscription_plans row.
type ShopSubscriptionPlanRow struct {
	ID               uuid.UUID  `json:"id"`
	OrgID            uuid.UUID  `json:"org_id"`
	Slug             string     `json:"slug"`
	Title            string     `json:"title"`
	Description      string     `json:"description"`
	State            string     `json:"state"`
	Currency         string     `json:"currency"`
	Timezone         string     `json:"timezone"`
	BoxSizes         []int16    `json:"box_sizes"`
	Interval         string     `json:"interval"`
	ChargeHourLocal  int16      `json:"charge_hour_local"`
	ShippingFeeMinor int64      `json:"shipping_fee_minor"`
	MaxCycleMinor    int64      `json:"max_cycle_minor"`
	ShipCountries    []string   `json:"ship_countries"`
	MinAge           *int16     `json:"min_age"`
	GiftVariantID    *uuid.UUID `json:"gift_variant_id"`
	MaxSkipsPerYear  int16      `json:"max_skips_per_year"`
	SkipNoticeDays   int16      `json:"skip_notice_days"`
	RetryDays        []int16    `json:"retry_days"`
	LinkDays         int16      `json:"link_days"`
	TokenKeepDays    int16      `json:"token_keep_days"`
	ReceiptMode      string     `json:"receipt_mode"`
	TermsVersion     int32      `json:"terms_version"`
	TermsText        string     `json:"terms_text"`
	Version          int32      `json:"version"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

const shopSubscriptionPlanColumns = `id, org_id, slug, title, description, state, currency, timezone, box_sizes, interval,
       charge_hour_local, shipping_fee_minor, max_cycle_minor, ship_countries, min_age, gift_variant_id,
       max_skips_per_year, skip_notice_days, retry_days, link_days, token_keep_days, receipt_mode,
       terms_version, terms_text, version, created_at, updated_at`

func scanShopSubscriptionPlanRow(row interface{ Scan(dest ...any) error }) (ShopSubscriptionPlanRow, error) {
	var p ShopSubscriptionPlanRow
	err := row.Scan(&p.ID, &p.OrgID, &p.Slug, &p.Title, &p.Description, &p.State, &p.Currency, &p.Timezone,
		&p.BoxSizes, &p.Interval, &p.ChargeHourLocal, &p.ShippingFeeMinor, &p.MaxCycleMinor, &p.ShipCountries,
		&p.MinAge, &p.GiftVariantID, &p.MaxSkipsPerYear, &p.SkipNoticeDays, &p.RetryDays, &p.LinkDays,
		&p.TokenKeepDays, &p.ReceiptMode, &p.TermsVersion, &p.TermsText, &p.Version, &p.CreatedAt, &p.UpdatedAt)
	return p, err
}

// InsertShopSubscriptionPlanParams are the columns of a new plan. Zero or nil
// values take the column defaults: State draft, BoxSizes {3,6,12},
// ChargeHourLocal 10, ShipCountries {IL}, MaxSkipsPerYear 2 (a non-nil
// pointer sets any value, 0 included), SkipNoticeDays 3, RetryDays {2,4},
// LinkDays 5, TokenKeepDays 30, ReceiptMode allpay.
type InsertShopSubscriptionPlanParams struct {
	OrgID            uuid.UUID
	Slug             string
	Title            string
	Description      string
	State            string
	Currency         string
	Timezone         string
	BoxSizes         []int16
	ChargeHourLocal  int16
	ShippingFeeMinor int64
	MaxCycleMinor    int64
	ShipCountries    []string
	MinAge           *int16
	GiftVariantID    *uuid.UUID
	MaxSkipsPerYear  *int16
	SkipNoticeDays   *int16
	RetryDays        []int16
	LinkDays         int16
	TokenKeepDays    *int16
	ReceiptMode      string
	TermsText        string
}

const insertShopSubscriptionPlan = `-- name: InsertShopSubscriptionPlan :one
INSERT INTO shop_subscription_plans (org_id, slug, title, description, state, currency, timezone, box_sizes,
                                     charge_hour_local, shipping_fee_minor, max_cycle_minor, ship_countries,
                                     min_age, gift_variant_id, max_skips_per_year, skip_notice_days, retry_days,
                                     link_days, token_keep_days, receipt_mode, terms_text)
VALUES ($1, $2, $3, $4, COALESCE(NULLIF($5, ''), 'draft'), $6, $7, COALESCE($8::smallint[], '{3,6,12}'),
        COALESCE(NULLIF($9::smallint, 0), 10), $10, $11, COALESCE($12::text[], '{IL}'),
        $13, $14, COALESCE($15::smallint, 2), COALESCE($16::smallint, 3), COALESCE($17::smallint[], '{2,4}'),
        COALESCE(NULLIF($18::smallint, 0), 5), COALESCE($19::smallint, 30), COALESCE(NULLIF($20, ''), 'allpay'), $21)
RETURNING ` + shopSubscriptionPlanColumns

// InsertShopSubscriptionPlan creates a plan.
func (q *Queries) InsertShopSubscriptionPlan(ctx context.Context, p InsertShopSubscriptionPlanParams) (ShopSubscriptionPlanRow, error) {
	return scanShopSubscriptionPlanRow(q.db.QueryRow(ctx, insertShopSubscriptionPlan, p.OrgID, p.Slug, p.Title,
		p.Description, p.State, p.Currency, p.Timezone, p.BoxSizes, p.ChargeHourLocal, p.ShippingFeeMinor,
		p.MaxCycleMinor, p.ShipCountries, p.MinAge, p.GiftVariantID, p.MaxSkipsPerYear, p.SkipNoticeDays,
		p.RetryDays, p.LinkDays, p.TokenKeepDays, p.ReceiptMode, p.TermsText))
}

const getShopSubscriptionPlan = `-- name: GetShopSubscriptionPlan :one
SELECT ` + shopSubscriptionPlanColumns + `
FROM   shop_subscription_plans
WHERE  id = $1 AND org_id = $2`

// GetShopSubscriptionPlan reads one plan of an organization; pgx.ErrNoRows
// when it is not this organization's.
func (q *Queries) GetShopSubscriptionPlan(ctx context.Context, id, orgID uuid.UUID) (ShopSubscriptionPlanRow, error) {
	return scanShopSubscriptionPlanRow(q.db.QueryRow(ctx, getShopSubscriptionPlan, id, orgID))
}

// ShopSubscriptionPlanItemRow is one product variant a plan offers.
type ShopSubscriptionPlanItemRow struct {
	PlanID    uuid.UUID `json:"plan_id"`
	VariantID uuid.UUID `json:"variant_id"`
	Position  int32     `json:"position"`
}

const insertShopSubscriptionPlanItem = `-- name: InsertShopSubscriptionPlanItem :exec
INSERT INTO shop_subscription_plan_items (plan_id, variant_id, position) VALUES ($1, $2, $3)
ON CONFLICT (plan_id, variant_id) DO UPDATE SET position = EXCLUDED.position`

// InsertShopSubscriptionPlanItem adds a variant to a plan's list (or moves it).
func (q *Queries) InsertShopSubscriptionPlanItem(ctx context.Context, planID, variantID uuid.UUID, position int32) error {
	_, err := q.db.Exec(ctx, insertShopSubscriptionPlanItem, planID, variantID, position)
	return err
}

const listShopSubscriptionPlanItems = `-- name: ListShopSubscriptionPlanItems :many
SELECT plan_id, variant_id, position FROM shop_subscription_plan_items
WHERE  plan_id = $1
ORDER  BY position, variant_id`

// ListShopSubscriptionPlanItems lists the variants a plan offers, in order.
func (q *Queries) ListShopSubscriptionPlanItems(ctx context.Context, planID uuid.UUID) ([]ShopSubscriptionPlanItemRow, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionPlanItems, planID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionPlanItemRow
	for rows.Next() {
		var it ShopSubscriptionPlanItemRow
		if err := rows.Scan(&it.PlanID, &it.VariantID, &it.Position); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// Subscriptions
// ─────────────────────────────────────────────────────────────────────────────

// ShopSubscriptionRow is one shop_subscriptions row.
type ShopSubscriptionRow struct {
	ID                  uuid.UUID  `json:"id"`
	OrgID               uuid.UUID  `json:"org_id"`
	PlanID              uuid.UUID  `json:"plan_id"`
	Number              int32      `json:"number"`
	Status              string     `json:"status"`
	PaymentMode         string     `json:"payment_mode"`
	Currency            string     `json:"currency"`
	LifecycleNo         int32      `json:"lifecycle_no"`
	CustomerID          *uuid.UUID `json:"customer_id"`
	BuyerName           string     `json:"buyer_name"`
	BuyerEmail          string     `json:"buyer_email"`
	BuyerPhone          string     `json:"buyer_phone"`
	BuyerEmailNorm      string     `json:"buyer_email_norm"`
	Locale              string     `json:"locale"`
	AnchorDay           int16      `json:"anchor_day"`
	NextChargeAt        *time.Time `json:"next_charge_at"`
	CycleSeq            int32      `json:"cycle_seq"`
	AgeConfirmedAt      time.Time  `json:"age_confirmed_at"`
	AgeConfirmedMin     int16      `json:"age_confirmed_min"`
	ConsentAt           time.Time  `json:"consent_at"`
	ConsentTermsVersion int32      `json:"consent_terms_version"`
	ConsentTextSHA256   string     `json:"consent_text_sha256"`
	ConsentIPHash       string     `json:"consent_ip_hash"`
	LinkEpoch           int32      `json:"link_epoch"`
	PauseReason         *string    `json:"pause_reason"`
	CancelNoticeAt      *time.Time `json:"cancel_notice_at"`
	CancelRecordedAt    *time.Time `json:"cancel_recorded_at"`
	CancelChannel       *string    `json:"cancel_channel"`
	CancelNote          *string    `json:"cancel_note"`
	Version             int32      `json:"version"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

const shopSubscriptionColumns = `id, org_id, plan_id, number, status, payment_mode, currency, lifecycle_no, customer_id,
       buyer_name, buyer_email, buyer_phone, buyer_email_norm, locale, anchor_day, next_charge_at, cycle_seq,
       age_confirmed_at, age_confirmed_min, consent_at, consent_terms_version, consent_text_sha256,
       consent_ip_hash, link_epoch, pause_reason, cancel_notice_at, cancel_recorded_at, cancel_channel,
       cancel_note, version, created_at, updated_at`

func scanShopSubscriptionRow(row interface{ Scan(dest ...any) error }) (ShopSubscriptionRow, error) {
	var s ShopSubscriptionRow
	err := row.Scan(&s.ID, &s.OrgID, &s.PlanID, &s.Number, &s.Status, &s.PaymentMode, &s.Currency,
		&s.LifecycleNo, &s.CustomerID, &s.BuyerName, &s.BuyerEmail, &s.BuyerPhone, &s.BuyerEmailNorm,
		&s.Locale, &s.AnchorDay, &s.NextChargeAt, &s.CycleSeq, &s.AgeConfirmedAt, &s.AgeConfirmedMin,
		&s.ConsentAt, &s.ConsentTermsVersion, &s.ConsentTextSHA256, &s.ConsentIPHash, &s.LinkEpoch,
		&s.PauseReason, &s.CancelNoticeAt, &s.CancelRecordedAt, &s.CancelChannel, &s.CancelNote,
		&s.Version, &s.CreatedAt, &s.UpdatedAt)
	return s, err
}

// InsertShopSubscriptionParams are the columns of a new subscription; its
// number comes from shop_subscription_number_seq.
type InsertShopSubscriptionParams struct {
	OrgID               uuid.UUID
	PlanID              uuid.UUID
	Status              string
	PaymentMode         string
	Currency            string
	CustomerID          *uuid.UUID
	BuyerName           string
	BuyerEmail          string
	BuyerPhone          string
	BuyerEmailNorm      string
	Locale              string
	AnchorDay           int16
	NextChargeAt        *time.Time
	AgeConfirmedAt      time.Time
	AgeConfirmedMin     int16
	ConsentAt           time.Time
	ConsentTermsVersion int32
	ConsentTextSHA256   string
	ConsentIPHash       string
}

const insertShopSubscription = `-- name: InsertShopSubscription :one
INSERT INTO shop_subscriptions (org_id, plan_id, status, payment_mode, currency, customer_id, buyer_name,
                                buyer_email, buyer_phone, buyer_email_norm, locale, anchor_day, next_charge_at,
                                age_confirmed_at, age_confirmed_min, consent_at, consent_terms_version,
                                consent_text_sha256, consent_ip_hash)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)
RETURNING ` + shopSubscriptionColumns

// InsertShopSubscription creates a subscription.
func (q *Queries) InsertShopSubscription(ctx context.Context, p InsertShopSubscriptionParams) (ShopSubscriptionRow, error) {
	return scanShopSubscriptionRow(q.db.QueryRow(ctx, insertShopSubscription, p.OrgID, p.PlanID, p.Status,
		p.PaymentMode, p.Currency, p.CustomerID, p.BuyerName, p.BuyerEmail, p.BuyerPhone, p.BuyerEmailNorm,
		p.Locale, p.AnchorDay, p.NextChargeAt, p.AgeConfirmedAt, p.AgeConfirmedMin, p.ConsentAt,
		p.ConsentTermsVersion, p.ConsentTextSHA256, p.ConsentIPHash))
}

const getShopSubscription = `-- name: GetShopSubscription :one
SELECT ` + shopSubscriptionColumns + `
FROM   shop_subscriptions
WHERE  id = $1 AND org_id = $2`

// GetShopSubscription reads one subscription of an organization without a
// lock; pgx.ErrNoRows when it is not this organization's.
func (q *Queries) GetShopSubscription(ctx context.Context, id, orgID uuid.UUID) (ShopSubscriptionRow, error) {
	return scanShopSubscriptionRow(q.db.QueryRow(ctx, getShopSubscription, id, orgID))
}

const getShopSubscriptionForUpdate = getShopSubscription + `
FOR UPDATE`

// GetShopSubscriptionForUpdate is GetShopSubscription with the row locked
// (lock order of spec 73 §5.1: after payment_intents, before cycles).
func (q *Queries) GetShopSubscriptionForUpdate(ctx context.Context, id, orgID uuid.UUID) (ShopSubscriptionRow, error) {
	return scanShopSubscriptionRow(q.db.QueryRow(ctx, getShopSubscriptionForUpdate, id, orgID))
}

// SetShopSubscriptionStateParams is the lifecycle part of a subscription a
// status change writes as a whole. ExpectedVersion guards the row.
type SetShopSubscriptionStateParams struct {
	ID               uuid.UUID
	ExpectedVersion  int32
	Status           string
	LifecycleNo      int32
	PauseReason      *string
	CancelNoticeAt   *time.Time
	CancelRecordedAt *time.Time
	CancelChannel    *string
	CancelNote       *string
	NextChargeAt     *time.Time
}

const setShopSubscriptionState = `-- name: SetShopSubscriptionState :one
UPDATE shop_subscriptions
SET    status = $3, lifecycle_no = $4, pause_reason = $5, cancel_notice_at = $6, cancel_recorded_at = $7,
       cancel_channel = $8, cancel_note = $9, next_charge_at = $10, version = version + 1, updated_at = now()
WHERE  id = $1 AND version = $2
RETURNING ` + shopSubscriptionColumns

// SetShopSubscriptionState writes a status change; pgx.ErrNoRows when the
// version moved under the caller.
func (q *Queries) SetShopSubscriptionState(ctx context.Context, p SetShopSubscriptionStateParams) (ShopSubscriptionRow, error) {
	return scanShopSubscriptionRow(q.db.QueryRow(ctx, setShopSubscriptionState, p.ID, p.ExpectedVersion, p.Status,
		p.LifecycleNo, p.PauseReason, p.CancelNoticeAt, p.CancelRecordedAt, p.CancelChannel, p.CancelNote,
		p.NextChargeAt))
}

const bumpShopSubscriptionVersion = `-- name: BumpShopSubscriptionVersion :one
UPDATE shop_subscriptions SET version = version + 1, updated_at = now()
WHERE  id = $1 AND version = $2
RETURNING version`

// BumpShopSubscriptionVersion marks a change of the box or the address;
// pgx.ErrNoRows when the version moved under the caller.
func (q *Queries) BumpShopSubscriptionVersion(ctx context.Context, id uuid.UUID, expected int32) (int32, error) {
	var v int32
	err := q.db.QueryRow(ctx, bumpShopSubscriptionVersion, id, expected).Scan(&v)
	return v, err
}

const nextShopSubscriptionCycleNo = `-- name: NextShopSubscriptionCycleNo :one
UPDATE shop_subscriptions SET cycle_seq = cycle_seq + 1, updated_at = now()
WHERE  id = $1
RETURNING cycle_seq`

// NextShopSubscriptionCycleNo takes the next cycle number of a subscription
// (cycle_seq), on the caller's transaction.
func (q *Queries) NextShopSubscriptionCycleNo(ctx context.Context, id uuid.UUID) (int32, error) {
	var n int32
	err := q.db.QueryRow(ctx, nextShopSubscriptionCycleNo, id).Scan(&n)
	return n, err
}

// ─────────────────────────────────────────────────────────────────────────────
// Starts (Idempotency-Key of the storefront)
// ─────────────────────────────────────────────────────────────────────────────

const lockShopSubscriptionStart = `-- name: LockShopSubscriptionStart :exec
SELECT pg_advisory_xact_lock(hashtextextended('shop_subscription_start:' || $1::text || ':' || $2::text, 0))`

// LockShopSubscriptionStart serializes the starts of one Idempotency-Key in
// one organization for the rest of the transaction.
func (q *Queries) LockShopSubscriptionStart(ctx context.Context, orgID uuid.UUID, key string) error {
	_, err := q.db.Exec(ctx, lockShopSubscriptionStart, orgID, key)
	return err
}

// ShopSubscriptionStartRow is one shop_subscription_starts row.
type ShopSubscriptionStartRow struct {
	OrgID          uuid.UUID `json:"org_id"`
	IdemKey        string    `json:"idem_key"`
	RequestSHA256  string    `json:"request_sha256"`
	SubscriptionID uuid.UUID `json:"subscription_id"`
	CreatedAt      time.Time `json:"created_at"`
}

const getShopSubscriptionStart = `-- name: GetShopSubscriptionStart :one
SELECT org_id, idem_key, request_sha256, subscription_id, created_at
FROM   shop_subscription_starts
WHERE  org_id = $1 AND idem_key = $2`

// GetShopSubscriptionStart reads the start of a key; pgx.ErrNoRows when the
// key is new.
func (q *Queries) GetShopSubscriptionStart(ctx context.Context, orgID uuid.UUID, key string) (ShopSubscriptionStartRow, error) {
	var r ShopSubscriptionStartRow
	err := q.db.QueryRow(ctx, getShopSubscriptionStart, orgID, key).
		Scan(&r.OrgID, &r.IdemKey, &r.RequestSHA256, &r.SubscriptionID, &r.CreatedAt)
	return r, err
}

const insertShopSubscriptionStart = `-- name: InsertShopSubscriptionStart :exec
INSERT INTO shop_subscription_starts (org_id, idem_key, request_sha256, subscription_id)
VALUES ($1, $2, $3, $4)`

// InsertShopSubscriptionStart records the subscription a key created.
func (q *Queries) InsertShopSubscriptionStart(ctx context.Context, orgID uuid.UUID, key, sha string, subscriptionID uuid.UUID) error {
	_, err := q.db.Exec(ctx, insertShopSubscriptionStart, orgID, key, sha, subscriptionID)
	return err
}

// ─────────────────────────────────────────────────────────────────────────────
// Box versions
// ─────────────────────────────────────────────────────────────────────────────

// ShopSubscriptionItemSetRow is one version of a subscription's box.
type ShopSubscriptionItemSetRow struct {
	ID               uuid.UUID `json:"id"`
	SubscriptionID   uuid.UUID `json:"subscription_id"`
	FromCycleNo      int32     `json:"from_cycle_no"`
	BoxSize          int16     `json:"box_size"`
	ShippingFeeMinor int64     `json:"shipping_fee_minor"`
	CreatedAt        time.Time `json:"created_at"`
}

const shopSubscriptionItemSetColumns = `id, subscription_id, from_cycle_no, box_size, shipping_fee_minor, created_at`

func scanShopSubscriptionItemSetRow(row interface{ Scan(dest ...any) error }) (ShopSubscriptionItemSetRow, error) {
	var s ShopSubscriptionItemSetRow
	err := row.Scan(&s.ID, &s.SubscriptionID, &s.FromCycleNo, &s.BoxSize, &s.ShippingFeeMinor, &s.CreatedAt)
	return s, err
}

const insertShopSubscriptionItemSet = `-- name: InsertShopSubscriptionItemSet :one
INSERT INTO shop_subscription_item_sets (subscription_id, from_cycle_no, box_size, shipping_fee_minor)
VALUES ($1, $2, $3, $4)
RETURNING ` + shopSubscriptionItemSetColumns

// InsertShopSubscriptionItemSet creates a version of the box valid from a
// cycle number on.
func (q *Queries) InsertShopSubscriptionItemSet(ctx context.Context, subscriptionID uuid.UUID, fromCycleNo int32, boxSize int16, shippingFeeMinor int64) (ShopSubscriptionItemSetRow, error) {
	return scanShopSubscriptionItemSetRow(q.db.QueryRow(ctx, insertShopSubscriptionItemSet, subscriptionID, fromCycleNo, boxSize, shippingFeeMinor))
}

const getShopSubscriptionItemSetAt = `-- name: GetShopSubscriptionItemSetAt :one
SELECT ` + shopSubscriptionItemSetColumns + `
FROM   shop_subscription_item_sets
WHERE  subscription_id = $1 AND from_cycle_no <= $2
ORDER  BY from_cycle_no DESC
LIMIT  1`

// GetShopSubscriptionItemSetAt reads the version of the box in force for a
// cycle number (the latest from_cycle_no not after it).
func (q *Queries) GetShopSubscriptionItemSetAt(ctx context.Context, subscriptionID uuid.UUID, cycleNo int32) (ShopSubscriptionItemSetRow, error) {
	return scanShopSubscriptionItemSetRow(q.db.QueryRow(ctx, getShopSubscriptionItemSetAt, subscriptionID, cycleNo))
}

const getShopSubscriptionItemSetByFrom = `-- name: GetShopSubscriptionItemSetByFrom :one
SELECT ` + shopSubscriptionItemSetColumns + `
FROM   shop_subscription_item_sets
WHERE  subscription_id = $1 AND from_cycle_no = $2
FOR UPDATE`

// GetShopSubscriptionItemSetByFrom locks the version that starts at exactly
// that cycle number; pgx.ErrNoRows when there is none.
func (q *Queries) GetShopSubscriptionItemSetByFrom(ctx context.Context, subscriptionID uuid.UUID, fromCycleNo int32) (ShopSubscriptionItemSetRow, error) {
	return scanShopSubscriptionItemSetRow(q.db.QueryRow(ctx, getShopSubscriptionItemSetByFrom, subscriptionID, fromCycleNo))
}

const updateShopSubscriptionItemSet = `-- name: UpdateShopSubscriptionItemSet :execrows
UPDATE shop_subscription_item_sets SET box_size = $2, shipping_fee_minor = $3
WHERE  id = $1
  AND  NOT EXISTS (SELECT 1 FROM shop_subscription_cycles c WHERE c.item_set_id = $1)`

// UpdateShopSubscriptionItemSet rewrites a version no cycle pinned yet; false
// when a cycle pinned it in the meantime.
func (q *Queries) UpdateShopSubscriptionItemSet(ctx context.Context, id uuid.UUID, boxSize int16, shippingFeeMinor int64) (bool, error) {
	tag, err := q.db.Exec(ctx, updateShopSubscriptionItemSet, id, boxSize, shippingFeeMinor)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

const shopSubscriptionItemSetPinned = `-- name: ShopSubscriptionItemSetPinned :one
SELECT EXISTS (SELECT 1 FROM shop_subscription_cycles WHERE item_set_id = $1)`

// ShopSubscriptionItemSetPinned tells whether a cycle already pinned the
// version (it may then never change).
func (q *Queries) ShopSubscriptionItemSetPinned(ctx context.Context, id uuid.UUID) (bool, error) {
	var b bool
	err := q.db.QueryRow(ctx, shopSubscriptionItemSetPinned, id).Scan(&b)
	return b, err
}

// ShopSubscriptionItemRow is one position of a box version.
type ShopSubscriptionItemRow struct {
	ItemSetID      uuid.UUID `json:"item_set_id"`
	VariantID      uuid.UUID `json:"variant_id"`
	Qty            int16     `json:"qty"`
	UnitPriceMinor int64     `json:"unit_price_minor"`
}

const insertShopSubscriptionItem = `-- name: InsertShopSubscriptionItem :exec
INSERT INTO shop_subscription_items (item_set_id, variant_id, qty, unit_price_minor)
VALUES ($1, $2, $3, $4)`

// InsertShopSubscriptionItem adds a position to a box version.
func (q *Queries) InsertShopSubscriptionItem(ctx context.Context, it ShopSubscriptionItemRow) error {
	_, err := q.db.Exec(ctx, insertShopSubscriptionItem, it.ItemSetID, it.VariantID, it.Qty, it.UnitPriceMinor)
	return err
}

const deleteShopSubscriptionItems = `-- name: DeleteShopSubscriptionItems :exec
DELETE FROM shop_subscription_items i
WHERE  i.item_set_id = $1
  AND  NOT EXISTS (SELECT 1 FROM shop_subscription_cycles c WHERE c.item_set_id = $1)`

// DeleteShopSubscriptionItems empties a version no cycle pinned yet, before
// it is rewritten.
func (q *Queries) DeleteShopSubscriptionItems(ctx context.Context, itemSetID uuid.UUID) error {
	_, err := q.db.Exec(ctx, deleteShopSubscriptionItems, itemSetID)
	return err
}

const listShopSubscriptionItems = `-- name: ListShopSubscriptionItems :many
SELECT item_set_id, variant_id, qty, unit_price_minor FROM shop_subscription_items
WHERE  item_set_id = $1
ORDER  BY variant_id`

// ListShopSubscriptionItems lists the positions of a box version.
func (q *Queries) ListShopSubscriptionItems(ctx context.Context, itemSetID uuid.UUID) ([]ShopSubscriptionItemRow, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionItems, itemSetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionItemRow
	for rows.Next() {
		var it ShopSubscriptionItemRow
		if err := rows.Scan(&it.ItemSetID, &it.VariantID, &it.Qty, &it.UnitPriceMinor); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// Address versions
// ─────────────────────────────────────────────────────────────────────────────

// ShopSubscriptionAddressRow is one version of a subscription's address.
type ShopSubscriptionAddressRow struct {
	ID             uuid.UUID `json:"id"`
	SubscriptionID uuid.UUID `json:"subscription_id"`
	FromCycleNo    int32     `json:"from_cycle_no"`
	ShipName       string    `json:"ship_name"`
	ShipLine1      string    `json:"ship_line1"`
	ShipLine2      string    `json:"ship_line2"`
	ShipCity       string    `json:"ship_city"`
	ShipPostal     string    `json:"ship_postal"`
	ShipCountry    string    `json:"ship_country"`
	CreatedAt      time.Time `json:"created_at"`
}

const shopSubscriptionAddressColumns = `id, subscription_id, from_cycle_no, ship_name, ship_line1, ship_line2, ship_city,
       ship_postal, ship_country, created_at`

func scanShopSubscriptionAddressRow(row interface{ Scan(dest ...any) error }) (ShopSubscriptionAddressRow, error) {
	var a ShopSubscriptionAddressRow
	err := row.Scan(&a.ID, &a.SubscriptionID, &a.FromCycleNo, &a.ShipName, &a.ShipLine1, &a.ShipLine2,
		&a.ShipCity, &a.ShipPostal, &a.ShipCountry, &a.CreatedAt)
	return a, err
}

const insertShopSubscriptionAddress = `-- name: InsertShopSubscriptionAddress :one
INSERT INTO shop_subscription_addresses (subscription_id, from_cycle_no, ship_name, ship_line1, ship_line2,
                                         ship_city, ship_postal, ship_country)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING ` + shopSubscriptionAddressColumns

// InsertShopSubscriptionAddress creates an address version valid from a cycle
// number on (ID and CreatedAt are ignored).
func (q *Queries) InsertShopSubscriptionAddress(ctx context.Context, a ShopSubscriptionAddressRow) (ShopSubscriptionAddressRow, error) {
	return scanShopSubscriptionAddressRow(q.db.QueryRow(ctx, insertShopSubscriptionAddress, a.SubscriptionID,
		a.FromCycleNo, a.ShipName, a.ShipLine1, a.ShipLine2, a.ShipCity, a.ShipPostal, a.ShipCountry))
}

const getShopSubscriptionAddressAt = `-- name: GetShopSubscriptionAddressAt :one
SELECT ` + shopSubscriptionAddressColumns + `
FROM   shop_subscription_addresses
WHERE  subscription_id = $1 AND from_cycle_no <= $2
ORDER  BY from_cycle_no DESC
LIMIT  1`

// GetShopSubscriptionAddressAt reads the address version in force for a cycle
// number.
func (q *Queries) GetShopSubscriptionAddressAt(ctx context.Context, subscriptionID uuid.UUID, cycleNo int32) (ShopSubscriptionAddressRow, error) {
	return scanShopSubscriptionAddressRow(q.db.QueryRow(ctx, getShopSubscriptionAddressAt, subscriptionID, cycleNo))
}

const getShopSubscriptionAddressByFrom = `-- name: GetShopSubscriptionAddressByFrom :one
SELECT ` + shopSubscriptionAddressColumns + `
FROM   shop_subscription_addresses
WHERE  subscription_id = $1 AND from_cycle_no = $2
FOR UPDATE`

// GetShopSubscriptionAddressByFrom locks the address version that starts at
// exactly that cycle number; pgx.ErrNoRows when there is none.
func (q *Queries) GetShopSubscriptionAddressByFrom(ctx context.Context, subscriptionID uuid.UUID, fromCycleNo int32) (ShopSubscriptionAddressRow, error) {
	return scanShopSubscriptionAddressRow(q.db.QueryRow(ctx, getShopSubscriptionAddressByFrom, subscriptionID, fromCycleNo))
}

const updateShopSubscriptionAddress = `-- name: UpdateShopSubscriptionAddress :execrows
UPDATE shop_subscription_addresses
SET    ship_name = $2, ship_line1 = $3, ship_line2 = $4, ship_city = $5, ship_postal = $6, ship_country = $7
WHERE  id = $1
  AND  NOT EXISTS (SELECT 1 FROM shop_subscription_cycles c WHERE c.address_id = $1)`

// UpdateShopSubscriptionAddress rewrites an address version no cycle pinned
// yet; false when a cycle pinned it in the meantime.
func (q *Queries) UpdateShopSubscriptionAddress(ctx context.Context, a ShopSubscriptionAddressRow) (bool, error) {
	tag, err := q.db.Exec(ctx, updateShopSubscriptionAddress, a.ID, a.ShipName, a.ShipLine1, a.ShipLine2,
		a.ShipCity, a.ShipPostal, a.ShipCountry)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Cycles
// ─────────────────────────────────────────────────────────────────────────────

// ShopSubscriptionCycleRow is one shop_subscription_cycles row.
type ShopSubscriptionCycleRow struct {
	ID               uuid.UUID  `json:"id"`
	SubscriptionID   uuid.UUID  `json:"subscription_id"`
	CycleNo          int32      `json:"cycle_no"`
	PeriodMonth      time.Time  `json:"period_month"`
	ChargeAt         time.Time  `json:"charge_at"`
	State            string     `json:"state"`
	BlockReason      *string    `json:"block_reason"`
	ItemSetID        *uuid.UUID `json:"item_set_id"`
	AddressID        *uuid.UUID `json:"address_id"`
	AmountMinor      *int64     `json:"amount_minor"`
	CreditedChargeID *uuid.UUID `json:"credited_charge_id"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

const shopSubscriptionCycleColumns = `id, subscription_id, cycle_no, period_month, charge_at, state, block_reason,
       item_set_id, address_id, amount_minor, credited_charge_id, created_at, updated_at`

func scanShopSubscriptionCycleRow(row interface{ Scan(dest ...any) error }) (ShopSubscriptionCycleRow, error) {
	var c ShopSubscriptionCycleRow
	err := row.Scan(&c.ID, &c.SubscriptionID, &c.CycleNo, &c.PeriodMonth, &c.ChargeAt, &c.State, &c.BlockReason,
		&c.ItemSetID, &c.AddressID, &c.AmountMinor, &c.CreditedChargeID, &c.CreatedAt, &c.UpdatedAt)
	return c, err
}

const insertShopSubscriptionCycle = `-- name: InsertShopSubscriptionCycle :one
INSERT INTO shop_subscription_cycles (subscription_id, cycle_no, period_month, charge_at, state)
VALUES ($1, $2, $3::date, $4, $5)
RETURNING ` + shopSubscriptionCycleColumns

// InsertShopSubscriptionCycle creates a cycle. periodMonth is the first day of
// the month the cycle pays for.
func (q *Queries) InsertShopSubscriptionCycle(ctx context.Context, subscriptionID uuid.UUID, cycleNo int32, periodMonth, chargeAt time.Time, state string) (ShopSubscriptionCycleRow, error) {
	return scanShopSubscriptionCycleRow(q.db.QueryRow(ctx, insertShopSubscriptionCycle, subscriptionID, cycleNo, periodMonth, chargeAt, state))
}

const getShopSubscriptionCycleForUpdate = `-- name: GetShopSubscriptionCycleForUpdate :one
SELECT ` + shopSubscriptionCycleColumns + `
FROM   shop_subscription_cycles
WHERE  id = $1 AND subscription_id = $2
FOR UPDATE`

// GetShopSubscriptionCycleForUpdate locks one cycle of a subscription.
func (q *Queries) GetShopSubscriptionCycleForUpdate(ctx context.Context, id, subscriptionID uuid.UUID) (ShopSubscriptionCycleRow, error) {
	return scanShopSubscriptionCycleRow(q.db.QueryRow(ctx, getShopSubscriptionCycleForUpdate, id, subscriptionID))
}

const listShopSubscriptionCycles = `-- name: ListShopSubscriptionCycles :many
SELECT ` + shopSubscriptionCycleColumns + `
FROM   shop_subscription_cycles
WHERE  subscription_id = $1
ORDER  BY cycle_no`

// ListShopSubscriptionCycles lists the cycles of a subscription in order.
func (q *Queries) ListShopSubscriptionCycles(ctx context.Context, subscriptionID uuid.UUID) ([]ShopSubscriptionCycleRow, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionCycles, subscriptionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionCycleRow
	for rows.Next() {
		c, err := scanShopSubscriptionCycleRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const setShopSubscriptionCycleState = `-- name: SetShopSubscriptionCycleState :one
UPDATE shop_subscription_cycles SET state = $2, block_reason = $3, updated_at = now()
WHERE  id = $1
RETURNING ` + shopSubscriptionCycleColumns

// SetShopSubscriptionCycleState moves a cycle; the caller checked the
// transition under the cycle's lock. blockReason is set for blocked only.
func (q *Queries) SetShopSubscriptionCycleState(ctx context.Context, id uuid.UUID, state string, blockReason *string) (ShopSubscriptionCycleRow, error) {
	return scanShopSubscriptionCycleRow(q.db.QueryRow(ctx, setShopSubscriptionCycleState, id, state, blockReason))
}

const pinShopSubscriptionCycle = `-- name: PinShopSubscriptionCycle :one
UPDATE shop_subscription_cycles
SET    item_set_id = $2, address_id = $3, amount_minor = $4, updated_at = now()
WHERE  id = $1 AND item_set_id IS NULL
RETURNING ` + shopSubscriptionCycleColumns

// PinShopSubscriptionCycle fixes the box, the address and the amount of a
// cycle at its first attempt; pgx.ErrNoRows when it was pinned already (a
// pinned cycle never changes).
func (q *Queries) PinShopSubscriptionCycle(ctx context.Context, id, itemSetID, addressID uuid.UUID, amountMinor int64) (ShopSubscriptionCycleRow, error) {
	return scanShopSubscriptionCycleRow(q.db.QueryRow(ctx, pinShopSubscriptionCycle, id, itemSetID, addressID, amountMinor))
}

// ─────────────────────────────────────────────────────────────────────────────
// Skips
// ─────────────────────────────────────────────────────────────────────────────

// ShopSubscriptionSkipRow is one shop_subscription_skips row.
type ShopSubscriptionSkipRow struct {
	SubscriptionID uuid.UUID  `json:"subscription_id"`
	PeriodMonth    time.Time  `json:"period_month"`
	Counted        bool       `json:"counted"`
	Channel        string     `json:"channel"`
	CreatedAt      time.Time  `json:"created_at"`
	RevokedAt      *time.Time `json:"revoked_at"`
}

const upsertShopSubscriptionSkip = `-- name: UpsertShopSubscriptionSkip :one
INSERT INTO shop_subscription_skips (subscription_id, period_month, counted, channel)
VALUES ($1, $2::date, $3, $4)
ON CONFLICT (subscription_id, period_month) DO UPDATE
SET    counted = EXCLUDED.counted, channel = EXCLUDED.channel, created_at = now(), revoked_at = NULL
WHERE  shop_subscription_skips.revoked_at IS NOT NULL
RETURNING subscription_id`

// UpsertShopSubscriptionSkip records a skip of a month, or re-activates one
// that was revoked. false when the month is already skipped (nothing written).
func (q *Queries) UpsertShopSubscriptionSkip(ctx context.Context, subscriptionID uuid.UUID, periodMonth time.Time, counted bool, channel string) (bool, error) {
	var id uuid.UUID
	err := q.db.QueryRow(ctx, upsertShopSubscriptionSkip, subscriptionID, periodMonth, counted, channel).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

const revokeShopSubscriptionSkip = `-- name: RevokeShopSubscriptionSkip :execrows
UPDATE shop_subscription_skips SET revoked_at = now()
WHERE  subscription_id = $1 AND period_month = $2::date AND revoked_at IS NULL`

// RevokeShopSubscriptionSkip takes a skip back; false when there was no live
// skip for the month.
func (q *Queries) RevokeShopSubscriptionSkip(ctx context.Context, subscriptionID uuid.UUID, periodMonth time.Time) (bool, error) {
	tag, err := q.db.Exec(ctx, revokeShopSubscriptionSkip, subscriptionID, periodMonth)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

const shopSubscriptionMonthSkipped = `-- name: ShopSubscriptionMonthSkipped :one
SELECT EXISTS (SELECT 1 FROM shop_subscription_skips
               WHERE subscription_id = $1 AND period_month = $2::date AND revoked_at IS NULL)`

// ShopSubscriptionMonthSkipped tells whether a month has a live skip (a cycle
// created for it again after a resume starts skipped).
func (q *Queries) ShopSubscriptionMonthSkipped(ctx context.Context, subscriptionID uuid.UUID, periodMonth time.Time) (bool, error) {
	var b bool
	err := q.db.QueryRow(ctx, shopSubscriptionMonthSkipped, subscriptionID, periodMonth).Scan(&b)
	return b, err
}

const listShopSubscriptionSkips = `-- name: ListShopSubscriptionSkips :many
SELECT subscription_id, period_month, counted, channel, created_at, revoked_at
FROM   shop_subscription_skips
WHERE  subscription_id = $1
ORDER  BY period_month`

// ListShopSubscriptionSkips lists every skip of a subscription, revoked ones
// included.
func (q *Queries) ListShopSubscriptionSkips(ctx context.Context, subscriptionID uuid.UUID) ([]ShopSubscriptionSkipRow, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionSkips, subscriptionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionSkipRow
	for rows.Next() {
		var s ShopSubscriptionSkipRow
		if err := rows.Scan(&s.SubscriptionID, &s.PeriodMonth, &s.Counted, &s.Channel, &s.CreatedAt, &s.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// Journal (INSERT only: a trigger refuses UPDATE and DELETE)
// ─────────────────────────────────────────────────────────────────────────────

// ShopSubscriptionEventRow is one shop_subscription_events row.
type ShopSubscriptionEventRow struct {
	ID uuid.UUID `json:"id"`
	// Seq orders the journal; entries of one transaction share At.
	Seq            int64           `json:"seq"`
	SubscriptionID uuid.UUID       `json:"subscription_id"`
	At             time.Time       `json:"at"`
	Kind           string          `json:"kind"`
	ActorType      string          `json:"actor_type"`
	ActorID        string          `json:"actor_id"`
	Channel        string          `json:"channel"`
	Data           json.RawMessage `json:"data"`
}

const insertShopSubscriptionEvent = `-- name: InsertShopSubscriptionEvent :one
INSERT INTO shop_subscription_events (subscription_id, kind, actor_type, actor_id, channel, data)
VALUES ($1, $2, $3, $4, $5, COALESCE($6::jsonb, '{}'::jsonb))
RETURNING id, seq, subscription_id, at, kind, actor_type, actor_id, channel, data`

// InsertShopSubscriptionEvent appends one journal entry (ID and At are set by
// the database).
func (q *Queries) InsertShopSubscriptionEvent(ctx context.Context, e ShopSubscriptionEventRow) (ShopSubscriptionEventRow, error) {
	var r ShopSubscriptionEventRow
	err := q.db.QueryRow(ctx, insertShopSubscriptionEvent, e.SubscriptionID, e.Kind, e.ActorType, e.ActorID,
		e.Channel, nullIfEmptyJSON(e.Data)).
		Scan(&r.ID, &r.Seq, &r.SubscriptionID, &r.At, &r.Kind, &r.ActorType, &r.ActorID, &r.Channel, &r.Data)
	return r, err
}

const listShopSubscriptionEvents = `-- name: ListShopSubscriptionEvents :many
SELECT id, seq, subscription_id, at, kind, actor_type, actor_id, channel, data
FROM   shop_subscription_events
WHERE  subscription_id = $1
ORDER  BY seq`

// ListShopSubscriptionEvents lists the journal of a subscription in the
// order it was written (seq, not at: one transaction's entries share at).
func (q *Queries) ListShopSubscriptionEvents(ctx context.Context, subscriptionID uuid.UUID) ([]ShopSubscriptionEventRow, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionEvents, subscriptionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionEventRow
	for rows.Next() {
		var r ShopSubscriptionEventRow
		if err := rows.Scan(&r.ID, &r.Seq, &r.SubscriptionID, &r.At, &r.Kind, &r.ActorType, &r.ActorID, &r.Channel, &r.Data); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// Gift of the first subscription
// ─────────────────────────────────────────────────────────────────────────────

const claimShopSubscriptionGift = `-- name: ClaimShopSubscriptionGift :one
INSERT INTO shop_subscription_gift_claims (org_id, buyer_key, subscription_id, state)
VALUES ($1, $2, $3, 'reserved')
ON CONFLICT (org_id, buyer_key) DO UPDATE SET subscription_id = EXCLUDED.subscription_id
WHERE  shop_subscription_gift_claims.subscription_id = EXCLUDED.subscription_id
RETURNING buyer_key`

// ClaimShopSubscriptionGift reserves the gift for one buyer key. true when the
// key is new OR its claim already belongs to this same subscription (a retry
// of the first cycle keeps its own gift); false when another subscription of
// the organization holds the key.
func (q *Queries) ClaimShopSubscriptionGift(ctx context.Context, orgID uuid.UUID, buyerKey string, subscriptionID uuid.UUID) (bool, error) {
	var k string
	err := q.db.QueryRow(ctx, claimShopSubscriptionGift, orgID, buyerKey, subscriptionID).Scan(&k)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

const grantShopSubscriptionGift = `-- name: GrantShopSubscriptionGift :exec
UPDATE shop_subscription_gift_claims SET state = 'granted'
WHERE  subscription_id = $1 AND state = 'reserved'`

// GrantShopSubscriptionGift turns the reserved claims of a subscription into
// granted ones (its first cycle was paid).
func (q *Queries) GrantShopSubscriptionGift(ctx context.Context, subscriptionID uuid.UUID) error {
	_, err := q.db.Exec(ctx, grantShopSubscriptionGift, subscriptionID)
	return err
}

const releaseShopSubscriptionGift = `-- name: ReleaseShopSubscriptionGift :exec
DELETE FROM shop_subscription_gift_claims
WHERE  subscription_id = $1 AND state = 'reserved'`

// ReleaseShopSubscriptionGift drops the reserved claims of a subscription
// whose first order closed unpaid.
func (q *Queries) ReleaseShopSubscriptionGift(ctx context.Context, subscriptionID uuid.UUID) error {
	_, err := q.db.Exec(ctx, releaseShopSubscriptionGift, subscriptionID)
	return err
}

// ─────────────────────────────────────────────────────────────────────────────
// Orders of a cycle (origin subscription, migration 0248)
// ─────────────────────────────────────────────────────────────────────────────

const insertSubscriptionShopOrder = `-- name: InsertSubscriptionShopOrder :one
INSERT INTO shop_orders (org_id, order_token, status, buyer_name, buyer_email, buyer_phone, ship_name,
                         ship_address1, ship_address2, ship_city, ship_postal, ship_country,
                         delivery_kind, delivery_note, currency, subtotal, discount, shipping_fee, total,
                         buyer_locale, source, expires_at, customer_id, origin, subscription_cycle_id)
VALUES ($1, $2, 'pending_payment', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, 0, $16, $17,
        $18, 'web', $19, $20, 'subscription', $21)
RETURNING ` + shopOrderColumns

// InsertSubscriptionShopOrder creates the shop order of one payment attempt of
// a subscription cycle: origin subscription, pending payment, no discount
// and no promo code. Only the listed InsertShopOrderParams fields are used.
func (q *Queries) InsertSubscriptionShopOrder(ctx context.Context, p InsertShopOrderParams, cycleID uuid.UUID) (ShopOrderRow, error) {
	if p.DeliveryKind == "" {
		p.DeliveryKind = "shipping"
	}
	return scanShopOrderRow(q.db.QueryRow(ctx, insertSubscriptionShopOrder, p.OrgID, p.OrderToken, p.BuyerName,
		p.BuyerEmail, p.BuyerPhone, p.ShipName, p.ShipAddress1, p.ShipAddress2, p.ShipCity, p.ShipPostal,
		p.ShipCountry, p.DeliveryKind, p.DeliveryNote, p.Currency, p.Subtotal, p.ShippingFee, p.Total,
		p.BuyerLocale, p.ExpiresAt, p.CustomerID, cycleID))
}

const insertSubscriptionShopOrderItem = `-- name: InsertSubscriptionShopOrderItem :exec
INSERT INTO shop_order_items (order_id, variant_id, product_title, variant_title, sku, qty,
                              unit_price_minor, total_minor, ordinal, product_kind, media_id, is_gift)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`

// InsertSubscriptionShopOrderItem adds a line to a subscription order. It
// never carries a sale (list_price_minor and sale_id stay NULL): a
// subscription is sold at the regular price. isGift marks the free gift line.
func (q *Queries) InsertSubscriptionShopOrderItem(ctx context.Context, it ShopOrderItemRow, isGift bool) error {
	kind := it.ProductKind
	if kind == "" {
		kind = "physical"
	}
	_, err := q.db.Exec(ctx, insertSubscriptionShopOrderItem, it.OrderID, it.VariantID, it.ProductTitle,
		it.VariantTitle, it.SKU, it.Qty, it.UnitPriceMinor, it.TotalMinor, it.Ordinal, kind, it.MediaID, isGift)
	return err
}

const shopOrderGiftLines = `-- name: ShopOrderGiftLines :one
SELECT count(*)::int FROM shop_order_items WHERE order_id = $1 AND is_gift`

// ShopOrderGiftLines counts the gift lines of an order.
func (q *Queries) ShopOrderGiftLines(ctx context.Context, orderID uuid.UUID) (int, error) {
	var n int
	err := q.db.QueryRow(ctx, shopOrderGiftLines, orderID).Scan(&n)
	return n, err
}
