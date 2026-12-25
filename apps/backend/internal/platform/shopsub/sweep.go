package shopsub

// sweep.go — shop_subscription.cycle_sweep, the job that runs the cycles of
// every subscription (spec 73 §5.2, stage S4).
//
// A self-scheduling arena-worker job (the pattern of reservationexpiry),
// every 60 seconds. Double work is prevented by locks and unique indexes,
// not by "one replica": a run that hangs for more than 5 minutes is claimed
// again by the worker, and every step re-checks its row under its lock. The
// steps of one run:
//
//  1. cycles less than 7 days ahead are created (cycle_no from cycle_seq on
//     the same transaction);
//  2. the 5-day reminder of every scheduled cycle is queued (letters.go);
//  3. cycles whose charge time has come get a token attempt (charge.go,
//     dispatch.go), at most PerOrgCharges per organization per run;
//  4. token attempts whose outcome is unknown, and closed ones still watched
//     for a late "paid", are read back (reconcile.go);
//  5. links, retries, pauses and token removal (stage S5): payment links
//     whose time is over or whose closing was asked for are closed
//     (paylink_revoke.go), blocked months are tried again or end
//     (stock.go), unpaid months get their retry, their link or the pause
//     (dunning.go), the saved cards of stopped subscriptions are removed
//     (token_cleanup.go) and the operator is told what needs a person
//     (alerts.go).
//
// The selections read ids with short statements and no locks; each row is
// then handled in its own transaction in the lock order of spec 73 §5.1, so
// one bad row never stops the others.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
)

// JobCycleSweep is the worker job type.
const JobCycleSweep = "shop_subscription.cycle_sweep"

// Sweep defaults.
const (
	DefaultSweepInterval = 60 * time.Second
	DefaultSweepBatch    = 200
	// DefaultPerOrgCharges bounds the card charges of one organization per
	// run (spec 73 §4.1).
	DefaultPerOrgCharges = 10
	// DefaultUnknownSettle is how long after the permit a "no such order"
	// answer may close an attempt as not sent (spec 73 §5.3 Г,
	// unknown_settle_minutes).
	DefaultUnknownSettle = 30 * time.Minute
	// DispatchWindow is the permit's life (spec 73 §5.3 Б).
	DispatchWindow = 60 * time.Second
	// dispatchMargin is taken off the permit's deadline before the call, so
	// a clock a little ahead of the database's cannot stretch it.
	dispatchMargin = 5 * time.Second
	// staleUnknownAlert: an attempt unknown for longer than this is reported
	// to the operator (spec 73 §5.3 Г).
	staleUnknownAlert = 30 * time.Minute
)

// ChargeModules builds an organization's card-charging module.
type ChargeModules interface {
	TokenModules
	// CurrentTokenModule is the configuration the organization takes card
	// payments on now. An error wrapping ErrNoTokenModule: there is none.
	CurrentTokenModule(ctx context.Context, orgID uuid.UUID) (TokenModule, error)
	// IssuedLinkModule is the configuration an already created payment link
	// is closed through. An error wrapping ErrNoTokenModule: there is none.
	IssuedLinkModule(ctx context.Context, orgID uuid.UUID) (TokenModule, error)
}

// ChargeEventApplier applies a payment event arena learned itself (the
// charge's answer, an order read back) through the payment webhook's own
// state machine, on the caller's transaction, scoped to the organization and
// the configuration the attempt was charged with. processed=false: nothing
// moved (ignored, duplicate, not ours). The worker implements it over
// hcheckout.Handler.ApplyProviderEventTx.
type ChargeEventApplier interface {
	ApplyChargeEventTx(ctx context.Context, tx pgx.Tx, orgID, configID uuid.UUID, ev payments.NormalizedEvent) (processed bool, err error)
}

// SweepScheduler enqueues the next run.
type SweepScheduler interface {
	ScheduleNext(ctx context.Context, at time.Time) error
}

