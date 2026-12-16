// Hand-maintained typed query wrappers; follow sqlc output conventions.
// source: retries, payment links, stopping and resuming a shop subscription,
// stock blocks and the removal of saved cards (spec
// 08_architecture/73_shop_subscription_execution_ru.md sections 3.3, 6.1-6.5,
// stage S5). The selections read ids WITHOUT locks; every row they name is
// locked again by the working transaction in the order of spec 73 §5.1. No
// query here reads a card token; MarkShopSubscriptionCardDeleted only wipes
// the sealed column.

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

func collectShopSubscriptionChargeRefs(rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close()
}) ([]ShopSubscriptionChargeRef, error) {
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

const listShopSubscriptionChargesOfCycle = `-- name: ListShopSubscriptionChargesOfCycle :many
SELECT ` + shopSubscriptionChargeColumns + `
FROM   shop_subscription_charges
WHERE  cycle_id = $1
ORDER  BY attempt_no`

// ListShopSubscriptionChargesOfCycle lists every attempt of a cycle in order
// (the retry rules read them). The caller holds the cycle's lock when it acts
// on the answer.
func (q *Queries) ListShopSubscriptionChargesOfCycle(ctx context.Context, cycleID uuid.UUID) ([]ShopSubscriptionChargeRow, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionChargesOfCycle, cycleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionChargeRow
	for rows.Next() {
		c, err := scanShopSubscriptionChargeRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const listShopSubscriptionDunningWork = `-- name: ListShopSubscriptionDunningWork :many
SELECT c.id, c.subscription_id, s.org_id
FROM   shop_subscription_cycles c
JOIN   shop_subscriptions s ON s.id = c.subscription_id
WHERE  s.status IN ('active', 'past_due') AND c.charge_at <= now()
  AND  (c.state = 'dunning'
        OR (c.state = 'blocked' AND c.block_reason = 'no_card')
        OR (c.state = 'scheduled'
            AND (s.payment_mode = 'link'
                 OR NOT EXISTS (SELECT 1 FROM shop_subscription_cards k
                                WHERE k.subscription_id = s.id AND k.state IN ('pending', 'active')))))
  -- no attempt of the subscription is under way (any cycle)
  AND  NOT EXISTS (SELECT 1 FROM shop_subscription_charges x
                   JOIN shop_subscription_cycles xc ON xc.id = x.cycle_id
                   WHERE xc.subscription_id = c.subscription_id
                     AND x.state IN ('prepared','dispatched','unknown','link_creating','link_open','link_revoking'))
  -- a month with money in IS listed: the step sends it to review (it is
  -- never retried, unpaid or paused there)
  -- an older cycle still waiting for its money goes first
  AND  NOT EXISTS (SELECT 1 FROM shop_subscription_cycles o
                   WHERE o.subscription_id = c.subscription_id AND o.charge_at < c.charge_at
                     AND o.state IN ('dunning','blocked','charging','link_open','review'))
ORDER  BY c.updated_at, c.id
LIMIT  $1`

// ListShopSubscriptionDunningWork lists the due cycles the retry rules of
// spec 73 §6.1 act on, one per subscription at a time: a cycle in dunning, a
// cycle blocked because no card can be charged, and a scheduled cycle that
// is paid by link (the subscription's mode, or a token-mode subscription
// without a card). Only subscriptions with no attempt under way and no older
// cycle still waiting are listed. The least recently touched come first, so
// cycles that wait for a later retry cannot starve the others: a month whose
// next step is a later retry is touched (TouchShopSubscriptionCycle) and goes
// to the back. A month that money arrived for (paid late and not given back,
// refunded before confirmed) is listed too: the step moves it to review
// instead of leaving it in dunning.
func (q *Queries) ListShopSubscriptionDunningWork(ctx context.Context, limit int32) ([]ShopSubscriptionDue, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionDunningWork, limit)
	if err != nil {
		return nil, err
	}
	return collectShopSubscriptionDue(rows, true)
}

const listShopSubscriptionLinksToClose = `-- name: ListShopSubscriptionLinksToClose :many
SELECT ` + shopSubscriptionChargeRefColumns + `
FROM   shop_subscription_charges c
JOIN   shop_subscription_cycles cy ON cy.id = c.cycle_id
JOIN   shop_subscriptions s ON s.id = cy.subscription_id
JOIN   shop_orders o ON o.id = c.shop_order_id
JOIN   payment_intents pi ON pi.id = c.payment_intent_id
WHERE  c.kind = 'link'
  AND  (c.next_check_at IS NULL OR c.next_check_at <= now())
  -- a payment parked for an operator is never closed or polled by the sweep
  AND  o.status <> 'manual_review' AND pi.state NOT IN ('manual_review', 'succeeded')
  AND  (c.state = 'link_revoking'
        OR (c.state IN ('link_creating', 'link_open')
            AND (o.status <> 'pending_payment'
                 OR o.expires_at <= now() + $2::double precision * interval '1 second')))
ORDER  BY c.next_check_at NULLS FIRST, c.id
LIMIT  $1`

// ListShopSubscriptionLinksToClose lists the link attempts whose page must be
// closed (spec 73 §6.1 steps 5-6): closing was requested (link_revoking), or
// the page's time is over — the order's hold minus holdExtra has passed, or
// the order no longer waits for payment.
func (q *Queries) ListShopSubscriptionLinksToClose(ctx context.Context, limit int32, holdExtra time.Duration) ([]ShopSubscriptionChargeRef, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionLinksToClose, limit, holdExtra.Seconds())
	if err != nil {
		return nil, err
	}
	return collectShopSubscriptionChargeRefs(rows)
}

const listShopSubscriptionLinksToReopen = `-- name: ListShopSubscriptionLinksToReopen :many
SELECT ` + shopSubscriptionChargeRefColumns + `
FROM   shop_subscription_charges c
JOIN   shop_subscription_cycles cy ON cy.id = c.cycle_id
JOIN   shop_subscriptions s ON s.id = cy.subscription_id
JOIN   shop_orders o ON o.id = c.shop_order_id
WHERE  c.kind = 'link' AND c.state = 'link_creating'
  AND  s.status IN ('active', 'past_due')
  AND  c.created_at < now() - $2::double precision * interval '1 second'
  AND  o.status = 'pending_payment'
  AND  o.expires_at > now() + $3::double precision * interval '1 second'
  AND  (c.next_check_at IS NULL OR c.next_check_at <= now())
ORDER  BY c.created_at, c.id
LIMIT  $1`

// ListShopSubscriptionLinksToReopen lists link attempts whose page was never
// created (a lost or failed provider answer) older than olderThan and still
// inside their time, whose next look (next_check_at, the backoff) has come:
// the page is asked for again under the same reference.
func (q *Queries) ListShopSubscriptionLinksToReopen(ctx context.Context, limit int32, olderThan, holdExtra time.Duration) ([]ShopSubscriptionChargeRef, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionLinksToReopen, limit, olderThan.Seconds(), holdExtra.Seconds())
	if err != nil {
		return nil, err
	}
	return collectShopSubscriptionChargeRefs(rows)
}

