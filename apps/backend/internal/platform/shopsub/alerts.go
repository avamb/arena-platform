package shopsub

// alerts.go — telling the operator, once, about a subscription's money that
// needs a person (spec 73 §5.3 Г, §5.5, §5.6, stage S5): a late payment, a
// payment refunded before arena confirmed it, a card charge without an
// outcome for more than 30 minutes, a month blocked by the merchant's
// account, a payment link whose closing is not confirmed an hour after it
// was due (the provider keeps answering "in progress" or "no such order", or
// the organization has no card configuration to ask with), and a payment
// page still not created 30 minutes after its slot was taken. The conditions are read from the rows themselves, so the payment
// webhook's transactions never wait for Telegram. Each one is recorded in the
// journal (ops_alerted, the alert and its ref) and only then sent, after the
// commit: an alert is sent at most once; a failed delivery is logged by the
// notifier and not repeated.

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
)

// EventOpsAlerted records that the operator was told about a condition.
const EventOpsAlerted = "ops_alerted"

// alertBatch bounds the alerts of one run.
const alertBatch = 50

const alertRecorded = `SELECT EXISTS (SELECT 1 FROM shop_subscription_events
WHERE subscription_id = $1 AND kind = $2 AND data->>'alert' = $3 AND data->>'ref' = $4)`

// runAlerts sends the alerts not sent yet.
func (w *Sweeper) runAlerts(ctx context.Context, st *SweepStats) error {
	if w.o.Alerts == nil {
		return nil
	}
	list, err := gen.New(w.db()).ListShopSubscriptionAlerts(ctx, alertBatch, staleUnknownAlert, linkNotClosedAlert, linkPageMissingAlert)
	if err != nil {
		return err
	}
	for _, a := range list {
		recorded := false
		if err := w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
			q := gen.New(tx)
			if _, err := lockSubscription(ctx, q, a.SubscriptionID, a.OrgID); err != nil {
				return err
			}
			var done bool
			if err := tx.QueryRow(ctx, alertRecorded, a.SubscriptionID, EventOpsAlerted, a.Kind, a.Ref.String()).Scan(&done); err != nil {
				return err
			}
			if done {
				return nil
			}
			recorded = true
			return Append(ctx, q, Event{SubscriptionID: a.SubscriptionID, Kind: EventOpsAlerted, Actor: Actor{Type: ActorSystem},
				Data: map[string]any{"alert": a.Kind, "ref": a.Ref.String(), "cycle_no": a.CycleNo}})
		}); err != nil {
			st.Failed++
			w.o.Logger.Error("shop subscription: recording an operator alert failed",
				slog.String("subscription_id", a.SubscriptionID.String()), slog.String("error", err.Error()))
			continue
		}
		if !recorded {
			continue
		}
		msg := opsalert.ShopSubscriptionAlert{Kind: a.Kind, OrgID: a.OrgID.String(), SubscriptionNumber: int64(a.Number),
			CycleNo: int64(a.CycleNo), Ref: a.Ref.String()}
		if err := w.o.Alerts.Send(ctx, msg.Text()); err != nil {
			w.o.Logger.Error("shop subscription: an operator alert was not delivered",
				slog.String("subscription_id", a.SubscriptionID.String()), slog.String("alert", a.Kind), slog.String("error", err.Error()))
		}
		st.Alerts++
	}
	return nil
}
