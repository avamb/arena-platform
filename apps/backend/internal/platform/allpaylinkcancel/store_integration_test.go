//go:build integration

package allpaylinkcancel_test

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpaylinkcancel"
)

type fixture struct {
	t                                   *testing.T
	pool                                *pgxpool.Pool
	store                               *allpaylinkcancel.PGStore
	org, venue, event, session, channel uuid.UUID
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set — skipping live DB integration test")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f := &fixture{t: t, pool: pool, store: allpaylinkcancel.NewPGStore(pool), org: uuid.New(), venue: uuid.New(),
		event: uuid.New(), session: uuid.New(), channel: uuid.New()}
	t.Cleanup(f.cleanup)
	f.exec(`INSERT INTO organizations (id, name, slug) VALUES ($1::uuid, 'Link cancel ' || $1::text, 'link-cancel-' || $1::text)`, f.org)
	f.exec(`INSERT INTO venues (id, org_id, name, timezone) VALUES ($1, $2, 'Link cancel venue', 'Asia/Jerusalem')`, f.venue, f.org)
	f.exec(`INSERT INTO events (id, org_id, name, status, visibility) VALUES ($1, $2, 'Link cancel event', 'draft', 'private')`, f.event, f.org)
	f.exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, admission_mode, currency, currency_source)
		VALUES ($1, $2, $3, now() + interval '20 days', now() + interval '20 days 2 hours', 100, 'scheduled', 'general_admission', 'ILS', 'override')`,
		f.session, f.event, f.venue)
	f.exec(`INSERT INTO sales_channels (id, org_id, name, provider, payment_mode) VALUES ($1, $2, 'Link cancel channel', 'allpay', 'direct_merchant')`,
		f.channel, f.org)
	return f
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%v\n%s", err, sql)
	}
}

func (f *fixture) cleanup() {
	for _, sql := range []string{
		`DELETE FROM payment_intents WHERE org_id = $1`,
		`DELETE FROM orders WHERE org_id = $1`,
		`DELETE FROM checkout_sessions WHERE org_id = $1`,
		`DELETE FROM reservations WHERE org_id = $1`,
		`DELETE FROM sales_channels WHERE org_id = $1`,
		`DELETE FROM sessions WHERE event_id IN (SELECT id FROM events WHERE org_id = $1)`,
		`DELETE FROM events WHERE org_id = $1`,
		`DELETE FROM venues WHERE org_id = $1`,
		`DELETE FROM organizations WHERE id = $1`,
	} {
		if _, err := f.pool.Exec(context.Background(), sql, f.org); err != nil {
			f.t.Logf("cleanup: %v (%s)", err, sql)
		}
	}
}

// payment is one checkout with its hold, order and payment intent. Empty
// fields take the values of an unpaid AllPay order the buyer cancelled.
type payment struct {
	checkout, hold, order, state, provider string
	age                                    time.Duration
	noPage, noOrder                        bool
}

func (f *fixture) add(p payment) uuid.UUID {
	f.t.Helper()
	set := func(s *string, def string) {
		if *s == "" {
			*s = def
		}
	}
	set(&p.checkout, "abandoned")
	set(&p.hold, "cancelled")
	set(&p.order, "cancelled")
	set(&p.state, "created")
	set(&p.provider, "allpay")
	res, err := gen.New(f.pool).InsertReservation(f.t.Context(), f.org, f.channel, f.session, nil, nil, 1, time.Now().UTC().Add(time.Hour))
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE reservations SET state = $2 WHERE id = $1`, res.ID, p.hold)
	cs, pay := uuid.New(), uuid.New()
	f.exec(`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state) VALUES ($1, $2, $3, $4, $5)`,
		cs, f.org, f.channel, res.ID, p.checkout)
	if !p.noOrder {
		f.exec(`INSERT INTO orders (id, org_id, channel_id, event_id, session_id, checkout_session_id, reservation_id, source, status,
				currency, subtotal, discount, charge, total)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'public_feed', $8, 'ILS', 10000, 0, 0, 10000)`,
			uuid.New(), f.org, f.channel, f.event, f.session, cs, res.ID, p.order)
	}
	var page any = "https://allpay.test/pay"
	if p.noPage {
		page = nil
	}
	f.exec(`INSERT INTO payment_intents (id, checkout_session_id, org_id, provider, provider_payment_id, amount, currency, state,
			hosted_checkout_url, created_at)
		VALUES ($1, $2, $3, $4, $5, 10000, 'ILS', $6, $7, now() - make_interval(secs => $8))`,
		pay, cs, f.org, p.provider, cs.String(), p.state, page, p.age.Seconds())
	return pay
}

