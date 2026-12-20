// Package allpayreconcile compares AllPay's own list of money movements with
// arena's books and tells an operator what arena does not know (spec
// 08_architecture/39_allpay_payment_provider_ru.md §8).
//
// AllPay announces payments and chargebacks by webhook and refunds not at all,
// so a lost webhook or a refund made in the AllPay dashboard leaves arena's
// books wrong. The self-scheduling worker job payment.allpay_reconcile
// (hourly) reads gettransactions for every usable AllPay configuration and:
//
//  1. Stores the movements of arena's own payments in provider_transactions.
//     The same API login may serve the organizer's other site or another
//     organization: a movement whose order is not a payment of the
//     configuration's organization is counted, never stored.
//  2. Compares each one with arena (judge.go).
//  3. Alerts the ops chat ONCE about each movement arena cannot explain. The
//     movements of a test configuration are stored and compared without an
//     alert.
//  4. Alerts the ops chat, at most daily, while something stands in the way
//     (standing.go): a live configuration whose login is in test mode at
//     AllPay (no buyer can pay), and a configuration no window of which was
//     read completely for StalledAfter.
//
// The job is READ-ONLY towards AllPay (gettransactions, and checkkeys once per
// live configuration and pass, are the only methods it can call, see Lister)
// and informational in arena: it writes its own two
// tables and ops_alerts, never a refund, dispute, payment, order or ticket,
// and takes no payment lock. Recording a dashboard refund is the work of
// refund.allpay_dashboard_sweep (internal/platform/allpayrefundsweep).
//
// # Reading
//
// The first pass reads the last 31 days; later ones start 3 days before the
// last day read completely, so a late row is still seen. A window is at most
// 31 days. The cursor moves only when every page of a window was received and
// the number of rows equals AllPay's total_n; otherwise the window is read
// again from its first page. A window larger than one pass may read is
// continued at its next page by the next pass.
//
// At most RequestsPerMinute requests a minute go out per API LOGIN (two
// configurations may share one; AllPay allows 30). The job never waits for the
// limit, so it never holds the worker idle: what does not fit is left for the
// next pass.
//
// The worker runs one job at a time, so an AllPay that hangs must not keep it:
// a pass takes at most PassTimeout, and after silentLimit configurations in a
// row without an answer no other one is read in that pass. The configuration
// read (or tried) longest ago goes first, so the next pass starts with the
// ones this pass left out.
//
// A row of another site that cannot be read is counted and skipped. A row of
// arena's own payment whose id, type, time, amount or currency cannot be read
// stops the window: it is never stored as something else.
package allpayreconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
)

// JobType is the worker_jobs.job_type of the job.
const JobType = "payment.allpay_reconcile"

// AlertPrefix starts the fingerprint of every alert of the job.
const AlertPrefix = "allpay_reconcile"

const (
	// DefaultInterval is the pause between passes.
	DefaultInterval = time.Hour
	// DefaultPassTimeout bounds a pass: the worker does nothing else
	// meanwhile, not even issuing tickets.
	DefaultPassTimeout = time.Minute
	// DefaultReadTimeout bounds the reading of one configuration, so a slow
	// one cannot use up the pass.
	DefaultReadTimeout = 20 * time.Second
	// DefaultCallTimeout bounds one AllPay call.
	DefaultCallTimeout = 8 * time.Second
	// silentLimit configurations in a row without an answer end the reading
	// of a pass: AllPay is down, not one login.
	silentLimit = 2
	// RequestsPerMinute per API login; AllPay allows 30.
	RequestsPerMinute = 25
	// OverlapDays are read again before the last complete day.
	OverlapDays = 3
	// DefaultGrace is how long a payment or a chargeback may be unknown to
	// arena before that is a finding (its webhook may be on the way).
	DefaultGrace = 30 * time.Minute

	// AlertRenotify makes the alert engine send each alert once: longer than
	// anything lives. The job itself stops at provider_transactions.alerted_at.
	AlertRenotify = 100 * 365 * 24 * time.Hour

	judgeBatch   = 200
	maxLastError = 480 // runes; the column allows 500
	// saveTimeout bounds storing the progress, also when the pass has just
	// run out of time: without it the configuration would keep its place at
	// the head of the queue.
	saveTimeout = 5 * time.Second
)

