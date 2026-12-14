package sessionchange

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// JobTypePickupCancellation notifies the organizer about paid pickup orders.
const JobTypePickupCancellation = "session.pickup_cancelled"

// PickupCancellationPayload is the organizer notification for one cancellation.
type PickupCancellationPayload struct {
	SessionID uuid.UUID `json:"session_id"`
	OrgID     uuid.UUID `json:"org_id"`
	EventID   uuid.UUID `json:"event_id"`
	EventName string    `json:"event_name"`
	Unclaimed int       `json:"unclaimed"`
}

// PickupOrder identifies a product order whose pickup moves with the session.
type PickupOrder struct {
	ID     uuid.UUID `json:"id"`
	Number int64     `json:"number"`
}

// pickupOrders loads the orders an organizer may still need to handle.
// shipped_at also covers older rows and orders that later moved to "failed".
func pickupOrders(ctx context.Context, db DB, sess Session, cancelled bool) (map[uuid.UUID][]PickupOrder, int, int, error) {
	rows, err := db.Query(ctx, `SELECT so.id, so.number, so.ticket_order_id,
			so.shipped_at IS NULL AND COALESCE(so.fulfillment_step, '') NOT IN ('handed_over', 'delivered')
		FROM shop_orders so
		WHERE so.org_id = $1 AND so.pickup_session_id = $2 AND so.delivery_kind = 'pickup'
			AND (so.status IN ('paid', 'shipped', 'partially_refunded')
				OR ($3 AND so.status = 'manual_review' AND so.review_reason = 'late_payment_no_stock'))
		ORDER BY so.number`, sess.OrgID, sess.ID, cancelled)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("sessionchange: pickup orders: %w", err)
	}
	defer rows.Close()
	byTicketOrder := make(map[uuid.UUID][]PickupOrder)
	var total, unclaimed int
	for rows.Next() {
		var so PickupOrder
		var orderID *uuid.UUID
		var waiting bool
		if err := rows.Scan(&so.ID, &so.Number, &orderID, &waiting); err != nil {
			return nil, 0, 0, fmt.Errorf("sessionchange: scan pickup order: %w", err)
		}
		total++
		if waiting {
			unclaimed++
			if orderID != nil {
				byTicketOrder[*orderID] = append(byTicketOrder[*orderID], so)
			}
		}
	}
	return byTicketOrder, total, unclaimed, rows.Err()
}