// due lists this fixture's links as a pass would see them.
func (f *fixture) due() map[uuid.UUID]int {
	f.t.Helper()
	links, err := f.store.Due(f.t.Context(), 100000, 100000)
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[uuid.UUID]int{}
	for _, l := range links {
		if l.OrgID == f.org {
			out[l.PaymentID] = l.Attempts
		}
	}
	return out
}

func TestStore_WhichLinksAreOver(t *testing.T) {
	f := newFixture(t)
	const day = 24 * time.Hour
	cases := []struct {
		name string
		p    payment
		over bool
	}{
		{"buyer cancelled", payment{}, true},
		{"buyer cancelled, seats kept in the hold", payment{hold: "draft"}, true},
		{"abandoned before an order existed", payment{noOrder: true}, true},
		{"expired", payment{checkout: "expired", hold: "expired", order: "expired"}, true},
		{"order and hold ended, checkout still open", payment{checkout: "pricing_confirmed", hold: "expired", order: "expired"}, true},
		{"page address unknown, old enough", payment{noPage: true, age: 5 * time.Minute}, true},
		{"six days old", payment{age: 6 * day}, true},

		{"waiting for payment", payment{checkout: "pricing_confirmed", hold: "active", order: "pending_payment"}, false},
		{"order cancelled, hold still live", payment{checkout: "pricing_confirmed", hold: "draft"}, false},
		{"hold ended, order still open", payment{checkout: "pricing_confirmed", hold: "expired", order: "pending_payment"}, false},
		{"revived by recover", payment{checkout: "pricing_confirmed", hold: "draft", order: "expired"}, false},
		{"paid", payment{checkout: "completed", hold: "converted", order: "paid", state: "succeeded"}, false},
		{"order paid, intent behind", payment{order: "paid"}, false},
		{"held for an operator", payment{checkout: "manual_review", order: "manual_review", state: "manual_review"}, false},
		{"order held for an operator", payment{checkout: "expired", order: "manual_review"}, false},
		{"payment already failed", payment{state: "failed"}, false},
		{"another provider", payment{provider: "stripe"}, false},
		{"page may still be being created", payment{noPage: true}, false},
		{"older than a week", payment{age: 7*day + time.Hour}, false},
	}
	ids := make([]uuid.UUID, len(cases))
	for i, c := range cases {
		ids[i] = f.add(c.p)
	}
	due := f.due()
	for i, c := range cases {
		if _, got := due[ids[i]]; got != c.over {
			t.Errorf("%s: listed = %v; want %v", c.name, got, c.over)
		}
		still, err := f.store.StillOver(t.Context(), ids[i])
		// The age only bounds what is listed first, not a link being closed.
		if want := c.over || c.p.age > 7*day; err != nil || still != want {
			t.Errorf("%s: still over = %v, %v; want %v", c.name, still, err, want)
		}
	}
}