// Config is one usable AllPay configuration with its cursor.
type Config struct {
	ID      uuid.UUID
	OrgID   uuid.UUID
	Mode    string
	Secrets map[string]string
	Cursor  Cursor
	// CompleteAt is when a window was last read completely, or when the
	// configuration was first read if none ever was; zero before that.
	CompleteAt time.Time
	// LastError is why the last read stopped; "" when it did not fail.
	LastError string
}

// Cursor is how far a configuration was read. Days are midnight UTC of the
// Israel calendar day (allpay.IsraelDay); a zero day is "none".
type Cursor struct {
	SyncedThrough time.Time
	// WindowFrom..WindowTo is the window being read, NextPage the page to read
	// next and WindowRows the rows received from it so far.
	WindowFrom, WindowTo time.Time
	NextPage             int
	WindowRows           int
}

// restart drops the window being read; the next one is computed from
// SyncedThrough.
func (c *Cursor) restart() {
	c.WindowFrom, c.WindowTo, c.NextPage, c.WindowRows = time.Time{}, time.Time{}, 1, 0
}

// Store is the job's own tables and its reads of arena's books.
type Store interface {
	// Configs lists active, fully configured, not deleted AllPay
	// configurations, the one read longest ago first.
	Configs(ctx context.Context) ([]Config, error)
	// SaveRows stores the rows whose order is an AllPay payment of the
	// configuration's organization and returns how many those were.
	SaveRows(ctx context.Context, cfg Config, rows []allpay.Transaction, at time.Time) (int, error)
	// OwnOrders returns those of refs that are AllPay payments of the
	// configuration's organization.
	OwnOrders(ctx context.Context, cfg Config, refs []string) (map[string]bool, error)
	// SaveCursor stores the progress; lastErr "" clears the last error,
	// complete says that a window was just read completely.
	SaveCursor(ctx context.Context, configID uuid.UUID, c Cursor, at time.Time, complete bool, lastErr string) error
	// OpenPayments lists, in id order after `after`, the payments with a row
	// still to be judged or reported.
	OpenPayments(ctx context.Context, configID, after uuid.UUID, limit int) ([]uuid.UUID, error)
	// Payments loads what arena knows about the payments, with their rows of
	// this configuration.
	Payments(ctx context.Context, configID uuid.UUID, ids []uuid.UUID) ([]Payment, error)
	SaveFindings(ctx context.Context, findings []Finding) error
	MarkAlerted(ctx context.Context, rowID uuid.UUID, at time.Time) error
}

// Lister is the ONLY thing the job can do with AllPay; both methods read.
type Lister interface {
	// LoginInTestMode is checkkeys: whether the login's Test mode switch is on.
	LoginInTestMode(ctx context.Context) (bool, error)
	// ListTransactions is gettransactions.
	ListTransactions(ctx context.Context, from, to time.Time, page int) (allpay.TransactionPage, error)
}

// Alerter sends one deduplicated ops alert and says whether it was delivered.
type Alerter interface {
	BeginPass()
	Deliver(ctx context.Context, in opswatchdog.AlertInput) (delivered bool, err error)
}

// EngineAlerts is the Alerter over the ops watchdog's alert engine.
type EngineAlerts struct{ Engine *opswatchdog.AlertEngine }

// BeginPass allows sending again after a failed send of an earlier pass.
func (a EngineAlerts) BeginPass() { a.Engine.BeginPass() }

