// Package paymentunconfirmed is the self-scheduling worker job
// payment.unconfirmed_check: it asks the payment provider about payments
// arena still holds as not paid and writes down the answer, so that a payment
// whose notification never arrived is noticed.
//
// The job only observes. It settles nothing and never locks or updates
// payment_intents: its answers are in payment_provider_checks (migration
// 0265), and ops.watchdog turns them into alerts (opswatchdog/
// payment_checks.go). The payment itself is settled by the provider's
// notification, delivered again.
//
// Which providers: every module that implements payments.PaymentPageReader.
// AllPay does not, its payments are read back by checkout.payment_recover and
// payment.allpay_reconcile.
package paymentunconfirmed

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
)

// JobType is the worker_jobs.job_type of the check.
const JobType = "payment.unconfirmed_check"

// Defaults and limits of a run.
const (
	DefaultInterval = time.Minute
	// DefaultBatchSize caps the payments asked about in one run.
	DefaultBatchSize = 40
	// concurrency is how many provider calls run at once.
	concurrency = 4
	// DefaultCallTimeout bounds one provider call.
	DefaultCallTimeout = 4 * time.Second
	// runBudget bounds the whole run: the worker does one job at a time, so a
	// provider that hangs must not hold ticket jobs. Payments the run did not
	// reach stay due.
	runBudget = 12 * time.Second
	// maxUnreachable: after this many calls without an answer (a timeout or a
	// network error) the provider is left alone until the next run.
	maxUnreachable = 3
	// minAge leaves a fresh page to its own notification.
	minAge = 3 * time.Minute
	// maxAge is when a payment is given up.
	maxAge = 7 * 24 * time.Hour
	// maxErrorGap: a payment that could not be read is asked again at least
	// this often, so an outage does not push it hours away.
	maxErrorGap = 30 * time.Minute
)

// gaps are the pauses after the first, second, ... question; the last one
// repeats until maxAge.
var gaps = []time.Duration{5 * time.Minute, 10 * time.Minute, 30 * time.Minute,
	time.Hour, 2 * time.Hour, 4 * time.Hour, 6 * time.Hour}

// Outcomes (payment_provider_checks.last_outcome).
const (
	OutcomePaid         = "paid"
	OutcomeOpen         = "open"
	OutcomeClosedUnpaid = "closed_unpaid"
	OutcomeNotAPage     = "not_a_page"
	OutcomeError        = "error"
)

// Candidate is one payment to ask about.
type Candidate struct {
	PaymentIntentID uuid.UUID
	OrgID           uuid.UUID
	Provider        string
	Reference       string
	// Attempts is how many times it was asked about before.
	Attempts int
	// ConfigID is the configuration that answered last time, if any.
	ConfigID *uuid.UUID
	// StartedWith is the configuration the payment was started with, nil when
	// nobody recorded it. Only its account can say that nobody paid.
	StartedWith *uuid.UUID
	// Mode is the payment's mode (paymentmode), empty when it is not known.
	Mode string
}

// Config is one payment configuration of an organization.
type Config struct {
	ID   uuid.UUID
	Mode string
	// InUse: switched on and not deleted.
	InUse   bool
	Secrets map[string]string
}

// Result is what one question found out.
type Result struct {
	Outcome string
	// ConfigID is the configuration that answered.
	ConfigID *uuid.UUID
	// ChargeRef is the provider's id of a paid payment.
	ChargeRef string
	Error     string
	At        time.Time
	// Next is when to ask again; nil: never.
	Next *time.Time
}

// Store is the database side. No method keeps a transaction open.
type Store interface {
	// Due lists payments to ask about now, the longest waiting of each
	// provider first and the providers in turn, so that the payments of one
	// that gives no answers cannot fill the batch.
	Due(ctx context.Context, providers []string, now time.Time, limit int) ([]Candidate, error)
	// Configs lists the organization's configurations of the provider in the
	// order to try them, switched off and deleted ones included.
	Configs(ctx context.Context, orgID uuid.UUID, provider string) ([]Config, error)
	Save(ctx context.Context, paymentIntentID uuid.UUID, r Result) error
}

// Scheduler enqueues the next run.
type Scheduler interface {
	ScheduleNext(ctx context.Context, at time.Time) error
}