// SweepOptions wires the sweep.
type SweepOptions struct {
	// Service builds attempts (its DB, Shop and Vault are used).
	Service *Service
	Modules ChargeModules
	Events  ChargeEventApplier
	// WebhookURL is the per-configuration callback the provider notifies a
	// charge to ("" sends none).
	WebhookURL func(configID uuid.UUID) string
	// DeclineAction maps a decline code read back from the provider to the
	// next step (allpay.DeclineAction); nil sends a link.
	DeclineAction func(code string) (action string, cardInvalid bool)
	// NotFoundIsFinal: the provider's "no such order" is final (VERIFY-5,
	// gate G0). False until G0 confirms it: such an attempt then stays
	// unknown and its cycle closed until an operator decides.
	NotFoundIsFinal bool
	UnknownSettle   time.Duration
	PerOrgCharges   int32
	Batch           int32
	Interval        time.Duration
	Scheduler       SweepScheduler
	// Alerts tells the operator about money that needs a person (alerts.go);
	// nil sends nothing.
	Alerts opsalert.Notifier
	Logger *slog.Logger
	Now    func() time.Time
}

// Sweeper runs the cycle sweep.
type Sweeper struct {
	o SweepOptions
}

// NewSweeper fills the defaults.
func NewSweeper(o SweepOptions) *Sweeper {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.UnknownSettle <= 0 {
		o.UnknownSettle = DefaultUnknownSettle
	}
	if o.PerOrgCharges <= 0 {
		o.PerOrgCharges = DefaultPerOrgCharges
	}
	if o.Batch <= 0 {
		o.Batch = DefaultSweepBatch
	}
	if o.Interval <= 0 {
		o.Interval = DefaultSweepInterval
	}
	if o.DeclineAction == nil {
		o.DeclineAction = func(string) (string, bool) { return payments.TokenActionSendLink, false }
	}
	return &Sweeper{o: o}
}

// SweepStats counts what one run did.
type SweepStats struct {
	CyclesCreated int
	Reminders     int
	Prepared      int
	Blocked       int
	Dispatched    int
	Reconciled    int
	Retried       int
	LinksClosed   int
	Unblocked     int
	Unpaid        int
	CardsDeleted  int
	Alerts        int
	Failed        int
}

// NewSweepHandler is the shop_subscription.cycle_sweep handler: one run, then
// the next one scheduled.
func NewSweepHandler(w *Sweeper) func(ctx context.Context, payload []byte) error {
	return func(ctx context.Context, _ []byte) error {
		st, err := w.RunOnce(ctx)
		if err != nil {
			return fmt.Errorf("shopsub: cycle sweep: %w", err)
		}
		if w.o.Scheduler != nil {
			if err := w.o.Scheduler.ScheduleNext(ctx, time.Now().Add(w.o.Interval)); err != nil {
				return fmt.Errorf("shopsub: schedule the next cycle sweep: %w", err)
			}
		}
		w.o.Logger.Info("shop subscription cycle sweep complete",
			"cycles_created", st.CyclesCreated, "reminders", st.Reminders, "prepared", st.Prepared, "blocked", st.Blocked,
			"dispatched", st.Dispatched, "reconciled", st.Reconciled, "retried", st.Retried,
			"links_closed", st.LinksClosed, "unblocked", st.Unblocked, "unpaid", st.Unpaid,
			"cards_deleted", st.CardsDeleted, "alerts", st.Alerts, "failed", st.Failed)
		return nil
	}
}

func (w *Sweeper) ready() error {
	if w == nil || w.o.Service == nil || w.o.Service.o.DB == nil || w.o.Service.o.Shop == nil {
		return errors.New("shopsub: the cycle sweep is not wired")
	}
	return nil
}

func (w *Sweeper) db() DB { return w.o.Service.o.DB }