// Deliver raises the alert. Raise swallows a failed send, so the delivery is
// read back from the alert's own row: last_notified_at is set only once the
// message was accepted.
func (a EngineAlerts) Deliver(ctx context.Context, in opswatchdog.AlertInput) (bool, error) {
	if err := a.Engine.Raise(ctx, in); err != nil {
		return false, err
	}
	row, err := a.Engine.Store.Get(ctx, in.Fingerprint)
	if err != nil {
		return false, err
	}
	return row != nil && row.LastNotifiedAt != nil, nil
}

// Scheduler queues the next pass.
type Scheduler interface {
	ScheduleNext(ctx context.Context, at time.Time) error
}

// Options wires the job.
type Options struct {
	Store  Store
	Lister func(cfg Config) Lister
	Alerts Alerter
	// Standing raises and resolves the alerts about a configuration.
	Standing  StandingAlerter
	Scheduler Scheduler
	Logger    *slog.Logger
	Interval  time.Duration
	// PassTimeout, ReadTimeout and CallTimeout bound one pass, one
	// configuration's reading and one request.
	PassTimeout time.Duration
	ReadTimeout time.Duration
	CallTimeout time.Duration
	Grace       time.Duration
	Now         func() time.Time
}

// Report counts what one pass did.
type Report struct {
	Configs     int // configurations handled without an error
	Requests    int // gettransactions calls
	Stored      int // rows of arena's payments received
	Foreign     int // rows that are not a payment of the organization
	UnknownType int // rows of a type arena does not know; not stored
	Unreadable  int // rows of other sites that cannot be read; not stored
	Limited     int // configurations left for the next pass by the request limit
	Unread      int // configurations left for the next pass because AllPay is silent
	Failed      int // configurations whose reading or judging failed
	Pending     int // rows to be judged again
	Found       int // rows an operator must be told about
	Alerted     int // alerts delivered
	AlertFailed int // alerts not delivered; sent again next pass
}

// Reconciler runs passes. One is kept for the life of the process: it
// remembers the requests of the last minute per login.
type Reconciler struct {
	o       Options
	limiter *loginLimiter
}

