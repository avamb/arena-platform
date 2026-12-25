//go:build integration

package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

// placesOf counts a session's held and sold places and fails when the
// inventory ledger says something else.
func placesOf(t *testing.T, ctx context.Context, pool *pgxpool.Pool, session uuid.UUID) (held, sold int) {
	t.Helper()
	var ledgerHeld, ledgerSold int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'held'), count(*) FILTER (WHERE status = 'sold'),
		(SELECT COALESCE(sum(capacity_held), 0) FROM inventory_ledger WHERE session_id = $1),
		(SELECT COALESCE(sum(capacity_sold), 0) FROM inventory_ledger WHERE session_id = $1)
		FROM session_seats WHERE session_id = $1`, session).Scan(&held, &sold, &ledgerHeld, &ledgerSold); err != nil {
		t.Fatalf("places: %v", err)
	}
	if held != ledgerHeld || sold != ledgerSold {
		t.Fatalf("places held %d sold %d, ledger held %d sold %d", held, sold, ledgerHeld, ledgerSold)
	}
	return held, sold
}

func reservationOf(t *testing.T, ctx context.Context, pool *pgxpool.Pool, csID uuid.UUID) (id uuid.UUID, state string) {
	t.Helper()
	if err := pool.QueryRow(ctx, `SELECT r.id, r.state FROM reservations r JOIN checkout_sessions cs ON cs.reservation_id = r.id
		WHERE cs.id = $1`, csID).Scan(&id, &state); err != nil {
		t.Fatalf("reservation: %v", err)
	}
	return id, state
}

func mustExec(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("%.80s: %v", sql, err)
	}
}

func addPlaces(t *testing.T, ctx context.Context, f *hostedOrgFixture, n int32) {
	t.Helper()
	if _, err := gen.New(f.pool).InsertGAUnits(ctx, f.sessionID, "ga|t1", 5, &f.tierID, n); err != nil {
		t.Fatalf("more places: %v", err)
	}
}

// A reservation is given back only when nobody can pay for it any more.
func TestReservationDelete_RefusedWhileAnOrderOrPaymentUsesIt(t *testing.T) {
	stub := newStubStripe(t)
	srv, staff := staffSaleServer(t, stub.baseURL())
	pool, ctx := srv.pgxPool, t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "resdel")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()

	refused := func(what string, id uuid.UUID, wantHeld int) {
		t.Helper()
		code, out := staff(http.MethodDelete, "/v1/reservations/"+id.String(), "")
		if code != http.StatusConflict || prom0113Code(out) != "reservation.payment_in_progress" {
			t.Fatalf("%s: DELETE = %d %v; want 409 reservation.payment_in_progress", what, code, out)
		}
		if held, _ := placesOf(t, ctx, pool, f.sessionID); held != wantHeld {
			t.Fatalf("%s: %d places held; want %d", what, held, wantHeld)
		}
	}

	csID, _, _ := startHostedCheckout(t, ctx, srv, f)
	resID, _ := reservationOf(t, ctx, pool, csID)
	refused("open order", resID, 2)

	mustExec(t, ctx, pool, `UPDATE orders SET status = 'cancelled' WHERE checkout_session_id = $1`, csID)
	refused("open payment page", resID, 2)
	mustExec(t, ctx, pool, `UPDATE payment_intents SET page_expires_at = now() - interval '1 minute', state = 'processing' WHERE checkout_session_id = $1`, csID)
	refused("payment being confirmed", resID, 2)

	// The page is over and the order is closed: the places go back.
	mustExec(t, ctx, pool, `UPDATE payment_intents SET state = 'requires_action' WHERE checkout_session_id = $1`, csID)
	if code, out := staff(http.MethodDelete, "/v1/reservations/"+resID.String(), ""); code != http.StatusOK {
		t.Fatalf("DELETE of an unused hold = %d %v; want 200", code, out)
	}
	if held, sold := placesOf(t, ctx, pool, f.sessionID); held != 0 || sold != 0 {
		t.Fatalf("held %d sold %d after the hold is given back", held, sold)
	}
	if code, _ := staff(http.MethodPatch, "/v1/reservations/"+resID.String()+"/activate", ""); code != http.StatusUnprocessableEntity {
		t.Fatalf("activate of an ended hold = %d; want 422", code)
	}

	// A paid checkout whose hold is not sold yet (the conversion is queued).
	paidCS, total, providerID := startHostedCheckout(t, ctx, srv, f)
	paid := stripeSessionCompletedWithAmount(providerID, "pi_resdel_"+uuid.NewString()[:8], total, "eur")
	if code, body := postSignedWebhookTo(t, srv, f.configWebhookPath(), paid, f.webhookSecret); code != http.StatusOK || !processed(t, body) {
		t.Fatalf("paid event = %d %s", code, body)
	}
	paidRes, _ := reservationOf(t, ctx, pool, paidCS)
	mustExec(t, ctx, pool, `UPDATE reservations SET state = 'active' WHERE id = $1`, paidRes)
	mustExec(t, ctx, pool, `UPDATE orders SET status = 'cancelled' WHERE checkout_session_id = $1`, paidCS)
	code, out := staff(http.MethodDelete, "/v1/reservations/"+paidRes.String(), "")
	if code != http.StatusConflict || prom0113Code(out) != "reservation.payment_in_progress" {
		t.Fatalf("DELETE under a completed checkout = %d %v", code, out)
	}

	// Places of a completed checkout that were lost anyway are an error of the
	// conversion job, not a quiet success.
	convert := func(id uuid.UUID) error {
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		return hcheckout.ConvertReservationInTx(ctx, gen.New(tx), id)
	}
	for _, state := range []string{"expired", "cancelled"} {
		mustExec(t, ctx, pool, `UPDATE reservations SET state = $2 WHERE id = $1`, paidRes, state)
		if err := convert(paidRes); !errors.Is(err, hcheckout.ErrReservationEnded) {
			t.Fatalf("conversion of a paid %s hold: %v; want ErrReservationEnded", state, err)
		}
	}
	if err := convert(resID); err != nil {
		t.Fatalf("conversion of an ended hold nobody paid for: %v", err)
	}
}

// The payment notice and DELETE arrive together, many times: the buyer who
// paid always keeps the places.
func TestReservationDelete_RaceWithPaymentWebhook(t *testing.T) {
	srv, staff := staffSaleServer(t, newStubStripe(t).baseURL())
	pool, ctx := srv.pgxPool, t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "resrace")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()
	const rounds = 30
	addPlaces(t, ctx, f, 2*rounds)

	for i := range rounds {
		csID, total, providerID := startHostedCheckout(t, ctx, srv, f)
		resID, _ := reservationOf(t, ctx, pool, csID)
		event := stripeSessionCompletedWithAmount(providerID, "pi_resrace_"+uuid.NewString()[:8], total, "eur")
		var wg sync.WaitGroup
		var hookCode, delCode int
		wg.Add(2)
		go func() {
			defer wg.Done()
			hookCode, _ = postSignedWebhookTo(t, srv, f.configWebhookPath(), event, f.webhookSecret)
		}()
		go func() {
			defer wg.Done()
			delCode, _ = staff(http.MethodDelete, "/v1/reservations/"+resID.String(), "")
		}()
		wg.Wait()
		if hookCode != http.StatusOK {
			// The hold was busy: the provider sends the notice again.
			hookCode, _ = postSignedWebhookTo(t, srv, f.configWebhookPath(), event, f.webhookSecret)
		}
		if delCode == http.StatusOK || hookCode != http.StatusOK {
			t.Fatalf("round %d: webhook %d, DELETE %d", i, hookCode, delCode)
		}
		if m := moneyFootprintOf(t, ctx, pool, csID, providerID); m.Checkout != "completed" || m.Order != "paid" || m.IssueJobs != 1 || m.LatePayments != 0 {
			t.Fatalf("round %d: %+v", i, m)
		}
		if held, sold := placesOf(t, ctx, pool, f.sessionID); held != 0 || sold != 2*(i+1) {
			t.Fatalf("round %d: held %d sold %d; want 0 and %d", i, held, sold, 2*(i+1))
		}
	}
}

// Activating a hold while it is being given back never revives it.
func TestReservationActivate_RaceWithDelete(t *testing.T) {
	srv, staff := staffSaleServer(t, newStubStripe(t).baseURL())
	pool, ctx := srv.pgxPool, t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "resact")
	defer f.cleanup()
	body, _ := json.Marshal(map[string]any{"session_id": f.sessionID, "channel_id": f.channelID, "org_id": f.orgID, "tier_id": f.tierID, "quantity": 1})
	for i := range 40 {
		code, out := staff(http.MethodPost, "/v1/reservations", string(body))
		if code != http.StatusCreated {
			t.Fatalf("round %d: reserve = %d %v", i, code, out)
		}
		id := out["reservation"].(map[string]any)["id"].(string)
		var wg sync.WaitGroup
		var actCode, delCode int
		wg.Add(2)
		go func() { defer wg.Done(); actCode, _ = staff(http.MethodPatch, "/v1/reservations/"+id+"/activate", "") }()
		go func() { defer wg.Done(); delCode, _ = staff(http.MethodDelete, "/v1/reservations/"+id, "") }()
		wg.Wait()
		var state string
		_ = pool.QueryRow(ctx, `SELECT state FROM reservations WHERE id = $1`, id).Scan(&state)
		held, _ := placesOf(t, ctx, pool, f.sessionID)
		switch {
		case delCode == http.StatusOK && state == "cancelled" && held == 0:
		case delCode == http.StatusConflict && actCode == http.StatusOK && state == "active" && held == 1:
			// The activation came first and DELETE said so; a second one works.
			if delCode, _ = staff(http.MethodDelete, "/v1/reservations/"+id, ""); delCode != http.StatusOK {
				t.Fatalf("round %d: second DELETE = %d", i, delCode)
			}
		default:
			t.Fatalf("round %d: activate %d, DELETE %d, state %s, held %d", i, actCode, delCode, state, held)
		}
	}
}
