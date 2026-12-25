// redeliver.go: ticket.redeliver_sweep queues again the ticket letters nobody
// is going to send.
//
// A ticket.deliver job gives up after worker.LetterMaxAttempts (about an hour)
// and leaves its delivery_jobs row 'pending'; before this sweep a longer mail
// outage lost such letters for good. The sweep looks only at rows that are
// still 'pending', so a letter that was accepted ('sent'), refused for good or
// left without an answer ('failed'), or is being sent ('processing') is never
// touched.
package delivery

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// JobTypeRedeliverSweep is the worker_jobs.job_type of the sweep.
const JobTypeRedeliverSweep = "ticket.redeliver_sweep"

const (
	// RedeliverInterval is the gap between passes.
	RedeliverInterval = 10 * time.Minute
	// redeliverAfter is how old a letter must be, and how long the sweep
	// waits after the letter's last job was queued.
	redeliverAfter = time.Hour
	// redeliverUntil: an older letter is left to people.
	redeliverUntil = 48 * time.Hour
	// redeliverMax is how often the sweep queues one letter.
	redeliverMax = 2
	// redeliverBatch caps the letters of one pass.
	redeliverBatch = 100
)

// noAnswerRe matches the failure of a job, recorded by the worker before
// 2026-12-25, whose message was handed over and got no 4xx or 5xx answer: the
// buyer may have that letter. Such a failure is permanent since then.
const noAnswerRe = `smtp: final DATA response: (?![45][0-9]{2}( |$))`

// redeliverKey counts, in the payload of a job this sweep queued, which
// requeue of the letter it is. The delivery handler ignores it.
const redeliverKey = "redelivery"

// lostLettersSQL picks one ticket per lost letter with the payload to queue.
// A letter is the ticket's order and address (the delivery job of one ticket
// mails every pending ticket of them), or the ticket alone.
//
//	cand  pending tickets that are due and still worth a letter
//	grp   every ticket whose jobs speak for the letter
//	jobs  the ticket.deliver jobs of those tickets
//
// Only jobs since the letter was last asked for (queued_at: a resend moves it)
// count, and there must be one: a row nobody queued a job for (the gateway's
// SEND_TICKETS_TO_EMAIL) is not this sweep's to mail.
//
// $1 job type, $2 oldest queued_at, $3 newest queued_at and newest job, $4
// requeues allowed, $5 limit, $6 the prefix of a failure no retry can cure, $7
// the payload key of the requeue number, $8 noAnswerRe.
const lostLettersSQL = `
WITH cand AS MATERIALIZED (
	SELECT dj.ticket_id, dj.queued_at, dj.recipient_email, t.order_id,
	       CASE WHEN t.order_id IS NOT NULL AND dj.recipient_email IS NOT NULL
	            THEN t.order_id::text || '|' || dj.recipient_email
	            ELSE dj.ticket_id::text END AS letter
	FROM   delivery_jobs dj
	JOIN   tickets t  ON t.id = dj.ticket_id AND t.status = 'active'
	JOIN   sessions s ON s.id = t.session_id AND s.end_at > now() AND s.status <> 'cancelled'
	WHERE  dj.status = 'pending' AND dj.queued_at > $2 AND dj.queued_at <= $3
	  AND  NOT EXISTS (SELECT 1 FROM email_letters l
	                   WHERE l.id = dj.email_letter_id AND l.sent_at >= dj.queued_at)
), letters AS MATERIALIZED (
	SELECT letter, max(queued_at) AS asked_at FROM cand GROUP BY letter
), grp AS MATERIALIZED (
	SELECT letter, ticket_id FROM cand
	UNION
	SELECT c.letter, dj.ticket_id
	FROM   cand c
	JOIN   tickets t ON t.order_id = c.order_id
	JOIN   delivery_jobs dj ON dj.ticket_id = t.id AND dj.recipient_email = c.recipient_email
), jobs AS MATERIALIZED (
	SELECT payload->>'ticket_id' AS ticket_id, payload, status, last_error, created_at, scheduled_at
	FROM   worker_jobs
	WHERE  job_type = $1 AND payload->>'ticket_id' IN (SELECT ticket_id::text FROM grp)
), state AS (
	SELECT l.letter,
	       bool_or(j.status IN ('pending', 'claimed')) AS live,
	       count(*) FILTER (WHERE j.created_at >= l.asked_at AND j.payload ? $7) AS requeued,
	       (array_agg(j.status ORDER BY j.created_at DESC, j.scheduled_at DESC)
	            FILTER (WHERE j.created_at >= l.asked_at))[1] AS last_status,
	       bool_or(j.created_at >= l.asked_at
	               AND (starts_with(j.last_error, $6) OR j.last_error ~ $8)) AS keep_off,
	       max(j.created_at) FILTER (WHERE j.created_at >= l.asked_at) AS last_at
	FROM   letters l
	JOIN   grp g ON g.letter = l.letter
	JOIN   jobs j ON j.ticket_id = g.ticket_id::text
	GROUP  BY l.letter
), lost AS (
	SELECT letter, requeued FROM state
	WHERE  NOT live AND requeued < $4 AND last_status = 'failed' AND last_at <= $3
	  AND  NOT COALESCE(keep_off, false)
)
SELECT DISTINCT ON (lost.letter) lost.requeued, own.payload
FROM   lost
JOIN   cand c ON c.letter = lost.letter
JOIN LATERAL (
	SELECT payload, created_at FROM jobs j WHERE j.ticket_id = c.ticket_id::text
	ORDER  BY created_at DESC, scheduled_at DESC LIMIT 1
) own ON true
ORDER  BY lost.letter, own.created_at DESC, c.ticket_id
LIMIT  $5`