// New fills the defaults.
func New(o Options) *Reconciler {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	if o.PassTimeout <= 0 {
		o.PassTimeout = DefaultPassTimeout
	}
	if o.ReadTimeout <= 0 {
		o.ReadTimeout = DefaultReadTimeout
	}
	if o.CallTimeout <= 0 {
		o.CallTimeout = DefaultCallTimeout
	}
	if o.Grace <= 0 {
		o.Grace = DefaultGrace
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Reconciler{o: o, limiter: newLoginLimiter(RequestsPerMinute, time.Minute)}
}

// Run is one pass. Only a failure to list the configurations is an error; a
// configuration that fails is counted, logged and tried again next time.
func (r *Reconciler) Run(ctx context.Context) (rep Report, err error) {
	if r.o.Store == nil || r.o.Lister == nil || r.o.Alerts == nil || r.o.Standing == nil {
		return rep, errors.New("allpayreconcile: store, lister and alerts are required")
	}
	ctx, cancel := context.WithTimeout(ctx, r.o.PassTimeout)
	defer cancel()
	r.o.Alerts.BeginPass()
	r.o.Standing.BeginPass()
	configs, err := r.o.Store.Configs(ctx)
	if err != nil {
		return rep, fmt.Errorf("allpayreconcile: list configurations: %w", err)
	}
	blocked := map[string]bool{} // logins AllPay answered 429 for in this pass
	silent := 0                  // configurations in a row without an answer
	for _, cfg := range configs {
		if ctx.Err() != nil {
			break
		}
		log := r.o.Logger.With("config_id", cfg.ID.String(), "org_id", cfg.OrgID.String())
		var (
			got     readResult
			readErr error
		)
		if silent < silentLimit {
			got, readErr = r.read(ctx, cfg, blocked, &rep, log)
			if got.silent {
				silent++
			} else {
				silent = 0
			}
			if silent == silentLimit {
				log.Warn("allpay reconcile: AllPay does not answer; the other configurations are read in the next pass")
			}
		} else {
			rep.Unread++
		}
		// What is already stored is judged even when the reading failed: a
		// pending row and an undelivered alert must not wait for AllPay.
		judgeErr := r.judge(ctx, cfg, &rep, log)
		if judgeErr != nil {
			log.Error("allpay reconcile: comparing the stored transactions failed; the next pass tries again", "error", judgeErr.Error())
		}
		r.reportMode(ctx, cfg, got.testMode, log)
		r.reportStalled(ctx, cfg, got, readErr, log)
		if readErr != nil || judgeErr != nil {
			rep.Failed++
		} else {
			rep.Configs++
		}
	}
	return rep, nil
}

// readResult is what one configuration's reading learned besides its error.
type readResult struct {
	// complete: at least one window was read completely.
	complete bool
	// silent: the last call got no answer (network, timeout, 5xx).
	silent bool
	// testMode is what AllPay said about the login of a live configuration;
	// nil when it was not asked or did not say.
	testMode *bool
}

// unanswered reports a call that says nothing about the login: no usable
// answer arrived. A 429 and an AllPay error code are answers.
func unanswered(err error) bool {
	return errors.Is(err, payments.ErrProviderUnreachable) && !isRateLimited(err)
}

func isRateLimited(err error) bool {
	var limited *payments.RateLimitedError
	return errors.As(err, &limited)
}

// cleanError is the text the column and a message take: no e-mail address,
// valid UTF-8, no NUL, bounded.
func cleanError(err error) string {
	s := strings.ReplaceAll(strings.ToValidUTF8(err.Error(), "?"), "\x00", " ")
	return opsalert.Truncate(strings.TrimSpace(opsalert.ScrubEmails(s)), maxLastError)
}

// read reads the configuration's windows up to today, as far as the request
// limit and the time allow. A returned error was already logged and stored.
func (r *Reconciler) read(ctx context.Context, cfg Config, blocked map[string]bool, rep *Report, log *slog.Logger) (res readResult, err error) {
	readCtx, cancel := context.WithTimeout(ctx, r.o.ReadTimeout)
	defer cancel()
	login := cfg.Secrets[allpay.SecretMerchantID]
	lister := r.o.Lister(cfg)
	today := allpay.IsraelDay(r.o.Now())
	cur := cfg.Cursor
	save := func(complete bool, lastErr string) error {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
		defer cancel()
		err := r.o.Store.SaveCursor(saveCtx, cfg.ID, cur, r.o.Now(), complete, lastErr)
		if err != nil {
			log.Warn("allpay reconcile: storing the cursor failed; the next pass reads the window again", "error", err.Error())
		}
		return err
	}
	fail := func(cause error) (readResult, error) {
		text := cleanError(cause)
		log.Warn("allpay reconcile: reading AllPay's transactions stopped; the next pass continues", "error", text)
		_ = save(false, text)
		if isRateLimited(cause) {
			blocked[login] = true
		}
		// A configuration that used up its own time was being answered.
		res.silent = unanswered(cause) && readCtx.Err() == nil
		return res, cause
	}
	if cfg.Mode == configModeLive && !blocked[login] {
		test, err := r.askMode(readCtx, lister)
		switch {
		case err == nil:
			res.testMode = &test
		case errors.Is(err, payments.ErrProviderUnreachable): // a 429 too
			return fail(err)
		default:
			// A refusal says nothing about the mode; the reading below meets
			// and stores its own.
			log.Warn("allpay reconcile: AllPay refused to tell the mode of the login", "error", cleanError(err))
		}
	}
	// Ids of the window received in this pass: a row that moved to another
	// page between two requests must not be counted twice.
	seen := map[string]bool{}
	for {
		if cur.WindowTo.IsZero() {
			cur.restart()
			cur.WindowFrom, cur.WindowTo = nextWindow(cur.SyncedThrough, today)
			clear(seen)
		}
		if readCtx.Err() != nil {
			return res, nil // out of time: the stored cursor continues next pass
		}
		if blocked[login] || !r.limiter.allow(login, r.o.Now()) {
			rep.Limited++
			log.Info("allpay reconcile: the request limit of the API login is used up; the next pass continues",
				"window_from", day(cur.WindowFrom), "window_to", day(cur.WindowTo), "page", cur.NextPage)
			return res, nil
		}
		page, err := r.request(readCtx, lister, cur)
		rep.Requests++
		if err != nil {
			return fail(err)
		}
		if err := r.store(ctx, cfg, page.Transactions, rep, log); err != nil {
			return fail(err)
		}
		for _, tx := range page.Transactions {
			// A row without a readable id cannot be recognised again: counted.
			if tx.ID == "" || !seen[tx.ID] {
				seen[tx.ID] = true
				cur.WindowRows++
			}
		}
		if page.NextPage != 0 {
			cur.NextPage = page.NextPage
			if err := save(false, ""); err != nil {
				return res, err
			}
			continue
		}
		from, to, received := cur.WindowFrom, cur.WindowTo, cur.WindowRows
		cur.restart()
		if received != page.Total {
			// The cursor stays: the window is read again from its first page.
			return fail(fmt.Errorf("allpayreconcile: window %s..%s is incomplete: %d transactions received, AllPay counts %d",
				day(from), day(to), received, page.Total))
		}
		if to.After(cur.SyncedThrough) {
			cur.SyncedThrough = to
		}
		if err := save(true, ""); err != nil {
			return res, err
		}
		res.complete = true
		if !to.Before(today) {
			return res, nil
		}
	}
}

func (r *Reconciler) askMode(ctx context.Context, lister Lister) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, r.o.CallTimeout)
	defer cancel()
	return lister.LoginInTestMode(ctx)
}

