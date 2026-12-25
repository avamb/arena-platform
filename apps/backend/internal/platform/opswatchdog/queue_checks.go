package opswatchdog

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Checks of the background queues themselves: is the outbox moving, does every
// periodic job still have a next run, are letters piling up.
const (
	// outboxStalledAfter is how long an outbox_events row may be due without
	// anybody taking it. The backlog check needs outboxBacklogThreshold rows,
	// which a quiet shop collects in days.
	outboxStalledAfter = 10 * time.Minute
	// lettersWaitingAttempts: a letter job with this many failed attempts that
	// is still queued means mail is not going out.
	lettersWaitingAttempts = 4
)

// Alert fingerprint prefixes of these checks.
const (
	fpOutboxStalled  = "outbox_stalled"
	fpPeriodicLost   = "periodic_job_lost"
	fpLettersWaiting = "letters_waiting"
)

// checkOutboxStalled alerts when the oldest outbox_events row that is due for
// delivery has waited too long: the dispatcher does not run. A row waiting for
// its own retry time is not due.
func (r *runner) checkOutboxStalled(ctx context.Context) error {
	now := r.clk.Now()
	var due *time.Time
	if err := r.pool.QueryRow(ctx, `
		SELECT min(GREATEST(occurred_at, next_attempt_at)) FROM outbox_events
		 WHERE processed_at IS NULL AND dead_lettered_at IS NULL
		   AND (next_attempt_at IS NULL OR next_attempt_at <= $1)`, now).Scan(&due); err != nil {
		return fmt.Errorf("outbox stalled: %w", err)
	}
	const title = "outbox events are not being delivered"
	var current []AlertInput
	if due != nil && now.Sub(*due) > outboxStalledAfter {
		current = append(current, AlertInput{
			Fingerprint: fpOutboxStalled + ":oldest",
			Severity:    "critical",
			Title:       title,
			Details: map[string]any{
				"oldest_due_at": due.UTC().Format(time.RFC3339),
				"waiting":       now.Sub(*due).Round(time.Second).String(),
			},
		})
	}
	return r.engine.Sync(ctx, fpOutboxStalled, current, func(string) string { return title })
}

// checkPeriodicJobs alerts for every expected periodic job without a pending
// or running row: nothing will ever start it again but a worker restart.
func (r *runner) checkPeriodicJobs(ctx context.Context) error {
	title := func(jobType string) string { return "periodic job " + jobType + " has no next run" }
	var current []AlertInput
	if len(r.periodicJobTypes) > 0 {
		rows, err := r.pool.Query(ctx, `
			SELECT t.job_type FROM unnest($1::text[]) AS t(job_type)
			 WHERE NOT EXISTS (SELECT 1 FROM worker_jobs j
			                    WHERE j.job_type = t.job_type AND j.status IN ('pending', 'claimed'))
			 ORDER BY 1`, r.periodicJobTypes)
		if err != nil {
			return fmt.Errorf("periodic jobs: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var jt string
			if err := rows.Scan(&jt); err != nil {
				return fmt.Errorf("periodic jobs: scan: %w", err)
			}
			current = append(current, AlertInput{
				Fingerprint: fpPeriodicLost + ":" + jt,
				Severity:    "critical",
				Title:       title(jt),
				Details:     map[string]any{"job_type": jt, "action": "restart arena-worker"},
			})
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("periodic jobs: %w", err)
		}
	}
	return r.engine.Sync(ctx, fpPeriodicLost, current, func(fp string) string {
		return title(strings.TrimPrefix(fp, fpPeriodicLost+":"))
	})
}

// checkLettersWaiting alerts while letters keep failing: they are still
// queued, so nothing is lost yet and the mail server can still be repaired.
func (r *runner) checkLettersWaiting(ctx context.Context) error {
	var waiting int64
	if len(r.letterJobTypes) > 0 {
		if err := r.pool.QueryRow(ctx, `
			SELECT count(*) FROM worker_jobs
			 WHERE status = 'pending' AND attempts >= $2 AND job_type = ANY($1)`,
			r.letterJobTypes, lettersWaitingAttempts).Scan(&waiting); err != nil {
			return fmt.Errorf("letters waiting: %w", err)
		}
	}
	var current []AlertInput
	if waiting > 0 {
		current = append(current, AlertInput{
			Fingerprint: fpLettersWaiting + ":mail",
			Severity:    "critical",
			Title:       fmt.Sprintf("mail is not going out, %d letters wait", waiting),
			Details:     map[string]any{"failed_attempts_at_least": lettersWaitingAttempts},
		})
	}
	return r.engine.Sync(ctx, fpLettersWaiting, current, func(string) string { return "mail is not going out" })
}
