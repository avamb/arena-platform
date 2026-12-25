-- event_delete_impact.sql — what deleting an event would touch (EC-10).

-- name: EventDeleteImpact :one
-- Live sessions, orders that were EVER paid (paid / partially_refunded /
-- refunded — the same set the summaries call "paid") and every ticket issued
-- for a session of the event. Deleting is refused when either of the last two
-- is above zero: the buyers hold valid tickets, so the only exit is archive.
-- The last three count purchases under way: live holds, orders waiting for a
-- payment or a decision, and payments that may still succeed (a created or
-- requires_action one only while its page may be open). The delete reads them
-- after LockEventSessions, so a hold is either counted or refused by the gate.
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
                 AND COALESCE(pi.page_expires_at, pi.created_at + interval '24 hours') > now())))::bigint AS open_payments;

-- name: LockEventSessions :exec
-- Locks every session of the event in id order, the lock each hold takes
-- before it checks that the session is on sale.
SELECT id FROM sessions
WHERE  event_id = $1
ORDER  BY id
FOR NO KEY UPDATE;

-- name: SessionOpenSales :one
-- The purchases under way of one session.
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
                 AND COALESCE(pi.page_expires_at, pi.created_at + interval '24 hours') > now())))::bigint AS open_payments;
