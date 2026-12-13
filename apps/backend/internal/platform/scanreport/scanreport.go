// Package scanreport is the worker job that tells an organization's sales
// chats how a date went at the door (spec 69 MA-1B): entered of total, by
// category and by gate, double entries and offline records. It runs two hours
// after the end of the date (the names cutoff of the app), looks back 48
// hours, claims each date once (sales_notification_deliveries key
// scanreport:<session>) and never runs in a request path.
package scanreport

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesnotify"
)

// JobType is the self-scheduling worker job.
const JobType = "scanner.session_report"

// DefaultInterval is how often the job looks at the clock.
const DefaultInterval = 5 * time.Minute

// batch bounds the dates one pass reports.
const batch = 50

// Announcer posts a report; salesnotify.Dispatcher implements it.
type Announcer interface {
	AnnounceSessionReport(ctx context.Context, r salesnotify.SessionReport) int
	// SessionReportsEnabled is false without a Telegram sender: the job then
	// selects and collects nothing.
	SessionReportsEnabled() bool
}

// Options configures the job.
type Options struct {
	Pool      *pgxpool.Pool
	Announcer Announcer
	Logger    *slog.Logger
	Interval  time.Duration
}

// Job is the worker job.
type Job struct {
	pool     *pgxpool.Pool
	ann      Announcer
	logger   *slog.Logger
	interval time.Duration
	// failures counts failed collections per date; after maxCollectFailures
	// the date is given up (in memory: a restart tries again).
	mu       sync.Mutex
	failures map[uuid.UUID]int
}

// maxCollectFailures is how many times a date whose numbers cannot be read is
// tried before it is left alone.
const maxCollectFailures = 3

// New builds the job.
func New(o Options) *Job {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	return &Job{pool: o.Pool, ann: o.Announcer, logger: o.Logger, interval: o.Interval, failures: map[uuid.UUID]int{}}
}

// ScheduleInitialJob seeds the queue once at worker start.
func ScheduleInitialJob(ctx context.Context, pool *pgxpool.Pool) error {
	var cnt int64
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM worker_jobs
		 WHERE job_type = $1 AND status IN ('pending', 'claimed')`, JobType).Scan(&cnt); err != nil {
		return fmt.Errorf("scanreport: check initial job: %w", err)
	}
	if cnt > 0 {
		return nil
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
		VALUES ($1, '{}', 3, 'pending', now())`, JobType); err != nil {
		return fmt.Errorf("scanreport: enqueue initial job: %w", err)
	}
	return nil
}

// Handler is the worker handler. The next run is queued BEFORE the work, so a
// failing pass never ends the chain.
func (j *Job) Handler() func(ctx context.Context, payload []byte) error {
	return func(ctx context.Context, _ []byte) error {
		if err := j.scheduleNext(ctx, time.Now().Add(j.interval)); err != nil {
			return err
		}
		n, err := j.RunOnce(ctx, time.Now().UTC())
		if err != nil {
			j.logger.Warn("scanner session report failed", slog.String("error", err.Error()))
		}
		if n > 0 {
			j.logger.Info("scanner session report", slog.Int("reports", n))
		}
		return nil
	}
}

func (j *Job) scheduleNext(ctx context.Context, at time.Time) error {
	tx, err := j.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("scanreport: schedule next run: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, JobType); err != nil {
		return fmt.Errorf("scanreport: schedule next run: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
		SELECT $1, '{}', 3, 'pending', $2
		WHERE NOT EXISTS (SELECT 1 FROM worker_jobs WHERE job_type = $1 AND status = 'pending')`,
		JobType, at); err != nil {
		return fmt.Errorf("scanreport: schedule next run: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("scanreport: schedule next run: %w", err)
	}
	return nil
}

// RunOnce reports every due date at now and answers how many reports went to
// at least one chat.
func (j *Job) RunOnce(ctx context.Context, now time.Time) (int, error) {
	if j.ann == nil || !j.ann.SessionReportsEnabled() {
		return 0, nil
	}
	q := gen.New(j.pool)
	cs, err := q.ListScanReportCandidates(ctx, now, batch)
	if err != nil {
		return 0, err
	}
	sent := 0
	var firstErr error
	for _, c := range cs {
		if j.gaveUp(c.SessionID) {
			continue
		}
		r, err := Collect(ctx, q, c)
		if err != nil {
			j.noteFailure(c.SessionID, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if j.ann.AnnounceSessionReport(ctx, r) > 0 {
			sent++
		}
	}
	return sent, firstErr
}

func (j *Job) gaveUp(id uuid.UUID) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.failures[id] >= maxCollectFailures
}

func (j *Job) noteFailure(id uuid.UUID, err error) {
	j.mu.Lock()
	j.failures[id]++
	n := j.failures[id]
	j.mu.Unlock()
	if n >= maxCollectFailures {
		j.logger.Error("scanner session report given up", slog.String("session_id", id.String()), slog.String("error", err.Error()))
	}
}

// Collect gathers the numbers of one date.
func Collect(ctx context.Context, q *gen.Queries, c gen.ScanReportCandidate) (salesnotify.SessionReport, error) {
	r := salesnotify.SessionReport{
		SessionID: c.SessionID.String(), OrgID: c.OrgID.String(), OrgName: c.OrgName,
		EventName: c.EventName, VenueName: c.VenueName, StartAt: c.StartAt, TimeZone: c.TimeZone,
	}
	cats, err := q.ScanReportByCategory(ctx, c.SessionID)
	if err != nil {
		return r, fmt.Errorf("scanreport: categories: %w", err)
	}
	for _, l := range cats {
		r.Categories = append(r.Categories, salesnotify.ReportCount{Name: l.Name, Entered: l.Entered, Total: l.Total})
		r.Entered += l.Entered
		r.Total += l.Total
	}
	gates, err := q.ScanReportByGate(ctx, c.OrgID, c.SessionID)
	if err != nil {
		return r, fmt.Errorf("scanreport: gates: %w", err)
	}
	for _, l := range gates {
		r.Gates = append(r.Gates, salesnotify.ReportCount{Name: l.Name, Entered: l.Entered})
	}
	if r.Conflicts, r.OfflineRecords, err = q.ScanReportFlags(ctx, c.OrgID, c.SessionID); err != nil {
		return r, fmt.Errorf("scanreport: flags: %w", err)
	}
	return r, nil
}