// lostLetter is one letter to queue again.
type lostLetter struct {
	requeued int
	payload  []byte
}

// body is the payload of the new job: a copy of the ticket's last job, which
// keeps its template, language and branding.
func (l lostLetter) body() ([]byte, error) {
	fields := map[string]any{}
	if err := json.Unmarshal(l.payload, &fields); err != nil {
		return nil, err
	}
	fields[redeliverKey] = l.requeued + 1
	return json.Marshal(fields)
}

// RedeliverLost runs one pass and returns how many letters it queued. Passes
// of several workers are serialized by an advisory lock held to the commit, so
// the second one sees the jobs of the first.
func RedeliverLost(ctx context.Context, pool *pgxpool.Pool, now time.Time) (int, error) {
	queued := 0
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, JobTypeRedeliverSweep); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, lostLettersSQL, JobType, now.Add(-redeliverUntil), now.Add(-redeliverAfter),
			redeliverMax, redeliverBatch, worker.PermanentPrefix, redeliverKey, noAnswerRe)
		if err != nil {
			return err
		}
		lost, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (lostLetter, error) {
			var l lostLetter
			err := row.Scan(&l.requeued, &l.payload)
			return l, err
		})
		if err != nil {
			return err
		}
		for _, l := range lost {
			body, err := l.body()
			if err != nil {
				return err
			}
			if _, err := worker.EnqueueInTx(ctx, tx, JobType, json.RawMessage(body), worker.LetterMaxAttempts); err != nil {
				return err
			}
			queued++
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("delivery: redeliver lost ticket letters: %w", err)
	}
	return queued, nil
}

// NewRedeliverSweepHandler is the self-scheduling worker handler of
// JobTypeRedeliverSweep.
func NewRedeliverSweepHandler(pool *pgxpool.Pool, logger *slog.Logger) worker.HandlerFunc {
	if logger == nil {
		logger = slog.Default()
	}
	return func(ctx context.Context, _ []byte) error {
		now := time.Now()
		if err := worker.ScheduleNext(ctx, pool, JobTypeRedeliverSweep, now.Add(RedeliverInterval)); err != nil {
			return err
		}
		n, err := RedeliverLost(ctx, pool, now)
		if err != nil {
			return err
		}
		if n > 0 {
			logger.Warn("delivery: lost ticket letters queued again", slog.Int("letters", n))
		}
		return nil
	}
}