// Options configures NewHandler.
type Options struct {
	Store     Store
	Scheduler Scheduler
	// Modules carries the provider test seams; Mode is set per configuration.
	Modules payments.Options
	Logger  *slog.Logger
	// Interval, BatchSize, CallTimeout and Now are for tests; zero values are
	// the defaults.
	Interval    time.Duration
	BatchSize   int
	CallTimeout time.Duration
	Now         func() time.Time
}

// Stats is what one run did.
type Stats struct{ Asked, Paid, Closed, Failed int }

// Providers lists the providers whose module can read a payment page.
func Providers() []string {
	var out []string
	for _, name := range paymodules.Registry().ModuleNames() {
		m, err := paymodules.Registry().Build(name, nil, payments.Options{})
		if err != nil {
			continue
		}
		if _, ok := m.(payments.PaymentPageReader); ok {
			out = append(out, name)
		}
	}
	return out
}

// NewHandler returns the worker handler. The next run is scheduled whatever
// happened to this one, also when its context ended.
func NewHandler(opts Options) func(ctx context.Context, payload []byte) error {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Interval <= 0 {
		opts.Interval = DefaultInterval
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = DefaultBatchSize
	}
	if opts.CallTimeout <= 0 {
		opts.CallTimeout = DefaultCallTimeout
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	c := &checker{o: opts, providers: Providers()}
	return func(ctx context.Context, _ []byte) error {
		stats, runErr := c.run(ctx)
		if opts.Scheduler != nil {
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if err := opts.Scheduler.ScheduleNext(sctx, time.Now().Add(opts.Interval)); err != nil {
				return fmt.Errorf("paymentunconfirmed: schedule next run: %w", err)
			}
		}
		if runErr != nil {
			// Logged, not returned: the next run is already queued, and a
			// retried job would queue a second one beside it.
			opts.Logger.Error("payment.unconfirmed_check failed", "error", runErr.Error())
			return nil
		}
		if stats.Asked > 0 {
			opts.Logger.Info("payment.unconfirmed_check complete",
				"asked", stats.Asked, "paid", stats.Paid, "closed", stats.Closed, "failed", stats.Failed)
		}
		return nil
	}
}

type checker struct {
	o         Options
	providers []string
}

func (c *checker) run(ctx context.Context) (stats Stats, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic: %v", rec)
		}
	}()
	if c.o.Store == nil || len(c.providers) == 0 {
		return stats, nil
	}
	ctx, cancel := context.WithTimeout(ctx, runBudget)
	defer cancel()
	down := &unreachable{count: map[string]int{}}
	rows, err := c.o.Store.Due(ctx, c.providers, c.o.Now(), c.o.BatchSize)
	if err != nil {
		return stats, err
	}

	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		feed = make(chan Candidate)
	)
	for range min(concurrency, len(rows)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for row := range feed {
				res, ok := c.safeCheck(ctx, row, down)
				if !ok {
					continue
				}
				mu.Lock()
				stats.Asked++
				switch res.Outcome {
				case OutcomePaid:
					stats.Paid++
				case OutcomeClosedUnpaid, OutcomeNotAPage:
					stats.Closed++
				case OutcomeError:
					stats.Failed++
				}
				mu.Unlock()
			}
		}()
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			break
		}
		feed <- row
	}
	close(feed)
	wg.Wait()
	return stats, nil
}

// safeCheck keeps a panic of one payment away from the others.
func (c *checker) safeCheck(ctx context.Context, row Candidate, down *unreachable) (res Result, ok bool) {
	defer func() {
		if rec := recover(); rec != nil {
			c.o.Logger.Error("payment.unconfirmed_check: panic",
				"payment_intent_id", row.PaymentIntentID.String(), "panic", fmt.Sprint(rec))
			ok = false
		}
	}()
	return c.check(ctx, row, down)
}

