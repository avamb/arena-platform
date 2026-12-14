// Hand-maintained typed query wrapper; follows sqlc output conventions.
// Run `make sqlc-generate` (requires sqlc >= v1.26) to regenerate from source.
// source: orders.sql

package gen

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// ─────────────────────────────────────────────────────────────────────────────
// OrderRow — shared result type for all orders queries
// ─────────────────────────────────────────────────────────────────────────────

// OrderRow is the result type returned by every orders query (migration
// 0092, W1-A6a, feature #486, spec §3.3). Money columns are bigint minor
// units; the DB enforces Total = Subtotal - Discount + Charge via CHECK.
// CustomerID, ExternalRef, PromoCodeID, buyer_* and payment_method are nil
// when unset; PaidAt/CancelledAt/ExpiresAt are nil until the corresponding
// lifecycle transition happens.
type OrderRow struct {
	ID                uuid.UUID       `json:"id"`
	SystemID          int64           `json:"system_id"`
	OrgID             uuid.UUID       `json:"org_id"`
	ChannelID         uuid.UUID       `json:"channel_id"`
	EventID           uuid.UUID       `json:"event_id"`
	SessionID         uuid.UUID       `json:"session_id"`
	CustomerID        *uuid.UUID      `json:"customer_id"`
	CheckoutSessionID uuid.UUID       `json:"checkout_session_id"`
	ReservationID     uuid.UUID       `json:"reservation_id"`
	ExternalRef       *string         `json:"external_ref"`
	Source            string          `json:"source"`
	Status            string          `json:"status"`
	Currency          string          `json:"currency"`
	Subtotal          int64           `json:"subtotal"`
	Discount          int64           `json:"discount"`
	Charge            int64           `json:"charge"`
	Total             int64           `json:"total"`
	ChargePercentBP   int32           `json:"charge_percent_bp"`
	PromoCodeID       *uuid.UUID      `json:"promo_code_id"`
	BuyerName         *string         `json:"buyer_name"`
	BuyerEmail        *string         `json:"buyer_email"`
	BuyerPhone        *string         `json:"buyer_phone"`
	PaymentMethod     *string         `json:"payment_method"`
	PaidAt            *time.Time      `json:"paid_at"`
	CancelledAt       *time.Time      `json:"cancelled_at"`
	ExpiresAt         *time.Time      `json:"expires_at"`
	Metadata          json.RawMessage `json:"metadata"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
	// SalesLinkID is the tracked sales link (migration 0167) the buyer came
	// through, nil when none. Attribution is the cleaned touch json ('{}' when
	// none), see spec 43 section 3.
	SalesLinkID *uuid.UUID      `json:"sales_link_id"`
	Attribution json.RawMessage `json:"attribution"`
	// IsTest is copied from sales_channels.is_test by a trigger when the order
	// is inserted and never changes afterwards (migration 0202).
	IsTest bool `json:"is_test"`
}

// scanOrderRow scans a single orders row.
func scanOrderRow(row interface {
	Scan(dest ...any) error
}) (OrderRow, error) {
	var o OrderRow
	err := row.Scan(
		&o.ID,
		&o.SystemID,
		&o.OrgID,
		&o.ChannelID,
		&o.EventID,
		&o.SessionID,
		&o.CustomerID,
		&o.CheckoutSessionID,
		&o.ReservationID,
		&o.ExternalRef,
		&o.Source,
		&o.Status,
		&o.Currency,
		&o.Subtotal,
		&o.Discount,
		&o.Charge,
		&o.Total,
		&o.ChargePercentBP,
		&o.PromoCodeID,
		&o.BuyerName,
		&o.BuyerEmail,
		&o.BuyerPhone,
		&o.PaymentMethod,
		&o.PaidAt,
		&o.CancelledAt,
		&o.ExpiresAt,
		&o.Metadata,
		&o.CreatedAt,
		&o.UpdatedAt,
		&o.SalesLinkID,
		&o.Attribution,
		&o.IsTest,
	)
	return o, err
}

// ─────────────────────────────────────────────────────────────────────────────
// InsertOrder
// ─────────────────────────────────────────────────────────────────────────────

const insertOrder = `-- name: InsertOrder :one
INSERT INTO orders (
    org_id, channel_id, event_id, session_id, customer_id,
    checkout_session_id, reservation_id, external_ref, source, status,
    currency, subtotal, discount, charge, total, charge_percent_bp,
    promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
    expires_at, metadata, sales_link_id, attribution
)
VALUES (
    $1, $2, $3, $4, $5,
    $6, $7, $8, $9, $10,
    $11, $12, $13, $14, $15, $16,
    $17, $18, $19, $20, $21,
    $22, $23, $24, COALESCE($25::jsonb, '{}'::jsonb)
)
RETURNING id, system_id, org_id, channel_id, event_id, session_id, customer_id,
          checkout_session_id, reservation_id, external_ref, source, status,
          currency, subtotal, discount, charge, total, charge_percent_bp,
          promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
          paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
          sales_link_id, attribution, is_test`

// InsertOrder creates a new order row. system_id defaults to the next value
// of compatibility_system_id_seq (>= 1e9), matching customers/tickets, so
// Bil24 wire responses can surface it as orderId. metadata may be nil, in
// which case the '{}'::jsonb column default applies.
//
// salesLinkID and attribution (migration 0167, spec 43 section 4.4) are the
// sales link the order is attributed to and the cleaned attribution object;
// nil means no link and an empty attribution means '{}'.
func (q *Queries) InsertOrder(
	ctx context.Context,
	orgID, channelID, eventID, sessionID uuid.UUID,
	customerID *uuid.UUID,
	checkoutSessionID, reservationID uuid.UUID,
	externalRef *string,
	source, status string,
	currency string,
	subtotal, discount, charge, total int64,
	chargePercentBP int32,
	promoCodeID *uuid.UUID,
	buyerName, buyerEmail, buyerPhone, paymentMethod *string,
	expiresAt *time.Time,
	metadata json.RawMessage,
	salesLinkID *uuid.UUID,
	attribution json.RawMessage,
) (OrderRow, error) {
	row := q.db.QueryRow(ctx, insertOrder,
		orgID, channelID, eventID, sessionID, customerID,
		checkoutSessionID, reservationID, externalRef, source, status,
		currency, subtotal, discount, charge, total, chargePercentBP,
		promoCodeID, buyerName, buyerEmail, buyerPhone, paymentMethod,
		expiresAt, metadata, salesLinkID, nullIfEmptyJSON(attribution),
	)
	return scanOrderRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// GetOrderByID
// ─────────────────────────────────────────────────────────────────────────────

const getOrderByID = `-- name: GetOrderByID :one
SELECT id, system_id, org_id, channel_id, event_id, session_id, customer_id,
       checkout_session_id, reservation_id, external_ref, source, status,
       currency, subtotal, discount, charge, total, charge_percent_bp,
       promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
       paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
       sales_link_id, attribution, is_test
FROM   orders
WHERE  id = $1
  AND  org_id = $2`

// GetOrderByID fetches an order by its UUID PK, scoped to the given org.
// Returns pgx.ErrNoRows when not found or owned by another org.
func (q *Queries) GetOrderByID(ctx context.Context, id, orgID uuid.UUID) (OrderRow, error) {
	row := q.db.QueryRow(ctx, getOrderByID, id, orgID)
	return scanOrderRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// LockOrderForUpdate
// ─────────────────────────────────────────────────────────────────────────────

const lockOrderForUpdate = `-- name: LockOrderForUpdate :one
SELECT id, system_id, org_id, channel_id, event_id, session_id, customer_id,
       checkout_session_id, reservation_id, external_ref, source, status,
       currency, subtotal, discount, charge, total, charge_percent_bp,
       promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
       paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
       sales_link_id, attribution, is_test
FROM   orders
WHERE  id = $1
  AND  org_id = $2
FOR UPDATE`

// LockOrderForUpdate is GetOrderByID plus a row-level lock (payment-window
// contract, owner decision 2026-09-13): PAY_ORDER calls this FIRST, inside
// its transaction, so concurrent PAY_ORDER calls for the same order
// serialize on the lock instead of racing a read-then-write status
// decision. Returns pgx.ErrNoRows when not found or owned by another org.
// MUST be called inside a transaction.
func (q *Queries) LockOrderForUpdate(ctx context.Context, id, orgID uuid.UUID) (OrderRow, error) {
	row := q.db.QueryRow(ctx, lockOrderForUpdate, id, orgID)
	return scanOrderRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// GetOrderBySystemID
// ─────────────────────────────────────────────────────────────────────────────

const getOrderBySystemID = `-- name: GetOrderBySystemID :one
SELECT id, system_id, org_id, channel_id, event_id, session_id, customer_id,
       checkout_session_id, reservation_id, external_ref, source, status,
       currency, subtotal, discount, charge, total, charge_percent_bp,
       promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
       paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
       sales_link_id, attribution, is_test
FROM   orders
WHERE  system_id = $1`

// GetOrderBySystemID fetches an order by the bigint system_id exposed to
// Bil24 clients as orderId (GET_ORDER_INFO, spec §7.8). Returns
// pgx.ErrNoRows when absent.
func (q *Queries) GetOrderBySystemID(ctx context.Context, systemID int64) (OrderRow, error) {
	row := q.db.QueryRow(ctx, getOrderBySystemID, systemID)
	return scanOrderRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// GetOrderByCheckoutSession
// ─────────────────────────────────────────────────────────────────────────────

const getOrderByCheckoutSession = `-- name: GetOrderByCheckoutSession :one
SELECT id, system_id, org_id, channel_id, event_id, session_id, customer_id,
       checkout_session_id, reservation_id, external_ref, source, status,
       currency, subtotal, discount, charge, total, charge_percent_bp,
       promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
       paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
       sales_link_id, attribution, is_test
FROM   orders
WHERE  checkout_session_id = $1`

// GetOrderByCheckoutSession loads the order minted from a checkout session
// (orders is 1:1 with checkout_sessions). Ticket issuance and the payment
// webhook both hold a checkout_session_id rather than an order id, so this is
// their entry point (W1-A6c, feature #488, spec §7.9 step 5 / §14.1). Returns
// pgx.ErrNoRows for a checkout session that never produced an order, which is
// a legitimate state for sessions created before the order aggregate existed.
func (q *Queries) GetOrderByCheckoutSession(ctx context.Context, checkoutSessionID uuid.UUID) (OrderRow, error) {
	row := q.db.QueryRow(ctx, getOrderByCheckoutSession, checkoutSessionID)
	return scanOrderRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// GetOrderByReservationID
// ─────────────────────────────────────────────────────────────────────────────

const getOrderByReservationID = `-- name: GetOrderByReservationID :one
SELECT id, system_id, org_id, channel_id, event_id, session_id, customer_id,
       checkout_session_id, reservation_id, external_ref, source, status,
       currency, subtotal, discount, charge, total, charge_percent_bp,
       promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
       paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
       sales_link_id, attribution, is_test
FROM   orders
WHERE  reservation_id = $1`

// GetOrderByReservationID loads the order holding a given reservation
// (orders is 1:1 with the reservation that backs its hold). CANCEL_RESERVATION
// (spec §7.12, feature #496) is keyed on the wire `reservationId` rather than
// an order id, so this is its lookup path. Returns pgx.ErrNoRows for a
// reservation that never became an order (or does not exist).
func (q *Queries) GetOrderByReservationID(ctx context.Context, reservationID uuid.UUID) (OrderRow, error) {
	row := q.db.QueryRow(ctx, getOrderByReservationID, reservationID)
	return scanOrderRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// FindOpenOrderByCustomerSession
// ─────────────────────────────────────────────────────────────────────────────

const findOpenOrderByCustomerSession = `-- name: FindOpenOrderByCustomerSession :one
SELECT id, system_id, org_id, channel_id, event_id, session_id, customer_id,
       checkout_session_id, reservation_id, external_ref, source, status,
       currency, subtotal, discount, charge, total, charge_percent_bp,
       promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
       paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
       sales_link_id, attribution, is_test
FROM   orders
WHERE  customer_id = $1
  AND  session_id = $2
  AND  status = 'pending_payment'`

// FindOpenOrderByCustomerSession resolves the single pending_payment order
// for a (customer, event session) pair, mirroring the partial unique index
// orders_one_pending_per_customer_session_uq. Used by CREATE_ORDER_EXT's
// "one open order per customer+session" rule (spec §3.3/§7.7). Returns
// pgx.ErrNoRows when there is no open order.
func (q *Queries) FindOpenOrderByCustomerSession(ctx context.Context, customerID, sessionID uuid.UUID) (OrderRow, error) {
	row := q.db.QueryRow(ctx, findOpenOrderByCustomerSession, customerID, sessionID)
	return scanOrderRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// ListOrdersByOrg
// ─────────────────────────────────────────────────────────────────────────────

const listOrdersByOrg = `-- name: ListOrdersByOrg :many
SELECT id, system_id, org_id, channel_id, event_id, session_id, customer_id,
       checkout_session_id, reservation_id, external_ref, source, status,
       currency, subtotal, discount, charge, total, charge_percent_bp,
       promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
       paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
       sales_link_id, attribution, is_test
FROM   orders
WHERE  org_id = $1
  AND  ($2 = '' OR status = $2)
  AND  ($3 = '' OR buyer_name  % $3 OR buyer_email % $3 OR buyer_phone % $3)
  AND  ($4::uuid IS NULL OR session_id = $4)
  AND  ($5::timestamptz IS NULL OR created_at >= $5)
  AND  ($6::timestamptz IS NULL OR created_at <= $6)
  AND  NOT (source = 'public_feed' AND buyer_email IS NULL
            AND status IN ('pending_payment', 'expired', 'cancelled', 'abandoned'))
ORDER  BY created_at DESC, id DESC
LIMIT  $7 OFFSET $8`

// ListOrdersByOrg lists orders for an organization, most recent first,
// optionally filtered by status, event session, a created_at range
// (W1-A6d, feature #489, spec §14.2), and fuzzy-matched against buyer_name /
// buyer_email / buyer_phone via pg_trgm similarity (the orders_buyer_*_trgm
// gin indexes back this predicate). Pass "" for statusFilter or search, and
// nil for sessionID/from/to, to skip the corresponding filter.
func (q *Queries) ListOrdersByOrg(
	ctx context.Context,
	orgID uuid.UUID,
	statusFilter, search string,
	sessionID *uuid.UUID,
	from, to *time.Time,
	limit, offset int32,
) ([]OrderRow, error) {
	rows, err := q.db.Query(ctx, listOrdersByOrg, orgID, statusFilter, search, sessionID, from, to, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var orders []OrderRow
	for rows.Next() {
		o, err := scanOrderRow(rows)
		if err != nil {
			return nil, err
		}
		orders = append(orders, o)
	}
	return orders, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// ListOrdersByCustomerAndOrg
// ─────────────────────────────────────────────────────────────────────────────

const listOrdersByCustomerAndOrg = `-- name: ListOrdersByCustomerAndOrg :many
SELECT id, system_id, org_id, channel_id, event_id, session_id, customer_id,
       checkout_session_id, reservation_id, external_ref, source, status,
       currency, subtotal, discount, charge, total, charge_percent_bp,
       promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
       paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
       sales_link_id, attribution, is_test
FROM   orders
WHERE  org_id = $1
  AND  customer_id = $2
ORDER  BY created_at DESC, id DESC
LIMIT  $3 OFFSET $4`

// ListOrdersByCustomerAndOrg lists every order a customer placed within one
// org, most recent first (W1-A4d, feature #482: the customer card's "org
// orders" tab, spec §12.3). Unlike ListOrdersByOrg this is an exact
// customer_id match, not a trgm search.
func (q *Queries) ListOrdersByCustomerAndOrg(
	ctx context.Context,
	orgID, customerID uuid.UUID,
	limit, offset int32,
) ([]OrderRow, error) {
	rows, err := q.db.Query(ctx, listOrdersByCustomerAndOrg, orgID, customerID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var orders []OrderRow
	for rows.Next() {
		o, err := scanOrderRow(rows)
		if err != nil {
			return nil, err
		}
		orders = append(orders, o)
	}
	return orders, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// UpdateOrderStatus
// ─────────────────────────────────────────────────────────────────────────────

const updateOrderStatus = `-- name: UpdateOrderStatus :one
UPDATE orders
SET    status       = $3,
       paid_at      = COALESCE($4, paid_at),
       cancelled_at = COALESCE($5, cancelled_at),
       updated_at   = now()
WHERE  id = $1
  AND  org_id = $2
RETURNING id, system_id, org_id, channel_id, event_id, session_id, customer_id,
          checkout_session_id, reservation_id, external_ref, source, status,
          currency, subtotal, discount, charge, total, charge_percent_bp,
          promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
          paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
          sales_link_id, attribution, is_test`

// UpdateOrderStatus transitions status and stamps the matching lifecycle
// timestamp. Pass nil for paidAt/cancelledAt to leave the existing column
// value untouched, non-nil to set it (used by the ordering package's
// MarkPaid / Cancel / Expire). Returns pgx.ErrNoRows when the order does not
// exist or belongs to another org.
func (q *Queries) UpdateOrderStatus(
	ctx context.Context,
	id, orgID uuid.UUID,
	status string,
	paidAt, cancelledAt *time.Time,
) (OrderRow, error) {
	row := q.db.QueryRow(ctx, updateOrderStatus, id, orgID, status, paidAt, cancelledAt)
	return scanOrderRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// UpdateOrderCheckout
// ─────────────────────────────────────────────────────────────────────────────

const updateOrderCheckout = `-- name: UpdateOrderCheckout :one
UPDATE orders
SET    external_ref       = $3,
       checkout_session_id = $4,
       reservation_id     = $5,
       currency           = $6,
       subtotal           = $7,
       discount           = $8,
       charge             = $9,
       total              = $10,
       charge_percent_bp  = $11,
       promo_code_id      = $12,
       buyer_name         = COALESCE($13, buyer_name),
       buyer_email        = COALESCE($14, buyer_email),
       buyer_phone        = COALESCE($15, buyer_phone),
       expires_at         = $16,
       updated_at         = now()
WHERE  id = $1
  AND  org_id = $2
  AND  status = 'pending_payment'
RETURNING id, system_id, org_id, channel_id, event_id, session_id, customer_id,
          checkout_session_id, reservation_id, external_ref, source, status,
          currency, subtotal, discount, charge, total, charge_percent_bp,
          promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
          paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
          sales_link_id, attribution, is_test`

// UpdateOrderCheckout re-points a still-open order at a freshly priced
// checkout session and rewrites its money columns (spec §7.7 step 5: a repeat
// CREATE_ORDER_EXT for the same customer+session returns the SAME orderId with
// updated external_ref, lines and sums). Buyer fields are only overwritten
// when non-nil, so a later request that omits e.g. fullName does not erase it.
//
// The status guard makes the update a no-op (pgx.ErrNoRows) once the order has
// been paid, cancelled or expired — a racing payment webhook must win.
func (q *Queries) UpdateOrderCheckout(
	ctx context.Context,
	id, orgID uuid.UUID,
	externalRef *string,
	checkoutSessionID, reservationID uuid.UUID,
	currency string,
	subtotal, discount, charge, total int64,
	chargePercentBP int32,
	promoCodeID *uuid.UUID,
	buyerName, buyerEmail, buyerPhone *string,
	expiresAt *time.Time,
) (OrderRow, error) {
	row := q.db.QueryRow(ctx, updateOrderCheckout,
		id, orgID, externalRef, checkoutSessionID, reservationID,
		currency, subtotal, discount, charge, total, chargePercentBP,
		promoCodeID, buyerName, buyerEmail, buyerPhone, expiresAt,
	)
	return scanOrderRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// SetOrderAttribution
// ─────────────────────────────────────────────────────────────────────────────

const setOrderAttribution = `-- name: SetOrderAttribution :one
UPDATE orders
SET    sales_link_id = $3,
       attribution   = COALESCE($4::jsonb, '{}'::jsonb),
       updated_at    = now()
WHERE  id = $1
  AND  org_id = $2
  AND  status = 'pending_payment'
RETURNING id, system_id, org_id, channel_id, event_id, session_id, customer_id,
          checkout_session_id, reservation_id, external_ref, source, status,
          currency, subtotal, discount, charge, total, charge_percent_bp,
          promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
          paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
          sales_link_id, attribution, is_test`

// SetOrderAttribution rewrites the attribution of a still-open order (spec 43
// section 4.4: a repeat CREATE_ORDER_EXT of the same cart with another
// attribution updates the order, last touch wins). Like UpdateOrderCheckout it
// is a no-op (pgx.ErrNoRows) once the order left pending_payment. An empty
// attribution stores '{}'.
func (q *Queries) SetOrderAttribution(
	ctx context.Context,
	id, orgID uuid.UUID,
	salesLinkID *uuid.UUID,
	attribution json.RawMessage,
) (OrderRow, error) {
	row := q.db.QueryRow(ctx, setOrderAttribution, id, orgID, salesLinkID, nullIfEmptyJSON(attribution))
	return scanOrderRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// OrderItemRow — shared result type for all order_items queries
// ─────────────────────────────────────────────────────────────────────────────

// OrderItemRow is the result type returned by every order_items query.
// order_items has one row PER UNIT (ticket or GA unit), never per category
// (spec §3.3): this is what GET_CART.seatList / ticketList need. SessionSeatID
// is nil for GA units minted without a seat row; TicketID is nil until
// IssueTicketsForCheckout backfills it via UpdateOrderItemTicket.
type OrderItemRow struct {
	ID            uuid.UUID  `json:"id"`
	OrderID       uuid.UUID  `json:"order_id"`
	Ordinal       int32      `json:"ordinal"`
	Kind          string     `json:"kind"`
	TierID        uuid.UUID  `json:"tier_id"`
	SessionSeatID *uuid.UUID `json:"session_seat_id"`
	TicketID      *uuid.UUID `json:"ticket_id"`
	UnitPrice     int64      `json:"unit_price"`
	Discount      int64      `json:"discount"`
	Charge        int64      `json:"charge"`
	Total         int64      `json:"total"`
}

// scanOrderItemRow scans a single order_items row.
func scanOrderItemRow(row interface {
	Scan(dest ...any) error
}) (OrderItemRow, error) {
	var i OrderItemRow
	err := row.Scan(
		&i.ID,
		&i.OrderID,
		&i.Ordinal,
		&i.Kind,
		&i.TierID,
		&i.SessionSeatID,
		&i.TicketID,
		&i.UnitPrice,
		&i.Discount,
		&i.Charge,
		&i.Total,
	)
	return i, err
}

const insertOrderItem = `-- name: InsertOrderItem :one
INSERT INTO order_items (
    order_id, ordinal, kind, tier_id, session_seat_id, ticket_id,
    unit_price, discount, charge, total
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING id, order_id, ordinal, kind, tier_id, session_seat_id, ticket_id,
          unit_price, discount, charge, total`

// InsertOrderItem adds one unit (ticket or GA unit) to an order. Pass nil
// for sessionSeatID on GA units minted without a seat row, and nil for
// ticketID until IssueTicketsForCheckout mints the ticket.
func (q *Queries) InsertOrderItem(
	ctx context.Context,
	orderID uuid.UUID,
	ordinal int32,
	kind string,
	tierID uuid.UUID,
	sessionSeatID, ticketID *uuid.UUID,
	unitPrice, discount, charge, total int64,
) (OrderItemRow, error) {
	row := q.db.QueryRow(ctx, insertOrderItem,
		orderID, ordinal, kind, tierID, sessionSeatID, ticketID,
		unitPrice, discount, charge, total,
	)
	return scanOrderItemRow(row)
}

const listOrderItemsByOrder = `-- name: ListOrderItemsByOrder :many
SELECT id, order_id, ordinal, kind, tier_id, session_seat_id, ticket_id,
       unit_price, discount, charge, total
FROM   order_items
WHERE  order_id = $1
ORDER  BY ordinal ASC`

// ListOrderItemsByOrder enumerates every line of an order in wire order
// (spec §3.3: order_items is one row per unit, feeding GET_ORDER_INFO.
// ticketList / GET_TICKETS_BY_ORDER directly).
func (q *Queries) ListOrderItemsByOrder(ctx context.Context, orderID uuid.UUID) ([]OrderItemRow, error) {
	rows, err := q.db.Query(ctx, listOrderItemsByOrder, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []OrderItemRow
	for rows.Next() {
		i, err := scanOrderItemRow(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	return items, rows.Err()
}

const setOrderPaymentMethod = `-- name: SetOrderPaymentMethod :exec
UPDATE orders
SET    payment_method = $3,
       updated_at     = now()
WHERE  id = $1
  AND  org_id = $2`

// SetOrderPaymentMethod records how the order was paid (spec §7.9: the Bil24
// compat gateway's PAY_ORDER stores the WooCommerce payment method verbatim).
// Kept separate from UpdateOrderStatus so the ordering aggregate's transition
// guard stays the single owner of the status column.
func (q *Queries) SetOrderPaymentMethod(ctx context.Context, id, orgID uuid.UUID, method string) error {
	_, err := q.db.Exec(ctx, setOrderPaymentMethod, id, orgID, method)
	return err
}

const updateOrderItemTicket = `-- name: UpdateOrderItemTicket :exec
UPDATE order_items
SET    ticket_id = $2
WHERE  id = $1`

// UpdateOrderItemTicket backfills ticket_id on an order item once
// IssueTicketsForCheckout mints the ticket row for that unit.
func (q *Queries) UpdateOrderItemTicket(ctx context.Context, id, ticketID uuid.UUID) error {
	_, err := q.db.Exec(ctx, updateOrderItemTicket, id, ticketID)
	return err
}

const deleteOrderItemsByOrder = `-- name: DeleteOrderItemsByOrder :exec
DELETE FROM order_items
WHERE  order_id = $1
  AND  ticket_id IS NULL`

// DeleteOrderItemsByOrder clears the per-unit lines of a still-unticketed
// order so they can be rewritten from the reconciled cart (spec §7.7 step 5).
// Items that already carry a ticket_id are deliberately NOT deleted: a ticket
// is issued only after payment, and an order with issued tickets is never a
// candidate for line rewriting.
func (q *Queries) DeleteOrderItemsByOrder(ctx context.Context, orderID uuid.UUID) error {
	_, err := q.db.Exec(ctx, deleteOrderItemsByOrder, orderID)
	return err
}

// ─────────────────────────────────────────────────────────────────────────────
// OrderEventRow — shared result type for all order_events queries
// ─────────────────────────────────────────────────────────────────────────────

// OrderEventRow is the result type returned by every order_events query.
// Type is a free-form event kind (spec §3.3: created|lines_reconciled|paid|
// amount_mismatch|hold_expired|hold_reacquired|cancelled|ticket_refunded|
// note); Actor is 'gateway:<channel display_number>' | 'user:<uuid>' |
// 'system'.
type OrderEventRow struct {
	ID        uuid.UUID       `json:"id"`
	OrderID   uuid.UUID       `json:"order_id"`
	Type      string          `json:"type"`
	Actor     string          `json:"actor"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

// scanOrderEventRow scans a single order_events row.
func scanOrderEventRow(row interface {
	Scan(dest ...any) error
}) (OrderEventRow, error) {
	var e OrderEventRow
	err := row.Scan(
		&e.ID,
		&e.OrderID,
		&e.Type,
		&e.Actor,
		&e.Payload,
		&e.CreatedAt,
	)
	return e, err
}

const insertOrderEvent = `-- name: InsertOrderEvent :one
INSERT INTO order_events (order_id, type, actor, payload)
VALUES ($1, $2, $3, $4)
RETURNING id, order_id, type, actor, payload, created_at`

// InsertOrderEvent appends one audit-trail row. payload may be nil, in
// which case the '{}'::jsonb column default applies.
func (q *Queries) InsertOrderEvent(
	ctx context.Context,
	orderID uuid.UUID,
	eventType, actor string,
	payload json.RawMessage,
) (OrderEventRow, error) {
	row := q.db.QueryRow(ctx, insertOrderEvent, orderID, eventType, actor, payload)
	return scanOrderEventRow(row)
}

const listOrderEventsByOrder = `-- name: ListOrderEventsByOrder :many
SELECT id, order_id, type, actor, payload, created_at
FROM   order_events
WHERE  order_id = $1
ORDER  BY created_at ASC`

// ListOrderEventsByOrder enumerates the audit trail of an order, oldest
// first (the order-drawer timeline reads this in this order).
func (q *Queries) ListOrderEventsByOrder(ctx context.Context, orderID uuid.UUID) ([]OrderEventRow, error) {
	rows, err := q.db.Query(ctx, listOrderEventsByOrder, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []OrderEventRow
	for rows.Next() {
		e, err := scanOrderEventRow(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// ListExpirableOrders
// ─────────────────────────────────────────────────────────────────────────────

const listExpirableOrders = `-- name: ListExpirableOrders :many
SELECT o.id, o.system_id, o.org_id, o.channel_id, o.event_id, o.session_id,
       o.customer_id, o.checkout_session_id, o.reservation_id, o.external_ref,
       o.source, o.status, o.currency, o.subtotal, o.discount, o.charge,
       o.total, o.charge_percent_bp, o.promo_code_id, o.buyer_name,
       o.buyer_email, o.buyer_phone, o.payment_method, o.paid_at,
       o.cancelled_at, o.expires_at, o.metadata, o.created_at, o.updated_at,
       o.sales_link_id, o.attribution, o.is_test
FROM   orders o
WHERE  o.status = 'pending_payment'
  AND  o.expires_at IS NOT NULL
  AND  o.expires_at < $1
  AND  NOT EXISTS (
           SELECT 1 FROM payment_intents pi
           WHERE  pi.checkout_session_id = o.checkout_session_id
             AND  pi.state = 'succeeded'
       )
  AND  NOT EXISTS (
           SELECT 1 FROM shop_orders s
           JOIN payment_intents pi ON pi.checkout_session_id = s.checkout_session_id
           WHERE s.checkout_session_id = o.checkout_session_id AND s.origin = 'ticket_cart'
             AND s.status = 'pending_payment' AND pi.state IN ('processing', 'manual_review')
       )
  AND  NOT EXISTS (
           SELECT 1 FROM reservations r
           WHERE  r.id = o.reservation_id
             AND  r.paying_until IS NOT NULL
             AND  r.paying_until > $1
       )
  AND  NOT EXISTS (
           SELECT 1 FROM payment_intents pi
           WHERE  pi.checkout_session_id = o.checkout_session_id
             AND  pi.state IN ('created', 'requires_action')
             AND  pi.page_expires_at IS NOT NULL
             AND  pi.page_expires_at + make_interval(secs => $3::float8) > $1
       )
ORDER  BY o.expires_at ASC
LIMIT  $2`

// ListExpirableOrders returns the candidate set of the order.expire_sweep
// worker job (W1-A6b, spec §14.1): pending_payment orders past their
// expires_at deadline whose checkout session never produced a succeeded
// payment intent. Orders that DID get paid in the window between expires_at
// and the sweep tick are deliberately excluded so the sweep can never expire
// a paid purchase.
//
// Spec 67 section 5.2: an order whose reservation is paying (paying_until
// after before) or whose open payment attempt's provider page is alive until
// page_expires_at + grace (the hard limit) is not a candidate either. Rows
// without paying_until and page_expires_at behave as before.
func (q *Queries) ListExpirableOrders(ctx context.Context, before time.Time, grace time.Duration, limit int32) ([]OrderRow, error) {
	rows, err := q.db.Query(ctx, listExpirableOrders, before, limit, grace.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var orders []OrderRow
	for rows.Next() {
		o, err := scanOrderRow(rows)
		if err != nil {
			return nil, err
		}
		orders = append(orders, o)
	}
	return orders, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// ExpireOrderIfStillPending
// ─────────────────────────────────────────────────────────────────────────────

const expireOrderIfStillPending = `-- name: ExpireOrderIfStillPending :one
UPDATE orders
SET    status     = 'expired',
       updated_at = now()
WHERE  id     = $1
  AND  status = 'pending_payment'
RETURNING id, system_id, org_id, channel_id, event_id, session_id, customer_id,
          checkout_session_id, reservation_id, external_ref, source, status,
          currency, subtotal, discount, charge, total, charge_percent_bp,
          promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
          paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
          sales_link_id, attribution, is_test`

// ExpireOrderIfStillPending flips one order to 'expired' only while it is
// still pending_payment. The status guard is what makes the sweep safe to run
// concurrently with a payment webhook: whichever transaction commits second
// matches zero rows and gets pgx.ErrNoRows instead of clobbering a paid order.
func (q *Queries) ExpireOrderIfStillPending(ctx context.Context, id uuid.UUID) (OrderRow, error) {
	row := q.db.QueryRow(ctx, expireOrderIfStillPending, id)
	return scanOrderRow(row)
}
