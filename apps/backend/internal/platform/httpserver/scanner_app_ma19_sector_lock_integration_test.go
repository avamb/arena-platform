//go:build integration

package httpserver

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Two passes take the sector lock in opposite sessions and then insert an
// unrestricted scope in the other session. FK checks take KEY SHARE there.
func TestScannerAppMA19_SectorSessionLocksCompatibleWithScopeFK(t *testing.T) {
	e := newMA15Env(t)
	f := e.fix(t, "sector lock")
	version := ma19SectorFixture(t, e, f)
	e.exec(t, `UPDATE sessions SET seating_plan_version_id=$2 WHERE id=$1`, f.session2, version)
	t.Cleanup(func() {
		e.exec(t, `DELETE FROM scanner_pass_sessions WHERE session_id=$1`, f.session2)
		e.exec(t, `UPDATE sessions SET seating_plan_version_id=NULL WHERE id=$1`, f.session2)
	})
	p, q := uuid.New(), uuid.New()
	e.exec(t, `INSERT INTO scanner_passes (id,org_id,label,kind,max_devices) VALUES ($1,$3,'lock P','demo',1),($2,$3,'lock Q','demo',1)`, p, q, f.org)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	pool := e.srv.pgxPool
	begin := func() pgx.Tx {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}

	t.Run("share allows opposite foreign keys", func(t *testing.T) {
		a, b := begin(), begin()
		defer a.Rollback(context.Background())
		defer b.Rollback(context.Background())
		if _, err := gen.New(a).LockScannerSectorSession(ctx, f.session); err != nil {
			t.Fatal(err)
		}
		if _, err := gen.New(b).LockScannerSectorSession(ctx, f.session2); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Exec(ctx, `INSERT INTO scanner_pass_sessions(pass_id,session_id) VALUES ($1,$2)`, p, f.session); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Exec(ctx, `INSERT INTO scanner_pass_sessions(pass_id,session_id) VALUES ($1,$2)`, q, f.session2); err != nil {
			t.Fatal(err)
		}
		if err := gen.New(a).SetScannerPassSectors(ctx, p, f.session, version, []string{"west|opaque"}, []string{"opaque:one"}); err != nil {
			t.Fatal(err)
		}
		if err := gen.New(b).SetScannerPassSectors(ctx, q, f.session2, version, []string{"west|opaque"}, []string{"opaque:one"}); err != nil {
			t.Fatal(err)
		}
		// Neither transaction commits before both cross-session FK checks finish.
		if _, err := a.Exec(ctx, `INSERT INTO scanner_pass_sessions(pass_id,session_id) VALUES ($1,$2)`, p, f.session2); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Exec(ctx, `INSERT INTO scanner_pass_sessions(pass_id,session_id) VALUES ($1,$2)`, q, f.session); err != nil {
			t.Fatal(err)
		}
		if err := a.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := b.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	})
	// Negative control preserves the former UPDATE lock to prove this exact
	// opposite-order workload reaches PostgreSQL's deadlock detector.
	t.Run("update lock deadlocks", func(t *testing.T) {
		a, b := begin(), begin()
		defer a.Rollback(context.Background())
		defer b.Rollback(context.Background())
		for _, tx := range []pgx.Tx{a, b} {
			if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout='4s'`); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := a.Exec(ctx, `SELECT id FROM sessions WHERE id=$1 FOR UPDATE`, f.session); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Exec(ctx, `SELECT id FROM sessions WHERE id=$1 FOR UPDATE`, f.session2); err != nil {
			t.Fatal(err)
		}
		// New pass IDs avoid the committed rows from the positive control.
		r, s := uuid.New(), uuid.New()
		e.exec(t, `INSERT INTO scanner_passes (id,org_id,label,kind,max_devices) VALUES ($1,$3,'lock R','demo',1),($2,$3,'lock S','demo',1)`, r, s, f.org)
		type result struct {
			tx  pgx.Tx
			err error
		}
		workerCtx, stopWorkers := context.WithCancel(ctx)
		defer stopWorkers()
		out := make(chan result, 2)
		go func() {
			_, err := a.Exec(workerCtx, `INSERT INTO scanner_pass_sessions(pass_id,session_id) VALUES ($1,$2)`, r, f.session2)
			out <- result{a, err}
		}()
		go func() {
			_, err := b.Exec(workerCtx, `INSERT INTO scanner_pass_sessions(pass_id,session_id) VALUES ($1,$2)`, s, f.session)
			out <- result{b, err}
		}()
		deadlock := false
		for i := 0; i < 2; i++ {
			select {
			case res := <-out:
				var pgErr *pgconn.PgError
				if errors.As(res.err, &pgErr) && pgErr.Code == "40P01" {
					deadlock = true
					if err := res.tx.Rollback(context.Background()); err != nil {
						t.Errorf("rollback deadlock victim: %v", err)
					}
				}
				if res.err != nil && (!errors.As(res.err, &pgErr) || pgErr.Code != "40P01") {
					t.Errorf("unexpected cross-insert error: %v", res.err)
				}
			case <-ctx.Done():
				stopWorkers()
				for remaining := 2 - i; remaining > 0; remaining-- {
					select {
					case <-out:
					case <-time.After(2 * time.Second):
						t.Fatal("cancelled cross-inserts did not finish")
					}
				}
				t.Fatal("deadlock control did not finish:", ctx.Err())
			}
		}
		if !deadlock {
			t.Fatal("former UPDATE locks did not produce expected 40P01")
		}
	})
}