// check asks about one payment and saves the answer. false: nothing was saved
// (the run ended meanwhile, the provider is not asked any more in this run, or
// the save failed) and the payment stays due.
func (c *checker) check(ctx context.Context, row Candidate, down *unreachable) (Result, bool) {
	res, asked := c.ask(ctx, row, down)
	if !asked || ctx.Err() != nil {
		// The run ended, not the provider: this says nothing about it.
		return res, false
	}
	res.At = c.o.Now()
	switch res.Outcome {
	case OutcomeOpen, OutcomeError:
		gap := gaps[min(row.Attempts, len(gaps)-1)]
		if res.Outcome == OutcomeError {
			gap = min(gap, maxErrorGap)
		}
		next := res.At.Add(gap)
		res.Next = &next
	}
	log := c.o.Logger.With("payment_intent_id", row.PaymentIntentID.String(), "provider", row.Provider)
	if err := c.o.Store.Save(ctx, row.PaymentIntentID, res); err != nil {
		log.Warn("payment.unconfirmed_check: the answer was not saved", "error", err.Error())
		return res, false
	}
	switch res.Outcome {
	case OutcomePaid:
		log.Warn("payment.unconfirmed_check: the provider reports a payment paid that arena holds as not paid")
	case OutcomeError:
		log.Warn("payment.unconfirmed_check: the payment could not be read", "error", res.Error)
	}
	return res, true
}

// ask tries the organization's configurations of the provider until one of
// them knows the payment. A configuration that fails does not stop the rest:
// the payment may belong to one that was switched off or replaced since.
//
// false: the provider was not asked, because it gave no answers in this run.
func (c *checker) ask(ctx context.Context, row Candidate, down *unreachable) (Result, bool) {
	failed := func(err error) (Result, bool) { return Result{Outcome: OutcomeError, Error: errorText(err)}, true }
	if down.is(row.Provider) {
		return Result{}, false
	}
	configs, err := c.o.Store.Configs(ctx, row.OrgID, row.Provider)
	if err != nil {
		return failed(err)
	}
	configs = ofMode(configs, row.Mode)
	var firstErr error
	var noPayment, sellingNoPayment, called bool
	// The configuration the payment was started with, else the one the
	// organization sells with: the first one in use in the order of the store,
	// live before test.
	selling := uuid.Nil
	for _, cfg := range configs {
		if cfg.InUse {
			selling = cfg.ID
			break
		}
	}
	if row.StartedWith != nil {
		selling = *row.StartedWith
	}
	for _, cfg := range answeredFirst(configs, cmp.Or(row.StartedWith, row.ConfigID)) {
		reader, err := c.reader(row.Provider, cfg)
		if err != nil {
			firstErr = cmpErr(firstErr, err)
			continue
		}
		if reader == nil {
			if row.StartedWith != nil && cfg.ID == selling {
				firstErr = cmpErr(firstErr, errors.New("the configuration the payment was started with has no keys"))
			}
			continue
		}
		if down.is(row.Provider) {
			// Another payment found out meanwhile. This one was asked about
			// with some of the configurations only: nothing is concluded.
			if !called {
				return Result{}, false
			}
			break
		}
		called = true
		callCtx, cancel := context.WithTimeout(ctx, c.o.CallTimeout)
		page, err := reader.ReadPaymentPage(callCtx, row.Reference)
		cancel()
		if ctx.Err() == nil {
			down.note(row.Provider, err)
		}
		id := cfg.ID
		switch {
		case errors.Is(err, payments.ErrNotAPaymentPage):
			return Result{Outcome: OutcomeNotAPage}, true
		case err != nil:
			firstErr = cmpErr(firstErr, err)
			continue
		}
		switch page.State {
		case payments.PaymentPagePaid:
			return Result{Outcome: OutcomePaid, ConfigID: &id, ChargeRef: chargeRef(page.ChargeRef)}, true
		case payments.PaymentPageClosedUnpaid:
			return Result{Outcome: OutcomeClosedUnpaid, ConfigID: &id}, true
		case payments.PaymentPageOpen:
			return Result{Outcome: OutcomeOpen, ConfigID: &id}, true
		default:
			noPayment = true
			sellingNoPayment = sellingNoPayment || cfg.ID == selling
		}
	}
	switch {
	case sellingNoPayment, noPayment && firstErr == nil:
		// Nobody paid yet, as far as the accounts that answered know. The one
		// the organization sells with is enough: a retired configuration whose
		// key died must not make every open page an error.
		return Result{Outcome: OutcomeOpen}, true
	case firstErr != nil:
		return failed(firstErr)
	}
	return failed(errors.New("the organization has no payment configuration of this provider with keys"))
}

// unreachable counts the calls of one run that got no answer, per provider.
type unreachable struct {
	mu    sync.Mutex
	count map[string]int
}

func (u *unreachable) is(provider string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.count[provider] >= maxUnreachable
}

