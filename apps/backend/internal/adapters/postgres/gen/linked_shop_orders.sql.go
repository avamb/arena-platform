// Hand-maintained typed query wrappers.
// source: linked_shop_orders.sql

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

const lockLinkedShopCheckout = `-- name: LockLinkedShopCheckout :one
SELECT ` + selectCheckoutSessionColumns + `
FROM checkout_sessions WHERE id = $1 FOR UPDATE`

func (q *Queries) LockLinkedShopCheckout(ctx context.Context, id uuid.UUID) (CheckoutSessionRow, error) {
	return scanCheckoutSessionRow(q.db.QueryRow(ctx, lockLinkedShopCheckout, id))
}

// LockLinkedShopTicketOrder takes the foreign key lock before the shop
// locks, so inserting or updating the linked order already holds it.
func (q *Queries) LockLinkedShopTicketOrder(ctx context.Context, checkoutID uuid.UUID) (OrderRow, error) {
	return scanOrderRow(q.db.QueryRow(ctx, getOrderByCheckoutSession+" FOR KEY SHARE", checkoutID))
}

const linkedShopOrdersSelect = `SELECT ` + shopOrderColumns + `
FROM shop_orders WHERE checkout_session_id = $1 AND org_id = $2 AND origin = 'ticket_cart'
ORDER BY id`

func (q *Queries) ListLinkedShopOrdersForUpdate(ctx context.Context, checkoutID, orgID uuid.UUID) ([]ShopOrderRow, error) {
	rows, err := q.db.Query(ctx, `-- name: ListLinkedShopOrdersForUpdate :many
`+linkedShopOrdersSelect+" FOR UPDATE", checkoutID, orgID)
	if err != nil {
		return nil, err
	}
	return collectShopOrders(rows)
}

func (q *Queries) ListLinkedShopOrders(ctx context.Context, checkoutID, orgID uuid.UUID) ([]ShopOrderRow, error) {
	rows, err := q.db.Query(ctx, `-- name: ListLinkedShopOrders :many
`+linkedShopOrdersSelect, checkoutID, orgID)
	if err != nil {
		return nil, err
	}
	return collectShopOrders(rows)
}

const lockLinkedShopSession = `-- name: LockLinkedShopSession :one
SELECT s.event_id, s.currency, s.start_at, s.status,
       EXISTS (
           SELECT 1 FROM ticket_tiers t
           WHERE t.session_id = s.id AND t.admits AND (
               EXISTS (SELECT 1 FROM orders o JOIN order_items oi ON oi.order_id = o.id
                       WHERE o.checkout_session_id = cs.id AND o.org_id = cs.org_id AND oi.tier_id = t.id)
               OR (r.session_id = s.id AND r.state = 'active'
                   AND NOT EXISTS (SELECT 1 FROM orders o JOIN order_items oi ON oi.order_id = o.id
                                   WHERE o.checkout_session_id = cs.id AND o.org_id = cs.org_id)
                   AND (
                   r.tier_id = t.id
                   OR EXISTS (SELECT 1 FROM reservation_ga_items ga
                              WHERE ga.reservation_id = r.id AND ga.tier_id = t.id)
                   OR EXISTS (SELECT 1 FROM reservation_seats rs JOIN session_seats ss ON ss.id = rs.session_seat_id
                              WHERE rs.reservation_id = r.id AND ss.session_id = s.id AND ss.tier_id = t.id)
               ))
           )
       )
FROM checkout_sessions cs
JOIN reservations r ON r.id = cs.reservation_id AND r.org_id = cs.org_id
JOIN sessions s ON s.id = $2 AND s.deleted_at IS NULL
JOIN events e ON e.id = s.event_id AND e.org_id = cs.org_id AND e.deleted_at IS NULL
WHERE cs.id = $1
FOR KEY SHARE OF s`

type LinkedShopSessionRow struct {
	EventID  uuid.UUID
	Currency string
	StartAt  time.Time
	Status   string
	Admits   bool
}

func (q *Queries) LockLinkedShopSession(ctx context.Context, checkoutID, sessionID uuid.UUID) (LinkedShopSessionRow, error) {
	var s LinkedShopSessionRow
	err := q.db.QueryRow(ctx, lockLinkedShopSession, checkoutID, sessionID).
		Scan(&s.EventID, &s.Currency, &s.StartAt, &s.Status, &s.Admits)
	return s, err
}

const insertLinkedShopOrder = `-- name: InsertLinkedShopOrder :one
INSERT INTO shop_orders (org_id, order_token, buyer_name, buyer_email, buyer_phone, buyer_locale, customer_id,
                        origin, delivery_kind, checkout_session_id, pickup_session_id, ticket_order_id,
                        currency, subtotal, total, metadata)
VALUES ($1, $2, $3, $4, $5, $6, $7, 'ticket_cart', 'pickup', $8, $9, $10,
        $11, $12, $12, jsonb_build_object('lines_version', $13::bigint))
RETURNING ` + shopOrderColumns

func (q *Queries) InsertLinkedShopOrder(ctx context.Context, o ShopOrderRow, linesVersion int64) (ShopOrderRow, error) {
	return scanShopOrderRow(q.db.QueryRow(ctx, insertLinkedShopOrder, o.OrgID, o.OrderToken, o.BuyerName, o.BuyerEmail,
		o.BuyerPhone, o.BuyerLocale, o.CustomerID, o.CheckoutSessionID, o.PickupSessionID, o.TicketOrderID,
		o.Currency, o.Total, linesVersion))
}

const updateLinkedShopOrder = `-- name: UpdateLinkedShopOrder :one
UPDATE shop_orders
SET status = $2, subtotal = $3, total = $3,
    cancelled_at = CASE WHEN $2 = 'cancelled' THEN now() END,
    expires_at = NULL, buyer_name = $4, buyer_email = $5, buyer_phone = $6,
    buyer_locale = $7, customer_id = $8, ticket_order_id = $9,
    metadata = metadata || jsonb_build_object('lines_version', $10::bigint), updated_at = now()
WHERE id = $1 AND origin = 'ticket_cart'
RETURNING ` + shopOrderColumns

func (q *Queries) UpdateLinkedShopOrder(ctx context.Context, o ShopOrderRow, linesVersion int64) (ShopOrderRow, error) {
	return scanShopOrderRow(q.db.QueryRow(ctx, updateLinkedShopOrder, o.ID, o.Status, o.Total, o.BuyerName,
		o.BuyerEmail, o.BuyerPhone, o.BuyerLocale, o.CustomerID, o.TicketOrderID, linesVersion))
}

const deleteLinkedShopOrderItems = `-- name: DeleteLinkedShopOrderItems :exec
DELETE FROM shop_order_items WHERE order_id = $1`

func (q *Queries) DeleteLinkedShopOrderItems(ctx context.Context, orderID uuid.UUID) error {
	_, err := q.db.Exec(ctx, deleteLinkedShopOrderItems, orderID)
	return err
}
