//go:build integration

// reservation_expiry_checkout_atomic_integration_test.go — the reservation TTL
// sweep expires the hold's checkout in the SAME transaction as the hold and
// its places (task 20, review r2-01a21).
//
// Before the fix the sweep committed the expired reservation and the freed
// places first and expired the checkout afterwards through a pool-bound call
// whose error was only logged. A failure between the two left the checkout
// pricing_confirmed on freed places, and the next pass skipped the already
// expired reservation, so a later payment could complete that checkout.
//
// Run with:
//
//	go test -tags integration ./apps/backend/internal/platform/httpserver/ \
//	    -run TestReservationExpiry_CheckoutExpiresAtomically
package httpserver

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
)

var errInjectedCheckoutExpiry = errors.New("injected: ExpireCheckoutSession failed")

func isExpireCheckoutSQL(sql string) bool {
	return strings.Contains(sql, "name: ExpireCheckoutSession ")
}

type injectedErrRow struct{ err error }

func (r injectedErrRow) Scan(...any) error { return r.err }

// failingExpireDB fails ExpireCheckoutSession and passes every other
// statement to the wrapped DBTX.
type failingExpireDB struct{ gen.DBTX }

func (d failingExpireDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if isExpireCheckoutSQL(sql) {
		return pgconn.CommandTag{}, errInjectedCheckoutExpiry
	}
	return d.DBTX.Exec(ctx, sql, args...)
}

func (d failingExpireDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if isExpireCheckoutSQL(sql) {
		return nil, errInjectedCheckoutExpiry
	}
	return d.DBTX.Query(ctx, sql, args...)
}

func (d failingExpireDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if isExpireCheckoutSQL(sql) {
		return injectedErrRow{err: errInjectedCheckoutExpiry}
	}
	return d.DBTX.QueryRow(ctx, sql, args...)
}

// failingExpireTx is a pgx.Tx whose ExpireCheckoutSession fails.
type failingExpireTx struct {
	pgx.Tx
}

func (t failingExpireTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return failingExpireDB{t.Tx}.Exec(ctx, sql, args...)
}

func (t failingExpireTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return failingExpireDB{t.Tx}.Query(ctx, sql, args...)
}

func (t failingExpireTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return failingExpireDB{t.Tx}.QueryRow(ctx, sql, args...)
}

// failingExpireStarter hands out transactions whose ExpireCheckoutSession fails.
type failingExpireStarter struct{ pool *pgxpool.Pool }

func (s failingExpireStarter) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := s.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return failingExpireTx{Tx: tx}, nil
}

