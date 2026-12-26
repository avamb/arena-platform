// Package allpayrefundsweep finds refunds made in the AllPay dashboard (spec
// 08_architecture/39_allpay_payment_provider_ru.md §8, line 281).
//
// AllPay sends no refund callback and its refund method returns no refund id,
// so a refund the organizer makes in the AllPay dashboard never reaches arena
// on its own: the order stays paid, the tickets stay valid and the shop goods
// stay sold. This self-scheduling worker job (refund.allpay_dashboard_sweep,
// hourly) closes that gap. One pass:
//
//  1. Lists succeeded AllPay payment intents created in the last LookBack (30
//     days) OR whose tickets' session starts or ends after that (refunds
//     happen near the event date), in id order after the cursor the previous
//     pass left in the job payload, so every payment is visited in turn and
//     the one checked longest ago comes first.
//  2. For each, reads arena's books under the payment's lock
//     (refunds.Engine.KnownProviderRefunds): what arena knows went back
//     THROUGH ALLPAY (arena's own refunds that reached it and earlier
//     dashboard refunds; external refunds and rows that never touched AllPay
//     do not count, and neither does an arena refund AllPay's module refused
//     before sending anything). A payment with a refund call in flight or
//     without an answer is skipped: that money may be AllPay's difference.
//  3. Reads the order back from AllPay (paymentstatus, READ-ONLY: the sweep
//     never sends a refund). A refunded total above arena's (capped at the
//     payment's amount) is an unexplained dashboard refund.
//  4. Records it through the generic dashboard-refund path
//     (refunds.Engine.RecordDashboardRefundGuarded, the path a Stripe
//     dashboard refund takes) with the deterministic id
//     allpay.DashboardRefundID(order, known, refunded) and a guard that
//     re-reads the same number under the payment lock: a refund recorded
//     meanwhile makes the event stale and nothing is written. The engine
//     reads the refund back through AllPay's RefundLookup, caps it to what is
//     left of the payment (external refunds included), and the apply step
//     (hcheckout's DashboardApply) cancels the tickets of a full refund, puts
//     them under review hold for a part that matches no whole allocation (an
//     operator is alerted by refund.sweep), and the shop part follows.
//
// What cannot be compared (AllPay knows less than arena, another currency, an
// unclear status, more refunded than paid) is never guessed at: an ops alert
// (deduplicated per payment and kind) names the order and the amounts.
//
// A second pass over the same state finds arena's books equal to AllPay's
// total and changes nothing; a replay of the same id is recognised by the
// engine before any budget is touched.
package allpayrefundsweep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// JobType is the worker_jobs.job_type of the sweep. refund.sweep is the
// refund engine's own job (refunds.JobType); this one only finds AllPay
// dashboard refunds.
const JobType = "refund.allpay_dashboard_sweep"

// EventType is the NormalizedEvent.Type of a refund the sweep found.
const EventType = "allpay.dashboard_refund"

// AlertPrefix starts the fingerprint of every alert the sweep raises.
const AlertPrefix = "allpay_refund_sweep"

const (
	// DefaultInterval: spec 39 line 281 asks for an hourly sweep.
	DefaultInterval = time.Hour
	// DefaultLookBack: payments created, or with a session, this recently.
	DefaultLookBack = 30 * 24 * time.Hour
	// DefaultMaxPayments caps the AllPay reads of one pass.
	DefaultMaxPayments = 1000
	// DefaultPassTimeout keeps a pass well under the worker's 5-minute
	// stale-claim timeout, so a pass is never run twice at once.
	DefaultPassTimeout = 4 * time.Minute
	// DefaultCallTimeout bounds one AllPay read.
	DefaultCallTimeout = 15 * time.Second
	// AlertRenotify: an alert that keeps recurring is repeated this rarely.
	AlertRenotify = 24 * time.Hour
)

// Candidate is one payment the pass looks at.
type Candidate struct {
	PaymentID uuid.UUID
	OrgID     uuid.UUID
	// Account names the configuration and the mode the payment was started
	// with, " " when nobody recorded them.
	Account string
}

// Store lists the candidates with an id above after, in id order.
type Store interface {
	Candidates(ctx context.Context, since time.Time, after uuid.UUID, limit int) ([]Candidate, error)
}

// Engine is the part of the refund engine the sweep uses.
type Engine interface {
	KnownProviderRefunds(ctx context.Context, paymentID uuid.UUID, notSent []string) (refunds.KnownProviderRefunds, error)
	RecordDashboardRefundGuarded(ctx context.Context, orgID uuid.UUID, provider string, ev payments.NormalizedEvent,
		opts refunds.DashboardRecordOptions, apply refunds.DashboardApply) (refunds.DashboardRefund, error)
}

