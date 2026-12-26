// allpay_cancel_links_wiring.go — the payment.allpay_cancel_links job as
// arena-worker runs it. Like NewPaymentRecoverer it lives here, so that the
// integration tests of this package exercise the worker's own wiring.
package httpserver

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpaylinkcancel"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hfeed"
)

// AllPayCancelLinksOptions assembles the job. A payment AllPay reports taken is
// settled by r, exactly as its lost notification would have been.
func AllPayCancelLinksOptions(pool *pgxpool.Pool, r *hfeed.PaymentRecoverer, logger *slog.Logger) allpaylinkcancel.Options {
	return allpaylinkcancel.Options{
		Store: allpaylinkcancel.NewPGStore(pool),
		Account: func(ctx context.Context, link allpaylinkcancel.Link) (allpaylinkcancel.Account, error) {
			// In turns: the keys the page was made with, then the ones the
			// organization has now.
			a, err := r.AttemptAccount(ctx, link.PaymentID, link.Attempts%2 == 1)
			if err != nil {
				return nil, err
			}
			return a, nil
		},
		Scheduler: allpaylinkcancel.NewPGScheduler(pool),
		Logger:    logger,
	}
}