const setShopSubscriptionChargeRevoking = `-- name: SetShopSubscriptionChargeRevoking :one
UPDATE shop_subscription_charges
SET    state = 'link_revoking', revoke_requested_at = COALESCE(revoke_requested_at, now()), next_check_at = now()
WHERE  id = $1 AND state = $2
RETURNING ` + shopSubscriptionChargeColumns

// SetShopSubscriptionChargeRevoking asks for a link attempt's page to be
// closed (spec 73 §6.1 step 6); pgx.ErrNoRows when it is no longer in from.
func (q *Queries) SetShopSubscriptionChargeRevoking(ctx context.Context, id uuid.UUID, from string) (ShopSubscriptionChargeRow, error) {
	return scanShopSubscriptionChargeRow(q.db.QueryRow(ctx, setShopSubscriptionChargeRevoking, id, from))
}

// ShopSubscriptionStoppable is an attempt a cancellation or a pause must
// look at, read without a lock.
type ShopSubscriptionStoppable struct {
	ChargeID        uuid.UUID
	CycleID         uuid.UUID
	PaymentIntentID uuid.UUID
	State           string
}

const listShopSubscriptionStoppableCharges = `-- name: ListShopSubscriptionStoppableCharges :many
SELECT c.id, c.cycle_id, c.payment_intent_id, c.state
FROM   shop_subscription_charges c
JOIN   shop_subscription_cycles cy ON cy.id = c.cycle_id
WHERE  cy.subscription_id = $1
  AND  c.state IN ('prepared','dispatched','unknown','link_creating','link_open','link_revoking')
ORDER  BY c.payment_intent_id`

