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
	// lettersWaitingAttempts: failed attempts after which a letter that is
	// still queued counts as waiting.
	lettersWaitingAttempts = 4
	// lettersWaitingMin letters must wait before anybody is told: one or two
	// can be a slow mailbox of the recipient.
	lettersWaitingMin = 3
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
// or running row. The worker queues such a job again within minutes, so an
// alert that comes back means its runs keep dying.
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
				Details:     map[string]any{"job_type": jt, "action": "arena-worker queues it again within 5 minutes; if this repeats, read its dead letters"},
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

// checkLettersWaiting alerts while several letters keep failing: they are
// still queued, so nothing is lost yet and the mail server can be repaired.
// The jobs of one order's tickets are one letter.
func (r *runner) checkLettersWaiting(ctx context.Context) error {
	const title = "letters are waiting to be sent"
	var waiting int64
	var oldest *time.Time
	if len(r.letterJobTypes) > 0 {
		if err := r.pool.QueryRow(ctx, `
			SELECT count(DISTINCT w.job_type || '|' || COALESCE(t.order_id::text || '|' || dj.recipient_email, w.payload::text)),
			       min(w.created_at)
			  FROM (SELECT job_type, payload, created_at,
			               CASE WHEN payload->>'ticket_id' ~ '^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$'
			                    THEN (payload->>'ticket_id')::uuid END AS ticket_id
			          FROM worker_jobs
			         WHERE status = 'pending' AND attempts >= $2 AND job_type = ANY($1)) w
			  LEFT JOIN tickets t ON t.id = w.ticket_id
			  LEFT JOIN delivery_jobs dj ON dj.ticket_id = t.id`,
			r.letterJobTypes, lettersWaitingAttempts).Scan(&waiting, &oldest); err != nil {
			return fmt.Errorf("letters waiting: %w", err)
		}
	}
	var current []AlertInput
	if waiting >= lettersWaitingMin && oldest != nil {
		current = append(current, AlertInput{
			Fingerprint: fpLettersWaiting + ":mail",
			Severity:    "critical",
			Title:       fmt.Sprintf("%d %s", waiting, title),
			Details: map[string]any{
				"oldest_waits":             r.clk.Now().Sub(*oldest).Round(time.Minute).String(),
				"failed_attempts_at_least": lettersWaitingAttempts,
			},
		})
	}
	return r.engine.Sync(ctx, fpLettersWaiting, current, func(string) string { return title })
}
