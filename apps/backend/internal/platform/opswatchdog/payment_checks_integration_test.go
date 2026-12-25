//go:build integration

package opswatchdog_test

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentunconfirmed"
)

func pcExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// pcPayment inserts a payment created half an hour ago.
func (f *wdFixture) pcPayment(t *testing.T, provider, state string, age time.Duration) uuid.UUID {
	t.Helper()
	id := uuid.New()
	pcExec(t, f.pool, `INSERT INTO payment_intents (id, org_id, provider, provider_payment_id, amount, currency, state, created_at)
		VALUES ($1, $2, $3, $4, 14000, 'ILS', $5, now() - $6::interval)`,
		id, f.orgID, provider, "cs_pc_"+id.String(), state, age)
	return id
}

func pcRun(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	n := &recordingNotifier{}
	if err := opswatchdog.NewHandler(opswatchdog.Options{Pool: pool, Notifier: n, Logger: quietTestLogger()})(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	return strings.Join(n.messages(), "\n---\n")
}

func pcOpen(t *testing.T, pool *pgxpool.Pool, fingerprint string) bool {
	t.Helper()
	row, err := opswatchdog.NewPGAlertStore(pool).Get(context.Background(), fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	return row != nil && row.ResolvedAt == nil
}

func TestPaymentUnconfirmed_LiveDB_ShopPaymentAndResolve(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	f := newWDFixture(t, ctx, pool)
	defer f.cleanup()
	defer cleanupOpsAlerts(t, ctx, pool, "payment_unconfirmed:%")
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM shop_orders WHERE org_id = $1`, f.orgID) }()

	store := paymentunconfirmed.NewPGStore(pool)
	paidAt := func(id uuid.UUID, ago time.Duration) {
		t.Helper()
		if err := store.Save(ctx, id, paymentunconfirmed.Result{Outcome: "paid", At: time.Now().Add(-ago)}); err != nil {
			t.Fatal(err)
		}
	}
	shop := f.pcPayment(t, "stripe", "failed", time.Hour)
	orderID := uuid.New()
	var number int64
	if err := pool.QueryRow(ctx, `INSERT INTO shop_orders (id, org_id, order_token, status, currency, subtotal, total, payment_intent_id, buyer_email)
		VALUES ($1, $2, $3, 'expired', 'ILS', 14000, 14000, $4, 'shop-buyer@example.com') RETURNING number`,
		orderID, f.orgID, hex.EncodeToString(append(orderID[:], shop[:]...)), shop).Scan(&number); err != nil {
		t.Fatal(err)
	}
	fresh := f.pcPayment(t, "stripe", "created", time.Hour)
	paidAt(shop, 3*time.Minute)
	paidAt(fresh, time.Minute)
	// The notification arrived; an operator refunded the money and closed the
	// payment as failed.
	closed := f.pcPayment(t, "stripe", "failed", time.Hour)
	pcExec(t, pool, `INSERT INTO payment_intent_events (payment_intent_id, provider_payment_id, event_type, resulting_state)
		VALUES ($1, $2, 'checkout.session.completed', 'manual_review')`, closed, "cs_pc_"+closed.String())
	paidAt(closed, time.Hour)

	fp := func(id uuid.UUID) string { return "payment_unconfirmed:" + id.String() }
	out := pcRun(t, pool)
	if !pcOpen(t, pool, fp(shop)) || !strings.Contains(out, fmt.Sprintf("shop_order: %d", number)) {
		t.Fatalf("no alert for the shop payment:\n%s", out)
	}
	if strings.Contains(out, "shop-buyer@example.com") {
		t.Fatalf("the alert names the buyer:\n%s", out)
	}
	if pcOpen(t, pool, fp(fresh)) || pcOpen(t, pool, fp(closed)) {
		t.Fatal("alerted a payment seen paid a minute ago, or one an operator closed")
	}
	// Parked for review is known to arena: that alert takes over.
	pcExec(t, pool, `UPDATE payment_intents SET state = 'manual_review' WHERE id = $1`, shop)
	pcRun(t, pool)
	if pcOpen(t, pool, fp(shop)) {
		t.Fatal("the alert outlived the settlement")
	}
}

func TestPaymentUnconfirmed_LiveDB_UnreadableOnePerOrgAndProvider(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	f := newWDFixture(t, ctx, pool)
	defer f.cleanup()
	defer cleanupOpsAlerts(t, ctx, pool, "payment_unconfirmed:%")

	store := paymentunconfirmed.NewPGStore(pool)
	save := func(id uuid.UUID, outcome string, ago time.Duration) {
		t.Helper()
		if err := store.Save(ctx, id, paymentunconfirmed.Result{Outcome: outcome, Error: "keys refused", At: time.Now().Add(-ago)}); err != nil {
			t.Fatal(err)
		}
	}
	a, b := f.pcPayment(t, "stripe", "created", 2*time.Hour), f.pcPayment(t, "stripe", "created", 2*time.Hour)
	save(a, "error", 20*time.Minute)
	fp := "payment_unconfirmed:unreadable:" + f.orgID.String() + ":stripe"
	pcRun(t, pool)
	if pcOpen(t, pool, fp) {
		t.Fatal("alerted after twenty minutes")
	}
	save(b, "error", 40*time.Minute)
	pcExec(t, pool, `UPDATE payment_provider_checks SET unreadable_since = unreadable_since - interval '20 minutes' WHERE payment_intent_id = $1`, a)
	save(a, "error", 0) // a later failure keeps the start of the run
	out := pcRun(t, pool)
	if !pcOpen(t, pool, fp) || strings.Count(out, "payments cannot be read at the provider") != 1 || !strings.Contains(out, "payments: 2") {
		t.Fatalf("want one WARN for both payments:\n%s", out)
	}
	save(a, "open", 0)
	save(b, "closed_unpaid", 0)
	pcRun(t, pool)
	if pcOpen(t, pool, fp) {
		t.Fatal("the alert stayed after both payments were read")
	}
}

func TestPaymentUnconfirmed_LiveDB_WhichPaymentsAreDue(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	f := newWDFixture(t, ctx, pool)
	defer f.cleanup()
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM payment_provider_configs WHERE org_id = $1`, f.orgID)
	}()
	store := paymentunconfirmed.NewPGStore(pool)

	const old = 20 * time.Minute
	due := map[string]uuid.UUID{
		"created":         f.pcPayment(t, "stripe", "created", old),
		"requires_action": f.pcPayment(t, "flitt", "requires_action", old),
		"processing":      f.pcPayment(t, "payplus", "processing", old),
		"failed":          f.pcPayment(t, "stripe", "failed", old),
		"asked before":    f.pcPayment(t, "stripe", "created", old),
	}
	notDue := map[string]uuid.UUID{
		"succeeded":    f.pcPayment(t, "stripe", "succeeded", old),
		"parked":       f.pcPayment(t, "stripe", "manual_review", old),
		"fresh":        f.pcPayment(t, "stripe", "created", 2*time.Minute),
		"too old":      f.pcPayment(t, "stripe", "created", 8*24*time.Hour),
		"allpay":       f.pcPayment(t, "allpay", "created", old),
		"asked lately": f.pcPayment(t, "stripe", "created", old),
		"closed":       f.pcPayment(t, "stripe", "created", old),
	}
	past, future := time.Now().Add(-time.Second), time.Now().Add(time.Minute)
	for id, r := range map[uuid.UUID]paymentunconfirmed.Result{
		due["asked before"]:    {Outcome: "open", At: past, Next: &past},
		notDue["asked lately"]: {Outcome: "open", At: past, Next: &future},
		notDue["closed"]:       {Outcome: "closed_unpaid", At: past},
	} {
		if err := store.Save(ctx, id, r); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := store.Due(ctx, paymentunconfirmed.Providers(), time.Now(), 200)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[uuid.UUID]bool{}
	for _, r := range rows {
		listed[r.PaymentIntentID] = true
	}
	for name, id := range due {
		if !listed[id] {
			t.Errorf("%s is not asked about", name)
		}
	}
	for name, id := range notDue {
		if listed[id] {
			t.Errorf("%s is asked about", name)
		}
	}

	// Live first, then the ones in use, retired ones last; none is left out.
	var want []uuid.UUID
	for _, c := range []struct {
		mode            string
		active, deleted bool
	}{{"live", false, false}, {"live", true, true}, {"test", true, false}} {
		id := uuid.New()
		want = append(want, id)
		pcExec(t, pool, `INSERT INTO payment_provider_configs (id, org_id, provider, mode, secrets, status, is_active, deleted_at)
			VALUES ($1, $2, 'stripe', $3, '{"api_key":"k"}', 'configured', $4, CASE WHEN $5 THEN now() END)`, id, f.orgID, c.mode, c.active, c.deleted)
	}
	configs, err := store.Configs(ctx, f.orgID, "stripe")
	if err != nil {
		t.Fatal(err)
	}
	var got []uuid.UUID
	for _, c := range configs {
		got = append(got, c.ID)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("configurations in the order %v, want %v", got, want)
	}
}

// TestManualReview_LiveDB_NewRowIsNotCrowdedOut: more parked rows of another
// kind than the row limit must not hide a new one.
func TestManualReview_LiveDB_NewRowIsNotCrowdedOut(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	f := newWDFixture(t, ctx, pool)
	defer f.cleanup()
	defer cleanupOpsAlerts(t, ctx, pool, "manual_review:%")
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM shop_orders WHERE org_id = $1`, f.orgID) }()

	pcExec(t, pool, `INSERT INTO shop_orders (org_id, order_token, status, currency, subtotal, total, created_at, updated_at)
		SELECT $1, md5(random()::text || n) || md5(random()::text || n), 'manual_review', 'ILS', 100, 100,
		       now() - interval '90 days', now() - interval '90 days'
		  FROM generate_series(1, 210) n`, f.orgID)
	id := f.pcPayment(t, "stripe", "manual_review", time.Minute)
	pcRun(t, pool)
	if !pcOpen(t, pool, "manual_review:payment_intent:"+id.String()) {
		t.Fatal("a new payment in manual_review raised no alert behind 210 old rows")
	}
}

// TestPaymentNotCompleted_LiveDB_RefundedLatePaymentIsFinished: a payment
// that came after its order had ended is finished once its refund succeeded.
func TestPaymentNotCompleted_LiveDB_RefundedLatePaymentIsFinished(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	f := newWDFixture(t, ctx, pool)
	defer f.cleanup()
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM late_payments WHERE org_id = $1`, f.orgID) }()

	cs := f.checkoutSessionOf(t, ctx, f.seedOrder(t, ctx, "cancelled", nil))
	id := f.pcPayment(t, "stripe", "succeeded", time.Hour)
	fp := "payment_not_completed:" + id.String()
	defer cleanupOpsAlerts(t, ctx, pool, fp)
	pcExec(t, pool, `UPDATE payment_intents SET succeeded_at = now() - interval '1 hour', checkout_session_id = $2 WHERE id = $1`, id, cs)
	refund := uuid.New()
	pcExec(t, pool, `INSERT INTO refunds (id, org_id, payment_intent_id, amount, currency, state) VALUES ($1, $2, $3, 14000, 'ILS', 'provider_pending')`, refund, f.orgID, id)
	pcExec(t, pool, `INSERT INTO late_payments (payment_intent_id, org_id, checkout_session_id, late_case, outcome, refund_id, amount, currency)
		VALUES ($1, $2, $3, 'after_window', 'refund_requested', $4, 14000, 'ILS')`, id, f.orgID, cs, refund)
	pcRun(t, pool)
	if !pcOpen(t, pool, fp) {
		t.Fatal("no alert while the refund is not settled")
	}
	pcExec(t, pool, `UPDATE refunds SET state = 'succeeded' WHERE id = $1`, refund)
	pcRun(t, pool)
	if pcOpen(t, pool, fp) {
		t.Fatal("a refunded late payment is still reported")
	}
}

