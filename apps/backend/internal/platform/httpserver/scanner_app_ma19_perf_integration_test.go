//go:build integration

package httpserver

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Run only on a disposable migrated arena_codex_* DB:
// SCANNER_SECTOR_PERF=1 go test -tags integration -run '^TestScannerMA19LocalPerf$' -count=1 -v ./apps/backend/internal/platform/httpserver
func TestScannerMA19LocalPerf(t *testing.T) {
	if os.Getenv("SCANNER_SECTOR_PERF") != "1" {
		t.Skip("opt-in performance harness")
	}
	config, err := pgx.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil || !strings.HasPrefix(config.Database, "arena_codex_") {
		t.Fatal("performance harness requires a disposable arena_codex_* database")
	}
	if config.Host != "localhost" && config.Host != "127.0.0.1" && config.Host != "::1" {
		t.Fatal("performance harness requires a local database")
	}
	for _, n := range []int{10000, 60000} {
		if os.Getenv("SCANNER_SECTOR_PERF_60K_ONLY") == "1" && n != 60000 {
			continue
		}
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			e := newMA15Env(t)
			f := e.fix(t, fmt.Sprint(n))
			version := ma19SectorFixture(t, e, f)
			pass, issuance := uuid.New(), uuid.New()
			e.exec(t, `INSERT INTO scanner_passes(id,org_id,label,kind,max_devices) VALUES($1,$2,'perf','demo',1)`, pass, f.org)
			e.exec(t, `INSERT INTO scanner_pass_sessions(pass_id,session_id,all_tiers,sector_plan_version_id,sector_keys) VALUES($1,$2,true,$3,ARRAY['perf'])`, pass, f.session, version)
			e.exec(t, `INSERT INTO complimentary_issuances(id,org_id,session_id,tier_id,qty,batch_id) VALUES($1,$2,$3,$4,$5,$6)`, issuance, f.org, f.session, f.tier, n, issuance.String())
			t.Cleanup(func() {
				e.exec(t, `DELETE FROM tickets WHERE complimentary_issuance_id=$1`, issuance)
				e.exec(t, `DELETE FROM complimentary_issuances WHERE id=$1`, issuance)
			})
			e.exec(t, `INSERT INTO session_seats(session_id,seat_key,sector_name,row_name,seat_number,tier_id,kind) SELECT $1,'perf:'||g,'Perf','1',g::text,$2,'seat' FROM generate_series(1,$3) g`, f.session, f.tier, n)
			e.exec(t, `INSERT INTO scanner_pass_sector_seats(pass_id,session_id,seat_key) SELECT $1,$2,'perf:'||g FROM generate_series(1,$3) g`, pass, f.session, n/2)
			e.exec(t, `INSERT INTO tickets(id,session_id,tier_id,status,complimentary_issuance_id,issued_at,seat_key) SELECT gen_random_uuid(),$1,CASE WHEN g%2=0 THEN $2::uuid ELSE $3::uuid END,'active',$4,now(),'perf:'||g FROM generate_series(1,$5) g`, f.session, f.tier, f.tierB, issuance, n)
			e.exec(t, `ANALYZE tickets`)
			e.exec(t, `ANALYZE session_seats`)
			e.exec(t, `ANALYZE scanner_pass_sector_seats`)
			e.exec(t, `ANALYZE scanner_ticket_seat_provenance`)
			q := gen.New(e.srv.pgxPool)
			ctx := context.Background()
			cases := []struct {
				name  string
				all   bool
				tiers []uuid.UUID
				pass  *uuid.UUID
			}{{"all", true, nil, nil}, {"category50", false, []uuid.UUID{f.tier}, nil}, {"sector50", true, nil, &pass}}
			for _, c := range cases {
				for _, op := range []string{"count", "list1000"} {
					var times []float64
					var rows int64
					for i := 0; i < 6; i++ {
						start := time.Now()
						if op == "count" {
							v, err := q.CountScannerCopyTickets(ctx, f.session, c.all, c.tiers, c.pass)
							if err != nil {
								t.Fatal(err)
							}
							rows = v
						} else {
							v, err := q.ListScannerCopyTickets(ctx, f.session, c.all, c.tiers, false, uuid.Nil, 1000, c.pass)
							if err != nil {
								t.Fatal(err)
							}
							rows = int64(len(v))
						}
						if i > 0 {
							times = append(times, float64(time.Since(start).Microseconds())/1000)
						}
					}
					sort.Float64s(times)
					t.Logf("n=%d mode=%s op=%s rows=%d warm_ms=%v median_ms=%.3f", n, c.name, op, rows, times, times[len(times)/2])
				}
			}
			if n == 60000 {
				source, err := os.ReadFile("../../adapters/postgres/gen/scanner_app_copy.sql.go")
				if err != nil {
					t.Fatal(err)
				}
				constant := func(name string) string {
					_, tail, ok := strings.Cut(string(source), "const "+name+" = `")
					if !ok {
						t.Fatalf("%s not found", name)
					}
					value, _, ok := strings.Cut(tail, "`")
					if !ok {
						t.Fatalf("%s unterminated", name)
					}
					return value
				}
				query := constant("countScannerCopyTickets")
				joins := strings.Replace(constant("sectorCopyJoins"), "SECTOR_PASS", "$4", 1)
				query = strings.Replace(query, "SECTOR_JOINS", joins, 1)
				query = strings.Replace(query, "SECTOR_FILTER", constant("sectorCopyPredicate"), 1)
				plan, err := e.srv.pgxPool.Query(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+query, f.session, true, []uuid.UUID{}, pass)
				if err != nil {
					t.Fatal(err)
				}
				defer plan.Close()
				for plan.Next() {
					var line string
					if err := plan.Scan(&line); err != nil {
						t.Fatal(err)
					}
					t.Log("EXPLAIN " + line)
				}
				if err := plan.Err(); err != nil {
					t.Fatal(err)
				}
				plan.Close()
				tx, err := e.srv.pgxPool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				if _, err = tx.Exec(ctx, `DELETE FROM scanner_ticket_seat_provenance WHERE session_id=$1`, f.session); err != nil {
					t.Fatal(err)
				}
				started := time.Now()
				tag, err := tx.Exec(ctx, `INSERT INTO scanner_ticket_seat_provenance (ticket_id,session_id,seat_key,kind) SELECT t.id,t.session_id,t.seat_key,ss.kind FROM tickets t JOIN session_seats ss ON ss.session_id=t.session_id AND ss.seat_key=t.seat_key WHERE t.session_id=$1 AND t.seat_key IS NOT NULL AND ss.kind IN ('seat','ga_unit')`, f.session)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("backfill rows=%d elapsed_ms=%.3f (DML only; excludes DDL lock acquisition)", tag.RowsAffected(), float64(time.Since(started).Microseconds())/1000)
				if err = tx.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
