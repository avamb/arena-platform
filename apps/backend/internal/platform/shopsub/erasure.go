package shopsub

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PurgeJournalTx deletes the journal of ONE subscription on the caller's
// transaction. The journal is append-only (migration 0247): its trigger lets
// a DELETE through only for the subscription named in the transaction-local
// setting shop_subscription.purge, which this function sets with
// set_config(..., true) (the same as SET LOCAL) and which ends with the
// transaction. It is the only place allowed to set it
// (tests/staticanalysis/shop_subscription_purge_guard_test.go); use it only
// to erase a whole subscription's personal data, never to correct history.
func PurgeJournalTx(ctx context.Context, tx pgx.Tx, subscriptionID uuid.UUID) (int64, error) {
	if subscriptionID == uuid.Nil {
		return 0, fmt.Errorf("shopsub: purge without a subscription")
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('shop_subscription.purge', $1, true)`, subscriptionID.String()); err != nil {
		return 0, fmt.Errorf("shopsub: purge setting: %w", err)
	}
	tag, err := tx.Exec(ctx, `DELETE FROM shop_subscription_events WHERE subscription_id = $1`, subscriptionID)
	if err != nil {
		return 0, fmt.Errorf("shopsub: purge journal: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('shop_subscription.purge', '', true)`); err != nil {
		return 0, fmt.Errorf("shopsub: purge setting reset: %w", err)
	}
	return tag.RowsAffected(), nil
}