func (r *Reconciler) request(ctx context.Context, lister Lister, cur Cursor) (allpay.TransactionPage, error) {
	ctx, cancel := context.WithTimeout(ctx, r.o.CallTimeout)
	defer cancel()
	return lister.ListTransactions(ctx, cur.WindowFrom, cur.WindowTo, cur.NextPage)
}

func (r *Reconciler) store(ctx context.Context, cfg Config, txs []allpay.Transaction, rep *Report, log *slog.Logger) error {
	if err := r.refuseUnreadable(ctx, cfg, txs, rep, log); err != nil {
		return err
	}
	known := make([]allpay.Transaction, 0, len(txs))
	for _, tx := range txs {
		if tx.Problem != "" {
			continue
		}
		switch tx.Type {
		case allpay.TransactionPayment, allpay.TransactionRefund, allpay.TransactionChargeback, allpay.TransactionChargebackRevert:
			known = append(known, tx)
		default:
			rep.UnknownType++
			log.Error("allpay reconcile: AllPay lists a transaction of a type arena does not know; it is not stored",
				"event", "allpay_reconcile_unknown_type", "type", tx.Type, "allpay_transaction_id", tx.ID)
		}
	}
	if len(known) == 0 {
		return nil
	}
	stored, err := r.o.Store.SaveRows(ctx, cfg, known, r.o.Now())
	if err != nil {
		return err
	}
	rep.Stored += stored
	rep.Foreign += len(known) - stored
	return nil
}

