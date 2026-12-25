//go:build integration

// click_hold_refund_integration_test.go — a hold of the click whose payment
// was sent back does not keep its seats: the buyer goes back to the seats
// (cancel with keep_hold), pays on the page that was still open, the payment
// is refunded, and the hold ends like any other. A payment that is still
// being delivered keeps its seats whatever the sweep does at that moment.
package httpserver

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/holdclose"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

type clickHoldOrder struct {
	*seatHoldFixture
	srv         *Server
	base        *allpayFixture // for the ls helpers
	cs          uuid.UUID
	token, page string
}

// newClickHoldOrder is an order of S-A-1 and S-A-2 on the payment step.
func newClickHoldOrder(t *testing.T, pool *pgxpool.Pool) *clickHoldOrder {
	t.Helper()
	ctx := t.Context()
	f := newSeatHoldFixture(t, ctx, pool, "chr"+uuid.NewString()[:4])
	o := &clickHoldOrder{seatHoldFixture: f, base: &allpayFixture{hostedOrgFixture: f.hostedOrgFixture}}
	money := moneyChecksCleanup(pool, f.orgID)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM late_payments WHERE org_id = $1`, f.orgID)
		money()
		f.cleanup()
	})
	lsExec(t, o.base, `UPDATE reservations SET hold_policy = jsonb_set(hold_policy, '{seat_keys}', '["S-A-1","S-A-2"]') WHERE id = $1`, f.reservationID)
	o.srv = buildEmbeddedServer(t, pool, newStubStripe(t).baseURL(), true)
	code, out, body := postHoldStart(t, o.srv, f, preparedHold)
	if code != http.StatusCreated {
		t.Fatalf("start = %d %s", code, body)
	}
	o.token = out["checkout_token"].(string)
	o.cs = uuid.MustParse(out["checkout_session"].(map[string]any)["id"].(string))
	if code, a := attachBuyer(t, o.srv, o.token, map[string]any{"email": f.buyerMail, "name": "First Buyer", "phone": f.buyerPhone}, nil); code != http.StatusOK {
		t.Fatalf("attach = %d %v", code, a)
	}
	o.page = *intentsOf(t, ctx, pool, o.cs.String())[0].ProviderPaymentID
	return o
}

func (o *clickHoldOrder) backToSeats(t *testing.T) {
	t.Helper()
	code, out, _ := postJSON(t, o.srv, "/v1/public/checkout/"+o.token+"/cancel", map[string]any{"keep_hold": true})
	if code != http.StatusOK || out["hold_kept"] != true {
		t.Fatalf("cancel keep_hold = %d %v", code, out)
	}
}

// paidNotice delivers the paid event. When the sweep has the hold locked at
// that moment the answer is 500 with nothing written, and the provider sends
// the same event again; it returns how many times that happened.
func (o *clickHoldOrder) paidNotice(t *testing.T) int {
	event := sessionCompletedEvent(o.page, "pi_ch_"+uuid.NewString()[:8], "paid")
	for again := range 5 {
		code, body := postSignedWebhook(t, o.srv, event, o.webhookSecret)
		if code == http.StatusOK {
			return again
		}
		if code != http.StatusInternalServerError || !strings.Contains(string(body), "failed to lock the checkout and its reservation") {
			t.Errorf("paid notice = %d %s", code, body)
			return again
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("the paid notice never got the hold")
	return 5
}

// endHold puts the hold and the payment page an hour into the past.
func (o *clickHoldOrder) endHold(t *testing.T) {
	t.Helper()
	lsExec(t, o.base, `UPDATE reservations SET expires_at = now() - interval '1 hour', paying_until = NULL, created_at = created_at - interval '2 hours' WHERE id = $1`, o.reservationID)
	lsExec(t, o.base, `UPDATE payment_intents SET page_expires_at = now() - interval '1 hour', created_at = created_at - interval '2 hours' WHERE checkout_session_id = $1`, o.cs)
}

func (o *clickHoldOrder) sweep(ctx context.Context) error {
	q := gen.New(o.pool)
	_, err := hcheckout.NewReservationProcessor(o.pool, q, slog.New(slog.NewTextHandler(io.Discard, nil))).WithCheckoutQueries(q).
		WithPaymentGrace(2*time.Minute).WithPageClosingProviders([]string{"stripe"}).ProcessExpiredReservations(ctx, 1000)
	return err
}

func (o *clickHoldOrder) holdState(t *testing.T) (state string, free int) {
	t.Helper()
	if err := o.pool.QueryRow(context.Background(), `SELECT state,
		(SELECT count(*) FROM session_seats WHERE session_id = $2 AND status = 'available' AND seat_key IN ('S-A-1','S-A-2'))
		FROM reservations WHERE id = $1`, o.reservationID, o.sessionID).Scan(&state, &free); err != nil {
		t.Fatal(err)
	}
	return state, free
}

func (o *clickHoldOrder) wantSeatsFree(t *testing.T) {
	t.Helper()
	s := lsRead(t, o.base, o.cs) // also: ledger = places
	if s.Checkout != "abandoned" || s.Order != "cancelled" || s.Outcome != "refund_requested" || s.Refunds != 1 || s.Refunded != s.Paid || s.Paid == 0 || s.Tickets != 0 {
		t.Errorf("%+v; want a cancelled order with one full refund", s)
	}
	if state, free := o.holdState(t); state != "expired" || free != 2 || s.PlacesHeld != 0 {
		t.Errorf("hold = %s, free seats = %d, held = %d; want an ended hold and both seats free", state, free, s.PlacesHeld)
	}
}

func TestClickHold_RefundedPaymentDoesNotKeepTheSeats(t *testing.T) {
	pool := integrationPool(t)
	for _, by := range []string{"sweep", "hold close"} {
		t.Run(by, func(t *testing.T) {
			o := newClickHoldOrder(t, pool)
			o.backToSeats(t)
			o.paidNotice(t)
			if s := lsRead(t, o.base, o.cs); s.Refunds != 1 || s.PlacesHeld != 2 {
				t.Fatalf("%+v; want a refund, and the seats still in the buyer's hold", s)
			}
			if err := o.sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			if state, free := o.holdState(t); state != "draft" || free != 0 {
				t.Fatalf("hold = %s, free seats = %d; a hold that has not ended stays", state, free)
			}
			o.endHold(t)
			if by == "sweep" {
				if err := o.sweep(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				mark, ok, err := claimForClose(t.Context(), pool, o.reservationID)
				if err != nil || !ok {
					t.Fatalf("claim = %v %v", ok, err)
				}
				if released, err := holdclose.NewPGStore(pool).Release(t.Context(), o.reservationID, mark, nil); err != nil || !released {
					t.Errorf("release = %v %v; want released", released, err)
				}
			}
			o.wantSeatsFree(t)
		})
	}
}

// The next order of the same hold is paid: the refund of the first one must
// not take its seats.
func TestClickHold_NextOrderOfTheHoldKeepsTheSeats(t *testing.T) {
	o := newClickHoldOrder(t, integrationPool(t))
	o.backToSeats(t)
	o.paidNotice(t)
	first := o.cs
	code, out, body := postHoldStart(t, o.srv, o.seatHoldFixture, preparedHold)
	if code != http.StatusCreated {
		t.Fatalf("second start = %d %s", code, body)
	}
	o.token, o.cs = out["checkout_token"].(string), uuid.MustParse(out["checkout_session"].(map[string]any)["id"].(string))
	if code, a := attachBuyer(t, o.srv, o.token, map[string]any{"email": o.buyerMail, "name": "First Buyer", "phone": o.buyerPhone}, nil); code != http.StatusOK {
		t.Fatalf("attach = %d %v", code, a)
	}
	o.page = *intentsOf(t, t.Context(), o.pool, o.cs.String())[0].ProviderPaymentID
	o.paidNotice(t)
	// The conversion of the hold is late.
	lsExec(t, o.base, `UPDATE reservations SET expires_at = now() - interval '1 hour', paying_until = NULL WHERE id = $1`, o.reservationID)
	if err := o.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, free := o.holdState(t); free != 0 {
		t.Fatalf("free seats = %d after the sweep; the second order is paid", free)
	}
	runIssueJobs(t, t.Context(), o.srv, o.cs)
	lsWantPaid(t, lsRead(t, o.base, o.cs), 2)
	if s := lsRead(t, o.base, first); s.Refunds != 1 || s.Tickets != 0 {
		t.Errorf("first order %+v; want its refund only", s)
	}
}

func TestClickHold_SweepRacesThePaidNotice(t *testing.T) {
	const rounds = 16
	pool := integrationPool(t)
	sweptFirst, redelivered := 0, 0
	for i := range rounds {
		cancelled := i%2 == 1
		o := newClickHoldOrder(t, pool)
		if cancelled {
			o.backToSeats(t)
		}
		o.endHold(t)
		var wg sync.WaitGroup
		begin := make(chan struct{})
		wg.Go(func() {
			<-begin
			redelivered += o.paidNotice(t)
		})
		wg.Go(func() {
			<-begin
			// A growing lead of the notice, so that both sides win some rounds.
			time.Sleep(time.Duration(i/2) * 12 * time.Millisecond)
			for range 4 {
				if err := o.sweep(context.Background()); err != nil {
					t.Errorf("sweep: %v", err)
				}
			}
		})
		close(begin)
		wg.Wait()
		if cancelled {
			if err := o.sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			o.wantSeatsFree(t)
		} else {
			runIssueJobs(t, t.Context(), o.srv, o.cs)
			s := lsRead(t, o.base, o.cs)
			lsWantPaid(t, s, 2)
			if s.PlacesSold != 2 {
				t.Errorf("sold = %d, want 2", s.PlacesSold)
			}
			if s.Outcome == "reacquired" {
				sweptFirst++
			}
		}
		if t.Failed() {
			t.Fatalf("round %d (cancelled %v)", i, cancelled)
		}
	}
	t.Logf("%d paid rounds: the sweep was first in %d; notices delivered again: %d", rounds/2, sweptFirst, redelivered)
}