// Modules builds an organization's payment module (refunds.ModuleSource).
type Modules interface {
	Build(ctx context.Context, orgID uuid.UUID, provider string) (payments.Module, error)
}

// TotalReader is what the AllPay module offers the sweep (allpay.Adapter).
type TotalReader interface {
	RefundedTotal(ctx context.Context, orderID string) (allpay.RefundedTotal, error)
}

// Alerter raises a deduplicated ops alert (opswatchdog.AlertEngine).
type Alerter interface {
	Raise(ctx context.Context, in opswatchdog.AlertInput) error
}

// Scheduler queues the next pass, which starts after the payment id `after`.
type Scheduler interface {
	ScheduleNext(ctx context.Context, at time.Time, after uuid.UUID) error
}

// Options wires the sweep.
type Options struct {
	Store   Store
	Engine  Engine
	Modules Modules
	// Apply is the ticket side of a recorded refund (hcheckout's
	// DashboardApply). Nil records the refund row only.
	Apply     refunds.DashboardApply
	Alerts    Alerter
	Scheduler Scheduler
	Logger    *slog.Logger
	Interval  time.Duration
	LookBack  time.Duration
	// MaxPayments, PassTimeout and CallTimeout bound one pass.
	MaxPayments int
	PassTimeout time.Duration
	CallTimeout time.Duration
	Now         func() time.Time
}

// Report counts what one pass did.
type Report struct {
	Checked     int // payments read back from AllPay
	Recorded    int // dashboard refunds written
	Parked      int // written for review over an already refunded payment
	Stale       int // skipped by the guard: arena's books changed meanwhile
	Busy        int // skipped: a refund call of the payment is unsettled
	Unclear     int // not comparable; an operator is alerted
	Unconfirmed int // the engine could not read the refund back (it records that itself)
	NotFound    int // the engine did not find the payment for the event
	Failed      int // a read or a write failed; the next pass tries again
}

// Sweeper runs passes.
type Sweeper struct{ o Options }