// refuseUnreadable is an error when a row of arena's own payment cannot be read
// exactly. The other unreadable rows belong to another site on the same login
// and are only counted; a row that names no order is one of them, because
// arena gives every payment its order id.
func (r *Reconciler) refuseUnreadable(ctx context.Context, cfg Config, txs []allpay.Transaction, rep *Report, log *slog.Logger) error {
	var refs []string
	bad := 0
	for _, tx := range txs {
		if tx.Problem != "" {
			bad++
			refs = append(refs, tx.OrderID)
		}
	}
	if bad == 0 {
		return nil
	}
	own, err := r.o.Store.OwnOrders(ctx, cfg, refs)
	if err != nil {
		return err
	}
	for _, tx := range txs {
		if tx.Problem != "" && own[tx.OrderID] {
			return fmt.Errorf("%w: transaction %q of order %s: %s", allpay.ErrTransactionsUnreadable, tx.ID, tx.OrderID, tx.Problem)
		}
	}
	rep.Unreadable += bad
	log.Warn("allpay reconcile: rows that are not arena's cannot be read; they are skipped", "rows", bad)
	return nil
}

// nextWindow is the next window to read: from OverlapDays before the last
// complete day (or the last 31 days when there is none), at most 31 days, not
// past today.
func nextWindow(synced, today time.Time) (from, to time.Time) {
	from = today.AddDate(0, 0, -(allpay.MaxTransactionDays - 1))
	if !synced.IsZero() {
		from = synced.AddDate(0, 0, -OverlapDays)
	}
	if from.After(today) { // a clock that went back
		from = today
	}
	to = from.AddDate(0, 0, allpay.MaxTransactionDays-1)
	if to.After(today) {
		to = today
	}
	return from, to
}

// judge compares the configuration's open rows with arena's books and reports
// what must be reported.
func (r *Reconciler) judge(ctx context.Context, cfg Config, rep *Report, log *slog.Logger) error {
	after := uuid.Nil
	for {
		ids, err := r.o.Store.OpenPayments(ctx, cfg.ID, after, judgeBatch)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		after = ids[len(ids)-1]
		list, err := r.o.Store.Payments(ctx, cfg.ID, ids)
		if err != nil {
			return err
		}
		findings := make([][]Finding, len(list))
		var changed []Finding
		for i, p := range list {
			findings[i] = judge(p, cfg.Mode, r.o.Grace, r.o.Now())
			for _, f := range findings[i] {
				if f.Finding != f.Row.Finding || f.Reason != f.Row.Reason {
					changed = append(changed, f)
				}
				if f.Finding == FindingPending {
					rep.Pending++
				}
			}
		}
		if len(changed) > 0 {
			if err := r.o.Store.SaveFindings(ctx, changed); err != nil {
				return err
			}
		}
		for i, p := range list {
			for _, f := range findings[i] {
				if f.needsAlert() && cfg.Mode == configModeLive {
					rep.Found++
					r.alert(ctx, p, f, findings[i], rep, log)
				}
			}
		}
	}
}

// alert reports one row and marks it only when the message was delivered.
func (r *Reconciler) alert(ctx context.Context, p Payment, f Finding, all []Finding, rep *Report, log *slog.Logger) {
	in := alertFor(p, f, all)
	log.Warn("allpay reconcile: "+in.Title, "event", "allpay_reconcile_"+f.Finding, "reason", f.Reason,
		"type", f.Row.Type, "allpay_transaction_id", f.Row.TxID, "payment_intent_id", p.ID.String(),
		"amount", f.Row.AmountMinor, "currency", f.Row.Currency)
	delivered, err := r.o.Alerts.Deliver(ctx, in)
	if err != nil || !delivered {
		rep.AlertFailed++
		text := "the message was not delivered"
		if err != nil {
			text = err.Error()
		}
		log.Warn("allpay reconcile: an alert was not delivered; the next pass sends it again",
			"allpay_transaction_id", f.Row.TxID, "error", text)
		return
	}
	rep.Alerted++
	if err := r.o.Store.MarkAlerted(ctx, f.Row.ID, r.o.Now()); err != nil {
		// The alert's own row remembers the delivery, so no second message.
		log.Warn("allpay reconcile: marking an alerted transaction failed", "allpay_transaction_id", f.Row.TxID, "error", err.Error())
	}
}

