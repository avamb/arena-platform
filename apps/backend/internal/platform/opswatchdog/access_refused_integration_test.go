//go:build integration

package opswatchdog_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
)

// stubBotAPI is a Bot API whose refusal is chosen per message.
type stubBotAPI struct {
	mu       sync.Mutex
	refuse   func(text string) (int, string) // 0 accepts
	accepted []string
}

func (s *stubBotAPI) set(f func(string) (int, string)) { s.mu.Lock(); s.refuse = f; s.mu.Unlock() }

func (s *stubBotAPI) messages() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.accepted...)
}

func (s *stubBotAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refuse != nil {
		if code, desc := s.refuse(req.Text); code != 0 {
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "description": desc})
			return
		}
	}
	s.accepted = append(s.accepted, req.Text)
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func newStubHandler(t *testing.T, pool *pgxpool.Pool, stub *stubBotAPI) func(context.Context, []byte) error {
	t.Helper()
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	h := opswatchdog.NewHandler(opswatchdog.Options{
		Pool:     pool,
		Notifier: opsalert.NewTelegramNotifier("tok", "chat", "", opsalert.WithBaseURL(srv.URL), opsalert.WithLogger(quietTestLogger())),
		Logger:   quietTestLogger(),
	})
	if err := h(context.Background(), nil); err != nil { // priming run
		t.Fatalf("priming run: %v", err)
	}
	return h
}

func readCursor(t *testing.T, pool *pgxpool.Pool, key string) string {
	t.Helper()
	var ts time.Time
	var id string
	if err := pool.QueryRow(context.Background(),
		`SELECT cursor_ts, COALESCE(cursor_id, '') FROM ops_watchdog_state WHERE key = $1`, key,
	).Scan(&ts, &id); err != nil {
		t.Fatalf("read cursor %s: %v", key, err)
	}
	return ts.UTC().Format(time.RFC3339Nano) + "/" + id
}

func seedDeadJobs(t *testing.T, pool *pgxpool.Pool, prefix string, n int) []string {
	t.Helper()
	types := make([]string, n)
	for i := range types {
		types[i] = fmt.Sprintf("%s.%d.", prefix, i) + uuid.NewString()[:8]
		if _, err := pool.Exec(context.Background(), `
			INSERT INTO worker_dead_letter
			    (original_job_id, job_type, payload, attempts, last_error, original_created_at)
			VALUES ($1, $2, '{}', 10, 'boom',
			        -- past the cursor even when the host clock runs ahead of the DB
			        GREATEST(clock_timestamp(), (SELECT cursor_ts FROM ops_watchdog_state
			                  WHERE key = 'dead_letter_worker_jobs') + interval '1 millisecond'))`, uuid.New(), types[i]); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM worker_dead_letter WHERE job_type = ANY($1)`, types)
	})
	return types
}

func TestAccessRefused_LiveDB_CursorStaysAndMessagesAreResent(t *testing.T) {
	for _, c := range []struct {
		code int
		desc string
	}{
		{401, "Unauthorized"},
		{403, "Forbidden: bot was kicked from the group chat"},
		{400, "Bad Request: chat not found"},
	} {
		t.Run(fmt.Sprint(c.code), func(t *testing.T) {
			pool := connectWatchdogTestDB(t)
			ctx := context.Background()
			stub := &stubBotAPI{}
			handler := newStubHandler(t, pool, stub)

			f := newWDFixture(t, ctx, pool)
			defer f.cleanup()
			paidAt := time.Now().UTC()
			orderID := f.seedOrder(t, ctx, "paid", &paidAt)
			f.seedTicket(t, ctx, orderID, f.checkoutSessionOf(t, ctx, orderID))
			var systemID int64
			if err := pool.QueryRow(ctx, `SELECT system_id FROM orders WHERE id=$1`, orderID).Scan(&systemID); err != nil {
				t.Fatal(err)
			}
			jobType := seedDeadJobs(t, pool, "watchdog_test.refused", 1)[0]
			sales, dead := readCursor(t, pool, "sales_feed"), readCursor(t, pool, "dead_letter_worker_jobs")

			stub.set(func(string) (int, string) { return c.code, c.desc })
			if err := handler(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if got := readCursor(t, pool, "sales_feed"); got != sales {
				t.Fatalf("sales cursor moved while access was refused: %s -> %s", sales, got)
			}
			if got := readCursor(t, pool, "dead_letter_worker_jobs"); got != dead {
				t.Fatalf("dead letter cursor moved while access was refused: %s -> %s", dead, got)
			}

			stub.set(nil)
			for i := 0; i < 2; i++ {
				if err := handler(ctx, nil); err != nil {
					t.Fatal(err)
				}
			}
			msgs := stub.messages()
			for _, marker := range []string{fmt.Sprintf("order: #%d\n", systemID), jobType} {
				if got := countContaining(msgs, marker); got != 1 {
					t.Fatalf("%q delivered %d times after access returned, want 1", marker, got)
				}
			}
		})
	}
}

func TestDigestFailure_LiveDB_TailStaysBehindCursor(t *testing.T) {
	for _, c := range []struct {
		name string
		code int
		desc string
	}{
		{"access", 403, "Forbidden: bot was blocked by the user"},
		{"content", 400, "Bad Request: message is too long"},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool := connectWatchdogTestDB(t)
			ctx := context.Background()
			stub := &stubBotAPI{}
			handler := newStubHandler(t, pool, stub)
			types := seedDeadJobs(t, pool, "watchdog_test.digest", 8)

			stub.set(func(text string) (int, string) {
				if strings.Contains(text, "new dead letters (worker_jobs)") {
					return c.code, c.desc
				}
				return 0, ""
			})
			if err := handler(ctx, nil); err != nil {
				t.Fatal(err)
			}
			var lastSentID string
			if err := pool.QueryRow(ctx, `SELECT id::text FROM worker_dead_letter
				WHERE job_type = ANY($1) ORDER BY failed_at, id OFFSET 4 LIMIT 1`, types).Scan(&lastSentID); err != nil {
				t.Fatal(err)
			}
			if got := readCursor(t, pool, "dead_letter_worker_jobs"); !strings.HasSuffix(got, "/"+lastSentID) {
				t.Fatalf("cursor = %s, want it on the last confirmed row %s", got, lastSentID)
			}

			stub.set(nil)
			if err := handler(ctx, nil); err != nil {
				t.Fatal(err)
			}
			msgs := stub.messages()
			for _, jt := range types {
				if got := countContaining(msgs, jt); got != 1 {
					t.Fatalf("%s delivered %d times, want 1", jt, got)
				}
			}
		})
	}
}