// ListShopSubscriptionStoppableCharges lists the attempts of a subscription
// that are not final yet, ordered by payment intent (the order their intents
// are locked in, spec 73 §5.1).
func (q *Queries) ListShopSubscriptionStoppableCharges(ctx context.Context, subscriptionID uuid.UUID) ([]ShopSubscriptionStoppable, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionStoppableCharges, subscriptionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionStoppable
	for rows.Next() {
		var s ShopSubscriptionStoppable
		if err := rows.Scan(&s.ChargeID, &s.CycleID, &s.PaymentIntentID, &s.State); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

const listBlockedShopSubscriptionCycles = `-- name: ListBlockedShopSubscriptionCycles :many
SELECT c.id, c.subscription_id, s.org_id
FROM   shop_subscription_cycles c
JOIN   shop_subscriptions s ON s.id = c.subscription_id
WHERE  c.state = 'blocked' AND s.status IN ('active', 'past_due')
  AND  ((c.block_reason = 'out_of_stock' AND c.updated_at <= now() - $2::double precision * interval '1 second')
        OR c.charge_at <= now() - $3::double precision * interval '1 second')
ORDER  BY c.charge_at, c.id
LIMIT  $1`

// ListBlockedShopSubscriptionCycles lists blocked cycles the sweep acts on
// (spec 73 §6.5): out of stock and untouched for retryAfter (tried again in
// case the goods are back), and any block older than maxAge from its charge
// time (it becomes unpaid).
func (q *Queries) ListBlockedShopSubscriptionCycles(ctx context.Context, limit int32, retryAfter, maxAge time.Duration) ([]ShopSubscriptionDue, error) {
	rows, err := q.db.Query(ctx, listBlockedShopSubscriptionCycles, limit, retryAfter.Seconds(), maxAge.Seconds())
	if err != nil {
		return nil, err
	}
	return collectShopSubscriptionDue(rows, true)
}

// ResumeShopSubscriptionParams are the columns a resume writes besides the
// status (spec 73 §6.4): the new consent, the age confirmed against the
// plan's current threshold, the new anchor day and how the next cycles are
// paid.
type ResumeShopSubscriptionParams struct {
	ID                  uuid.UUID
	AnchorDay           int16
	PaymentMode         string
	AgeConfirmedAt      time.Time
	AgeConfirmedMin     int16
	ConsentAt           time.Time
	ConsentTermsVersion int32
	ConsentTextSHA256   string
	ConsentIPHash       string
}

const resumeShopSubscription = `-- name: ResumeShopSubscription :one
UPDATE shop_subscriptions
SET    anchor_day = $2, payment_mode = $3, age_confirmed_at = $4, age_confirmed_min = $5, consent_at = $6,
       consent_terms_version = $7, consent_text_sha256 = $8, consent_ip_hash = $9,
       version = version + 1, updated_at = now()
WHERE  id = $1
RETURNING ` + shopSubscriptionColumns

// ResumeShopSubscription writes the consent, age, anchor day and payment mode
// of a resume; the caller holds the subscription's lock and has moved the
// status with SetShopSubscriptionState first.
func (q *Queries) ResumeShopSubscription(ctx context.Context, p ResumeShopSubscriptionParams) (ShopSubscriptionRow, error) {
	return scanShopSubscriptionRow(q.db.QueryRow(ctx, resumeShopSubscription, p.ID, p.AnchorDay, p.PaymentMode,
		p.AgeConfirmedAt, p.AgeConfirmedMin, p.ConsentAt, p.ConsentTermsVersion, p.ConsentTextSHA256, p.ConsentIPHash))
}

// ShopSubscriptionCardRef names a saved card the token clean-up acts on.
type ShopSubscriptionCardRef struct {
	CardID         uuid.UUID
	SubscriptionID uuid.UUID
	OrgID          uuid.UUID
}

const listShopSubscriptionCardsToDelete = `-- name: ListShopSubscriptionCardsToDelete :many
SELECT k.id, k.subscription_id, k.org_id
FROM   shop_subscription_cards k
JOIN   shop_subscriptions s ON s.id = k.subscription_id
JOIN   shop_subscription_plans p ON p.id = s.plan_id
WHERE  k.state <> 'deleted'
  AND  (s.status = 'ended'
        OR (s.status = 'cancelled' AND s.cancel_recorded_at IS NOT NULL
            AND s.cancel_recorded_at + make_interval(days => p.token_keep_days) <= now()))
ORDER  BY k.created_at, k.id
LIMIT  $1`

// ListShopSubscriptionCardsToDelete lists the saved cards whose token must go
// (spec 73 §3.3): every card of an ended subscription at once, and of a
// cancelled one token_keep_days after the cancellation was recorded.
func (q *Queries) ListShopSubscriptionCardsToDelete(ctx context.Context, limit int32) ([]ShopSubscriptionCardRef, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionCardsToDelete, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionCardRef
	for rows.Next() {
		var r ShopSubscriptionCardRef
		if err := rows.Scan(&r.CardID, &r.SubscriptionID, &r.OrgID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const countShopSubscriptionCardsSharingToken = `-- name: CountShopSubscriptionCardsSharingToken :one
SELECT count(*)::int
FROM   shop_subscription_cards
WHERE  org_id = $1 AND id <> $2 AND state IN ('pending', 'active')
  AND  token_fingerprint = ANY($3::text[])`

// CountShopSubscriptionCardsSharingToken counts the OTHER live cards (pending,
// active) of the organization that hold the same token, by any of its
// fingerprints (one per key version): the provider's token is deleted only
// when there are none (spec 73 §3.3).
func (q *Queries) CountShopSubscriptionCardsSharingToken(ctx context.Context, orgID, exceptCardID uuid.UUID, fingerprints []string) (int, error) {
	var n int
	err := q.db.QueryRow(ctx, countShopSubscriptionCardsSharingToken, orgID, exceptCardID, fingerprints).Scan(&n)
	return n, err
}

const markShopSubscriptionCardDeleted = `-- name: MarkShopSubscriptionCardDeleted :execrows
UPDATE shop_subscription_cards SET state = 'deleted', token_sealed = '', state_changed_at = now()
WHERE  id = $1 AND state <> 'deleted'`

// MarkShopSubscriptionCardDeleted retires a card for good and wipes its
// sealed token (arena's copy); false when it was deleted already. The caller
// holds the card's lock.
func (q *Queries) MarkShopSubscriptionCardDeleted(ctx context.Context, id uuid.UUID) (bool, error) {
	tag, err := q.db.Exec(ctx, markShopSubscriptionCardDeleted, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ShopSubscriptionAlert is one condition an operator is told about once.
type ShopSubscriptionAlert struct {
	Kind           string
	Ref            uuid.UUID
	SubscriptionID uuid.UUID
	OrgID          uuid.UUID
	Number         int32
	CycleNo        int32
}

const listShopSubscriptionAlerts = `-- name: ListShopSubscriptionAlerts :many
SELECT a.kind, a.ref, a.subscription_id, s.org_id, s.number, a.cycle_no
FROM  (SELECT CASE c.state WHEN 'late_success' THEN 'late_payment' ELSE 'refunded_before_confirm' END AS kind,
              c.id AS ref, cy.subscription_id, cy.cycle_no
       FROM   shop_subscription_charges c
       JOIN   shop_subscription_cycles cy ON cy.id = c.cycle_id
       WHERE  c.state IN ('late_success', 'refunded_before_confirm')
       UNION ALL
       SELECT 'charge_unknown', c.id, cy.subscription_id, cy.cycle_no
       FROM   shop_subscription_charges c
       JOIN   shop_subscription_cycles cy ON cy.id = c.cycle_id
       WHERE  c.state IN ('dispatched', 'unknown')
         AND  c.dispatched_at < now() - $2::double precision * interval '1 second'
       UNION ALL
       SELECT 'merchant_config', cy.id, cy.subscription_id, cy.cycle_no
       FROM   shop_subscription_cycles cy
       WHERE  cy.state = 'blocked' AND cy.block_reason = 'merchant_config'
       UNION ALL
       SELECT 'link_not_closed', c.id, cy.subscription_id, cy.cycle_no
       FROM   shop_subscription_charges c
       JOIN   shop_subscription_cycles cy ON cy.id = c.cycle_id
       JOIN   shop_orders o ON o.id = c.shop_order_id
       WHERE  c.kind = 'link' AND o.status <> 'manual_review'
         AND  ((c.state = 'link_revoking' AND c.revoke_requested_at < now() - $3::double precision * interval '1 second')
               OR (c.state = 'link_open' AND o.expires_at < now() - $3::double precision * interval '1 second'))
       UNION ALL
       SELECT 'link_page_missing', c.id, cy.subscription_id, cy.cycle_no
       FROM   shop_subscription_charges c
       JOIN   shop_subscription_cycles cy ON cy.id = c.cycle_id
       WHERE  c.kind = 'link' AND c.state = 'link_creating'
         AND  c.created_at < now() - $4::double precision * interval '1 second') a
JOIN   shop_subscriptions s ON s.id = a.subscription_id
WHERE  NOT EXISTS (SELECT 1 FROM shop_subscription_events e
                   WHERE e.subscription_id = a.subscription_id AND e.kind = 'ops_alerted'
                     AND e.data->>'alert' = a.kind AND e.data->>'ref' = a.ref::text)
ORDER  BY a.subscription_id, a.ref
LIMIT  $1`

// ListShopSubscriptionAlerts lists the conditions an operator must hear about
// (spec 73 §5.3 Г, §5.5) that were not announced yet: a late payment, a
// payment refunded before arena confirmed it, a charge without an outcome for
// longer than unknownFor, and a cycle blocked by the merchant's
// configuration, a payment link whose closing is not confirmed notClosedFor
// after it was due, and a payment page still not created pageMissingFor after
// its slot was taken. An announcement is the journal entry ops_alerted with the
// same alert and ref.
func (q *Queries) ListShopSubscriptionAlerts(ctx context.Context, limit int32, unknownFor, notClosedFor, pageMissingFor time.Duration) ([]ShopSubscriptionAlert, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionAlerts, limit, unknownFor.Seconds(), notClosedFor.Seconds(), pageMissingFor.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionAlert
	for rows.Next() {
		var a ShopSubscriptionAlert
		if err := rows.Scan(&a.Kind, &a.Ref, &a.SubscriptionID, &a.OrgID, &a.Number, &a.CycleNo); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

const touchShopSubscriptionCycle = `-- name: TouchShopSubscriptionCycle :exec
UPDATE shop_subscription_cycles SET updated_at = now() WHERE id = $1`

// TouchShopSubscriptionCycle moves a month that waits for a later step to
// the back of the retry step's list; the caller holds the cycle's lock.
func (q *Queries) TouchShopSubscriptionCycle(ctx context.Context, id uuid.UUID) error {
	_, err := q.db.Exec(ctx, touchShopSubscriptionCycle, id)
	return err
}

const getOpenShopSubscriptionCycleOfMonthForUpdate = `-- name: GetOpenShopSubscriptionCycleOfMonthForUpdate :one
SELECT ` + shopSubscriptionCycleColumns + `
FROM   shop_subscription_cycles
WHERE  subscription_id = $1 AND period_month = $2 AND state <> 'cancelled'
FOR UPDATE`

// GetOpenShopSubscriptionCycleOfMonthForUpdate locks the one month that is
// not cancelled (shop_subscription_cycles_month_uq); pgx.ErrNoRows when there
// is none. The caller holds the subscription's lock.
func (q *Queries) GetOpenShopSubscriptionCycleOfMonthForUpdate(ctx context.Context, subscriptionID uuid.UUID, periodMonth time.Time) (ShopSubscriptionCycleRow, error) {
	return scanShopSubscriptionCycleRow(q.db.QueryRow(ctx, getOpenShopSubscriptionCycleOfMonthForUpdate, subscriptionID, periodMonth))
}

const setShopSubscriptionCycleChargeAt = `-- name: SetShopSubscriptionCycleChargeAt :one
UPDATE shop_subscription_cycles SET charge_at = $2, updated_at = now()
WHERE  id = $1
RETURNING ` + shopSubscriptionCycleColumns

// SetShopSubscriptionCycleChargeAt moves a month's charge time (a resume's
// "pay now"); the caller holds the cycle's lock.
func (q *Queries) SetShopSubscriptionCycleChargeAt(ctx context.Context, id uuid.UUID, at time.Time) (ShopSubscriptionCycleRow, error) {
	return scanShopSubscriptionCycleRow(q.db.QueryRow(ctx, setShopSubscriptionCycleChargeAt, id, at))
}

const listShopSubscriptionCardsSharingToken = `-- name: ListShopSubscriptionCardsSharingToken :many
SELECT id, subscription_id, org_id
FROM   shop_subscription_cards
WHERE  org_id = $1 AND id <> $2 AND state IN ('pending', 'active')
  AND  token_fingerprint = ANY($3::text[])
ORDER  BY id`

// ListShopSubscriptionCardsSharingToken lists the OTHER live cards of the
// organization that hold the same token (CountShopSubscriptionCardsSharingToken
// names them): a token deleted at the provider leaves them uncharged.
func (q *Queries) ListShopSubscriptionCardsSharingToken(ctx context.Context, orgID, exceptCardID uuid.UUID, fingerprints []string) ([]ShopSubscriptionCardRef, error) {
	rows, err := q.db.Query(ctx, listShopSubscriptionCardsSharingToken, orgID, exceptCardID, fingerprints)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopSubscriptionCardRef
	for rows.Next() {
		var r ShopSubscriptionCardRef
		if err := rows.Scan(&r.CardID, &r.SubscriptionID, &r.OrgID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