func TestReservationExpiry_CheckoutExpiresAtomically(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f, done := lateFixture(t, ctx, pool, "t20a")
	defer done()
	stub := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, stub)
	q := gen.New(pool)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	st := lateStartCheckout(t, srv, f, nil)
	csID := uuid.MustParse(st.CheckoutSession.ID)
	if held := heldOf(t, ctx, pool, f.sessionID); held != 2 {
		t.Fatalf("held before expiry = %d; want 2", held)
	}
	if _, err := pool.Exec(ctx, `UPDATE reservations SET expires_at = now() - interval '1 minute'
		WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, csID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE orders SET expires_at = now() - interval '1 minute' WHERE checkout_session_id = $1`, csID); err != nil {
		t.Fatal(err)
	}

	states := func() (cs, res string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT cs.state, r.state FROM checkout_sessions cs
			JOIN reservations r ON r.id = cs.reservation_id WHERE cs.id = $1`, csID).Scan(&cs, &res); err != nil {
			t.Fatalf("states: %v", err)
		}
		return cs, res
	}

	// Pass 1: expiring the checkout fails. Nothing may be released.
	failing := hcheckout.NewReservationProcessor(failingExpireStarter{pool: pool}, q, logger).
		WithCheckoutQueries(gen.New(failingExpireDB{pool}))
	if _, err := failing.ProcessExpiredReservations(ctx, 100); err != nil {
		t.Fatalf("pass 1 poll: %v", err)
	}
	cs, res := states()
	held := heldOf(t, ctx, pool, f.sessionID)
	t.Logf("after the failing pass: checkout=%s reservation=%s held=%d", cs, res, held)
	if cs != "pricing_confirmed" || res == "expired" || held != 2 {
		t.Errorf("after the failing pass checkout=%s reservation=%s held=%d; want pricing_confirmed, not expired, 2 held", cs, res, held)
	}

	// Pass 2: the same sweep without the failure expires both.
	if _, err := hcheckout.NewReservationProcessor(pool, q, logger).WithCheckoutQueries(q).ProcessExpiredReservations(ctx, 100); err != nil {
		t.Fatalf("pass 2 poll: %v", err)
	}
	if _, err := ordering.RunExpireSweep(ctx, q, time.Now().UTC(), 100, logger); err != nil {
		t.Fatalf("order sweep: %v", err)
	}
	cs, res = states()
	held = heldOf(t, ctx, pool, f.sessionID)
	t.Logf("after the retry pass: checkout=%s reservation=%s held=%d", cs, res, held)
	if cs != "expired" || res != "expired" || held != 0 {
		t.Errorf("after the retry pass checkout=%s reservation=%s held=%d; want expired/expired/0", cs, res, held)
	}

	// Somebody else bought the freed places.
	if _, err := pool.Exec(ctx, `UPDATE session_seats SET status = 'sold' WHERE session_id = $1 AND kind = 'ga_unit'`, f.sessionID); err != nil {
		t.Fatal(err)
	}

	pi, err := q.GetPaymentIntentByProviderID(ctx, csID.String())
	if err != nil {
		t.Fatalf("payment intent: %v", err)
	}
	stub.markPaid(t, csID.String())
	code, body := postAllPayWebhook(t, srv, f.configWebhookPath(), f.webhook(t, csID.String(), 1, pi.Amount, f.apiKey))
	t.Logf("late webhook = %d: %s", code, body)
	if code != http.StatusOK {
		t.Errorf("late webhook = %d: %s; want 200", code, body)
	}

	var issue int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = 'checkout.issue_tickets' AND payload->>'checkout_session_id' = $1`, csID.String()).Scan(&issue)
	csRow, _ := q.GetCheckoutSessionByID(ctx, csID)
	var lateCase, outcome string
	_ = pool.QueryRow(ctx, `SELECT late_case, outcome FROM late_payments WHERE payment_intent_id = $1`, pi.ID).Scan(&lateCase, &outcome)
	t.Logf("after the webhook: checkout=%s issue_jobs=%d late_payment=%q/%q", csRow.State, issue, lateCase, outcome)
	if issue != 0 {
		t.Errorf("issue_tickets jobs = %d; a ticket must not be issued on places sold to another buyer", issue)
	}
	if csRow.State == "completed" {
		t.Errorf("checkout completed on freed places")
	}
	if lateCase != latepayment.CaseDelayedNotice || outcome != latepayment.OutcomeRefundRequested {
		t.Errorf("late payment = %q/%q; want %s/%s", lateCase, outcome, latepayment.CaseDelayedNotice, latepayment.OutcomeRefundRequested)
	}
}

