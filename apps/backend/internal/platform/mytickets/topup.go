package mytickets

import (
	"context"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

type TopUpOrder struct {
	ID, SessionID              uuid.UUID
	Name, Email, Phone, Locale string
}

// ReadTopUpOrder scopes the ticket order exactly like ListOrders. Writers
// lock the order before checking its current eligibility and pending top-ups.
func ReadTopUpOrder(ctx context.Context, q *gen.Queries, sess Session, id uuid.UUID, lock bool) (TopUpOrder, error) {
	query := `
		SELECT o.id, o.session_id, COALESCE(o.buyer_name, ''), o.buyer_email,
		       COALESCE(o.buyer_phone, ''), COALESCE(cs.buyer_locale, '')
		FROM orders o
		JOIN checkout_sessions cs ON cs.id = o.checkout_session_id AND cs.org_id = o.org_id
		WHERE o.id = $1 AND o.org_id = $2 AND o.buyer_email ILIKE $3
		  AND o.source IN ` + ticketOrderSources + ` AND ` + orderVisible
	if lock {
		query += " FOR NO KEY UPDATE OF o"
	}
	var o TopUpOrder
	err := q.DB().QueryRow(ctx, query, id, sess.OrgID, EscapeLike(sess.Email)).
		Scan(&o.ID, &o.SessionID, &o.Name, &o.Email, &o.Phone, &o.Locale)
	return o, err
}