func (u *unreachable) note(provider string, err error) {
	var netErr net.Error
	if err == nil || (!errors.Is(err, context.DeadlineExceeded) && !errors.As(err, &netErr) && !errors.Is(err, payments.ErrProviderUnreachable)) {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.count[provider]++
}

// chargeRef drops an id too long to be one.
func chargeRef(ref string) string {
	if ref = strings.TrimSpace(ref); len(ref) > 255 {
		return ""
	}
	return ref
}

// cmpErr keeps the first error: configurations are tried in the order in which
// they are likely to own the payment.
func cmpErr(first, err error) error {
	if first != nil {
		return first
	}
	return err
}

// ofMode keeps the configurations that speak for a payment of the mode. When
// that is not known a live one does, and a test one only without any live one
// (the rule of paymentmode).
func ofMode(configs []Config, mode string) []Config {
	if mode == "" {
		mode = "test"
		for _, c := range configs {
			if c.Mode == "live" {
				mode = "live"
			}
		}
	}
	out := make([]Config, 0, len(configs))
	for _, c := range configs {
		if c.Mode == mode {
			out = append(out, c)
		}
	}
	return out
}

// answeredFirst moves the configuration that answered last time to the front.
func answeredFirst(configs []Config, last *uuid.UUID) []Config {
	if last == nil {
		return configs
	}
	out := make([]Config, 0, len(configs))
	for _, c := range configs {
		if c.ID == *last {
			out = append(out, c)
		}
	}
	for _, c := range configs {
		if c.ID != *last {
			out = append(out, c)
		}
	}
	return out
}

// reader builds the provider's module from one configuration. nil without an
// error: the configuration has no keys to ask with.
func (c *checker) reader(provider string, cfg Config) (payments.PaymentPageReader, error) {
	entry, ok := paymodules.Registry().Get(provider)
	if !ok {
		return nil, fmt.Errorf("%w: %s", payments.ErrUnknownProvider, provider)
	}
	for _, s := range entry.Descriptor.Secrets {
		if s.Credential && strings.TrimSpace(cfg.Secrets[s.Key]) == "" {
			return nil, nil
		}
	}
	opts := c.o.Modules
	opts.Mode = cfg.Mode
	m, err := entry.Build(cfg.Secrets, opts)
	if err != nil {
		return nil, err
	}
	r, ok := m.(payments.PaymentPageReader)
	if !ok {
		return nil, fmt.Errorf("%s payments cannot be read by reference", provider)
	}
	return r, nil
}

// errorText is the provider's refusal without e-mail addresses, short enough
// for an alert.
func errorText(err error) string {
	s := strings.ToValidUTF8(strings.TrimSpace(opsalert.ScrubEmails(err.Error())), "")
	s = strings.ReplaceAll(s, "\x00", "")
	if s == "" {
		return "unknown error"
	}
	if r := []rune(s); len(r) > 300 {
		return string(r[:300])
	}
	return s
}

// PGScheduler enqueues the next run in worker_jobs.
type PGScheduler struct{ pool *pgxpool.Pool }

// NewPGScheduler builds the production scheduler.
func NewPGScheduler(pool *pgxpool.Pool) *PGScheduler { return &PGScheduler{pool: pool} }

// ScheduleNext implements Scheduler: it queues the next run unless one is
// already pending, so a run repeated after a stale claim never grows a second
// chain. The run that calls it is still claimed and does not count.
func (s *PGScheduler) ScheduleNext(ctx context.Context, at time.Time) error {
	return enqueue(ctx, s.pool, at, []string{"pending"})
}

// ScheduleInitialJob seeds the first run at start-up unless one is pending or
// running.
func ScheduleInitialJob(ctx context.Context, pool *pgxpool.Pool) error {
	return enqueue(ctx, pool, time.Now(), []string{"pending", "claimed"})
}

// enqueue inserts one run unless a job in one of the statuses exists. The
// advisory lock makes check and insert one step for two workers.
func enqueue(ctx context.Context, pool *pgxpool.Pool, at time.Time, unless []string) error {
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, JobType); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
			SELECT $1::text, '{}', 3, 'pending', $2::timestamptz
			WHERE NOT EXISTS (SELECT 1 FROM worker_jobs WHERE job_type = $1::text AND status = ANY($3::text[]))`,
			JobType, at, unless)
		return err
	})
	if err != nil {
		return fmt.Errorf("paymentunconfirmed: enqueue a run: %w", err)
	}
	return nil
}