func TestStore_RecordAndTurns(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	id := f.add(payment{age: 8 * 24 * time.Hour}) // only its pending row keeps it listed
	record := func(r allpaylinkcancel.Result) {
		t.Helper()
		if err := f.store.Record(ctx, id, r); err != nil {
			t.Fatal(err)
		}
	}
	record(allpaylinkcancel.Result{Outcome: allpaylinkcancel.OutcomePending, NextAt: time.Now().Add(time.Hour), LastError: "x"})
	if len(f.due()) != 0 {
		t.Error("a link was listed before its next attempt")
	}
	f.exec(`UPDATE payment_link_cancellations SET next_attempt_at = now() - interval '1 second' WHERE payment_intent_id = $1`, id)
	if got := f.due(); len(got) != 1 || got[id] != 1 {
		t.Errorf("due = %v; want the pending link with one attempt", got)
	}
	record(allpaylinkcancel.Result{Outcome: allpaylinkcancel.OutcomeCancelled})
	record(allpaylinkcancel.Result{Outcome: allpaylinkcancel.OutcomeNotFound}) // a final outcome stays
	var outcome string
	var attempts int
	var open bool
	if err := f.pool.QueryRow(ctx, `SELECT outcome, attempts, next_attempt_at IS NOT NULL OR last_error IS NOT NULL
		FROM payment_link_cancellations WHERE payment_intent_id = $1`, id).Scan(&outcome, &attempts, &open); err != nil {
		t.Fatal(err)
	}
	if outcome != allpaylinkcancel.OutcomeCancelled || attempts != 2 || open || len(f.due()) != 0 {
		t.Errorf("row = %s, %d attempts, open %v; due %v", outcome, attempts, open, f.due())
	}

	// A second organization with one link is served before the rest of a
	// queue, whatever its age.
	other := newFixture(t)
	for range 3 {
		f.add(payment{age: time.Hour})
	}
	last := other.add(payment{})
	links, err := f.store.Due(ctx, 100000, 2)
	if err != nil {
		t.Fatal(err)
	}
	var orgs []uuid.UUID
	for _, l := range links {
		if l.OrgID == f.org || l.PaymentID == last {
			orgs = append(orgs, l.OrgID)
		}
	}
	if !slices.Equal(orgs, []uuid.UUID{f.org, other.org, f.org}) {
		t.Errorf("order of organizations = %v; want %s, %s, %s", orgs, f.org, other.org, f.org)
	}
}

// Rows an earlier version left as final although the payment is still open are
// asked about again; a closed link never is.
func TestStore_OpenPaymentBehindAFinalRow(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		outcome  string
		attempts int
		p        payment
		due      bool
	}{
		{allpaylinkcancel.OutcomeAlreadyPaid, 1, payment{}, true},
		{allpaylinkcancel.OutcomeGaveUp, 12, payment{}, true},
		{allpaylinkcancel.OutcomeNotFound, 1, payment{}, true},
		{allpaylinkcancel.OutcomeAlreadyPaid, 1, payment{state: "succeeded"}, false},
		{allpaylinkcancel.OutcomeGaveUp, allpaylinkcancel.MaxAttempts, payment{}, false},
		{allpaylinkcancel.OutcomeNotFound, 1, payment{noPage: true, age: time.Hour}, false},
		{allpaylinkcancel.OutcomeCancelled, 1, payment{}, false},
		{allpaylinkcancel.OutcomeAlreadyCancelled, 1, payment{}, false},
		{allpaylinkcancel.OutcomeAlreadyPaid, 1, payment{age: 8 * 24 * time.Hour}, false},
	} {
		id := f.add(c.p)
		f.exec(`INSERT INTO payment_link_cancellations (payment_intent_id, outcome, attempts) VALUES ($1, $2, $3)`, id, c.outcome, c.attempts)
		if _, got := f.due()[id]; got != c.due {
			t.Errorf("%s after %d attempts, %+v: due = %v; want %v", c.outcome, c.attempts, c.p, got, c.due)
		}
	}
}

func TestScheduler_KeepsOneChain(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	clean := func() { f.exec(`DELETE FROM worker_jobs WHERE job_type = $1`, allpaylinkcancel.JobType) }
	clean()
	t.Cleanup(clean)
	s := allpaylinkcancel.NewPGScheduler(f.pool)
	for range 2 {
		if err := allpaylinkcancel.ScheduleInitialJob(ctx, f.pool); err != nil {
			t.Fatal(err)
		}
		if err := s.ScheduleNext(ctx, time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1`, allpaylinkcancel.JobType).Scan(&n); err != nil || n != 1 {
		t.Errorf("jobs = %d, %v; want 1", n, err)
	}
}