// New fills the defaults.
func New(o Options) *Sweeper {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	if o.LookBack <= 0 {
		o.LookBack = DefaultLookBack
	}
	if o.MaxPayments <= 0 {
		o.MaxPayments = DefaultMaxPayments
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
	return &Sweeper{o: o}
}

// Run is one pass starting after the payment id `after` (uuid.Nil: from the
// beginning). next is where the following pass starts: the last payment this
// pass handled, or uuid.Nil once the list is exhausted. Only a failure to
// list the candidates is an error; a payment that fails is counted and left
// for the next round.
func (s *Sweeper) Run(ctx context.Context, after uuid.UUID) (rep Report, next uuid.UUID, err error) {
	if s.o.Store == nil || s.o.Engine == nil || s.o.Modules == nil {
		return rep, after, errors.New("allpayrefundsweep: store, engine and modules are required")
	}
	ctx, cancel := context.WithTimeout(ctx, s.o.PassTimeout)
	defer cancel()
	cands, err := s.o.Store.Candidates(ctx, s.o.Now().Add(-s.o.LookBack), after, s.o.MaxPayments)
	if err != nil {
		return rep, after, fmt.Errorf("allpayrefundsweep: list payments: %w", err)
	}
	next = after
	done := 0
	// One module per account and pass: the configuration is read once.
	type account struct {
		org     uuid.UUID
		started string
	}
	readers := map[account]TotalReader{}
	for _, c := range cands {
		if ctx.Err() != nil {
			break
		}
		key := account{c.OrgID, c.Account}
		reader, ok := readers[key]
		if !ok {
			reader = s.reader(refunds.WithPayment(ctx, c.PaymentID), c.OrgID)
			readers[key] = reader
		}
		if reader != nil {
			// The engine reads a refund it records back from the same account.
			s.one(refunds.WithPayment(ctx, c.PaymentID), c, reader, &rep)
		}
		next = c.PaymentID
		done++
	}
	if done == len(cands) && len(cands) < s.o.MaxPayments {
		next = uuid.Nil // the whole list was seen: start again from the top
	}
	return rep, next, nil
}

// reader builds the AllPay module of the payment ctx names, or nil when it
// cannot.
func (s *Sweeper) reader(ctx context.Context, orgID uuid.UUID) TotalReader {
	callCtx, cancel := context.WithTimeout(ctx, s.o.CallTimeout)
	defer cancel()
	module, err := s.o.Modules.Build(callCtx, orgID, allpay.Name)
	if err != nil {
		s.o.Logger.Warn("allpay refund sweep: the organization's AllPay module cannot be built; its payments are skipped this pass",
			"org_id", orgID.String(), "error", err.Error())
		return nil
	}
	reader, ok := module.(TotalReader)
	if !ok {
		s.o.Logger.Error("allpay refund sweep: the AllPay module cannot read an order's refunded total", "org_id", orgID.String())
		return nil
	}
	return reader
}

// Verdict kinds of decide.
const (
	verdictNothing     = "nothing"
	verdictRecord      = "record"
	verdictKnowsLess   = "allpay_knows_less"
	verdictCurrency    = "currency_differs"
	verdictOverPayment = "refunded_over_payment"
)

// verdict is what one comparison decided. An alert kind may come with a
// record (over payment: the part up to the payment is still recorded).
type verdict struct {
	record   bool
	from, to int64
	alert    string
}

// decide compares AllPay's refunded total with what arena knows went back
// through AllPay. It is pure: the arithmetic of the sweep.
//
//   - Another currency: nothing comparable, an alert.
//   - AllPay knows less than arena: an alert, nothing recorded.
//   - AllPay refunded more than the payment: `to` is clamped to the payment's
//     amount BEFORE the id is built, so the next pass finds the same state and
//     does not mint a second over-payment row for the same money; an alert.
//   - Otherwise the difference to − from is recorded, when there is one.
func decide(known, payAmount int64, payCurrency string, total allpay.RefundedTotal) verdict {
	if total.Currency != "" && !strings.EqualFold(total.Currency, payCurrency) {
		return verdict{alert: verdictCurrency}
	}
	to := total.RefundedMinor
	v := verdict{from: known}
	if to > payAmount {
		to, v.alert = payAmount, verdictOverPayment
	}
	v.to = to
	switch {
	case total.RefundedMinor < known:
		return verdict{alert: verdictKnowsLess, from: known, to: total.RefundedMinor}
	case to > known:
		v.record = true
	}
	return v
}

func (s *Sweeper) one(ctx context.Context, c Candidate, reader TotalReader, rep *Report) {
	log := s.o.Logger.With("payment_intent_id", c.PaymentID.String(), "org_id", c.OrgID.String())
	notSent := allpay.NotSentRefundCodes()
	books, err := s.o.Engine.KnownProviderRefunds(ctx, c.PaymentID, notSent)
	if err != nil {
		rep.Failed++
		log.Warn("allpay refund sweep: reading arena's refunds failed", "error", err.Error())
		return
	}
	pay := books.Payment
	if !strings.EqualFold(pay.Provider, allpay.Name) || pay.State != "succeeded" || pay.OrgID != c.OrgID {
		return
	}
	if books.Unsettled > 0 {
		// A refund call of this payment is in flight or ended without an
		// answer: AllPay's difference may be that refund. The refund engine
		// settles it first.
		rep.Busy++
		return
	}
	orderID := deref(pay.ProviderChargeRef)
	if orderID == "" {
		orderID = deref(pay.ProviderPaymentID)
	}
	if orderID == "" {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, s.o.CallTimeout)
	total, err := reader.RefundedTotal(callCtx, orderID)
	cancel()
	switch {
	case errors.Is(err, allpay.ErrOrderNotFound), errors.Is(err, allpay.ErrOrderNotPaid), errors.Is(err, allpay.ErrRefundedTotalUnclear):
		rep.Unclear++
		reason := "AllPay's answer for the order is unclear"
		switch {
		case errors.Is(err, allpay.ErrOrderNotFound):
			reason = "AllPay has no such order under this organization's API login"
		case errors.Is(err, allpay.ErrOrderNotPaid):
			reason = "AllPay reports the order unpaid"
		}
		s.alert(ctx, log, c, "unclear", "AllPay order of a paid arena payment cannot be compared", map[string]any{
			"order_id": orderID, "payment_intent_id": c.PaymentID.String(), "reason": reason,
			"arena_refunded": books.ProviderKnown, "amount": pay.Amount, "currency": pay.Currency})
		return
	case err != nil:
		rep.Failed++
		log.Warn("allpay refund sweep: reading the order from AllPay failed", "order_id", orderID, "error", err.Error())
		return
	}
	rep.Checked++
	v := decide(books.ProviderKnown, pay.Amount, pay.Currency, total)
	details := map[string]any{"order_id": orderID, "payment_intent_id": c.PaymentID.String(),
		"allpay_refunded": total.RefundedMinor, "arena_refunded": books.ProviderKnown, "amount": pay.Amount,
		"currency": pay.Currency, "allpay_currency": total.Currency}
	switch v.alert {
	case verdictCurrency:
		rep.Unclear++
		s.alert(ctx, log, c, v.alert, "AllPay holds an order in another currency than arena's payment", details)
		return
	case verdictKnowsLess:
		rep.Unclear++
		s.alert(ctx, log, c, v.alert, "AllPay reports less refunded than arena knows", details)
		return
	case verdictOverPayment:
		s.alert(ctx, log, c, v.alert, "AllPay reports more refunded than the payment; recorded up to the payment's amount", details)
	}
	if !v.record {
		return
	}
	ev := payments.NormalizedEvent{
		Kind:              payments.EventRefundUpdated,
		Type:              EventType,
		ProviderPaymentID: orderID,
		ProviderChargeRef: orderID,
		ProviderRefundID:  allpay.DashboardRefundID(orderID, v.from, v.to),
		Status:            "succeeded",
		RefundStatus:      payments.RefundSucceeded,
		AmountMinor:       v.to - v.from,
		Currency:          strings.ToUpper(pay.Currency),
	}
	res, err := s.o.Engine.RecordDashboardRefundGuarded(ctx, c.OrgID, allpay.Name, ev, refunds.DashboardRecordOptions{
		Guard:        refunds.ExpectKnownRefunds(c.PaymentID, v.from, notSent),
		NotSentCodes: notSent,
	}, s.o.Apply)
	switch {
	case err != nil:
		rep.Failed++
		log.Error("allpay refund sweep: recording a refund made in the AllPay dashboard failed; the next pass tries again",
			"order_id", orderID, "provider_refund_id", ev.ProviderRefundID, "error", err.Error())
	case res.Skipped:
		rep.Stale++
	case res.Unconfirmed:
		rep.Unconfirmed++
		log.Error("allpay refund sweep: the dashboard refund could not be read back from AllPay; the engine recorded it for an operator",
			"order_id", orderID, "provider_refund_id", ev.ProviderRefundID)
	case res.Parked:
		rep.Parked++
		log.Error("allpay refund sweep: AllPay reports a refund over an already refunded payment; recorded for review",
			"event", "allpay_dashboard_refund_over_payment", "order_id", orderID, "refund_id", res.Refund.ID.String(),
			"amount", res.Refund.Amount, "currency", res.Refund.Currency)
	case res.Created:
		rep.Recorded++
		log.Warn("allpay refund sweep: recorded a refund made in the AllPay dashboard",
			"event", "allpay_dashboard_refund", "order_id", orderID, "refund_id", res.Refund.ID.String(),
			"amount", res.Refund.Amount, "currency", res.Refund.Currency, "full", res.Full, "capped", res.Capped)
	case !res.Found:
		rep.NotFound++
		log.Warn("allpay refund sweep: the engine did not find the payment of a dashboard refund (AllPay's read-back disagreed)",
			"order_id", orderID, "provider_refund_id", ev.ProviderRefundID)
	}
}

// alert logs and raises a deduplicated ops alert: one fingerprint per payment
// and kind, repeated at most every AlertRenotify. Order and payment ids and
// amounts only, never buyer data.
func (s *Sweeper) alert(ctx context.Context, log *slog.Logger, c Candidate, kind, title string, details map[string]any) {
	log.Error("allpay refund sweep: "+title+"; an operator must check the order", "event", "allpay_refund_sweep_"+kind, "details", details)
	if s.o.Alerts == nil {
		return
	}
	if err := s.o.Alerts.Raise(ctx, opswatchdog.AlertInput{
		Fingerprint: AlertPrefix + ":" + c.PaymentID.String() + ":" + kind,
		Severity:    "high",
		Title:       title,
		Details:     details,
	}); err != nil {
		log.Warn("allpay refund sweep: raising an ops alert failed", "error", err.Error())
	}
}

// payload is the job payload: where the pass starts.
type payload struct {
	After string `json:"after,omitempty"`
}

// NewHandler returns the worker handler. It schedules the next pass exactly
// once per run, even after a failed pass, so one bad pass cannot end the
// chain; only a failed schedule is an error (the worker retries the job).
func NewHandler(o Options) func(ctx context.Context, payload []byte) error {
	s := New(o)
	return func(ctx context.Context, raw []byte) error {
		after := cursorOf(raw)
		rep, next, err := s.Run(ctx, after)
		if err != nil {
			s.o.Logger.Error("allpay refund sweep pass failed", "error", err.Error())
		} else if rep != (Report{}) {
			s.o.Logger.Info("allpay refund sweep complete", "checked", rep.Checked, "recorded", rep.Recorded,
				"parked", rep.Parked, "stale", rep.Stale, "busy", rep.Busy, "unclear", rep.Unclear,
				"unconfirmed", rep.Unconfirmed, "not_found", rep.NotFound, "failed", rep.Failed)
		}
		if s.o.Scheduler != nil {
			if serr := s.o.Scheduler.ScheduleNext(context.WithoutCancel(ctx), s.o.Now().Add(s.o.Interval), next); serr != nil {
				return fmt.Errorf("allpayrefundsweep: schedule next pass: %w", serr)
			}
		}
		return nil
	}
}

func cursorOf(raw []byte) uuid.UUID {
	var p payload
	if len(raw) == 0 || json.Unmarshal(raw, &p) != nil {
		return uuid.Nil
	}
	id, err := uuid.Parse(p.After)
	if err != nil {
		return uuid.Nil
	}
	return id
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}

// PGStore lists candidates from payment_intents.
type PGStore struct{ pool *pgxpool.Pool }

// NewPGStore returns the store.
func NewPGStore(pool *pgxpool.Pool) *PGStore { return &PGStore{pool: pool} }

// Candidates lists succeeded AllPay payments created since `since`, or whose
// order's session (or a ticket's session) starts or ends at or after it, with
// an id above after, in id order.
func (s *PGStore) Candidates(ctx context.Context, since time.Time, after uuid.UUID, limit int) ([]Candidate, error) {
	rows, err := s.pool.Query(ctx, `SELECT pi.id, pi.org_id, COALESCE(pi.provider_config_id::text, '') || ' ' || COALESCE(pi.provider_mode, '')
		FROM payment_intents pi
		WHERE pi.provider = $1 AND pi.state = 'succeeded' AND pi.id > $3
		  AND COALESCE(pi.provider_charge_ref, pi.provider_payment_id, '') <> ''
		  AND (pi.created_at > $2
		    OR EXISTS (SELECT 1 FROM orders o JOIN sessions s ON s.id = o.session_id
		               WHERE o.checkout_session_id = pi.checkout_session_id AND o.org_id = pi.org_id
		                 AND GREATEST(s.start_at, COALESCE(s.end_at, s.start_at)) >= $2)
		    OR EXISTS (SELECT 1 FROM tickets t JOIN sessions s ON s.id = t.session_id
		               WHERE t.checkout_session_id = pi.checkout_session_id
		                 AND GREATEST(s.start_at, COALESCE(s.end_at, s.start_at)) >= $2))
		ORDER BY pi.id LIMIT $4`, allpay.Name, since, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.PaymentID, &c.OrgID, &c.Account); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PGScheduler queues passes in worker_jobs.
type PGScheduler struct{ pool *pgxpool.Pool }

// NewPGScheduler returns the scheduler.
func NewPGScheduler(pool *pgxpool.Pool) *PGScheduler { return &PGScheduler{pool: pool} }

// ScheduleNext inserts the next pass, carrying the cursor, unless one is
// already pending, so a re-run pass never grows a second chain.
func (s *PGScheduler) ScheduleNext(ctx context.Context, at time.Time, after uuid.UUID) error {
	p := payload{}
	if after != uuid.Nil {
		p.After = after.String()
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
		SELECT $1, $3::jsonb, 3, 'pending', $2
		WHERE NOT EXISTS (SELECT 1 FROM worker_jobs WHERE job_type = $1 AND status = 'pending')`, JobType, at, string(raw)); err != nil {
		return fmt.Errorf("allpayrefundsweep: schedule next pass: %w", err)
	}
	return nil
}

// ScheduleInitialJob seeds the first pass at start-up unless one is pending
// or running.
func ScheduleInitialJob(ctx context.Context, pool *pgxpool.Pool) error {
	var n int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND status IN ('pending', 'claimed')`,
		JobType).Scan(&n); err != nil {
		return fmt.Errorf("allpayrefundsweep: check initial job: %w", err)
	}
	if n > 0 {
		return nil
	}
	if _, err := pool.Exec(ctx, `INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
		VALUES ($1, '{}', 3, 'pending', now())`, JobType); err != nil {
		return fmt.Errorf("allpayrefundsweep: enqueue initial job: %w", err)
	}
	return nil
}
