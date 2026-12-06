package scannerapp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrIntentPairUnavailable = errors.New("scannerapp: intent-capable pairing unavailable")

// PairForIntentProtocol is a disabled integration primitive, not an HTTP
// endpoint. It must not be used by legacy Pair: a device can be enrolled only
// in the transaction which creates it, before any token is returned. A future
// route must first verify explicit client support for durable intents and the
// complete freeze/lineage protocol. None of those guarantees exists yet.
func PairForIntentProtocol(ctx context.Context, db *pgxpool.Pool, p PairParams, now time.Time) (PairResult, error) {
	if db == nil {
		return PairResult{}, ErrIntentPairUnavailable
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return PairResult{}, fmt.Errorf("scannerapp: begin intent pairing: %w", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	// Pair creates the device inside a nested savepoint on this transaction.
	// Do not return its tokens if enrolment or the outer commit fails.
	result, err := Pair(ctx, tx, p, now)
	if err != nil {
		return PairResult{}, err
	}
	var status string
	if err := tx.QueryRow(ctx, `SELECT public.scanner_enroll_fresh_intent_device($1,$2)`, result.Device.OrgID, result.Device.ID).Scan(&status); err != nil {
		return PairResult{}, fmt.Errorf("scannerapp: enrol intent device: %w", err)
	}
	if status != "enrolled" {
		return PairResult{}, ErrIntentPairUnavailable
	}
	if err := tx.Commit(ctx); err != nil {
		// An ambiguous commit cannot safely return a device or credentials.
		return PairResult{}, fmt.Errorf("scannerapp: commit intent pairing: %w", err)
	}
	return result, nil
}
