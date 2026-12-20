// Package allpaylinkcancel closes the AllPay payment links of orders that are
// over (spec 08_architecture/39_allpay_payment_provider_ru.md §7).
//
// An AllPay page stays payable until its own expiry time. When the buyer
// cancels, the hold expires or a shop order is closed before that, the page
// could still take money for seats that are back on sale. The self-scheduling
// worker job payment.allpay_cancel_links finds such links in the database and
// asks AllPay to close them (cancelpayment).
//
// The job is deliberately not a step of any release path: seats and goods go
// back first and whatever AllPay answers, also when it does not answer at all.
// It writes its own table only (payment_link_cancellations, migration 0261).
// payment_intents.state stays as it is, so a payment that arrives in spite of
// the cancellation goes through the late-payment path as before.
//
// # Which links
//
// See overSQL (store.go). A cancelled order_id can never be used at AllPay
// again (error 28), so a link is closed only when arena will not ask for a
// page under that id any more:
//
//   - an abandoned checkout is final: /recover refuses it and a later checkout
//     of the same seat hold is a new checkout with a new id;
//   - an expired checkout can be revived by /recover under its own id, but
//     that creates no new page: the buyer is offered the recorded one, which
//     AllPay closed itself before the hold ended (page expiry = hold minus
//     grace). checkout.payment_recover creates a page again only for an order
//     AllPay does not know, and cancelling such an order changes nothing
//     there (error 6);
//   - a shop order that is cancelled or expired is never reopened for payment.
//
// Subscription attempts are closed by their own sweep
// (internal/platform/shopsub/paylink_revoke.go) and are never touched here.
//
// # Answers
//
// Closed, already closed, already paid and "no such order" are final.
// A paid ticket order is settled as a late payment by its webhook or, if that is
// lost, by checkout.payment_recover; a paid shop order without tickets only by
// its webhook, so that one is logged as a warning.
//
// "The buyer is paying right now" (error 27) is normal and asked again. So is a
// failed call, with a warning in the log. Both stop after MaxAttempts: by then
// the page's own expiry time is long past.
package allpaylinkcancel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
)

// JobType is the worker_jobs.job_type of the job.
const JobType = "payment.allpay_cancel_links"

const (
	// DefaultInterval is the pause between passes.
	DefaultInterval = 30 * time.Second
	// DefaultPassTimeout bounds a pass: the worker runs one job at a time, so
	// it does nothing else meanwhile, not even issuing tickets.
	DefaultPassTimeout = 30 * time.Second
	// DefaultCallTimeout bounds one AllPay call.
	DefaultCallTimeout = 5 * time.Second
	// MaxAttempts is how often AllPay is asked about one link (about two
	// hours with the back-off below).
	MaxAttempts = 12

	firstBackoff = time.Minute
	maxBackoff   = 15 * time.Minute
	// passLimit and perOrgLimit bound one pass. AllPay allows 60 calls in 10
	// seconds per login.
	passLimit   = 100
	perOrgLimit = 20
	// downAfter organizations in a row without an answer mean AllPay itself
	// is down: the pass ends instead of waiting for every one of them.
	downAfter = 2

	maxLastError = 480 // runes; the column allows 500
)

// Outcomes of payment_link_cancellations.
const (
	OutcomePending          = "pending"
	OutcomeCancelled        = "cancelled"
	OutcomeAlreadyCancelled = "already_cancelled"
	OutcomeAlreadyPaid      = "already_paid"
	OutcomeNotFound         = "not_found"
	OutcomeGaveUp           = "gave_up"
)

// Link is one unpaid AllPay link whose order is over.
type Link struct {
	PaymentID uuid.UUID
	OrgID     uuid.UUID
	// OrderRef is AllPay's order_id.
	OrderRef string
	// ShopOnly: a payment of a shop order without tickets.
	ShopOnly bool
	// Attempts is how often AllPay was already asked.
	Attempts int
}

// Result is what one attempt learned.
type Result struct {
	Outcome string
	// NextAt is set with OutcomePending only.
	NextAt    time.Time
	LastError string
}

// Store is the job's reads of arena's state and its own table.
type Store interface {
	// Due lists links to close now, taking the organizations in turn.
	Due(ctx context.Context, limit, perOrg int) ([]Link, error)
	// StillOver re-reads one link right before the call.
	StillOver(ctx context.Context, paymentID uuid.UUID) (bool, error)
	// Record stores an attempt; a final outcome is never overwritten.
	Record(ctx context.Context, paymentID uuid.UUID, r Result) error
}

