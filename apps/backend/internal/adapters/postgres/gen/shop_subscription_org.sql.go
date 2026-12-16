// Hand-maintained typed query wrappers; follow sqlc output conventions.
// source: the organizer's side of the shop subscription (spec
// 08_architecture/73_shop_subscription_execution_ru.md §9, stage S8a): the
// plans, the subscription list with its attention flags, the deliveries due
// soon, and the late-payment refund chain. Every query names org_id: a row of
// another organization is never read.

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ─────────────────────────────────────────────────────────────────────────────
// Plans
// ─────────────────────────────────────────────────────────────────────────────

const listShopSubscriptionPlans = `-- name: ListShopSubscriptionPlans :many
SELECT ` + shopSubscriptionPlanColumns + `
FROM   shop_subscription_plans
WHERE  org_id = $1
ORDER  BY created_at DESC, id DESC`

// ListShopSubscriptionPlans lists an organization's plans, newest first.
func (q *Queries) ListShopSubscriptionPlans(ctx context.Context, orgID uuid.UUID) ([]ShopSubscriptionPlanRow, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionPlans, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionPlanRow
	for rows.Next() {
		p, err := scanShopSubscriptionPlanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpdateShopSubscriptionPlanParams is the whole plan as it is written back;
// the caller merges the change into the row it read. ExpectedVersion guards
// against a concurrent edit; TermsVersion is the caller's (grown when the
// terms text changed).
type UpdateShopSubscriptionPlanParams struct {
	ID               uuid.UUID
	OrgID            uuid.UUID
	ExpectedVersion  int32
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
	MaxSkipsPerYear  int16
	SkipNoticeDays   int16
	RetryDays        []int16
	LinkDays         int16
	TokenKeepDays    int16
	ReceiptMode      string
	TermsVersion     int32
	TermsText        string
}

const updateShopSubscriptionPlan = `-- name: UpdateShopSubscriptionPlan :one
UPDATE shop_subscription_plans
SET    slug = $4, title = $5, description = $6, state = $7, currency = $8, timezone = $9, box_sizes = $10,
       charge_hour_local = $11, shipping_fee_minor = $12, max_cycle_minor = $13, ship_countries = $14,
       min_age = $15, gift_variant_id = $16, max_skips_per_year = $17, skip_notice_days = $18,
       retry_days = $19, link_days = $20, token_keep_days = $21, receipt_mode = $22,
       terms_version = $23, terms_text = $24, version = version + 1, updated_at = now()
WHERE  id = $1 AND org_id = $2 AND version = $3
RETURNING ` + shopSubscriptionPlanColumns

// UpdateShopSubscriptionPlan writes a plan back; pgx.ErrNoRows when it is not
// this organization's or its version moved.
func (q *Queries) UpdateShopSubscriptionPlan(ctx context.Context, p UpdateShopSubscriptionPlanParams) (ShopSubscriptionPlanRow, error) {
	return scanShopSubscriptionPlanRow(q.db.QueryRow(ctx, updateShopSubscriptionPlan, p.ID, p.OrgID, p.ExpectedVersion,
		p.Slug, p.Title, p.Description, p.State, p.Currency, p.Timezone, p.BoxSizes, p.ChargeHourLocal,
		p.ShippingFeeMinor, p.MaxCycleMinor, p.ShipCountries, p.MinAge, p.GiftVariantID, p.MaxSkipsPerYear,
		p.SkipNoticeDays, p.RetryDays, p.LinkDays, p.TokenKeepDays, p.ReceiptMode, p.TermsVersion, p.TermsText))
}

const deleteShopSubscriptionPlanItems = `-- name: DeleteShopSubscriptionPlanItems :exec
DELETE FROM shop_subscription_plan_items WHERE plan_id = $1`

// DeleteShopSubscriptionPlanItems empties a plan's list (it is written again).
func (q *Queries) DeleteShopSubscriptionPlanItems(ctx context.Context, planID uuid.UUID) error {
	_, err := q.db.Exec(ctx, deleteShopSubscriptionPlanItems, planID)
	return err
}

const countShopSubscriptionsOfPlan = `-- name: CountShopSubscriptionsOfPlan :one
SELECT count(*) FROM shop_subscriptions WHERE plan_id = $1 AND org_id = $2 AND status <> 'ended'`

// CountShopSubscriptionsOfPlan counts the plan's subscriptions that are not
// ended (a plan with subscribers keeps its currency).
func (q *Queries) CountShopSubscriptionsOfPlan(ctx context.Context, planID, orgID uuid.UUID) (int64, error) {
	var n int64
	err := q.db.QueryRow(ctx, countShopSubscriptionsOfPlan, planID, orgID).Scan(&n)
	return n, err
}

// ─────────────────────────────────────────────────────────────────────────────
// The subscription list
// ─────────────────────────────────────────────────────────────────────────────

// ShopSubscriptionListFilter selects a page of an organization's
// subscriptions, newest first. Q matches the number exactly, or a part of
// the name, e-mail or phone. After* is the cursor (the last row of the
// previous page).
type ShopSubscriptionListFilter struct {
	OrgID          uuid.UUID
	Status         string
	PlanID         *uuid.UUID
	Attention      bool
	Q              string
	AfterCreatedAt *time.Time
	AfterID        *uuid.UUID
	// ID reads one subscription (the detail's summary).
	ID    *uuid.UUID
	Limit int32
}

// ShopSubscriptionListRow is one subscription with what the list shows.
type ShopSubscriptionListRow struct {
	Subscription  ShopSubscriptionRow
	PlanTitle     string
	BoxSize       int16
	TotalMinor    int64
	PriceOutdated bool
	ForeignCard   bool
	Attention     []string
}

// shopSubscriptionAttentionSQL lists why a subscription s needs attention
// (spec 73 §9 «Требуют внимания»), in a fixed order.
const shopSubscriptionAttentionSQL = `array_remove(ARRAY[
    CASE WHEN s.status = 'past_due' THEN 'past_due' END,
    CASE WHEN s.status = 'paused' THEN 'paused' END,
    CASE WHEN EXISTS (SELECT 1 FROM shop_subscription_cycles c WHERE c.subscription_id = s.id
                      AND c.state = 'blocked' AND c.block_reason <> 'age_reconfirm') THEN 'blocked' END,
    CASE WHEN EXISTS (SELECT 1 FROM shop_subscription_charges x JOIN shop_subscription_cycles c ON c.id = x.cycle_id
                      WHERE c.subscription_id = s.id AND x.state IN ('dispatched','unknown')
                        AND x.dispatched_at < now() - interval '30 minutes') THEN 'unknown' END,
    CASE WHEN EXISTS (SELECT 1 FROM shop_subscription_cycles c WHERE c.subscription_id = s.id AND c.state = 'review')
              OR EXISTS (SELECT 1 FROM shop_subscription_charges x JOIN shop_subscription_cycles c ON c.id = x.cycle_id
                         WHERE c.subscription_id = s.id AND x.state = 'late_success'
                           AND NOT EXISTS (SELECT 1 FROM refunds r
                                           WHERE (r.idempotency_key = 'sub_late:' || x.id::text
                                                  OR starts_with(r.idempotency_key, 'sub_late:' || x.id::text || ':'))
                                             AND r.state NOT IN ('rejected','failed'))
                           AND c.credited_charge_id IS DISTINCT FROM x.id) THEN 'review' END,
    CASE WHEN EXISTS (SELECT 1 FROM shop_subscription_charges x JOIN shop_subscription_cycles c ON c.id = x.cycle_id
                      WHERE c.subscription_id = s.id AND x.state = 'refunded_before_confirm') THEN 'refunded_before_confirm' END,
    CASE WHEN p.gift_variant_id IS NOT NULL
              AND EXISTS (SELECT 1 FROM shop_subscription_cycles c WHERE c.subscription_id = s.id
                          AND c.cycle_no = 1 AND c.state = 'paid')
              AND EXISTS (SELECT 1 FROM shop_subscription_gift_claims g WHERE g.subscription_id = s.id AND g.state = 'reserved')
         THEN 'gift_missing' END,
    CASE WHEN EXISTS (SELECT 1 FROM shop_subscription_cycles c WHERE c.subscription_id = s.id
                      AND c.state = 'blocked' AND c.block_reason = 'age_reconfirm') THEN 'age_reconfirm' END
  ]::text[], NULL)`

// The newest box version of s (the one with the highest from_cycle_no).
const shopSubscriptionLatestSetSQL = `(SELECT st.id FROM shop_subscription_item_sets st
   WHERE st.subscription_id = s.id ORDER BY st.from_cycle_no DESC LIMIT 1)`

const listShopSubscriptionsPage = `-- name: ListShopSubscriptionsPage :many
SELECT ` + shopSubscriptionColumnsS + `, p.title,
       COALESCE((SELECT st.box_size FROM shop_subscription_item_sets st WHERE st.id = ` + shopSubscriptionLatestSetSQL + `), 0)::smallint,
       COALESCE((SELECT st.shipping_fee_minor FROM shop_subscription_item_sets st WHERE st.id = ` + shopSubscriptionLatestSetSQL + `), 0)
         + COALESCE((SELECT sum(i.qty::bigint * i.unit_price_minor) FROM shop_subscription_items i
                     WHERE i.item_set_id = ` + shopSubscriptionLatestSetSQL + `), 0),
       EXISTS (SELECT 1 FROM shop_subscription_items i JOIN shop_variants v ON v.id = i.variant_id
               WHERE i.item_set_id = ` + shopSubscriptionLatestSetSQL + ` AND v.price_minor <> i.unit_price_minor),
       EXISTS (SELECT 1 FROM shop_subscription_cards k WHERE k.subscription_id = s.id
               AND k.state IN ('pending','active') AND k.foreign_card),
       ` + shopSubscriptionAttentionSQL + `
FROM   shop_subscriptions s
JOIN   shop_subscription_plans p ON p.id = s.plan_id AND p.org_id = s.org_id
WHERE  s.org_id = $1
  AND  ($2::text = '' OR s.status = $2::text)
  AND  ($3::uuid IS NULL OR s.plan_id = $3)
  AND  ($4::text = '' OR (s.number::text = $4::text OR strpos(lower(s.buyer_name), lower($4::text)) > 0
                    OR strpos(lower(s.buyer_email), lower($4::text)) > 0 OR strpos(s.buyer_phone, $4::text) > 0))
  AND  ($5::timestamptz IS NULL OR (s.created_at, s.id) < ($5::timestamptz, $6::uuid))
  AND  (NOT $7::boolean OR cardinality(` + shopSubscriptionAttentionSQL + `) > 0)
  AND  ($9::uuid IS NULL OR s.id = $9)
ORDER  BY s.created_at DESC, s.id DESC
LIMIT  $8`

// shopSubscriptionColumnsS is shopSubscriptionColumns qualified with s.
const shopSubscriptionColumnsS = `s.id, s.org_id, s.plan_id, s.number, s.status, s.payment_mode, s.currency, s.lifecycle_no,
       s.customer_id, s.buyer_name, s.buyer_email, s.buyer_phone, s.buyer_email_norm, s.locale, s.anchor_day,
       s.next_charge_at, s.cycle_seq, s.age_confirmed_at, s.age_confirmed_min, s.consent_at,
       s.consent_terms_version, s.consent_text_sha256, s.consent_ip_hash, s.link_epoch, s.pause_reason,
       s.cancel_notice_at, s.cancel_recorded_at, s.cancel_channel, s.cancel_note, s.version, s.created_at,
       s.updated_at`

// ListShopSubscriptionsPage reads one page of an organization's subscriptions.
func (q *Queries) ListShopSubscriptionsPage(ctx context.Context, f ShopSubscriptionListFilter) ([]ShopSubscriptionListRow, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionsPage, f.OrgID, f.Status, f.PlanID, f.Q,
		f.AfterCreatedAt, f.AfterID, f.Attention, f.Limit, f.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionListRow
	for rows.Next() {
		var r ShopSubscriptionListRow
		s := &r.Subscription
		if err := rows.Scan(&s.ID, &s.OrgID, &s.PlanID, &s.Number, &s.Status, &s.PaymentMode, &s.Currency,
			&s.LifecycleNo, &s.CustomerID, &s.BuyerName, &s.BuyerEmail, &s.BuyerPhone, &s.BuyerEmailNorm,
			&s.Locale, &s.AnchorDay, &s.NextChargeAt, &s.CycleSeq, &s.AgeConfirmedAt, &s.AgeConfirmedMin,
			&s.ConsentAt, &s.ConsentTermsVersion, &s.ConsentTextSHA256, &s.ConsentIPHash, &s.LinkEpoch,
			&s.PauseReason, &s.CancelNoticeAt, &s.CancelRecordedAt, &s.CancelChannel, &s.CancelNote,
			&s.Version, &s.CreatedAt, &s.UpdatedAt,
			&r.PlanTitle, &r.BoxSize, &r.TotalMinor, &r.PriceOutdated, &r.ForeignCard, &r.Attention); err != nil {
			return nil, err
		}
		if r.Attention == nil {
			r.Attention = []string{}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const shopSubscriptionForeignDeclines = `-- name: ShopSubscriptionForeignDeclines :one
SELECT count(*) FILTER (WHERE x.state = 'declined'),
       count(*) FILTER (WHERE x.state IN ('declined','succeeded','late_success'))
FROM   shop_subscription_charges x
JOIN   shop_subscription_cards k ON k.id = x.card_id
JOIN   shop_subscriptions s ON s.id = k.subscription_id
WHERE  s.org_id = $1 AND k.foreign_card AND x.kind = 'token'`

// ShopSubscriptionForeignDeclines counts the organization's charges of
// foreign cards that ended: declined ones and all of them.
func (q *Queries) ShopSubscriptionForeignDeclines(ctx context.Context, orgID uuid.UUID) (declined, total int64, err error) {
	err = q.db.QueryRow(ctx, shopSubscriptionForeignDeclines, orgID).Scan(&declined, &total)
	return declined, total, err
}

// ─────────────────────────────────────────────────────────────────────────────
// Detail
// ─────────────────────────────────────────────────────────────────────────────

const listShopSubscriptionItemSets = `-- name: ListShopSubscriptionItemSets :many
SELECT ` + shopSubscriptionItemSetColumns + `
FROM   shop_subscription_item_sets
WHERE  subscription_id = $1
ORDER  BY from_cycle_no`

// ListShopSubscriptionItemSets lists every box version of a subscription.
func (q *Queries) ListShopSubscriptionItemSets(ctx context.Context, subscriptionID uuid.UUID) ([]ShopSubscriptionItemSetRow, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionItemSets, subscriptionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionItemSetRow
	for rows.Next() {
		r, err := scanShopSubscriptionItemSetRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const listShopSubscriptionAddresses = `-- name: ListShopSubscriptionAddresses :many
SELECT ` + shopSubscriptionAddressColumns + `
FROM   shop_subscription_addresses
WHERE  subscription_id = $1
ORDER  BY from_cycle_no`

// ListShopSubscriptionAddresses lists every address version of a subscription.
func (q *Queries) ListShopSubscriptionAddresses(ctx context.Context, subscriptionID uuid.UUID) ([]ShopSubscriptionAddressRow, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionAddresses, subscriptionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionAddressRow
	for rows.Next() {
		r, err := scanShopSubscriptionAddressRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// Deliveries due soon
// ─────────────────────────────────────────────────────────────────────────────

// ShopSubscriptionUpcomingRow is a cycle due in the window with its
// subscription's list fields.
type ShopSubscriptionUpcomingRow struct {
	Cycle        ShopSubscriptionCycleRow
	Number       int32
	BuyerName    string
	Currency     string
	Subscription uuid.UUID
}

const listUpcomingShopSubscriptionCycles = `-- name: ListUpcomingShopSubscriptionCycles :many
SELECT c.id, c.subscription_id, c.cycle_no, c.period_month, c.charge_at, c.state, c.block_reason,
       c.item_set_id, c.address_id, c.amount_minor, c.credited_charge_id, c.created_at, c.updated_at,
       s.number, s.buyer_name, s.currency
FROM   shop_subscription_cycles c
JOIN   shop_subscriptions s ON s.id = c.subscription_id
WHERE  s.org_id = $1 AND c.charge_at < $2
  AND  c.state IN ('scheduled','dunning','charging','link_open','skipped','blocked')
  AND  (c.state <> 'skipped' OR c.charge_at >= now())
ORDER  BY c.charge_at, c.id
LIMIT  $3`

// ListUpcomingShopSubscriptionCycles lists an organization's cycles due before
// until that will be charged (scheduled, dunning, charging, link_open) or
// that are blocked or (still ahead) skipped; months already overdue and
// still open come too.
func (q *Queries) ListUpcomingShopSubscriptionCycles(ctx context.Context, orgID uuid.UUID, until time.Time, limit int32) ([]ShopSubscriptionUpcomingRow, error) {
	rows, err := q.db.Query(ctx, listUpcomingShopSubscriptionCycles, orgID, until, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionUpcomingRow
	for rows.Next() {
		var r ShopSubscriptionUpcomingRow
		c := &r.Cycle
		if err := rows.Scan(&c.ID, &c.SubscriptionID, &c.CycleNo, &c.PeriodMonth, &c.ChargeAt, &c.State,
			&c.BlockReason, &c.ItemSetID, &c.AddressID, &c.AmountMinor, &c.CreditedChargeID, &c.CreatedAt,
			&c.UpdatedAt, &r.Number, &r.BuyerName, &r.Currency); err != nil {
			return nil, err
		}
		r.Subscription = c.SubscriptionID
		out = append(out, r)
	}
	return out, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// Operator actions
// ─────────────────────────────────────────────────────────────────────────────

const latestShopSubscriptionCycleEventAt = `-- name: LatestShopSubscriptionCycleEventAt :one
SELECT max(at) FROM shop_subscription_events
WHERE  subscription_id = $1 AND kind = $2 AND data->>'cycle_id' = $3::text`

// LatestShopSubscriptionCycleEventAt is when the journal last recorded kind
// for a cycle (nil when never).
func (q *Queries) LatestShopSubscriptionCycleEventAt(ctx context.Context, subscriptionID uuid.UUID, kind string, cycleID uuid.UUID) (*time.Time, error) {
	var at *time.Time
	err := q.db.QueryRow(ctx, latestShopSubscriptionCycleEventAt, subscriptionID, kind, cycleID.String()).Scan(&at)
	return at, err
}

// ShopLateRefundRow is one refund of a late subscription payment.
type ShopLateRefundRow struct {
	ID               uuid.UUID
	State            string
	ProviderRefundID *string
	IdempotencyKey   string
}

const listShopLateRefunds = `-- name: ListShopLateRefunds :many
SELECT id, state, provider_refund_id, idempotency_key
FROM   refunds
WHERE  org_id = $1 AND (idempotency_key = $2 OR starts_with(idempotency_key, $2 || ':'))
ORDER  BY requested_at, id`

// ListShopLateRefunds lists the refunds of a late payment, oldest first: the
// one keyed baseKey and those made again after it (baseKey:<n>).
func (q *Queries) ListShopLateRefunds(ctx context.Context, orgID uuid.UUID, baseKey string) ([]ShopLateRefundRow, error) {
	rows, err := q.db.Query(ctx, listShopLateRefunds, orgID, baseKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopLateRefundRow
	for rows.Next() {
		var r ShopLateRefundRow
		if err := rows.Scan(&r.ID, &r.State, &r.ProviderRefundID, &r.IdempotencyKey); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const resumeShopSubscriptionKeepConsent = `-- name: ResumeShopSubscriptionKeepConsent :one
UPDATE shop_subscriptions
SET    payment_mode = $2, version = version + 1, updated_at = now()
WHERE  id = $1
RETURNING ` + shopSubscriptionColumns

// ResumeShopSubscriptionKeepConsent writes the payment mode of an operator's
// resume and leaves the subscriber's own consent, age confirmation and
// anchor day exactly as they agreed to them; the caller holds the lock and
// has moved the status first.
func (q *Queries) ResumeShopSubscriptionKeepConsent(ctx context.Context, id uuid.UUID, paymentMode string) (ShopSubscriptionRow, error) {
	return scanShopSubscriptionRow(q.db.QueryRow(ctx, resumeShopSubscriptionKeepConsent, id, paymentMode))
}
