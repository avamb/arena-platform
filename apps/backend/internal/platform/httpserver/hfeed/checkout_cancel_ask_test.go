package hfeed

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/holdpolicy"
)

// askReader is a payment starter that can only read an attempt back.
type askReader struct {
	PaymentStarter
	ask func(context.Context, gen.PaymentIntentRow) (HostedPaymentLookup, error)
}

func (r askReader) LookupPaymentAttempt(ctx context.Context, pi gen.PaymentIntentRow) (HostedPaymentLookup, error) {
	return r.ask(ctx, pi)
}

func askHandler(ask func(context.Context, gen.PaymentIntentRow) (HostedPaymentLookup, error)) *Handler {
	return &Handler{logger: slog.New(slog.NewTextHandler(io.Discard, nil)), paymentStarter: askReader{ask: ask}}
}

// A payment module that panics has not answered, the others have.
func TestAskAttempts_APanicIsSilence(t *testing.T) {
	broken, fine := gen.PaymentIntentRow{ID: uuid.New()}, gen.PaymentIntentRow{ID: uuid.New()}
	h := askHandler(func(_ context.Context, pi gen.PaymentIntentRow) (HostedPaymentLookup, error) {
		if pi.ID == broken.ID {
			panic("adapter bug")
		}
		return HostedPaymentLookup{Result: payments.HostedPaymentLookupResult{State: payments.HostedPaymentUnpaid}}, nil
	})
	for range 2 {
		got := h.askAttempts(t.Context(), []gen.PaymentIntentRow{broken, fine})
		if got[0].err == nil || got[0].unpaid(time.Now()) {
			t.Fatalf("the broken module = %+v; want no answer", got[0])
		}
		if !got[1].unpaid(time.Now()) {
			t.Fatalf("the other attempt = %+v; want unpaid", got[1])
		}
	}
}

// A button pressed many times at once is one call to the provider; the next
// press after the answer is a new one.
func TestAskAttempts_ManyPressesAreOneCall(t *testing.T) {
	pi := gen.PaymentIntentRow{ID: uuid.New()}
	var calls atomic.Int32
	answer := make(chan struct{})
	ask := func(context.Context, gen.PaymentIntentRow) (HostedPaymentLookup, error) {
		calls.Add(1)
		<-answer
		return HostedPaymentLookup{Result: payments.HostedPaymentLookupResult{State: payments.HostedPaymentUnpaid}}, nil
	}
	var wg sync.WaitGroup
	for range 20 {
		// A Handler is built for every request.
		h := askHandler(ask)
		wg.Go(func() {
			if got := h.askAttempts(t.Context(), []gen.PaymentIntentRow{pi}); !got[0].unpaid(time.Now()) {
				t.Errorf("answer = %+v; want unpaid", got[0])
			}
		})
	}
	time.Sleep(200 * time.Millisecond)
	close(answer)
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Errorf("20 presses made %d calls; want 1", n)
	}
	askHandler(ask).askAttempts(t.Context(), []gen.PaymentIntentRow{pi})
	if n := calls.Load(); n != 2 {
		t.Errorf("calls after a later press = %d; want 2: an old answer must not be used again", n)
	}
}

// A press that joined the question of another one keeps its own time limit.
func TestAskAttempts_AJoinedPressStopsWaiting(t *testing.T) {
	pi := gen.PaymentIntentRow{ID: uuid.New()}
	release := make(chan struct{})
	defer close(release)
	h := askHandler(func(context.Context, gen.PaymentIntentRow) (HostedPaymentLookup, error) {
		<-release
		return HostedPaymentLookup{}, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if got := h.askAttempts(ctx, []gen.PaymentIntentRow{pi}); !errors.Is(got[0].err, context.DeadlineExceeded) {
		t.Errorf("err = %v; want the deadline", got[0].err)
	}
}

// The condition by which a payment keeps a cart is written in SQL, once in Go
// and once in the query file; its numbers are these constants.
func TestLinkedPaymentHoldsStockSQL_MatchesTheConstants(t *testing.T) {
	for _, want := range []string{
		fmt.Sprintf("interval '%d minutes'", int(ReconcileMargin.Minutes())),
		fmt.Sprintf("GREATEST(\n                                   %d,", int(holdpolicy.MinProviderPageLifetime.Seconds())),
	} {
		if !strings.Contains(gen.LinkedPaymentHoldsStockSQL, want) {
			t.Errorf("gen.LinkedPaymentHoldsStockSQL has no %q", want)
		}
	}
	raw, err := os.ReadFile("../../../adapters/postgres/queries/hold_close.sql")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ReplaceAll(string(raw), "\r\n", "\n"), gen.LinkedPaymentHoldsStockSQL) {
		t.Error("queries/hold_close.sql and gen.LinkedPaymentHoldsStockSQL differ")
	}
}
