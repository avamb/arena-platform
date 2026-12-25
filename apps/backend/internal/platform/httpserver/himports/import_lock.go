package himports

// import_lock.go — the row locks of an import that changes an existing session.
//
// Two orders are in use for the rows of one event. Publishing an event writes
// the events row and then its sessions. Everything that writes a session (a
// hold, a sale, a move) locks the session, and the trigger of migration 0080
// then updates the events row. An import needs both rows, so it takes the
// event first and never WAITS for the session while it holds the event: when
// the session is busy, both are given back (a savepoint) and taken again a
// moment later. It therefore cannot be a part of a lock cycle with either.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// sessionLockWait is how long an import tries to get a busy session.
	sessionLockWait = 15 * time.Second
	// The pause between two tries grows from the first to the last value.
	sessionLockPauseMin = 20 * time.Millisecond
	sessionLockPauseMax = 250 * time.Millisecond
)

const lockEventForImportSQL = `SELECT 1 FROM events WHERE id = $1 FOR NO KEY UPDATE`

const lockSessionNoWaitSQL = `SELECT event_id FROM sessions WHERE id = $1 FOR UPDATE NOWAIT`

// lockEventThenSession locks the event of a session and the session itself, in
// this order, for the rest of the transaction. eventID is the event the caller
// read, uuid.Nil when it has read none; it is checked under the lock. A session that is gone leaves
// nothing locked but its former event; the caller reads it again and answers.
func lockEventThenSession(ctx context.Context, tx pgx.Tx, sessionID, eventID uuid.UUID) error {
	deadline := time.Now().Add(sessionLockWait)
	for pause := sessionLockPauseMin; ; pause = min(pause*2, sessionLockPauseMax) {
		owner, err := tryLockEventThenSession(ctx, tx, sessionID, eventID)
		var pgErr *pgconn.PgError
		switch {
		case err == nil && owner == eventID:
			return nil
		case err == nil:
			// The event was not known yet, or the session has another one now.
			eventID = owner
			if time.Now().Before(deadline) {
				continue
			}
		case errors.Is(err, pgx.ErrNoRows):
			return nil
		case !errors.As(err, &pgErr) || pgErr.Code != "55P03":
			return fmt.Errorf("lock event and session: %w", err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("lock session %s: still busy after %s", sessionID, sessionLockWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
	}
}

// tryLockEventThenSession is one try inside a savepoint, which keeps the locks
// only when both rows were locked and belong together.
func tryLockEventThenSession(ctx context.Context, tx pgx.Tx, sessionID, eventID uuid.UUID) (uuid.UUID, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	defer func() { _ = sp.Rollback(ctx) }()
	if _, err := sp.Exec(ctx, lockEventForImportSQL, eventID); err != nil {
		return uuid.Nil, err
	}
	var owner uuid.UUID
	if err := sp.QueryRow(ctx, lockSessionNoWaitSQL, sessionID).Scan(&owner); err != nil {
		return uuid.Nil, err
	}
	if owner != eventID {
		return owner, nil
	}
	return owner, sp.Commit(ctx)
}
