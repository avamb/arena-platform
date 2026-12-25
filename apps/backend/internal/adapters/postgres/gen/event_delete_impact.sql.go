// Hand-maintained typed query wrapper; follows sqlc output conventions.
// Run `make sqlc-generate` (requires sqlc >= v1.26) to regenerate from source.
// source: event_delete_impact.sql

package gen

import (
	"context"

	"github.com/google/uuid"
)

const eventDeleteImpact = `-- name: EventDeleteImpact :one
SELECT
    (SELECT count(*) FROM sessions s
      WHERE s.event_id = $1 AND s.deleted_at IS NULL)::bigint            AS sessions,
    (SELECT count(*) FROM orders o
      WHERE o.event_id = $1
        AND o.status IN ('paid', 'partially_refunded', 'refunded'))::bigint AS paid_orders,
    (SELECT count(*) FROM tickets t
       JOIN sessions s ON s.id = t.session_id
      WHERE s.event_id = $1)::bigint                                       AS tickets,
    (SELECT count(*) FROM reservations r
      WHERE r.session_id IN (SELECT s.id FROM sessions s WHERE s.event_id = $1)
        AND r.state IN ('draft', 'active') AND r.expires_at > now())::bigint AS live_holds,
    (SELECT count(*) FROM orders o
      WHERE o.session_id IN (SELECT s.id FROM sessions s WHERE s.event_id = $1)
        AND o.status IN ('pending_payment', 'manual_review'))::bigint        AS open_orders,
    (SELECT count(*) FROM payment_intents pi
       JOIN checkout_sessions cs ON cs.id = pi.checkout_session_id
       JOIN reservations r       ON r.id  = cs.reservation_id
      WHERE r.session_id IN (SELECT s.id FROM sessions s WHERE s.event_id = $1)
        AND (pi.state IN ('processing', 'authorized', 'manual_review')
             OR (pi.state IN ('created', 'requires_action')
                 AND COALESCE(pi.page_expires_at, pi.created_at + interval '24 hours') > now())))::bigint AS open_payments`

// EventDeleteImpactRow is what deleting an event would touch: its live
// sessions, the orders that were ever paid (paid, partially refunded or
// refunded) and every ticket issued for any of its sessions.
type EventDeleteImpactRow struct {
	Sessions   int64 `json:"sessions"`
	PaidOrders int64 `json:"paid_orders"`
	Tickets    int64 `json:"tickets"`
	OpenSales
}

// OpenSales are the purchases under way of an event or a session: live holds,
// orders waiting for a payment or a decision (pending_payment, manual_review)
// and payments that may still succeed.
type OpenSales struct {
	LiveHolds    int64 `json:"live_holds"`
	OpenOrders   int64 `json:"open_orders"`
	OpenPayments int64 `json:"open_payments"`
}

// EventDeleteImpact counts, in one round trip, what an event's deletion would
// affect. An event with paid orders or issued tickets must never be deleted
// (archive instead): the caller refuses with 409 event.has_paid_orders. An
// event with a purchase under way waits for it: 409 event.has_open_orders.
func (q *Queries) EventDeleteImpact(ctx context.Context, eventID uuid.UUID) (EventDeleteImpactRow, error) {
	var r EventDeleteImpactRow
	err := q.db.QueryRow(ctx, eventDeleteImpact, eventID).Scan(&r.Sessions, &r.PaidOrders, &r.Tickets,
		&r.LiveHolds, &r.OpenOrders, &r.OpenPayments)
	return r, err
}

const lockEventSessions = `-- name: LockEventSessions :exec
SELECT id FROM sessions
WHERE  event_id = $1
ORDER  BY id
FOR NO KEY UPDATE`

// LockEventSessions locks every session of the event in id order. A hold
// locks the same row before its sale gate, so once this returns a hold is
// either committed (EventDeleteImpact counts it) or waits and then finds the
// event deleted. Call it inside the deleting transaction.
func (q *Queries) LockEventSessions(ctx context.Context, eventID uuid.UUID) error {
	_, err := q.db.Exec(ctx, lockEventSessions, eventID)
	return err
}

const sessionOpenSales = `-- name: SessionOpenSales :one
SELECT
    (SELECT count(*) FROM reservations r
      WHERE r.session_id = $1
        AND r.state IN ('draft', 'active') AND r.expires_at > now())::bigint AS live_holds,
    (SELECT count(*) FROM orders o
      WHERE o.session_id = $1
        AND o.status IN ('pending_payment', 'manual_review'))::bigint        AS open_orders,
    (SELECT count(*) FROM payment_intents pi
       JOIN checkout_sessions cs ON cs.id = pi.checkout_session_id
       JOIN reservations r       ON r.id  = cs.reservation_id
      WHERE r.session_id = $1
        AND (pi.state IN ('processing', 'authorized', 'manual_review')
             OR (pi.state IN ('created', 'requires_action')
                 AND COALESCE(pi.page_expires_at, pi.created_at + interval '24 hours') > now())))::bigint AS open_payments`

// SessionOpenSales counts the purchases under way of one session. The caller
// holds the session row lock.
func (q *Queries) SessionOpenSales(ctx context.Context, sessionID uuid.UUID) (OpenSales, error) {
	var r OpenSales
	err := q.db.QueryRow(ctx, sessionOpenSales, sessionID).Scan(&r.LiveHolds, &r.OpenOrders, &r.OpenPayments)
	return r, err
}
