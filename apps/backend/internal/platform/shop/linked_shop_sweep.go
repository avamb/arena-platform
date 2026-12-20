package shop

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

const LinkedShopSweepJobType = "shop.linked_order.expire_sweep"
const linkedShopSweepInterval = 10 * time.Minute

// Order cancellation commits before ReleaseHold. If that release fails,
// the checkout can still be open. Match its current reservation so a
// cancelled order for a previous reservation cannot close a recovered cart.
const linkedShopSweepEligibleSQL = `(
	cs.state IN ('expired', 'abandoned')
OR EXISTS (
	SELECT 1 FROM reservations r
	WHERE r.id = cs.reservation_id AND r.state IN ('expired', 'cancelled')
)
	OR (cs.state IN ('created', 'pricing_confirmed', 'payment_started') AND EXISTS (
		SELECT 1 FROM orders ord
		WHERE ord.checkout_session_id = cs.id AND ord.org_id = cs.org_id
		  AND ord.reservation_id = cs.reservation_id AND ord.status IN ('cancelled', 'expired')
	))
)`

func ScheduleInitialLinkedShopSweep(ctx context.Context, db gen.DBTX) error {
	return scheduleInitialJob(ctx, db, LinkedShopSweepJobType)
}

func (s *Service) LinkedShopSweepHandler(db gen.DBTX) func(context.Context, []byte) error {
	scheduler := &PGScheduler{db: db, jobType: LinkedShopSweepJobType}
	return func(ctx context.Context, _ []byte) error {
		if err := scheduler.ScheduleNext(ctx, time.Now().Add(linkedShopSweepInterval)); err != nil {
			return err
		}
		return s.sweepLinkedShopOrders(ctx, db)
	}
}

func (s *Service) sweepLinkedShopOrders(ctx context.Context, db gen.DBTX) error {
	rows, err := db.Query(ctx, `
		SELECT cs.id
		FROM checkout_sessions cs
		WHERE `+linkedShopSweepEligibleSQL+`
		  AND EXISTS (
			SELECT 1 FROM shop_orders o
			WHERE o.checkout_session_id = cs.id
			  AND o.origin = 'ticket_cart' AND o.status = 'pending_payment'
		  )
		  AND NOT `+fmt.Sprintf(linkedPaymentOwnsStockSQL, "cs.id")+`
		ORDER BY cs.updated_at, cs.id
		LIMIT $1`, sweepBatch)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.sweepLinkedShopCheckout(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) sweepLinkedShopCheckout(ctx context.Context, id uuid.UUID) error {
	var state string
	var expired bool
	var closed int
	err := s.inTx(ctx, func(tx pgx.Tx, q *gen.Queries) error {
		err := tx.QueryRow(ctx, `
			SELECT cs.state, cs.state = 'expired' OR EXISTS (
				SELECT 1 FROM reservations r WHERE r.id = cs.reservation_id AND r.state = 'expired'
			) OR EXISTS (
				SELECT 1 FROM orders ord WHERE ord.checkout_session_id = cs.id AND ord.org_id = cs.org_id
				AND ord.reservation_id = cs.reservation_id AND ord.status = 'expired'
			) FROM checkout_sessions cs
			WHERE cs.id = $1 AND `+linkedShopSweepEligibleSQL+`
			FOR UPDATE OF cs SKIP LOCKED`, id).Scan(&state, &expired)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		status := StatusCancelled
		if expired {
			status = StatusExpired
		}
		closed, err = closeLinkedShopOrdersTx(ctx, q, []uuid.UUID{id}, uuid.Nil, status)
		return err
	})
	if err == nil && closed > 0 {
		s.logger.Warn("linked shop orders still held after ticket order or checkout closed",
			"checkout_session_id", id, "checkout_state", state, "shop_orders_closed", closed)
	}
	return err
}
