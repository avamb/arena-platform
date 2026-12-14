package hfeed

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
)

type paymentRecoverStore struct {
	*gen.Queries
	pool *pgxpool.Pool
}

func NewPaymentRecoverStore(pool *pgxpool.Pool) PaymentRecoverStore {
	return &paymentRecoverStore{Queries: gen.New(pool), pool: pool}
}

func (s *paymentRecoverStore) WithOpenHostedAttempt(ctx context.Context, row gen.StalledHostedPaymentAttemptRow, use func(recoverAttemptQueries, openHostedAttempt) error) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.WithTx(tx)
		pi, err := q.GetPaymentIntentByIDForUpdate(ctx, row.PaymentIntentID)
		if err != nil {
			return err
		}
		if pi.State != "created" || pi.HostedCheckoutURL != nil || pi.OrgID != row.OrgID || pi.CheckoutSessionID == nil ||
			*pi.CheckoutSessionID != row.CheckoutSessionID || pi.Provider != row.Provider ||
			derefOr(pi.ProviderPaymentID) != row.ProviderPaymentID || pi.Amount != row.Amount || pi.ShopAmount != row.ShopAmount {
			return nil
		}
		cs, err := q.LockCheckoutSessionForPayment(ctx, row.CheckoutSessionID)
		if err != nil {
			return err
		}
		if cs.OrgID != row.OrgID || cs.ReservationID != row.ReservationID || cs.State != "pricing_confirmed" && cs.State != "payment_started" {
			return nil
		}
		hold, err := q.LockHoldAfterCheckout(ctx, cs.ReservationID)
		if err != nil {
			return err
		}
		if hold.ClosingStartedAt != nil || hold.State != "draft" && hold.State != "active" || !hold.ExpiresAt.After(time.Now()) {
			return nil
		}
		order, err := q.LockOrderForUpdate(ctx, row.OrderID, row.OrgID)
		if err != nil {
			return err
		}
		if order.Status != ordering.StatusPendingPayment || order.ReservationID != hold.ID || order.CheckoutSessionID != cs.ID {
			return nil
		}
		_, recordedPageExpiry, err := q.GetLatePaymentWindowBounds(ctx, pi.ID, hold.ID)
		if err != nil {
			return err
		}
		return use(q, openHostedAttempt{checkout: cs, holdExpiresAt: hold.ExpiresAt, pageExpiresAt: recordedPageExpiry})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}