// A checkout that owns the hold (completed, or manual_review with a payment
// in flight) keeps the reservation and its places away from the TTL sweep:
// they are left to the conversion. A manual_review checkout whose payment
// failed is expired as before.
func TestReservationExpiry_CheckoutOwnsTheHold(t *testing.T) {
	cases := []struct {
		name, label, checkout, intent string
		untouched                     bool
	}{
		{"completed", "t20c", "completed", "", true},
		{"manual_review with a payment in flight", "t20m", "manual_review", "created", true},
		{"manual_review with a failed payment", "t20f", "manual_review", "failed", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := integrationPool(t)
			ctx := t.Context()
			f, done := lateFixture(t, ctx, pool, tc.label)
			defer done()
			stub := newStubAllPayServer(t, f)
			srv := allpayServer(t, pool, stub)
			q := gen.New(pool)
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))

			st := lateStartCheckout(t, srv, f, nil)
			csID := uuid.MustParse(st.CheckoutSession.ID)
			if _, err := pool.Exec(ctx, `UPDATE checkout_sessions SET state = $2 WHERE id = $1`, csID, tc.checkout); err != nil {
				t.Fatal(err)
			}
			if tc.intent != "" {
				if _, err := pool.Exec(ctx, `UPDATE payment_intents SET state = $2 WHERE checkout_session_id = $1`, csID, tc.intent); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := pool.Exec(ctx, `UPDATE reservations SET expires_at = now() - interval '1 minute'
				WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, csID); err != nil {
				t.Fatal(err)
			}
			if _, err := hcheckout.NewReservationProcessor(pool, q, logger).WithCheckoutQueries(q).ProcessExpiredReservations(ctx, 100); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			var cs, res string
			var seatsHeld int
			if err := pool.QueryRow(ctx, `SELECT cs.state, r.state,
				(SELECT count(*) FROM session_seats ss WHERE ss.reservation_id = r.id AND ss.status = 'held')
				FROM checkout_sessions cs JOIN reservations r ON r.id = cs.reservation_id WHERE cs.id = $1`, csID).
				Scan(&cs, &res, &seatsHeld); err != nil {
				t.Fatalf("states: %v", err)
			}
			held := heldOf(t, ctx, pool, f.sessionID)
			t.Logf("after the sweep: checkout=%s reservation=%s held=%d seats held=%d", cs, res, held, seatsHeld)
			if tc.untouched {
				if cs != tc.checkout || res == "expired" || held != 2 || seatsHeld != 2 {
					t.Errorf("checkout=%s reservation=%s held=%d seats=%d; want %s, not expired, 2 held, 2 seats",
						cs, res, held, seatsHeld, tc.checkout)
				}
				return
			}
			if cs != "expired" || res != "expired" || held != 0 {
				t.Errorf("checkout=%s reservation=%s held=%d; want expired/expired/0", cs, res, held)
			}
		})
	}
}

// A reservation whose checkout owns the hold is filtered out of the sweep's
// poll before its LIMIT: with a batch of one, a protected row that is the
// oldest expired one must not be picked again and again while a later
// expired hold waits behind it.
func TestReservationExpiry_ProtectedRowsDoNotFillTheBatch(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	q := gen.New(pool)

	fp, doneP := lateFixture(t, ctx, pool, "t20p")
	defer doneP()
	srvP := allpayServer(t, pool, newStubAllPayServer(t, fp))
	protected := uuid.MustParse(lateStartCheckout(t, srvP, fp, nil).CheckoutSession.ID)

	fo, doneO := lateFixture(t, ctx, pool, "t20o")
	defer doneO()
	srvO := allpayServer(t, pool, newStubAllPayServer(t, fo))
	open := uuid.MustParse(lateStartCheckout(t, srvO, fo, nil).CheckoutSession.ID)

	// The protected hold: manual_review with a payment in flight, expired
	// long before anything else in the database.
	if _, err := pool.Exec(ctx, `UPDATE checkout_sessions SET state = 'manual_review' WHERE id = $1`, protected); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE payment_intents SET state = 'created' WHERE checkout_session_id = $1`, protected); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE reservations SET expires_at = now() - interval '20 years'
		WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, protected); err != nil {
		t.Fatal(err)
	}
	// The ordinary hold, expired a minute ago.
	if _, err := pool.Exec(ctx, `UPDATE reservations SET expires_at = now() - interval '1 minute'
		WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, open); err != nil {
		t.Fatal(err)
	}

	stateOf := func(csID uuid.UUID) (cs, res string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT cs.state, r.state FROM checkout_sessions cs
			JOIN reservations r ON r.id = cs.reservation_id WHERE cs.id = $1`, csID).Scan(&cs, &res); err != nil {
			t.Fatalf("states: %v", err)
		}
		return cs, res
	}

	proc := hcheckout.NewReservationProcessor(pool, q, logger).WithCheckoutQueries(q)
	// Batches of one. Other expired rows left in a shared database are
	// worked off one per pass; the protected row must never take the slot.
	passes := 0
	for ; passes < 500; passes++ {
		if _, res := stateOf(open); res == "expired" {
			break
		}
		n, err := proc.ProcessExpiredReservations(ctx, 1)
		if err != nil {
			t.Fatalf("sweep: %v", err)
		}
		if n == 0 {
			break
		}
	}
	cs, res := stateOf(open)
	t.Logf("after %d passes: open checkout=%s reservation=%s", passes, cs, res)
	if cs != "expired" || res != "expired" {
		t.Errorf("open hold checkout=%s reservation=%s; want expired/expired (a protected row starved the batch)", cs, res)
	}
	if held := heldOf(t, ctx, pool, fo.sessionID); held != 0 {
		t.Errorf("open hold still holds %d places; want 0", held)
	}

	cs, res = stateOf(protected)
	if cs != "manual_review" || res == "expired" {
		t.Errorf("protected hold checkout=%s reservation=%s; want manual_review, not expired", cs, res)
	}
	if held := heldOf(t, ctx, pool, fp.sessionID); held != 2 {
		t.Errorf("protected hold holds %d places; want 2", held)
	}
}