// RunOnce runs every step once. A failure of one row is logged and counted;
// only a failure to select work is returned.
func (w *Sweeper) RunOnce(ctx context.Context) (SweepStats, error) {
	var st SweepStats
	if err := w.ready(); err != nil {
		return st, err
	}
	q := gen.New(w.db())

	// 1. Cycles less than 7 days ahead.
	subs, err := q.ListShopSubscriptionsNeedingCycle(ctx, w.o.Batch, CycleLeadTime)
	if err != nil {
		return st, err
	}
	for _, d := range subs {
		created, err := w.createNextCycle(ctx, d)
		if err != nil {
			st.Failed++
			w.o.Logger.Error("shop subscription: creating the next cycle failed",
				slog.String("subscription_id", d.SubscriptionID.String()), slog.String("error", err.Error()))
			continue
		}
		if created {
			st.CyclesCreated++
		}
	}

	// 2. The 5-day reminders and the card-expiry letters. A failure here is
	// logged and counted: letters never hold the charge steps back.
	if err := w.runReminders(ctx, &st); err != nil {
		st.Failed++
		w.o.Logger.Error("shop subscription: the reminder step failed", slog.String("error", err.Error()))
	}
	if err := w.runCardExpiry(ctx, &st); err != nil {
		st.Failed++
		w.o.Logger.Error("shop subscription: the card-expiry step failed", slog.String("error", err.Error()))
	}

	// 5a. Payment links that must close free their months' slots first; then
	// the blocked months and the unpaid ones take their next step (a retry
	// charge counts against the organization's cap of this run).
	if err := w.runLinkClosing(ctx, &st); err != nil {
		return st, err
	}
	if err := w.runBlocked(ctx, &st); err != nil {
		return st, err
	}
	charged := map[uuid.UUID]int32{}
	if err := w.runDunning(ctx, &st, charged); err != nil {
		return st, err
	}

	// 3. Attempts left prepared by a stopped worker, then the due cycles.
	// Without the card key no saved card can be opened: nothing is charged
	// (and nothing is blocked for it, the buyer is not at fault); the
	// read-back below still runs.
	if w.chargingEnabled() {
		stale, err := q.ListShopSubscriptionChargesToDispatch(ctx, w.o.Batch, 2*DispatchWindow)
		if err != nil {
			return st, err
		}
		for _, ref := range stale {
			if err := w.dispatchPrepared(ctx, ref); err != nil {
				st.Failed++
				w.o.Logger.Error("shop subscription: dispatching a prepared attempt failed",
					slog.String("charge_id", ref.ChargeID.String()), slog.String("error", err.Error()))
				continue
			}
			st.Dispatched++
		}
		due, err := q.ListDueShopSubscriptionCycles(ctx, w.o.PerOrgCharges, w.o.Batch)
		if err != nil {
			return st, err
		}
		for _, d := range due {
			// The cap of spec 73 §4.1 counts the retries of this run too.
			if charged[d.OrgID] >= w.o.PerOrgCharges {
				continue
			}
			charged[d.OrgID]++
			outcome, err := w.chargeCycle(ctx, d)
			if err != nil {
				st.Failed++
				w.o.Logger.Error("shop subscription: charging a cycle failed",
					slog.String("cycle_id", d.CycleID.String()), slog.String("error", err.Error()))
				continue
			}
			switch outcome {
			case "blocked":
				st.Blocked++
			case "dispatched":
				st.Prepared++
				st.Dispatched++
			case "prepared":
				st.Prepared++
			}
		}
	}

	// 4. Read back what is not known.
	if w.o.Modules != nil && w.o.Events != nil {
		refs, err := q.ListShopSubscriptionChargesToReconcile(ctx, w.o.Batch)
		if err != nil {
			return st, err
		}
		for _, ref := range refs {
			if err := w.reconcileCharge(ctx, ref); err != nil {
				st.Failed++
				w.o.Logger.Error("shop subscription: reading an attempt back failed",
					slog.String("charge_id", ref.ChargeID.String()), slog.String("error", err.Error()))
				continue
			}
			st.Reconciled++
		}
	}

	// 5b. Saved cards of stopped subscriptions, then the operator's alerts.
	if err := w.runTokenCleanup(ctx, &st); err != nil {
		return st, err
	}
	if err := w.runAlerts(ctx, &st); err != nil {
		return st, err
	}
	return st, nil
}