// Canceller is the ONLY thing the job can do with AllPay.
type Canceller interface {
	CancelPayment(ctx context.Context, orderRef string) (payments.CancelOutcome, error)
}

// Scheduler queues the next pass.
type Scheduler interface {
	ScheduleNext(ctx context.Context, at time.Time) error
}

// Options wires the job.
type Options struct {
	Store Store
	// Canceller is the organization's own AllPay account, the configuration
	// its payment pages are created with.
	Canceller   func(ctx context.Context, orgID uuid.UUID) (Canceller, error)
	Scheduler   Scheduler
	Logger      *slog.Logger
	Interval    time.Duration
	PassTimeout time.Duration
	CallTimeout time.Duration
	Now         func() time.Time
}

// Report counts what one pass did.
type Report struct {
	Closed  int // closed now or before
	Paid    int // AllPay reports the order paid
	Unknown int // AllPay has no such order
	Paying  int // the buyer is paying right now
	Failed  int // no usable answer; asked again later
	GaveUp  int // last attempt used
	Skipped int // left for a later pass
}

// Job runs passes.
type Job struct{ o Options }

// New fills the defaults.
func New(o Options) *Job {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	if o.PassTimeout <= 0 {
		o.PassTimeout = DefaultPassTimeout
	}
	if o.CallTimeout <= 0 {
		o.CallTimeout = DefaultCallTimeout
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Job{o: o}
}

// Run is one pass. Only a failure to list the links is an error. After a
// failed call the organization's other links wait for the next pass, so one
// broken configuration costs a pass one call and never blocks the others.
func (j *Job) Run(ctx context.Context) (rep Report, err error) {
	if j.o.Store == nil || j.o.Canceller == nil {
		return rep, errors.New("allpaylinkcancel: store and canceller are required")
	}
	ctx, cancel := context.WithTimeout(ctx, j.o.PassTimeout)
	defer cancel()
	links, err := j.o.Store.Due(ctx, passLimit, perOrgLimit)
	if err != nil {
		return rep, fmt.Errorf("allpaylinkcancel: list links: %w", err)
	}
	failedOrgs := map[uuid.UUID]bool{}
	unreachable := 0
	for i, link := range links {
		if ctx.Err() != nil || unreachable >= downAfter {
			rep.Skipped += len(links) - i
			break
		}
		if failedOrgs[link.OrgID] {
			rep.Skipped++
			continue
		}
		log := j.o.Logger.With("payment_intent_id", link.PaymentID.String(), "org_id", link.OrgID.String())
		over, err := j.o.Store.StillOver(ctx, link.PaymentID)
		if err != nil {
			rep.Skipped++
			log.Warn("allpay link cancel: re-reading the payment failed; the next pass tries again", "error", err.Error())
			continue
		}
		if !over {
			rep.Skipped++
			continue
		}
		outcome, callErr := j.call(ctx, link)
		if callErr != nil && ctx.Err() != nil {
			rep.Skipped += len(links) - i // the pass ran out of time, not AllPay
			break
		}
		if callErr == nil {
			unreachable = 0
		} else {
			failedOrgs[link.OrgID] = true
			// A 429 is about one login, not about AllPay being down.
			var limited *payments.RateLimitedError
			if errors.Is(callErr, payments.ErrProviderUnreachable) && !errors.As(callErr, &limited) {
				unreachable++
			}
		}
		res := j.result(link, outcome, callErr, &rep, log)
		// The answer is in hand: it is stored even when the pass just ended.
		if err := j.o.Store.Record(context.WithoutCancel(ctx), link.PaymentID, res); err != nil {
			// Asked again next pass: AllPay answers a repeated cancellation
			// the same way.
			log.Warn("allpay link cancel: storing the outcome failed", "outcome", res.Outcome, "error", err.Error())
		}
	}
	return rep, nil
}

func (j *Job) call(ctx context.Context, link Link) (payments.CancelOutcome, error) {
	ctx, cancel := context.WithTimeout(ctx, j.o.CallTimeout)
	defer cancel()
	c, err := j.o.Canceller(ctx, link.OrgID)
	if err != nil {
		return "", fmt.Errorf("no usable AllPay configuration: %w", err)
	}
	return c.CancelPayment(ctx, link.OrderRef)
}

// result decides what an answer means.
func (j *Job) result(link Link, outcome payments.CancelOutcome, callErr error, rep *Report, log *slog.Logger) Result {
	switch {
	case errors.Is(callErr, payments.ErrPaymentOrderNotFound):
		rep.Unknown++
		return Result{Outcome: OutcomeNotFound}
	case callErr == nil && outcome == payments.CancelClosed:
		rep.Closed++
		return Result{Outcome: OutcomeCancelled}
	case callErr == nil && outcome == payments.CancelAlreadyClosed:
		rep.Closed++
		return Result{Outcome: OutcomeAlreadyCancelled}
	case callErr == nil && outcome == payments.CancelAlreadyPaid:
		rep.Paid++
		if link.ShopOnly {
			// checkout.payment_recover reads back payments of a checkout
			// session only, so for a shop order without tickets the webhook is
			// the one thing that brings the money into arena's books. If it was
			// lost, payment.allpay_reconcile reports "paid at AllPay, not paid
			// in arena".
			log.Warn("allpay link cancel: AllPay reports a closed shop order paid; only its webhook settles it, nothing reads it back",
				"event", "allpay_closed_shop_order_paid")
			return Result{Outcome: OutcomeAlreadyPaid}
		}
		// Its webhook or checkout.payment_recover settles it as a late payment.
		log.Info("allpay link cancel: AllPay reports the order paid; the payment's own path settles it")
		return Result{Outcome: OutcomeAlreadyPaid}
	case callErr == nil && outcome != payments.CancelInProgress:
		callErr = fmt.Errorf("unknown cancellation outcome %q", outcome)
	}

	attempt := link.Attempts + 1
	lastError := ""
	if callErr == nil {
		rep.Paying++
	} else {
		rep.Failed++
		lastError = cleanError(callErr)
		log.Warn("allpay link cancel: AllPay did not close an unpaid link; the seats are already free",
			"attempt", attempt, "error", lastError)
	}
	if attempt >= MaxAttempts {
		rep.GaveUp++
		return Result{Outcome: OutcomeGaveUp, LastError: lastError}
	}
	wait := backoff(attempt)
	var limited *payments.RateLimitedError
	if errors.As(callErr, &limited) && limited.RetryAfter > wait {
		wait = min(limited.RetryAfter, time.Hour)
	}
	return Result{Outcome: OutcomePending, NextAt: j.o.Now().Add(wait), LastError: lastError}
}

// backoff is the wait after attempt n (from 1): 1, 2, 4, 8, then 15 minutes.
func backoff(attempt int) time.Duration {
	d := firstBackoff
	for i := 1; i < attempt && d < maxBackoff; i++ {
		d *= 2
	}
	return min(d, maxBackoff)
}

// cleanError is the text the column takes: valid UTF-8, no NUL, bounded.
func cleanError(err error) string {
	s := strings.ReplaceAll(strings.ToValidUTF8(err.Error(), "?"), "\x00", " ")
	return opsalert.Truncate(strings.TrimSpace(s), maxLastError)
}

// NewHandler returns the worker handler. It schedules the next pass exactly
// once per run, even after a failed pass, so one bad pass cannot end the
// chain; only a failed schedule is an error (the worker retries the job).
func NewHandler(o Options) func(ctx context.Context, payload []byte) error {
	j := New(o)
	return func(ctx context.Context, _ []byte) error {
		rep, err := j.Run(ctx)
		if err != nil {
			j.o.Logger.Error("allpay link cancel pass failed", "error", err.Error())
		} else if rep != (Report{}) {
			j.o.Logger.Info("allpay link cancel complete", "closed", rep.Closed, "paid", rep.Paid, "unknown", rep.Unknown,
				"paying", rep.Paying, "failed", rep.Failed, "gave_up", rep.GaveUp, "skipped", rep.Skipped)
		}
		if j.o.Scheduler != nil {
			if serr := j.o.Scheduler.ScheduleNext(context.WithoutCancel(ctx), j.o.Now().Add(j.o.Interval)); serr != nil {
				return fmt.Errorf("allpaylinkcancel: schedule next pass: %w", serr)
			}
		}
		return nil
	}
}
