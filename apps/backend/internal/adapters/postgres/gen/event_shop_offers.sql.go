// Hand-maintained typed query wrappers; follow sqlc output conventions.
// source: event_shop_offers of migration 0239 (spec 71 section 4.1)
//
// The shop products an event offers in its ticket cart, and the few reads
// the offers' editor and the public feed need around them.

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// EventShopOfferRow is one event_shop_offers row.
type EventShopOfferRow struct {
	ID            uuid.UUID `json:"id"`
	OrgID         uuid.UUID `json:"org_id"`
	EventID       uuid.UUID `json:"event_id"`
	ProductID     uuid.UUID `json:"product_id"`
	Position      int32     `json:"position"`
	MaxPerOrder   int32     `json:"max_per_order"`
	CutoffMinutes int32     `json:"cutoff_minutes"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

const listEventShopOffers = `-- name: ListEventShopOffers :many
SELECT id, org_id, event_id, product_id, position, max_per_order, cutoff_minutes, created_at, updated_at
FROM   event_shop_offers
WHERE  event_id = $1 AND org_id = $2
ORDER  BY position, created_at, id`

// ListEventShopOffers lists an event's offers in display order.
func (q *Queries) ListEventShopOffers(ctx context.Context, eventID, orgID uuid.UUID) ([]EventShopOfferRow, error) {
	rows, err := q.db.Query(ctx, listEventShopOffers, eventID, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EventShopOfferRow
	for rows.Next() {
		var r EventShopOfferRow
		if err := rows.Scan(&r.ID, &r.OrgID, &r.EventID, &r.ProductID, &r.Position, &r.MaxPerOrder,
			&r.CutoffMinutes, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const eventShopOffersStamp = `-- name: EventShopOffersStamp :one
SELECT count(*)::int, max(updated_at)
FROM   event_shop_offers
WHERE  event_id = $1`

// EventShopOffersStamp counts an event's offers and reads their latest
// updated_at (nil when there are none): the inputs of the list's version.
func (q *Queries) EventShopOffersStamp(ctx context.Context, eventID uuid.UUID) (int32, *time.Time, error) {
	var n int32
	var last *time.Time
	err := q.db.QueryRow(ctx, eventShopOffersStamp, eventID).Scan(&n, &last)
	return n, last, err
}

const deleteEventShopOffers = `-- name: DeleteEventShopOffers :exec
DELETE FROM event_shop_offers WHERE event_id = $1`

// DeleteEventShopOffers removes every offer of an event.
func (q *Queries) DeleteEventShopOffers(ctx context.Context, eventID uuid.UUID) error {
	_, err := q.db.Exec(ctx, deleteEventShopOffers, eventID)
	return err
}

const insertEventShopOffer = `-- name: InsertEventShopOffer :exec
INSERT INTO event_shop_offers (org_id, event_id, product_id, position, max_per_order, cutoff_minutes)
VALUES ($1, $2, $3, $4, $5, $6)`

// InsertEventShopOfferParams are the columns of a new offer.
type InsertEventShopOfferParams struct {
	OrgID         uuid.UUID
	EventID       uuid.UUID
	ProductID     uuid.UUID
	Position      int32
	MaxPerOrder   int32
	CutoffMinutes int32
}

// InsertEventShopOffer writes one offer.
func (q *Queries) InsertEventShopOffer(ctx context.Context, p InsertEventShopOfferParams) error {
	_, err := q.db.Exec(ctx, insertEventShopOffer, p.OrgID, p.EventID, p.ProductID, p.Position, p.MaxPerOrder, p.CutoffMinutes)
	return err
}

const eventInOrg = `-- name: EventInOrg :one
SELECT EXISTS (SELECT 1 FROM events WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL)`

// EventInOrg reports whether a live event belongs to the organization.
func (q *Queries) EventInOrg(ctx context.Context, eventID, orgID uuid.UUID) (bool, error) {
	var ok bool
	err := q.db.QueryRow(ctx, eventInOrg, eventID, orgID).Scan(&ok)
	return ok, err
}

const lockEventInOrg = `-- name: LockEventInOrg :one
SELECT id FROM events WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL FOR UPDATE`

// LockEventInOrg locks a live event of the organization; pgx.ErrNoRows when
// there is none.
func (q *Queries) LockEventInOrg(ctx context.Context, eventID, orgID uuid.UUID) error {
	var id uuid.UUID
	return q.db.QueryRow(ctx, lockEventInOrg, eventID, orgID).Scan(&id)
}

const listEventSaleCurrencies = `-- name: ListEventSaleCurrencies :many
SELECT DISTINCT currency
FROM   sessions
WHERE  event_id = $1 AND deleted_at IS NULL AND status <> 'cancelled'
ORDER  BY currency`

// ListEventSaleCurrencies lists the currencies of an event's live,
// non-cancelled sessions.
func (q *Queries) ListEventSaleCurrencies(ctx context.Context, eventID uuid.UUID) ([]string, error) {
	rows, err := q.db.Query(ctx, listEventSaleCurrencies, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const listShopProductsByIDsAnyState = `-- name: ListShopProductsByIDsAnyState :many
SELECT ` + shopProductColumns + `
FROM   shop_products
WHERE  org_id = $1 AND id = ANY($2::uuid[])`

// ListShopProductsByIDsAnyState reads the organization's products by id,
// deleted ones included (an offer may outlive its product's deletion).
func (q *Queries) ListShopProductsByIDsAnyState(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID) ([]ShopProductRow, error) {
	rows, err := q.db.Query(ctx, listShopProductsByIDsAnyState, orgID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopProductRow
	for rows.Next() {
		p, err := scanShopProductRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

const getSalesChannelPaymentMode = `-- name: GetSalesChannelPaymentMode :one
SELECT payment_mode FROM sales_channels WHERE id = $1`

// GetSalesChannelPaymentMode reads a sales channel's payment_mode.
func (q *Queries) GetSalesChannelPaymentMode(ctx context.Context, channelID uuid.UUID) (string, error) {
	var mode string
	err := q.db.QueryRow(ctx, getSalesChannelPaymentMode, channelID).Scan(&mode)
	return mode, err
}