// createNextCycle creates the cycle after the latest one of an active
// subscription when its charge is less than CycleLeadTime away, under the
// subscription's lock. The date is the anchor day of the month after the
// latest cycle that counts (NextCycleChargeAt), or the explicit schedule
// when that lies further ahead (a resume).
func (w *Sweeper) createNextCycle(ctx context.Context, d gen.ShopSubscriptionDue) (bool, error) {
	created := false
	err := w.o.Service.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		sub, err := lockSubscription(ctx, q, d.SubscriptionID, d.OrgID)
		if err != nil {
			return err
		}
		if sub.Status != StatusActive {
			return nil
		}
		if sub.PaymentMode == PaymentToken && !w.chargingEnabled() {
			// No card can be charged now: no new month is lined up behind
			// the ones already waiting (S4 review).
			return nil
		}
		plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
		if err != nil {
			return err
		}
		loc, err := LoadLocation(plan.Timezone)
		if err != nil {
			return err
		}
		cycles, err := q.ListShopSubscriptionCycles(ctx, sub.ID)
		if err != nil {
			return err
		}
		now := w.o.Now()
		if HasDueOpenCycle(cycles, now) {
			// After an outage the months are caught up one at a time: the
			// next one is created only once the due one has its outcome.
			return nil
		}
		last, ok := lastPeriodMonth(cycles)
		if !ok {
			return nil
		}
		chargeAt := NextCycleChargeAt(last, int(sub.AnchorDay), int(plan.ChargeHourLocal), loc)
		if sub.NextChargeAt != nil && sub.NextChargeAt.After(chargeAt) {
			chargeAt = ChargeAtFor(PeriodMonthOf(*sub.NextChargeAt, loc), int(sub.AnchorDay), int(plan.ChargeHourLocal), loc)
		}
		if !chargeAt.Before(now.Add(CycleLeadTime)) {
			return nil
		}
		// A second cycle of the month (a race with another run) fails the
		// insert and aborts the transaction: ErrCycleExists rolls it back.
		cycle, err := CreateCycleTx(ctx, tx, sub, PeriodMonthOf(chargeAt, loc), chargeAt, Actor{Type: ActorSystem})
		if err != nil {
			return err
		}
		created = true
		if cycle.State == CycleScheduled && (sub.NextChargeAt == nil || !sub.NextChargeAt.Equal(cycle.ChargeAt)) {
			// The schedule the buyer sees names the cycle that waits now.
			cycles = append(cycles, cycle)
			next := NextChargeFromCycles(cycles, int(sub.AnchorDay), int(plan.ChargeHourLocal), loc)
			if _, err := q.SetShopSubscriptionNextChargeAt(ctx, sub.ID, &next); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, ErrCycleExists) {
		return false, nil
	}
	return created, err
}

// PGSweepScheduler schedules the next run as a worker_jobs row.
type PGSweepScheduler struct {
	DB gen.DBTX
}

// ScheduleNext enqueues the next run due at `at`.
func (s PGSweepScheduler) ScheduleNext(ctx context.Context, at time.Time) error {
	const q = `INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
		VALUES ($1, '{}', 3, 'pending', $2)`
	if _, err := s.DB.Exec(ctx, q, JobCycleSweep, at); err != nil {
		return fmt.Errorf("shopsub: schedule the next cycle sweep: %w", err)
	}
	return nil
}

// ScheduleInitialSweep enqueues the first run at worker start-up unless one
// is already pending or claimed; every later run is self-scheduled.
func ScheduleInitialSweep(ctx context.Context, db gen.DBTX) error {
	var n int64
	if err := db.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND status IN ('pending', 'claimed')`,
		JobCycleSweep).Scan(&n); err != nil {
		return fmt.Errorf("shopsub: check the cycle sweep job: %w", err)
	}
	if n > 0 {
		return nil
	}
	if _, err := db.Exec(ctx, `INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
		VALUES ($1, '{}', 3, 'pending', now())`, JobCycleSweep); err != nil {
		return fmt.Errorf("shopsub: enqueue the first cycle sweep: %w", err)
	}
	return nil
}

// chargingEnabled tells whether step 3 can charge cards at all.
func (w *Sweeper) chargingEnabled() bool {
	return w.o.Modules != nil && w.o.Events != nil && w.o.Service.o.Vault.Enabled()
}

// HasDueOpenCycle tells whether a cycle whose charge time has come still
// waits for its money (scheduled, being charged, retried, blocked, in
// review): then no later cycle is created yet.
func HasDueOpenCycle(cycles []gen.ShopSubscriptionCycleRow, now time.Time) bool {
	for _, c := range cycles {
		switch c.State {
		case CycleScheduled, CycleCharging, CycleDunning, CycleBlocked, CycleLinkOpen, CycleReview:
			if !c.ChargeAt.After(now) {
				return true
			}
		}
	}
	return false
}
