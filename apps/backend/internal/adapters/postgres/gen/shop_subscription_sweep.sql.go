// Hand-maintained typed query wrappers; follow sqlc output conventions.
// source: the cycle sweep of a shop subscription and its token attempts
// (spec 08_architecture/73_shop_subscription_execution_ru.md sections
// 5.2-5.5, stage S4). The selections read ids WITHOUT locks; every row they
// name is locked again by the working transaction in the order of spec 73
// §5.1. No query here reads or writes a card token.

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ShopSubscriptionDue names a subscription (or one of its cycles) a sweep
// step has work for.
type ShopSubscriptionDue struct {
	CycleID        uuid.UUID
	SubscriptionID uuid.UUID
	OrgID          uuid.UUID
}

func collectShopSubscriptionDue(rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close()
}, withCycle bool) ([]ShopSubscriptionDue, error) {
	defer rows.Close()
	var out []ShopSubscriptionDue
	for rows.Next() {
		var d ShopSubscriptionDue
		var err error
		if withCycle {
			err = rows.Scan(&d.CycleID, &d.SubscriptionID, &d.OrgID)
		} else {
			err = rows.Scan(&d.SubscriptionID, &d.OrgID)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// shopSubscriptionNextChargeSQL is the charge time of the cycle after the
// latest one that counts (a cancelled cycle does not), in the plan's zone:
// the anchor day of the following month at the plan's hour. An explicit
// schedule set later (a resume) wins when it is further ahead.
const shopSubscriptionNextChargeSQL = `GREATEST(
    make_timestamptz(extract(year FROM l.last + interval '1 month')::int,
                     extract(month FROM l.last + interval '1 month')::int,
                     s.anchor_day, p.charge_hour_local, 0, 0, p.timezone),
    COALESCE(s.next_charge_at, '-infinity'::timestamptz))`

const listShopSubscriptionsNeedingCycle = `-- name: ListShopSubscriptionsNeedingCycle :many
SELECT s.id, s.org_id
FROM   shop_subscriptions s
JOIN   shop_subscription_plans p ON p.id = s.plan_id
JOIN   LATERAL (SELECT max(c.period_month)::timestamp AS last
                FROM   shop_subscription_cycles c
                WHERE  c.subscription_id = s.id AND c.state <> 'cancelled') l ON true
WHERE  s.status = 'active' AND l.last IS NOT NULL
  AND  ` + shopSubscriptionNextChargeSQL + ` < now() + $2::double precision * interval '1 second'
ORDER  BY s.id
LIMIT  $1`

// ListShopSubscriptionsNeedingCycle lists active subscriptions whose next
// cycle is due within lead (spec 73 §3.4: a cycle is created when its charge
// is less than 7 days away). The caller recomputes the date under the
// subscription's lock before it creates anything.
func (q *Queries) ListShopSubscriptionsNeedingCycle(ctx context.Context, limit int32, lead time.Duration) ([]ShopSubscriptionDue, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionsNeedingCycle, limit, lead.Seconds())
	if err != nil {
		return nil, err
	}
	return collectShopSubscriptionDue(rows, false)
}

const listDueShopSubscriptionCycles = `-- name: ListDueShopSubscriptionCycles :many
SELECT id, subscription_id, org_id
FROM  (SELECT one.id, one.subscription_id, one.org_id, one.charge_at,
              row_number() OVER (PARTITION BY one.org_id ORDER BY one.charge_at, one.id) AS rn
       FROM  (SELECT DISTINCT ON (c.subscription_id) c.id, c.subscription_id, s.org_id, c.charge_at
              FROM   shop_subscription_cycles c
              JOIN   shop_subscriptions s ON s.id = c.subscription_id
              WHERE  c.state = 'scheduled' AND c.charge_at <= now()
                AND  s.status IN ('active', 'past_due') AND s.payment_mode = 'token'
                -- no attempt of the subscription is under way (any cycle)
                AND  NOT EXISTS (SELECT 1 FROM shop_subscription_charges x
                                 JOIN shop_subscription_cycles xc ON xc.id = x.cycle_id
                                 WHERE xc.subscription_id = c.subscription_id
                                   AND x.state IN ('prepared','dispatched','unknown','link_creating',
                                                   'link_open','link_revoking'))
                AND  NOT EXISTS (SELECT 1 FROM shop_subscription_charges x
                                 WHERE x.cycle_id = c.id AND x.state IN ('succeeded','late_success','refunded_before_confirm'))
                -- an attempt arena itself did not send waits before the next one
                AND  NOT EXISTS (SELECT 1 FROM shop_subscription_charges x
                                 WHERE x.cycle_id = c.id AND x.state = 'cancelled_unsent'
                                   AND x.finished_at > now() - interval '15 minutes')
                -- an older cycle still waiting for its money goes first
                AND  NOT EXISTS (SELECT 1 FROM shop_subscription_cycles o
                                 WHERE o.subscription_id = c.subscription_id AND o.charge_at < c.charge_at
                                   AND o.state IN ('dunning','blocked','charging','link_open','review'))
              ORDER  BY c.subscription_id, c.charge_at, c.id) one) d
WHERE  rn <= $1
ORDER  BY charge_at, id
LIMIT  $2`

// ListDueShopSubscriptionCycles lists, for token-mode subscriptions, the
// OLDEST scheduled cycle whose charge time has come, one per subscription,
// and only for a subscription with no attempt under way on any cycle and no
// older cycle still waiting for its money (after an outage a subscription
// is never charged for several months in one pass); at most perOrg per
// organization (spec 73 §4.1: at most 10 charges a pass per organization).
// A cycle whose attempt arena closed unsent less than 15 minutes ago
// (ShopSubscriptionUnsentRetryDelay) waits.
func (q *Queries) ListDueShopSubscriptionCycles(ctx context.Context, perOrg, limit int32) ([]ShopSubscriptionDue, error) {
	rows, err := q.db.Query(ctx, listDueShopSubscriptionCycles, perOrg, limit)
	if err != nil {
		return nil, err
	}
	return collectShopSubscriptionDue(rows, true)
}

const listShopSubscriptionChargesToDispatch = `-- name: ListShopSubscriptionChargesToDispatch :many
SELECT ` + shopSubscriptionChargeRefColumns + `
FROM   shop_subscription_charges c
JOIN   shop_subscription_cycles cy ON cy.id = c.cycle_id
JOIN   shop_subscriptions s ON s.id = cy.subscription_id
WHERE  c.kind = 'token' AND c.state = 'prepared'
  AND  c.created_at < now() - $2::double precision * interval '1 second'
ORDER  BY c.created_at
LIMIT  $1`

// ListShopSubscriptionChargesToDispatch lists token attempts prepared at
// least olderThan ago and never permitted (the worker stopped between steps
// A and B of spec 73 §5.3). Step B re-checks everything before any call.
func (q *Queries) ListShopSubscriptionChargesToDispatch(ctx context.Context, limit int32, olderThan time.Duration) ([]ShopSubscriptionChargeRef, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionChargesToDispatch, limit, olderThan.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionChargeRef
	for rows.Next() {
		r, err := scanShopSubscriptionChargeRef(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const listShopSubscriptionChargesToReconcile = `-- name: ListShopSubscriptionChargesToReconcile :many
SELECT ` + shopSubscriptionChargeRefColumns + `
FROM   shop_subscription_charges c
JOIN   shop_subscription_cycles cy ON cy.id = c.cycle_id
JOIN   shop_subscriptions s ON s.id = cy.subscription_id
WHERE  c.kind = 'token'
  AND  ((c.state = 'dispatched' AND c.dispatch_deadline <= now()
         AND (c.next_check_at IS NULL OR c.next_check_at <= now()))
    OR  (c.state = 'unknown' AND (c.next_check_at IS NULL OR c.next_check_at <= now()))
    OR  (c.state IN ('declined', 'not_sent') AND c.watch_until > now()
         AND c.next_check_at IS NOT NULL AND c.next_check_at <= now()))
ORDER  BY c.next_check_at NULLS FIRST, c.id
LIMIT  $1`

// ListShopSubscriptionChargesToReconcile lists the token attempts whose
// outcome is read back now (spec 73 §5.3 Г): a permit that ran out without an
// answer, an unknown answer, and a closed attempt still watched for a late
// "paid" (48 hours).
func (q *Queries) ListShopSubscriptionChargesToReconcile(ctx context.Context, limit int32) ([]ShopSubscriptionChargeRef, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionChargesToReconcile, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionChargeRef
	for rows.Next() {
		r, err := scanShopSubscriptionChargeRef(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const permitShopSubscriptionCharge = `-- name: PermitShopSubscriptionCharge :one
UPDATE shop_subscription_charges
SET    state = 'dispatched',
       dispatch_deadline = now() + $2::double precision * interval '1 second',
       dispatched_at = now()
WHERE  id = $1 AND state = 'prepared'
RETURNING ` + shopSubscriptionChargeColumns

// PermitShopSubscriptionCharge is step B of spec 73 §5.3: a prepared attempt
// gets its short-lived permit to be sent (dispatched, deadline now + window).
// pgx.ErrNoRows when the attempt is no longer prepared: then nothing may be
// sent. The caller holds the subscription, the cycle and the attempt.
func (q *Queries) PermitShopSubscriptionCharge(ctx context.Context, id uuid.UUID, window time.Duration) (ShopSubscriptionChargeRow, error) {
	return scanShopSubscriptionChargeRow(q.db.QueryRow(ctx, permitShopSubscriptionCharge, id, window.Seconds()))
}

const setShopSubscriptionChargeCheck = `-- name: SetShopSubscriptionChargeCheck :exec
UPDATE shop_subscription_charges SET next_check_at = $2, watch_until = $3 WHERE id = $1`

// SetShopSubscriptionChargeCheck sets when the attempt is read back next and
// until when a closed attempt is watched (nil clears either).
func (q *Queries) SetShopSubscriptionChargeCheck(ctx context.Context, id uuid.UUID, nextCheckAt, watchUntil *time.Time) error {
	_, err := q.db.Exec(ctx, setShopSubscriptionChargeCheck, id, nextCheckAt, watchUntil)
	return err
}

// ShopSubscriptionChargeDecline is the provider's refusal of one attempt.
type ShopSubscriptionChargeDecline struct {
	ErrorCode     *int32
	DeclineCode   *string
	DeclineReason *string
	Retryable     *bool
	CardInvalid   bool
}

const recordShopSubscriptionChargeDecline = `-- name: RecordShopSubscriptionChargeDecline :exec
UPDATE shop_subscription_charges
SET    error_code = $2, decline_code = $3, decline_reason = $4, retryable = $5, card_invalid = $6
WHERE  id = $1`

// RecordShopSubscriptionChargeDecline stores why the provider refused the
// attempt (the retry rules of spec 73 §6.1 read it).
func (q *Queries) RecordShopSubscriptionChargeDecline(ctx context.Context, id uuid.UUID, d ShopSubscriptionChargeDecline) error {
	_, err := q.db.Exec(ctx, recordShopSubscriptionChargeDecline, id, d.ErrorCode, d.DeclineCode, d.DeclineReason,
		d.Retryable, d.CardInvalid)
	return err
}

const setShopSubscriptionNextChargeAt = `-- name: SetShopSubscriptionNextChargeAt :execrows
UPDATE shop_subscriptions SET next_charge_at = $2, version = version + 1, updated_at = now()
WHERE  id = $1 AND next_charge_at IS DISTINCT FROM $2`

// SetShopSubscriptionNextChargeAt moves the date the buyer sees as the next
// charge; false when it already was that. The caller holds the
// subscription's lock.
func (q *Queries) SetShopSubscriptionNextChargeAt(ctx context.Context, id uuid.UUID, at *time.Time) (bool, error) {
	tag, err := q.db.Exec(ctx, setShopSubscriptionNextChargeAt, id, at)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

const getShopSubscriptionCardForUpdate = `-- name: GetShopSubscriptionCardForUpdate :one
SELECT ` + shopSubscriptionCardColumns + `
FROM   shop_subscription_cards
WHERE  id = $1 AND subscription_id = $2
FOR UPDATE`

// GetShopSubscriptionCardForUpdate locks one card of a subscription.
func (q *Queries) GetShopSubscriptionCardForUpdate(ctx context.Context, id, subscriptionID uuid.UUID) (ShopSubscriptionCardRow, error) {
	return scanShopSubscriptionCardRow(q.db.QueryRow(ctx, getShopSubscriptionCardForUpdate, id, subscriptionID))
}

const getShopSubscriptionCard = `-- name: GetShopSubscriptionCard :one
SELECT ` + shopSubscriptionCardColumns + `
FROM   shop_subscription_cards
WHERE  id = $1 AND subscription_id = $2`

// GetShopSubscriptionCard reads one card of a subscription without a lock.
func (q *Queries) GetShopSubscriptionCard(ctx context.Context, id, subscriptionID uuid.UUID) (ShopSubscriptionCardRow, error) {
	return scanShopSubscriptionCardRow(q.db.QueryRow(ctx, getShopSubscriptionCard, id, subscriptionID))
}

const getShopSubscriptionCharge = `-- name: GetShopSubscriptionCharge :one
SELECT ` + shopSubscriptionChargeColumns + `
FROM   shop_subscription_charges
WHERE  id = $1 AND cycle_id = $2`

// GetShopSubscriptionCharge reads one attempt of a cycle without a lock.
func (q *Queries) GetShopSubscriptionCharge(ctx context.Context, id, cycleID uuid.UUID) (ShopSubscriptionChargeRow, error) {
	return scanShopSubscriptionChargeRow(q.db.QueryRow(ctx, getShopSubscriptionCharge, id, cycleID))
}

const getShopSubscriptionCycle = `-- name: GetShopSubscriptionCycle :one
SELECT ` + shopSubscriptionCycleColumns + `
FROM   shop_subscription_cycles
WHERE  id = $1 AND subscription_id = $2`

// GetShopSubscriptionCycle reads one cycle of a subscription without a lock.
func (q *Queries) GetShopSubscriptionCycle(ctx context.Context, id, subscriptionID uuid.UUID) (ShopSubscriptionCycleRow, error) {
	return scanShopSubscriptionCycleRow(q.db.QueryRow(ctx, getShopSubscriptionCycle, id, subscriptionID))
}

// ShopSubscriptionUnsentRetryDelay is how long a cycle waits after arena
// closed one of its attempts unsent (the literal in
// listDueShopSubscriptionCycles).
const ShopSubscriptionUnsentRetryDelay = 15 * time.Minute

const countRecentUnsentShopSubscriptionCharges = `-- name: CountRecentUnsentShopSubscriptionCharges :one
SELECT count(*)::int
FROM   shop_subscription_charges
WHERE  cycle_id = $1 AND state = 'cancelled_unsent' AND finished_at > $2`

// CountRecentUnsentShopSubscriptionCharges counts the attempts of a cycle
// arena closed unsent since a moment.
func (q *Queries) CountRecentUnsentShopSubscriptionCharges(ctx context.Context, cycleID uuid.UUID, since time.Time) (int, error) {
	var n int
	err := q.db.QueryRow(ctx, countRecentUnsentShopSubscriptionCharges, cycleID, since).Scan(&n)
	return n, err
}