// alertFor is the message: ids, order number, amounts, type and date. Never
// buyer data. The fingerprint names the organization and AllPay's transaction,
// not the configuration: a movement is one message, also when the organization
// files the same login again under a new configuration.
func alertFor(p Payment, f Finding, all []Finding) opswatchdog.AlertInput {
	d := map[string]any{
		"type":                  f.Row.Type,
		"amount":                opsalert.FormatMinorUnits(f.Row.AmountMinor, f.Row.Currency),
		"date":                  f.Row.OccurredAt.UTC().Format(time.RFC3339),
		"allpay_transaction_id": f.Row.TxID,
		"allpay_order_id":       p.OrderRef,
		"payment_intent_id":     p.ID.String(),
		"org_id":                p.OrgID.String(),
		"arena_payment":         p.State + ", " + opsalert.FormatMinorUnits(p.Amount, p.Currency),
	}
	if p.OrderNumber != 0 {
		d["arena_order"] = strconv.FormatInt(p.OrderNumber, 10)
	}
	if p.ShopOrderNumber != 0 {
		d["arena_shop_order"] = strconv.FormatInt(p.ShopOrderNumber, 10)
	}
	var title string
	switch f.Row.Type {
	case allpay.TransactionRefund:
		title = "Refund made in the AllPay dashboard"
		d["recorded_in_arena"] = dashboardRecorded(p, all)
	case allpay.TransactionChargeback:
		title = "AllPay chargeback"
		d["dispute_in_arena"] = disputeText(p.Dispute, f.Reason, "the chargeback webhook did not arrive")
	case allpay.TransactionChargebackRevert:
		title = "AllPay chargeback reversed"
		d["dispute_in_arena"] = disputeText(p.Dispute, f.Reason, "the reversal webhook did not arrive")
	default:
		title = paymentTitle(f.Reason)
		d["reason"] = f.Reason
	}
	return opswatchdog.AlertInput{
		Fingerprint: AlertPrefix + ":" + p.OrgID.String() + ":" + f.Row.TxID,
		Severity:    "high",
		Title:       title,
		Details:     d,
	}
}

func disputeText(d *Dispute, reason, missing string) string {
	switch {
	case d == nil:
		return "no, " + missing
	case reason == ReasonDisputeRecorded:
		return "yes, " + d.ID.String() + " (" + d.State + ")"
	}
	return d.ID.String() + " (" + d.State + "), but " + missing
}

// NewHandler returns the worker handler. It schedules the next pass exactly
// once per run, even after a failed pass, so one bad pass cannot end the
// chain; only a failed schedule is an error (the worker retries the job).
func NewHandler(o Options) func(ctx context.Context, payload []byte) error {
	r := New(o)
	return func(ctx context.Context, _ []byte) error {
		rep, err := r.Run(ctx)
		if err != nil {
			r.o.Logger.Error("allpay reconcile pass failed", "error", err.Error())
		} else if rep != (Report{}) {
			r.o.Logger.Info("allpay reconcile complete", "configs", rep.Configs, "requests", rep.Requests,
				"stored", rep.Stored, "foreign", rep.Foreign, "unknown_type", rep.UnknownType, "unreadable", rep.Unreadable,
				"limited", rep.Limited, "unread", rep.Unread,
				"failed", rep.Failed, "pending", rep.Pending, "found", rep.Found, "alerted", rep.Alerted,
				"alert_failed", rep.AlertFailed)
		}
		if r.o.Scheduler != nil {
			if serr := r.o.Scheduler.ScheduleNext(context.WithoutCancel(ctx), r.o.Now().Add(r.o.Interval)); serr != nil {
				return fmt.Errorf("allpayreconcile: schedule next pass: %w", serr)
			}
		}
		return nil
	}
}

func day(t time.Time) string {
	return t.Format("2006-01-02") // allow:timeformat — a calendar day in a log line
}
