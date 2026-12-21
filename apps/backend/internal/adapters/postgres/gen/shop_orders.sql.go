// Hand-maintained typed query wrappers; follow sqlc output conventions.
// source: shop orders and stock of migration 0172 (spec 08_architecture/47
// sections 2 and 3)

package gen

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ShopOrderRow is one shop_orders row.
type ShopOrderRow struct {
	ID              uuid.UUID       `json:"id"`
	OrgID           uuid.UUID       `json:"org_id"`
	Number          int64           `json:"number"`
	OrderToken      string          `json:"order_token"`
	CustomerID      *uuid.UUID      `json:"customer_id"`
	Status          string          `json:"status"`
	BuyerName       string          `json:"buyer_name"`
	BuyerEmail      string          `json:"buyer_email"`
	BuyerPhone      string          `json:"buyer_phone"`
	ShipName        string          `json:"ship_name"`
	ShipAddress1    string          `json:"ship_address1"`
	ShipAddress2    string          `json:"ship_address2"`
	ShipCity        string          `json:"ship_city"`
	ShipPostal      string          `json:"ship_postal"`
	ShipCountry     string          `json:"ship_country"`
	DeliveryKind    string          `json:"delivery_kind"`
	DeliveryNote    string          `json:"delivery_note"`
	Currency        string          `json:"currency"`
	Subtotal        int64           `json:"subtotal"`
	Discount        int64           `json:"discount"`
	ShippingFee     int64           `json:"shipping_fee"`
	Total           int64           `json:"total"`
	RefundedMinor   int64           `json:"refunded_minor"`
	PaymentIntentID *uuid.UUID      `json:"payment_intent_id"`
	Provider        *string         `json:"provider"`
	BuyerLocale     *string         `json:"buyer_locale"`
	Source          string          `json:"source"`
	ExternalRef     *string         `json:"external_ref"`
	PaidAt          *time.Time      `json:"paid_at"`
	ShippedAt       *time.Time      `json:"shipped_at"`
	CancelledAt     *time.Time      `json:"cancelled_at"`
	TrackingNote    string          `json:"tracking_note"`
	ExpiresAt       *time.Time      `json:"expires_at"`
	Metadata        json.RawMessage `json:"metadata"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
	StaffNote       string          `json:"staff_note"`
	StaffNoteBy     string          `json:"staff_note_by"`
	StaffNoteAt     *time.Time      `json:"staff_note_at"`
	// ReviewReason says why a manual_review order waits for a person:
	// late_payment_no_stock or payment_unconfirmed (migration 0180); nil
	// otherwise.
	ReviewReason *string `json:"review_reason"`
	// PromoCodeID is the personal "Refer a friend" code the order was bought
	// with (migration 0191); discount holds what it took off the goods.
	PromoCodeID *uuid.UUID `json:"promo_code_id"`
	// FulfillmentStep is the parcel's progress (migration 0199): waiting,
	// packed, handed_over, delivered or failed; nil for an unpaid order or one
	// with nothing to ship.
	FulfillmentStep   *string    `json:"fulfillment_step"`
	Origin            string     `json:"origin"`
	CheckoutSessionID *uuid.UUID `json:"checkout_session_id"`
	TicketOrderID     *uuid.UUID `json:"ticket_order_id"`
	PickupSessionID   *uuid.UUID `json:"pickup_session_id"`
}

const shopOrderColumns = `id, org_id, number, order_token, customer_id, status, buyer_name, buyer_email, buyer_phone,
       ship_name, ship_address1, ship_address2, ship_city, ship_postal, ship_country, delivery_kind,
       delivery_note, currency, subtotal, discount, shipping_fee, total, refunded_minor,
       payment_intent_id, provider, buyer_locale, source, external_ref, paid_at, shipped_at,
       cancelled_at, tracking_note, expires_at, metadata, created_at, updated_at,
       staff_note, staff_note_by, staff_note_at, review_reason, promo_code_id, fulfillment_step,
       origin, checkout_session_id, ticket_order_id, pickup_session_id`

func scanShopOrderRow(row interface{ Scan(dest ...any) error }) (ShopOrderRow, error) {
	var o ShopOrderRow
	err := row.Scan(&o.ID, &o.OrgID, &o.Number, &o.OrderToken, &o.CustomerID, &o.Status, &o.BuyerName,
		&o.BuyerEmail, &o.BuyerPhone, &o.ShipName, &o.ShipAddress1, &o.ShipAddress2, &o.ShipCity,
		&o.ShipPostal, &o.ShipCountry, &o.DeliveryKind, &o.DeliveryNote, &o.Currency, &o.Subtotal,
		&o.Discount, &o.ShippingFee, &o.Total, &o.RefundedMinor, &o.PaymentIntentID, &o.Provider,
		&o.BuyerLocale, &o.Source, &o.ExternalRef, &o.PaidAt, &o.ShippedAt, &o.CancelledAt,
		&o.TrackingNote, &o.ExpiresAt, &o.Metadata, &o.CreatedAt, &o.UpdatedAt,
		&o.StaffNote, &o.StaffNoteBy, &o.StaffNoteAt, &o.ReviewReason, &o.PromoCodeID, &o.FulfillmentStep,
		&o.Origin, &o.CheckoutSessionID, &o.TicketOrderID, &o.PickupSessionID)
	return o, err
}

func collectShopOrders(rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close()
}) ([]ShopOrderRow, error) {
	defer rows.Close()
	var out []ShopOrderRow
	for rows.Next() {
		o, err := scanShopOrderRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// InsertShopOrderParams are the columns of a new order. Status "" means
// pending_payment, Source "" means web.
type InsertShopOrderParams struct {
	OrgID        uuid.UUID
	OrderToken   string
	Status       string
	BuyerName    string
	BuyerEmail   string
	BuyerPhone   string
	ShipName     string
	ShipAddress1 string
	ShipAddress2 string
	ShipCity     string
	ShipPostal   string
	ShipCountry  string
	DeliveryKind string
	DeliveryNote string
	Currency     string
	Subtotal     int64
	Discount     int64
	ShippingFee  int64
	Total        int64
	BuyerLocale  *string
	Source       string
	ExternalRef  *string
	ExpiresAt    *time.Time
	CustomerID   *uuid.UUID
	// BuyerIPHash is the salted hash of the client key at checkout (the
	// live-unpaid cap per address counts it); nil = unknown.
	BuyerIPHash *string
	// PromoCodeID is the personal code the order was bought with; Discount is
	// what it took off Subtotal.
	PromoCodeID     *uuid.UUID
	TicketOrderID   *uuid.UUID
	PickupSessionID *uuid.UUID
	Origin          string
	// Attribution is the cleaned attribution object of the storefront
	// (migration 0263); nil or empty stores '{}'.
	Attribution json.RawMessage
}

const lockShopBuyer = `-- name: LockShopBuyer :exec
SELECT pg_advisory_xact_lock(hashtextextended('shop_buyer:' || $1::text || ':' || lower($2::text), 0))`

// LockShopBuyer serializes the checkouts of one buyer e-mail in one shop for
// the rest of the transaction, so the pending-order cap cannot be raced.
func (q *Queries) LockShopBuyer(ctx context.Context, orgID uuid.UUID, email string) error {
	_, err := q.db.Exec(ctx, lockShopBuyer, orgID, email)
	return err
}

const countLivePendingShopOrders = `-- name: CountLivePendingShopOrders :one
SELECT count(*)::int FROM shop_orders
WHERE  org_id = $1 AND lower(buyer_email) = lower($2) AND origin NOT IN ('ticket_cart', 'subscription')
  AND  status = 'pending_payment' AND expires_at > now()`

// CountLivePendingShopOrders counts a buyer's orders in one shop that still
// hold goods. Orders of a subscription cycle (origin subscription) never count:
// the buyer did not place them, so they must not block the buyer's own
// checkout (spec 73 §2, S1).
func (q *Queries) CountLivePendingShopOrders(ctx context.Context, orgID uuid.UUID, email string) (int, error) {
	var n int
	err := q.db.QueryRow(ctx, countLivePendingShopOrders, orgID, email).Scan(&n)
	return n, err
}

const countLivePendingShopOrdersByIP = `-- name: CountLivePendingShopOrdersByIP :one
SELECT count(*)::int FROM shop_orders
WHERE  org_id = $1 AND buyer_ip_hash = $2 AND origin NOT IN ('ticket_cart', 'subscription')
  AND  status = 'pending_payment' AND expires_at > now()`

// CountLivePendingShopOrdersByIP counts the orders of one client key (the
// salted hash stored as buyer_ip_hash) in one shop that still hold goods;
// subscription orders never count.
func (q *Queries) CountLivePendingShopOrdersByIP(ctx context.Context, orgID uuid.UUID, ipHash string) (int, error) {
	var n int
	err := q.db.QueryRow(ctx, countLivePendingShopOrdersByIP, orgID, ipHash).Scan(&n)
	return n, err
}

const listShopOrderDownloads = `-- name: ListShopOrderDownloads :many
SELECT oi.id, oi.product_title, oi.variant_title, oi.media_id, oi.download_count
FROM   shop_order_items oi
WHERE  oi.order_id = $1 AND oi.product_kind = 'digital'
ORDER  BY oi.ordinal`

// ShopOrderDownload is one digital line of an order and the file it sold when
// it was bought (nil when the line has no file).
type ShopOrderDownload struct {
	ItemID        uuid.UUID
	ProductTitle  string
	VariantTitle  string
	MediaID       *uuid.UUID
	DownloadCount int32
}

// ListShopOrderDownloads lists the digital lines of an order with the file
// each one was sold with.
func (q *Queries) ListShopOrderDownloads(ctx context.Context, orderID uuid.UUID) ([]ShopOrderDownload, error) {
	rows, err := q.db.Query(ctx, listShopOrderDownloads, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopOrderDownload
	for rows.Next() {
		var d ShopOrderDownload
		if err := rows.Scan(&d.ItemID, &d.ProductTitle, &d.VariantTitle, &d.MediaID, &d.DownloadCount); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

const consumeShopOrderDownload = `-- name: ConsumeShopOrderDownload :one
UPDATE shop_order_items SET download_count = download_count + 1
WHERE  id = $1 AND order_id = $2 AND download_count < $3
RETURNING download_count`

// ConsumeShopOrderDownload counts one served download on a line of the
// order, in one atomic statement; false when the line has already used its
// limit (or is not a line of the order).
func (q *Queries) ConsumeShopOrderDownload(ctx context.Context, itemID, orderID uuid.UUID, limit int32) (bool, error) {
	var n int32
	err := q.db.QueryRow(ctx, consumeShopOrderDownload, itemID, orderID, limit).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

const insertShopOrder = `-- name: InsertShopOrder :one
INSERT INTO shop_orders (org_id, order_token, status, buyer_name, buyer_email, buyer_phone, ship_name,
                         ship_address1, ship_address2, ship_city, ship_postal, ship_country,
                         delivery_kind, delivery_note, currency, subtotal, discount, shipping_fee, total,
                         buyer_locale, source, external_ref, expires_at, customer_id, buyer_ip_hash, promo_code_id,
                         ticket_order_id, pickup_session_id, origin, attribution)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26,
        $27, $28, COALESCE(NULLIF($29, ''), 'shop'), $30::jsonb)