// TestPaymentUnconfirmed_LiveDB_Ends: a full refund and the age end the alert,
// each with its own words; a partial refund does not.
func TestPaymentUnconfirmed_LiveDB_Ends(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	f := newWDFixture(t, ctx, pool)
	defer f.cleanup()
	defer cleanupOpsAlerts(t, ctx, pool, "payment_unconfirmed:%")
	store := paymentunconfirmed.NewPGStore(pool)
	seen := func(chargeRef string) uuid.UUID {
		t.Helper()
		id := f.pcPayment(t, "stripe", "created", time.Hour)
		if err := store.Save(ctx, id, paymentunconfirmed.Result{Outcome: "paid", ChargeRef: chargeRef, At: time.Now().Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	refund := func(id uuid.UUID, amount int64) {
		t.Helper()
		pcExec(t, pool, `INSERT INTO refunds (org_id, payment_intent_id, amount, currency, state) VALUES ($1, $2, $3, 'ILS', 'succeeded')`, f.orgID, id, amount)
	}
	early := func(ref string, amount int64) {
		t.Helper()
		pcExec(t, pool, `INSERT INTO early_provider_refunds (org_id, provider, provider_charge_ref, provider_refund_id, amount, currency)
			VALUES ($1, 'stripe', $2, $3, $4, 'ILS')`, f.orgID, ref, "re_"+uuid.NewString(), amount)
	}
	refRecorded, refEarly := "pi_"+uuid.NewString(), "pi_"+uuid.NewString()
	recorded, earlier, partial, aged := seen(refRecorded), seen(refEarly), seen(""), seen("")
	fp := func(id uuid.UUID) string { return "payment_unconfirmed:" + id.String() }
	pcRun(t, pool)
	for _, id := range []uuid.UUID{recorded, earlier, partial, aged} {
		if !pcOpen(t, pool, fp(id)) {
			t.Fatal("no alert to end")
		}
	}
	refund(recorded, 10000)
	refund(partial, 13999)
	early(refEarly, 6000)
	pcRun(t, pool)
	if !pcOpen(t, pool, fp(recorded)) || !pcOpen(t, pool, fp(earlier)) || !pcOpen(t, pool, fp(partial)) {
		t.Fatal("a partial refund ended the alert")
	}
	refund(recorded, 4000)
	early(refEarly, 8000)
	pcExec(t, pool, `UPDATE payment_provider_checks SET paid_seen_at = now() - interval '15 days' WHERE payment_intent_id = $1`, aged)
	out := pcRun(t, pool)
	if pcOpen(t, pool, fp(recorded)) || pcOpen(t, pool, fp(earlier)) || pcOpen(t, pool, fp(aged)) || !pcOpen(t, pool, fp(partial)) {
		t.Fatalf("open: recorded %v, early %v, aged %v, partial %v", pcOpen(t, pool, fp(recorded)), pcOpen(t, pool, fp(earlier)), pcOpen(t, pool, fp(aged)), pcOpen(t, pool, fp(partial)))
	}
	if strings.Count(out, "was refunded in full") != 2 || strings.Count(out, "still not settled in arena") != 1 || strings.Contains(out, "is settled in arena") {
		t.Fatalf("the messages do not say what happened:\n%s", out)
	}
	if out := pcRun(t, pool); strings.Contains(out, aged.String()) || pcOpen(t, pool, fp(aged)) {
		t.Fatal("the aged alert came back")
	}
}

// TestPaymentUnconfirmed_LiveDB_RowLimitResolvesNothing: newer payments push an
// open alert out of the row limit; that is not an end.
func TestPaymentUnconfirmed_LiveDB_RowLimitResolvesNothing(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	f := newWDFixture(t, ctx, pool)
	defer f.cleanup()
	defer cleanupOpsAlerts(t, ctx, pool, "payment_unconfirmed:%")
	id := f.pcPayment(t, "stripe", "created", 3*time.Hour)
	if err := paymentunconfirmed.NewPGStore(pool).Save(ctx, id, paymentunconfirmed.Result{Outcome: "paid", At: time.Now().Add(-2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	pcRun(t, pool)
	pcExec(t, pool, `WITH p AS (INSERT INTO payment_intents (org_id, provider, provider_payment_id, amount, currency, state)
			SELECT $1::uuid, 'stripe', 'cs_many_' || gen_random_uuid(), 100, 'ILS', 'created' FROM generate_series(1, 210) RETURNING id)
		INSERT INTO payment_provider_checks (payment_intent_id, last_outcome, last_checked_at, paid_seen_at)
		SELECT id, 'paid', now(), now() - interval '1 hour' FROM p`, f.orgID)
	out := pcRun(t, pool)
	if !pcOpen(t, pool, "payment_unconfirmed:"+id.String()) || strings.Contains(out, "resolved") {
		t.Fatal("an alert outside the row limit was reported as ended")
	}
}

// TestPaymentUnconfirmed_LiveDB_ProvidersTakeTurns: many due payments of one
// provider leave room for another one's.
func TestPaymentUnconfirmed_LiveDB_ProvidersTakeTurns(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	f := newWDFixture(t, ctx, pool)
	defer f.cleanup()
	for range 10 {
		f.pcPayment(t, "stripe", "created", time.Hour)
	}
	other := f.pcPayment(t, "flitt", "created", 5*time.Minute)
	rows, err := paymentunconfirmed.NewPGStore(pool).Due(ctx, paymentunconfirmed.Providers(), time.Now(), 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 || !slices.ContainsFunc(rows, func(c paymentunconfirmed.Candidate) bool { return c.PaymentIntentID == other }) {
		t.Fatalf("the batch %v leaves the other provider out", rows)
	}
}

// TestPaymentUnconfirmed_LiveDB_OneChain: a repeated run queues no second next
// run, and the run in progress does not stop the next one.
func TestPaymentUnconfirmed_LiveDB_OneChain(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	clean := func() { pcExec(t, pool, `DELETE FROM worker_jobs WHERE job_type = $1`, paymentunconfirmed.JobType) }
	clean()
	defer clean()
	pcExec(t, pool, `INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at) VALUES ($1, '{}', 3, 'claimed', now())`, paymentunconfirmed.JobType)
	pending := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND status = 'pending'`, paymentunconfirmed.JobType).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := paymentunconfirmed.ScheduleInitialJob(ctx, pool); err != nil || pending() != 0 {
		t.Fatalf("a start-up beside a running job queued %d (%v)", pending(), err)
	}
	s := paymentunconfirmed.NewPGScheduler(pool)
	for range 2 {
		if err := s.ScheduleNext(ctx, time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if n := pending(); n != 1 {
		t.Fatalf("pending runs = %d, want 1", n)
	}
}
