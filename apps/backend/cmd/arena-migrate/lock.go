package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/pressly/goose/v3/lock"
)

// acquireMigrateLock takes goose's own Postgres session advisory lock
// (pg_try_advisory_lock on lock.DefaultLockID, retried every 5 s) on a
// dedicated connection, so two arena-migrate runs against one database
// (a deploy job plus a hand-run, or two deploys) serialize instead of racing
// on schema_migrations. The legacy goose.UpContext API does not lock by
// itself. The returned release function unlocks and returns the connection;
// closing the connection also drops the lock, so a crashed run never leaves
// it held.
func acquireMigrateLock(ctx context.Context, db *sql.DB, logger *slog.Logger) (release func(), err error) {
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return nil, fmt.Errorf("create session locker: %w", err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("lock connection: %w", err)
	}
	if err := locker.SessionLock(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("acquire migration advisory lock: %w", err)
	}
	return func() {
		// The caller's context may already be done; unlock on a fresh one.
		if uerr := locker.SessionUnlock(context.Background(), conn); uerr != nil {
			logger.Warn("release migration advisory lock", "error", uerr.Error())
		}
		if cerr := conn.Close(); cerr != nil {
			logger.Warn("close lock connection", "error", cerr.Error())
		}
	}, nil
}
