// checkout_payment_recover.go — checkout.payment_recover (П-19, П-15,
// internal/platform/paymentrecover): settles hosted payment attempts recorded
// before the provider call that never got their payment page. A paid one goes
// through the payment webhook's own state machine; an unpaid or unknown one
// gets its page asked for again under the same reference (AllPay order_id).
package main

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hfeed"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentrecover"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// recoverProcessor adapts hfeed.PaymentRecoverer to paymentrecover.Processor.
type recoverProcessor struct{ r *hfeed.PaymentRecoverer }

// RecoverStalledPayments runs both passes: the attempts that never got their
// page (П-19), then the reconciliation of handed-out pages no notification
// settled (П-15 §5.4 п. 5). A failure of the first does not skip the second.
func (p recoverProcessor) RecoverStalledPayments(ctx context.Context, limit int32) (paymentrecover.Stats, error) {
	s, err := p.r.RecoverStalledPayments(ctx, limit)
	rs, rerr := p.r.ReconcileUnsettledPayments(ctx, limit)
	if err == nil {
		err = rerr
	}
	return paymentrecover.Stats{
		Examined: s.Examined, Applied: s.Applied, Relinked: s.Relinked,
		Pending: s.Pending, TooLate: s.TooLate, Failed: s.Failed + rs.Failed,
		Reconciled: rs.Asked, ReconcileSettled: rs.Settled,
	}, err
}

// registerPaymentRecoverHandler registers checkout.payment_recover.
func registerPaymentRecoverHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) {
	reg.Register(paymentrecover.JobType, paymentrecover.NewHandler(paymentrecover.Options{
		Processor: recoverProcessor{r: httpserver.NewPaymentRecoverer(pool, cfg, logger)},
		Scheduler: paymentrecover.NewPGScheduler(pool),
		Logger:    logger,
	}))
}

// schedulePaymentRecover seeds the first run at start-up. Non-fatal: the
// webhook still settles every attempt whose page the buyer reached.
func schedulePaymentRecover(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) {
	if err := paymentrecover.ScheduleInitialJob(ctx, pool); err != nil {
		logger.Warn("could not schedule initial checkout payment recovery job", "error", err.Error())
	}
}
