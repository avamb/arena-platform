//go:build integration

package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestScannerAppMA19_SectorTargetMoveRace(t *testing.T) {
	for _, kind := range []string{"undo", "override"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("SCANNER_SECTORS_ENABLED", "true")
			e := newMA15Env(t)
			f := e.fix(t, "target race "+kind)
			e.exec(t, `UPDATE sessions SET doors_open_at=now()-interval '1 hour' WHERE id=$1`, f.session)
			version := ma19SectorFixture(t, e, f)
			owner := e.user(t, "target race owner")
			e.member(t, owner, f.org, "org_admin")
			admin := e.token(t, owner)
			pass, _ := e.createPass(t, f.org, admin, ma11PassBody("West", 2, ma19SectorSession(f.session, version, `["west|opaque"]`)))
			_, token := e.moreDevice(t, f.org, uuid.MustParse(pass.ID), "target phone")
			ticket, code := e.sell(t, f.org, f.session, &f.tier, "race ticket")
			e.exec(t, `UPDATE tickets SET seat_key='opaque:one' WHERE id=$1`, ticket)
			entry := ma13Entry(f.session, code)
			if got := e.one(t, token, entry); got.Verdict != "admitted" || !got.Marked {
				t.Fatalf("initial entry: %+v", got)
			}
			target := entry
			if kind == "override" {
				target = ma13Entry(f.session, code).offline(time.Now().UTC(), "needs_decision")
				if got := e.one(t, token, target); got.Marked {
					t.Fatalf("needs_decision unexpectedly marked the ticket: %+v", got)
				}
			}
			var before string
			if err := e.srv.pgxPool.QueryRow(context.Background(), `SELECT row_to_json(s)::text FROM scanner_ticket_states s WHERE ticket_id=$1`, ticket).Scan(&before); err != nil {
				t.Fatal(err)
			}
			originalUsed := e.usedAt(t, ticket)
			if originalUsed == nil {
				t.Fatal("entry did not mark ticket")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			tx, err := e.srv.pgxPool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			var blocker int32
			if err = tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blocker); err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(ctx, `UPDATE tickets SET seat_key='opaque:two' WHERE id=$1`, ticket); err != nil {
				t.Fatal(err)
			}
			rec := ma13Rec{"scan_id": uuid.NewString(), "kind": kind, "session_ids": []string{f.session.String()}, "scanned_at": time.Now().UTC().Format(time.RFC3339Nano), "clock_synced": true, "target_scan_id": target["scan_id"]}
			if kind == "override" {
				rec["decision"] = "admit"
			}
			type response struct {
				status int
				body   string
				err    error
			}
			done := make(chan response, 1)
			joined := false
			go func() { status, _, body, err := e.post(token, rec); done <- response{status, body, err} }()
			defer func() {
				_ = tx.Rollback(context.Background())
				if joined {
					return
				}
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Error("scan did not finish after releasing ticket")
				}
			}()
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				var blocked bool
				if err = e.srv.pgxPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity a WHERE $1=ANY(pg_blocking_pids(a.pid)))`, blocker).Scan(&blocked); err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case early := <-done:
					joined = true
					t.Fatalf("scan finished before acquiring ticket lock: %+v", early)
				case <-ctx.Done():
					t.Fatal("scan did not block on ticket:", ctx.Err())
				case <-ticker.C:
				}
			}
			if err = tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			var out response
			select {
			case out = <-done:
				joined = true
			case <-ctx.Done():
				t.Fatal("scan did not finish after move:", ctx.Err())
			}
			if out.err != nil || out.status != http.StatusOK {
				t.Fatalf("scan HTTP: %+v", out)
			}
			var decoded struct {
				Results []ma13Result `json:"results"`
			}
			if err = json.Unmarshal([]byte(out.body), &decoded); err != nil {
				t.Fatal(err)
			}
			if len(decoded.Results) != 1 || decoded.Results[0].Verdict != "refused" || decoded.Results[0].reason() != "not_found" || decoded.Results[0].Marked {
				t.Fatalf("scope race response: %s", out.body)
			}
			var after string
			if err = e.srv.pgxPool.QueryRow(ctx, `SELECT row_to_json(s)::text FROM scanner_ticket_states s WHERE ticket_id=$1`, ticket).Scan(&after); err != nil {
				t.Fatal(err)
			}
			used := e.usedAt(t, ticket)
			if after != before || used == nil || !used.Equal(*originalUsed) {
				t.Fatalf("%s altered fold or used_at after scope change: before=%s after=%s", kind, before, after)
			}
		})
	}
}