RETURNING ` + shopOrderColumns

// InsertShopOrder creates an order; its number comes from
// compatibility_system_id_seq.
func (q *Queries) InsertShopOrder(ctx context.Context, p InsertShopOrderParams) (ShopOrderRow, error) {
	if p.Status == "" {
		p.Status = "pending_payment"
	}
	if p.Source == "" {
		p.Source = "web"
	}
	if p.DeliveryKind == "" {
		p.DeliveryKind = "shipping"
	}
	attribution := "{}"
	if len(p.Attribution) > 0 {
		attribution = string(p.Attribution)
	}
	return scanShopOrderRow(q.db.QueryRow(ctx, insertShopOrder, p.OrgID, p.OrderToken, p.Status, p.BuyerName,
		p.BuyerEmail, p.BuyerPhone, p.ShipName, p.ShipAddress1, p.ShipAddress2, p.ShipCity, p.ShipPostal,
		p.ShipCountry, p.DeliveryKind, p.DeliveryNote, p.Currency, p.Subtotal, p.Discount, p.ShippingFee,
		p.Total, p.BuyerLocale, p.Source, p.ExternalRef, p.ExpiresAt, p.CustomerID, p.BuyerIPHash, p.PromoCodeID,
		p.TicketOrderID, p.PickupSessionID, p.Origin, attribution))
}

const getShopOrderAttribution = `-- name: GetShopOrderAttribution :one
SELECT attribution FROM shop_orders WHERE id = $1 AND org_id = $2`

// GetShopOrderAttribution reads the stored attribution object of an order
// ('{}' when it has none). It is not part of ShopOrderRow on purpose: the
// shared scanner feeds many queries and nothing else reads the column yet.
func (q *Queries) GetShopOrderAttribution(ctx context.Context, id, orgID uuid.UUID) (json.RawMessage, error) {
	var b []byte
	err := q.db.QueryRow(ctx, getShopOrderAttribution, id, orgID).Scan(&b)
	return json.RawMessage(b), err
}

// ShopOrderItemRow is one line of an order.
type ShopOrderItemRow struct {
	ID             uuid.UUID  `json:"id"`
	OrderID        uuid.UUID  `json:"order_id"`
	VariantID      *uuid.UUID `json:"variant_id"`
	ProductTitle   string     `json:"product_title"`
	VariantTitle   string     `json:"variant_title"`
	SKU            *string    `json:"sku"`
	Qty            int32      `json:"qty"`
	UnitPriceMinor int64      `json:"unit_price_minor"`
	TotalMinor     int64      `json:"total_minor"`
	Ordinal        int32      `json:"ordinal"`
	// ProductKind is the product's kind when the line was bought; "" on
	// insert means physical.
	ProductKind string `json:"product_kind"`
	// MediaID is the file a digital line sold when it was bought; nil for
	// other kinds.
	MediaID        *uuid.UUID `json:"media_id"`
	ListPriceMinor *int64     `json:"list_price_minor"`
	SaleID         *uuid.UUID `json:"sale_id"`
}

const insertShopOrderItem = `-- name: InsertShopOrderItem :exec
INSERT INTO shop_order_items (order_id, variant_id, product_title, variant_title, sku, qty,
                              unit_price_minor, total_minor, ordinal, product_kind, media_id, list_price_minor, sale_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`

// InsertShopOrderItem adds a line to an order (ID is ignored).
func (q *Queries) InsertShopOrderItem(ctx context.Context, it ShopOrderItemRow) error {
	kind := it.ProductKind
	if kind == "" {
		kind = "physical"
	}
	_, err := q.db.Exec(ctx, insertShopOrderItem, it.OrderID, it.VariantID, it.ProductTitle, it.VariantTitle,
		it.SKU, it.Qty, it.UnitPriceMinor, it.TotalMinor, it.Ordinal, kind, it.MediaID, it.ListPriceMinor, it.SaleID)
	return err
}

const listShopOrderItems = `-- name: ListShopOrderItems :many
SELECT id, order_id, variant_id, product_title, variant_title, sku, qty, unit_price_minor, total_minor, ordinal,
       product_kind, media_id, list_price_minor, sale_id
FROM   shop_order_items
WHERE  order_id = ANY($1::uuid[])
ORDER  BY order_id, ordinal`

// ListShopOrderItems lists the lines of the given orders in order.
func (q *Queries) ListShopOrderItems(ctx context.Context, orderIDs []uuid.UUID) ([]ShopOrderItemRow, error) {
	rows, err := q.db.Query(ctx, listShopOrderItems, orderIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopOrderItemRow
	for rows.Next() {
		var it ShopOrderItemRow
		if err := rows.Scan(&it.ID, &it.OrderID, &it.VariantID, &it.ProductTitle, &it.VariantTitle, &it.SKU,
			&it.Qty, &it.UnitPriceMinor, &it.TotalMinor, &it.Ordinal, &it.ProductKind, &it.MediaID, &it.ListPriceMinor, &it.SaleID); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

const insertShopStockMove = `-- name: InsertShopStockMove :exec
INSERT INTO shop_stock_moves (org_id, variant_id, order_id, delta, reason)
VALUES ($1, $2, $3, $4, $5)`

// InsertShopStockMove journals one stock or hold movement.
func (q *Queries) InsertShopStockMove(ctx context.Context, orgID, variantID uuid.UUID, orderID *uuid.UUID, delta int32, reason string) error {
	_, err := q.db.Exec(ctx, insertShopStockMove, orgID, variantID, orderID, delta, reason)
	return err
}

const getShopOrder = `-- name: GetShopOrder :one
SELECT ` + shopOrderColumns + ` FROM shop_orders WHERE id = $1 AND org_id = $2`

// GetShopOrder reads an order of the organization.
func (q *Queries) GetShopOrder(ctx context.Context, id, orgID uuid.UUID) (ShopOrderRow, error) {
	return scanShopOrderRow(q.db.QueryRow(ctx, getShopOrder, id, orgID))
}

const getShopOrderForUpdate = `-- name: GetShopOrderForUpdate :one
SELECT ` + shopOrderColumns + ` FROM shop_orders WHERE id = $1 AND org_id = $2 FOR UPDATE`

// GetShopOrderForUpdate reads and locks an order of the organization.
func (q *Queries) GetShopOrderForUpdate(ctx context.Context, id, orgID uuid.UUID) (ShopOrderRow, error) {
	return scanShopOrderRow(q.db.QueryRow(ctx, getShopOrderForUpdate, id, orgID))
}

const getShopOrderByToken = `-- name: GetShopOrderByToken :one
SELECT ` + shopOrderColumns + ` FROM shop_orders WHERE order_token = $1`

// GetShopOrderByToken reads the order a buyer holds the token of.
func (q *Queries) GetShopOrderByToken(ctx context.Context, token string) (ShopOrderRow, error) {
	return scanShopOrderRow(q.db.QueryRow(ctx, getShopOrderByToken, token))
}

const getShopOrderByPaymentIntentForUpdate = `-- name: GetShopOrderByPaymentIntentForUpdate :one
SELECT ` + shopOrderColumns + ` FROM shop_orders WHERE payment_intent_id = $1 FOR UPDATE`

// GetShopOrderByPaymentIntentForUpdate reads and locks the order a payment
// intent pays for. pgx.ErrNoRows: the payment is not a shop payment.
func (q *Queries) GetShopOrderByPaymentIntentForUpdate(ctx context.Context, paymentIntentID uuid.UUID) (ShopOrderRow, error) {
	return scanShopOrderRow(q.db.QueryRow(ctx, getShopOrderByPaymentIntentForUpdate, paymentIntentID))
}

// ListShopOrdersParams filters the order list. Empty Status lists every
// status; Query matches the order number exactly or the buyer's e-mail or
// name as a case-insensitive substring; From/To bound created_at
// (inclusive, exclusive).
type ListShopOrdersParams struct {
	OrgID  uuid.UUID
	Status string
	// View is a ready-made tab of the order list ("" = none): to_ship (paid
	// or partly refunded, something to hand over, not shipped yet), unpaid,
	// shipped or refunds. It narrows the list together with Status.
	View string
	// Step narrows the list to one delivery step (fulfillment_step) among
	// the orders that can still move: paid, shipped or partly refunded.
	// "" lists every step.
	Step   string
	Query  string
	From   *time.Time
	To     *time.Time
	Limit  int32
	Offset int32
}

// The order list's tabs as SQL, over shop_orders columns; $8 is the view name.
// to_ship: a paid (or partly refunded) order with something to hand over that
// has not been shipped yet. A digital or service order (delivery_kind none)
// has nothing to ship, and neither has an order imported from the old store
// (source shopify): it is a record, whatever Shopify says about its parcel.
const shopOrderViewCondition = `$8::text = ''
        OR ($8 = 'to_ship' AND status IN ('paid', 'partially_refunded') AND delivery_kind <> 'none' AND shipped_at IS NULL AND source <> 'shopify')
        OR ($8 = 'unpaid' AND status = 'pending_payment')
        OR ($8 = 'shipped' AND status = 'shipped')
        OR ($8 = 'refunds' AND status IN ('refunded', 'partially_refunded'))`

const listShopOrders = `-- name: ListShopOrders :many
SELECT ` + shopOrderColumns + `
FROM   shop_orders
WHERE  org_id = $1
  AND  ($2::text = '' OR status = $2)
  AND  ($3::text = '' OR number::text = $3
        OR buyer_email ILIKE '%' || $3 || '%' OR buyer_name ILIKE '%' || $3 || '%'
        OR (source = 'shopify' AND external_ref IN ($3, '#' || $3)))
  AND  ($4::timestamptz IS NULL OR created_at >= $4)
  AND  ($5::timestamptz IS NULL OR created_at < $5)
  AND  (` + shopOrderViewCondition + `)
  AND  ($9::text = '' OR (fulfillment_step = $9 AND status IN ('paid', 'shipped', 'partially_refunded')))
ORDER  BY created_at DESC, id DESC
LIMIT  $6 OFFSET $7`

// ListShopOrders lists one page of an organization's orders, newest first.
func (q *Queries) ListShopOrders(ctx context.Context, p ListShopOrdersParams) ([]ShopOrderRow, error) {
	rows, err := q.db.Query(ctx, listShopOrders, p.OrgID, p.Status, p.Query, p.From, p.To, p.Limit, p.Offset, p.View, p.Step)
	if err != nil {
		return nil, err
	}
	return collectShopOrders(rows)
}

const setShopOrderPayment = `-- name: SetShopOrderPayment :exec
UPDATE shop_orders SET payment_intent_id = $2, provider = $3, updated_at = now() WHERE id = $1`

// SetShopOrderPayment links an order to the payment intent that pays for it.
func (q *Queries) SetShopOrderPayment(ctx context.Context, id, paymentIntentID uuid.UUID, provider string) error {
	_, err := q.db.Exec(ctx, setShopOrderPayment, id, paymentIntentID, provider)
	return err
}

const setShopOrderStatus = `-- name: SetShopOrderStatus :one
UPDATE shop_orders
SET    status = $2,
       paid_at = CASE WHEN $2 = 'paid' THEN COALESCE(paid_at, now()) ELSE paid_at END,
       fulfillment_step = CASE WHEN $2 = 'paid' AND delivery_kind <> 'none'
                               THEN COALESCE(fulfillment_step, 'waiting') ELSE fulfillment_step END,
       review_reason = CASE WHEN $2 = 'manual_review' THEN review_reason ELSE NULL END,
       shipped_at = CASE WHEN $2 = 'shipped' THEN now() ELSE shipped_at END,
       cancelled_at = CASE WHEN $2 = 'cancelled' THEN now() ELSE cancelled_at END,
       tracking_note = COALESCE($3, tracking_note),
       metadata = metadata || COALESCE($4::jsonb, '{}'::jsonb),
       updated_at = now()
WHERE  id = $1
RETURNING ` + shopOrderColumns

// SetShopOrderStatus moves an order to status, stamping paid_at (paid only: a
// paid order with something to ship also starts at fulfillment_step waiting; a
// parked order gets its paid_at from SetShopOrderReview, and only when money
// was really taken), shipped_at or cancelled_at for those statuses, and
// clearing review_reason once the order leaves manual_review. trackingNote nil keeps the note; meta is
// merged into metadata (nil merges nothing). The caller decides whether the
// transition is allowed, under the order's lock.
func (q *Queries) SetShopOrderStatus(ctx context.Context, id uuid.UUID, status string, trackingNote *string, meta json.RawMessage) (ShopOrderRow, error) {
	return scanShopOrderRow(q.db.QueryRow(ctx, setShopOrderStatus, id, status, trackingNote, nullIfEmptyJSON(meta)))
}

const setShopOrderReview = `-- name: SetShopOrderReview :one
UPDATE shop_orders
SET    status = 'manual_review',
       review_reason = $2,
       paid_at = CASE WHEN $3::boolean THEN COALESCE(paid_at, now()) ELSE paid_at END,
       metadata = metadata || COALESCE($4::jsonb, '{}'::jsonb),
       updated_at = now()
WHERE  id = $1
RETURNING ` + shopOrderColumns

// SetShopOrderReview parks an order in manual_review for reason
// (late_payment_no_stock or payment_unconfirmed). moneyTaken stamps paid_at:
// true for a late payment whose money arrived, false while the payment is not
// confirmed, so an order with an unconfirmed payment never reads as paid.
// meta is merged into metadata (nil merges nothing). The caller decides
// whether the transition is allowed, under the order's lock.
func (q *Queries) SetShopOrderReview(ctx context.Context, id uuid.UUID, reason string, moneyTaken bool, meta json.RawMessage) (ShopOrderRow, error) {
	return scanShopOrderRow(q.db.QueryRow(ctx, setShopOrderReview, id, reason, moneyTaken, nullIfEmptyJSON(meta)))
}

const reopenShopOrderForReview = `-- name: ReopenShopOrderForReview :one
UPDATE shop_orders
SET    status = 'manual_review',
       review_reason = $2,
       paid_at = COALESCE(paid_at, now()),
       metadata = metadata || COALESCE($3::jsonb, '{}'::jsonb),
       updated_at = now()
WHERE  id = $1 AND status IN ('expired', 'cancelled')
RETURNING ` + shopOrderColumns

// ReopenShopOrderForReview parks a CLOSED order (expired or cancelled) in
// manual_review because money arrived for it after all (spec 73 §5.5: a late
// payment of a shop subscription attempt). paid_at is stamped (the money was
// taken); stock is not touched: a closed order holds nothing and its goods
// were never sold. pgx.ErrNoRows when the order is not expired or cancelled.
// The caller holds the order's lock.
func (q *Queries) ReopenShopOrderForReview(ctx context.Context, id uuid.UUID, reason string, meta json.RawMessage) (ShopOrderRow, error) {
	return scanShopOrderRow(q.db.QueryRow(ctx, reopenShopOrderForReview, id, reason, nullIfEmptyJSON(meta)))
}

const setShopOrderRefunded = `-- name: SetShopOrderRefunded :one
UPDATE shop_orders SET status = $2, refunded_minor = $3, updated_at = now()
WHERE  id = $1
RETURNING ` + shopOrderColumns

// SetShopOrderRefunded records how much of the order went back and the status
// that follows from it.
func (q *Queries) SetShopOrderRefunded(ctx context.Context, id uuid.UUID, status string, refunded int64) (ShopOrderRow, error) {
	return scanShopOrderRow(q.db.QueryRow(ctx, setShopOrderRefunded, id, status, refunded))
}

const lockShopOrderVariants = `-- name: LockShopOrderVariants :exec
SELECT v.id FROM shop_variants v
WHERE  v.id IN (SELECT oi.variant_id FROM shop_order_items oi
                WHERE oi.order_id = ANY($1::uuid[]) AND oi.variant_id IS NOT NULL)
ORDER  BY v.id
FOR UPDATE OF v`

// LockShopOrderVariants locks the variant rows of an order's lines, in id
// order like the checkout, before anything reads or changes their stock or
// journals a move on them (the journal's foreign key takes a KEY SHARE lock
// on the variant; taken in hash order without this first it deadlocks a
// checkout of two variants).
func (q *Queries) LockShopOrderVariants(ctx context.Context, orderID uuid.UUID) error {
	return q.LockShopOrdersVariants(ctx, []uuid.UUID{orderID})
}

// LockShopOrdersVariants is LockShopOrderVariants for several orders at once:
// the union of their variants, in one id order (the expiry sweep).
func (q *Queries) LockShopOrdersVariants(ctx context.Context, orderIDs []uuid.UUID) error {
	_, err := q.db.Exec(ctx, lockShopOrderVariants, orderIDs)
	return err
}

const shopOrderShortages = `-- name: ShopOrderShortages :many
SELECT l.variant_id, l.qty, v.stock,
       COALESCE((SELECT sum(ooi.qty) FROM shop_order_items ooi
                 JOIN shop_orders o ON o.id = ooi.order_id
                 WHERE ooi.variant_id = v.id AND o.id <> $1
                   AND ` + shopOrderHoldsStock + `), 0)::int
FROM   (SELECT oi.variant_id, sum(oi.qty)::int AS qty
        FROM   shop_order_items oi
        WHERE  oi.order_id = $1 AND oi.variant_id IS NOT NULL
        GROUP  BY oi.variant_id) l
JOIN   shop_variants v ON v.id = l.variant_id
WHERE  v.track_stock
ORDER  BY v.id`

// ShopOrderLine is one tracked variant of an order with its shelf stock and
// what OTHER live pending orders hold of it (the order's own hold is left
// out, so a still-held order is never short of its own goods).
type ShopOrderLine struct {
	VariantID uuid.UUID `json:"variant_id"`
	Qty       int32     `json:"qty"`
	Stock     int32     `json:"stock"`
	Held      int32     `json:"held"`
}

// ShopOrderShortages reads, for every stock-tracking variant of the order,
// the ordered quantity, the stock and the quantity the live holds of other
// orders keep. Call it
// after LockShopOrderVariants, as its own statement, so the held quantity is
// read after the lock (READ COMMITTED: a locking statement keeps its older
// snapshot for everything but the locked rows).
func (q *Queries) ShopOrderShortages(ctx context.Context, orderID uuid.UUID) ([]ShopOrderLine, error) {
	rows, err := q.db.Query(ctx, shopOrderShortages, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopOrderLine
	for rows.Next() {
		var l ShopOrderLine
		if err := rows.Scan(&l.VariantID, &l.Qty, &l.Stock, &l.Held); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

const shopOrderHoldLive = `-- name: ShopOrderHoldLive :one
SELECT COALESCE(` + shopOrderHoldsStock + `, false)
FROM   shop_orders o WHERE o.id = $1`

// ShopOrderHoldLive says, on the transaction's own clock (the clock
// ShopHeldSQL uses), whether the order still holds its goods.
func (q *Queries) ShopOrderHoldLive(ctx context.Context, orderID uuid.UUID) (bool, error) {
	var live bool
	err := q.db.QueryRow(ctx, shopOrderHoldLive, orderID).Scan(&live)
	return live, err
}

const applyShopOrderSale = `-- name: ApplyShopOrderSale :exec
WITH lines AS (
    SELECT oi.variant_id, sum(oi.qty)::int AS qty
    FROM   shop_order_items oi
    WHERE  oi.order_id = $1 AND oi.variant_id IS NOT NULL
    GROUP  BY oi.variant_id
), moved AS (
    UPDATE shop_variants v SET stock = v.stock - l.qty, updated_at = now()
    FROM   lines l
    WHERE  v.id = l.variant_id AND v.track_stock
    RETURNING v.id, l.qty
)
INSERT INTO shop_stock_moves (org_id, variant_id, order_id, delta, reason)
SELECT $2, id, $1, -qty, 'sale' FROM moved`

// ApplyShopOrderSale takes a paid order's quantities off the shelf (variants
// that track stock) and journals each as a sale. Call LockShopOrderVariants
// first so concurrent writers take the variant locks in one order. The order's hold ends by
// itself when its status leaves pending_payment.
func (q *Queries) ApplyShopOrderSale(ctx context.Context, orderID, orgID uuid.UUID) error {
	_, err := q.db.Exec(ctx, applyShopOrderSale, orderID, orgID)
	return err
}

const journalShopOrderHold = `-- name: JournalShopOrderHold :exec
INSERT INTO shop_stock_moves (org_id, variant_id, order_id, delta, reason)
SELECT $2, oi.variant_id, $1, CASE WHEN $3 = 'reserve' THEN -sum(oi.qty) ELSE sum(oi.qty) END, $3
FROM   shop_order_items oi
JOIN   shop_variants v ON v.id = oi.variant_id
WHERE  oi.order_id = $1 AND v.track_stock
GROUP  BY oi.variant_id`

// JournalShopOrderHold journals the start (reason "reserve") or the end
// ("release") of an order's hold, one row per variant that tracks stock (a
// digital product never moves stock).
func (q *Queries) JournalShopOrderHold(ctx context.Context, orderID, orgID uuid.UUID, reason string) error {
	_, err := q.db.Exec(ctx, journalShopOrderHold, orderID, orgID, reason)
	return err
}

const restockRefundedShopOrder = `-- name: RestockRefundedShopOrder :many
WITH sold AS (
    SELECT m.variant_id, (-sum(m.delta))::int AS qty
    FROM   shop_stock_moves m
    JOIN   shop_variants v ON v.id = m.variant_id
    WHERE  m.order_id = $1 AND m.org_id = $2 AND m.reason = 'sale' AND v.track_stock
    GROUP  BY m.variant_id
    HAVING -sum(m.delta) > 0
), journaled AS (
    INSERT INTO shop_stock_moves (org_id, variant_id, order_id, delta, reason)
    SELECT $2, variant_id, $1, qty, 'refund' FROM sold
    ON CONFLICT (order_id, variant_id) WHERE reason = 'refund' DO NOTHING
    RETURNING variant_id, delta
)
UPDATE shop_variants v SET stock = v.stock + j.delta, updated_at = now()
FROM   journaled j
WHERE  v.id = j.variant_id
RETURNING v.id, j.delta`

// ShopRestockMove is one variant a refunded order put back on the shelf.
type ShopRestockMove struct {
	VariantID uuid.UUID `json:"variant_id"`
	Qty       int32     `json:"qty"`
}

// RestockRefundedShopOrder puts back on the shelf what the order's sale took
// off it (its 'sale' moves, variants that still track stock) and journals
// each variant as a 'refund' move. The partial unique index
// shop_stock_moves_refund_once_uq (migration 0245) allows one refund move
// per order and variant; stock moves only for the rows the INSERT won, so a
// second call returns nothing and changes nothing. An order that never took
// stock (manual_review, imported) has no sale moves and restocks nothing.
// Call LockShopOrderVariants first, like every other stock writer.
func (q *Queries) RestockRefundedShopOrder(ctx context.Context, orderID, orgID uuid.UUID) ([]ShopRestockMove, error) {
	rows, err := q.db.Query(ctx, restockRefundedShopOrder, orderID, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopRestockMove
	for rows.Next() {
		var m ShopRestockMove
		if err := rows.Scan(&m.VariantID, &m.Qty); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

const expireShopOrders = `-- name: ExpireShopOrders :many
WITH due AS (
    SELECT o.id
    FROM   shop_orders o
    WHERE  o.origin <> 'ticket_cart' AND o.status = 'pending_payment' AND o.expires_at <= now()
      AND  NOT EXISTS (SELECT 1 FROM payment_intents pi
                       WHERE pi.id = o.payment_intent_id AND pi.state IN ('processing', 'succeeded', 'manual_review'))
      AND  NOT (o.origin = 'subscription' AND ` + ShopSubscriptionOrderAttemptLiveSQL + `)
    ORDER  BY o.expires_at
    LIMIT  $1
    FOR UPDATE SKIP LOCKED
)
UPDATE shop_orders o SET status = 'expired', updated_at = now()
FROM   due
WHERE  o.id = due.id
RETURNING o.id, o.org_id`

// ExpireShopOrders flips at most limit pending orders whose hold passed to
// expired and returns them (id, org id). An order whose payment is still
// processing (an asynchronous method on its way), already succeeded, or is
// parked for review, is left for the webhook and the operator. So is the
// order of a shop subscription attempt that is not final yet (the same rule
// as shopOrderHoldsStock: its goods stay held). The caller journals the releases in the same transaction.
func (q *Queries) ExpireShopOrders(ctx context.Context, limit int32) ([][2]uuid.UUID, error) {
	rows, err := q.db.Query(ctx, expireShopOrders, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]uuid.UUID
	for rows.Next() {
		var id, org uuid.UUID
		if err := rows.Scan(&id, &org); err != nil {
			return nil, err
		}
		out = append(out, [2]uuid.UUID{id, org})
	}
	return out, rows.Err()
}

const sumShopPaymentRefunds = `-- name: SumShopPaymentRefunds :one
SELECT COALESCE(sum(amount) FILTER (WHERE state = 'succeeded' AND origin <> 'referral_cashback'), 0)::bigint,
       COALESCE(sum(amount) FILTER (WHERE state NOT IN ('failed', 'rejected')), 0)::bigint,
       COALESCE(sum(amount) FILTER (WHERE state NOT IN ('failed', 'rejected') AND origin <> 'referral_cashback'), 0)::bigint
FROM   refunds
WHERE  payment_intent_id = $1`

// SumShopPaymentRefunds sums a payment's refunds: accepted is what went back
// (succeeded refunds only: a pending one may still fail), live every refund
// that may still return money (not failed or rejected). A "Refer a friend"
// cashback (origin referral_cashback) is money returned to the referrer's
// card but not a refund of the goods: it counts in live (the payment cannot
// give back more than it took) and never in accepted, so it changes neither the
// order's status nor its refunded amount.
func (q *Queries) SumShopPaymentRefunds(ctx context.Context, paymentIntentID uuid.UUID) (accepted, live, liveGoods int64, err error) {
	err = q.db.QueryRow(ctx, sumShopPaymentRefunds, paymentIntentID).Scan(&accepted, &live, &liveGoods)
	return accepted, live, liveGoods, err
}

func (q *Queries) ShopOrderHasSale(ctx context.Context, orderID uuid.UUID) (bool, error) {
	var hasSale bool
	err := q.db.QueryRow(ctx, `
        SELECT EXISTS (SELECT 1 FROM shop_order_items WHERE order_id = $1 AND sale_id IS NOT NULL)`,
		orderID).Scan(&hasSale)
	return hasSale, err
}

const countShopPaymentOpenRefunds = `-- name: CountShopPaymentOpenRefunds :one
SELECT count(*) FILTER (WHERE state IN ('requested', 'approved', 'provider_pending', 'manual_review')),
       count(*) FILTER (WHERE state = 'succeeded')
FROM   refunds
WHERE  payment_intent_id = $1 AND origin <> 'referral_cashback'`

// CountShopPaymentOpenRefunds counts a payment's refunds of the goods (a
// "Refer a friend" cashback, origin referral_cashback, is left out): pending
// is every refund not settled yet (requested, approved, provider_pending,
// manual_review), succeeded every refund that returned its money. Failed and
// rejected refunds count in neither.
func (q *Queries) CountShopPaymentOpenRefunds(ctx context.Context, paymentIntentID uuid.UUID) (pending, succeeded int64, err error) {
	err = q.db.QueryRow(ctx, countShopPaymentOpenRefunds, paymentIntentID).Scan(&pending, &succeeded)
	return pending, succeeded, err
}

const sumShopPaymentCashback = `-- name: SumShopPaymentCashback :one
SELECT COALESCE(sum(amount), 0)::bigint
FROM   refunds
WHERE  payment_intent_id = $1 AND origin = 'referral_cashback' AND state = 'succeeded'`

// SumShopPaymentCashback is the "Refer a friend" cashback that has gone back
// to the referrer's card from a payment (succeeded refunds of origin
// referral_cashback only). It never changes an order's status by itself, but
// it counts when the ordinary refunds plus the cashback have returned the whole
// payment: the order is then refunded (see shop.refundStatus).
func (q *Queries) SumShopPaymentCashback(ctx context.Context, paymentIntentID uuid.UUID) (int64, error) {
	var n int64
	err := q.db.QueryRow(ctx, sumShopPaymentCashback, paymentIntentID).Scan(&n)
	return n, err
}

const getShopRefundByKey = `-- name: GetShopRefundByKey :one
SELECT id, shop_order_id, amount
FROM   refunds
WHERE  org_id = $1 AND idempotency_key = $2`

// ShopRefundKeyRow is the refund an Idempotency-Key created.
type ShopRefundKeyRow struct {
	ID          uuid.UUID
	ShopOrderID *uuid.UUID
	Amount      int64
}

// GetShopRefundByKey finds the refund a shop refund call with this
// Idempotency-Key created in the organization (pgx.ErrNoRows: none yet).
func (q *Queries) GetShopRefundByKey(ctx context.Context, orgID uuid.UUID, key string) (ShopRefundKeyRow, error) {
	var r ShopRefundKeyRow
	err := q.db.QueryRow(ctx, getShopRefundByKey, orgID, key).Scan(&r.ID, &r.ShopOrderID, &r.Amount)
	return r, err
}

const setShopRefundKey = `-- name: SetShopRefundKey :exec
UPDATE refunds SET shop_order_id = $2, idempotency_key = $3 WHERE id = $1`

// SetShopRefundKey ties a freshly inserted refund to its shop order and to
// the Idempotency-Key of the call, so a repeat of the call finds it.
func (q *Queries) SetShopRefundKey(ctx context.Context, refundID, shopOrderID uuid.UUID, key string) error {
	_, err := q.db.Exec(ctx, setShopRefundKey, refundID, shopOrderID, key)
	return err
}

// ShopOrderCounts is how many orders each tab of the order list holds.
type ShopOrderCounts struct {
	All     int64 `json:"all"`
	ToShip  int64 `json:"to_ship"`
	Unpaid  int64 `json:"unpaid"`
	Shipped int64 `json:"shipped"`
	Refunds int64 `json:"refunds"`
	// Steps counts the orders that can still move (paid, shipped or partly
	// refunded) by delivery step, like the list's step filter.
	Steps    ShopOrderStepCounts `json:"steps"`
	Timezone *string             `json:"timezone,omitempty"`
}

// ShopOrderStepCounts is how many orders stand at each delivery step.
type ShopOrderStepCounts struct {
	Waiting    int64 `json:"waiting"`
	Packed     int64 `json:"packed"`
	HandedOver int64 `json:"handed_over"`
	Delivered  int64 `json:"delivered"`
	Failed     int64 `json:"failed"`
}

// shopOrderStepOpen opens the FILTER of one step count.
const shopOrderStepOpen = `status IN ('paid', 'shipped', 'partially_refunded') AND fulfillment_step = `

const countShopOrders = `-- name: CountShopOrders :one
SELECT count(*),
       count(*) FILTER (WHERE status IN ('paid', 'partially_refunded') AND delivery_kind <> 'none' AND shipped_at IS NULL AND source <> 'shopify'),
       count(*) FILTER (WHERE status = 'pending_payment'),
       count(*) FILTER (WHERE status = 'shipped'),
       count(*) FILTER (WHERE status IN ('refunded', 'partially_refunded')),
       count(*) FILTER (WHERE ` + shopOrderStepOpen + `'waiting'),
       count(*) FILTER (WHERE ` + shopOrderStepOpen + `'packed'),
       count(*) FILTER (WHERE ` + shopOrderStepOpen + `'handed_over'),
       count(*) FILTER (WHERE ` + shopOrderStepOpen + `'delivered'),
       count(*) FILTER (WHERE ` + shopOrderStepOpen + `'failed'),
       (SELECT timezone FROM shop_settings WHERE org_id = $1)
FROM   shop_orders
WHERE  org_id = $1`

// CountShopOrders counts an organization's orders for the tabs of the list,
// in one pass. The conditions are the ones of shopOrderViewCondition.
func (q *Queries) CountShopOrders(ctx context.Context, orgID uuid.UUID) (ShopOrderCounts, error) {
	var c ShopOrderCounts
	err := q.db.QueryRow(ctx, countShopOrders, orgID).Scan(&c.All, &c.ToShip, &c.Unpaid, &c.Shipped, &c.Refunds,
		&c.Steps.Waiting, &c.Steps.Packed, &c.Steps.HandedOver, &c.Steps.Delivered, &c.Steps.Failed, &c.Timezone)
	return c, err
}

const setShopOrderStaffNote = `-- name: SetShopOrderStaffNote :one
UPDATE shop_orders
SET    staff_note = $2,
       staff_note_by = $3,
       staff_note_at = CASE WHEN $2::text = '' THEN NULL ELSE now() END,
       updated_at = now()
WHERE  id = $1
RETURNING ` + shopOrderColumns

// SetShopOrderStaffNote replaces the internal note of an order. An empty note
// clears the author and the time too.
func (q *Queries) SetShopOrderStaffNote(ctx context.Context, id uuid.UUID, note, by string) (ShopOrderRow, error) {
	if note == "" {
		by = ""
	}
	return scanShopOrderRow(q.db.QueryRow(ctx, setShopOrderStaffNote, id, note, by))
}
