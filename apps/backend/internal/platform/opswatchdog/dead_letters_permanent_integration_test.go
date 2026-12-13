//go:build integration

package opswatchdog_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
)

// A dead-letter row Telegram refuses for good (400) must not hold the feed:
// the cursor moves past it and the next row is delivered.
func TestDeadLetters_LiveDB_PermanentRefusalDoesNotBlockFeed(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()

	var mu sync.Mutex
	var accepted []string
	badType := "watchdog_test.badrow." + uuid.NewString()[:8]
	goodType := "watchdog_test.goodrow." + uuid.NewString()[:8]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s := string(b)
		if strings.Contains(s, badType) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: can't parse entities"}`))
			return
		}
		mu.Lock()
		accepted = append(accepted, s)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	notifier := opsalert.NewTelegramNotifier("tok", "chat", "", opsalert.WithBaseURL(srv.URL), opsalert.WithLogger(quietTestLogger()))

	handler := opswatchdog.NewHandler(opswatchdog.Options{Pool: pool, Notifier: notifier, Logger: quietTestLogger()})
	if err := handler(ctx, nil); err != nil {
		t.Fatalf("priming run: %v", err)
	}
	for _, jt := range []string{badType, goodType} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO worker_dead_letter
			    (original_job_id, job_type, payload, attempts, last_error, original_created_at)
			VALUES ($1, $2, '{}', 10, 'boom', now())`, uuid.New(), jt); err != nil {
			t.Fatalf("seed: %v", err)
		}
		jt := jt
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM worker_dead_letter WHERE job_type = $1`, jt)
		})
	}
	for i := 0; i < 2; i++ {
		if err := handler(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if got := countContaining(accepted, goodType); got != 1 {
		t.Fatalf("good row delivered %d times, want exactly 1", got)
	}
}
