package opswatchdog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// loadCursor returns the stored (ts, id) cursor for key, defaulting to "now,
// empty" (and persisting that default) when no row exists yet — this is
// what guarantees a first run never replays history (see
// EnsureInitialCursors; this is the same fallback for the rare case a check
// runs before that seeding, or a new cursor key ships later).
func (r *runner) loadCursor(ctx context.Context, key string) (time.Time, string, error) {
	c, err := r.cursors.Get(ctx, key)
	if err != nil {
		return time.Time{}, "", err
	}
	if c == nil || c.TS == nil {
		now := r.clk.Now()
		if err := r.cursors.Set(ctx, key, Cursor{TS: &now, ID: ""}); err != nil {
			return time.Time{}, "", err
		}
		return now, "", nil
	}
	return *c.TS, c.ID, nil
}

func (r *runner) saveCursor(ctx context.Context, key string, ts time.Time, id string) error {
	return r.cursors.Set(ctx, key, Cursor{TS: &ts, ID: id})
}

// ─────────────────────────────────────────────────────────────────────────
// (a) Sales feed
// ─────────────────────────────────────────────────────────────────────────

func (r *runner) checkSalesFeed(ctx context.Context) error {
	ts, id, err := r.loadCursor(ctx, cursorSalesFeed)
	if err != nil {
		return fmt.Errorf("sales_feed: load cursor: %w", err)
	}

	const q = `
		SELECT o.id::text, o.system_id, org.name, ev.name, o.source, o.currency,
		       o.total, o.paid_at,
		       (SELECT count(*) FROM tickets t WHERE t.order_id = o.id AND t.status = 'active')
		  FROM orders o
		  JOIN organizations org ON org.id = o.org_id
		  JOIN events ev ON ev.id = o.event_id
		 WHERE o.status = 'paid'
		   AND o.paid_at IS NOT NULL
		   AND o.source <> 'legacy_import' -- sold in Bil24 before the platform
		   AND (o.paid_at > $1 OR (o.paid_at = $1 AND o.id::text > $2))
		 ORDER BY o.paid_at ASC, o.id ASC
		 LIMIT $3
	`
	rows, err := r.pool.Query(ctx, q, ts, id, checkRowLimit)
	if err != nil {
		return fmt.Errorf("sales_feed: query: %w", err)
	}
	defer rows.Close()

	var sales []saleLine
	var batch []feedRow
	for rows.Next() {
		var s saleLine
		var orderID string
		var systemID int64
		var paidAt time.Time
		if err := rows.Scan(&orderID, &systemID, &s.OrgName, &s.EventTitle, &s.Source,
			&s.Currency, &s.Total, &paidAt, &s.TicketCount); err != nil {
			return fmt.Errorf("sales_feed: scan: %w", err)
		}
		s.OrderNumber = fmt.Sprintf("%d", systemID)
		sales = append(sales, s)
		batch = append(batch, feedRow{ts: paidAt, id: orderID})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sales_feed: iterate: %w", err)
	}
	if len(sales) == 0 {
		return nil
	}

	if len(sales) > digestThreshold {
		err := r.engine.SendConfirmed(ctx, formatSalesDigest(sales))
		if err == nil {
			return r.advanceTo(ctx, cursorSalesFeed, &batch[len(batch)-1])
		}
		if !errors.Is(err, opsalert.ErrPermanent) {
			r.logger.Warn("ops.watchdog: sales digest notify failed, will retry next pass", "error", err.Error())
			return nil
		}
		// The digest text is refused: report the first sales one by one, the
		// rest stays behind the cursor.
		r.logger.Warn("ops.watchdog: sales digest refused by Telegram", "error", err.Error())
		sales, batch = sales[:digestThreshold], batch[:digestThreshold]
	}
	for i, s := range sales {
		batch[i].msg = formatSaleMessage(s)
	}
	return r.deliverFeed(ctx, cursorSalesFeed, batch, nil)
}

// ─────────────────────────────────────────────────────────────────────────
// (b) Paid but no tickets issued
// ─────────────────────────────────────────────────────────────────────────

func (r *runner) checkPaidNoTickets(ctx context.Context) error {
	cutoff := r.clk.Now().Add(-paidNoTicketsAge)

	const q = `
		SELECT o.id::text, o.system_id, org.name, ev.name, o.paid_at
		  FROM orders o
		  JOIN organizations org ON org.id = o.org_id
		  JOIN events ev ON ev.id = o.event_id
		 -- partially_refunded: a part of the money went back before the tickets
		 -- were issued, the rest still has to be delivered.
		 WHERE o.status IN ('paid', 'partially_refunded')
		   AND o.paid_at IS NOT NULL
		   AND o.paid_at < $1
		   -- Issuance gave the order up for good (its money went back): nothing
		   -- will ever be issued, whatever the status says.
		   AND NOT EXISTS (
		         SELECT 1 FROM audit_events a
		          WHERE a.resource_type = 'checkout_session'
		            AND a.resource_id = o.checkout_session_id::text
		            AND a.action = $3
		       )
		   -- ANY ticket counts, whatever its status. Filtering on 'active' made
		   -- every refunded or cancelled order — and, on the day, every order
		   -- whose tickets had been scanned at the door — look like "paid but
		   -- nothing issued" and page a CRITICAL every 30 minutes (first seen on
		   -- production 2026-09-20 for a cancelled staging order).
		   AND NOT EXISTS (
		         SELECT 1 FROM tickets t WHERE t.order_id = o.id
		       )
		 ORDER BY o.paid_at ASC
		 LIMIT $2
	`
	rows, err := r.pool.Query(ctx, q, cutoff, checkRowLimit, refunds.AuditIssuanceVoided)
	if err != nil {
		return fmt.Errorf("paid_no_tickets: query: %w", err)
	}
	defer rows.Close()

	var current []AlertInput
	for rows.Next() {
		var orderID, orgName, eventName string
		var systemID int64
		var paidAt time.Time
		if err := rows.Scan(&orderID, &systemID, &orgName, &eventName, &paidAt); err != nil {
			return fmt.Errorf("paid_no_tickets: scan: %w", err)
		}
		current = append(current, AlertInput{
			Fingerprint: fpPaidNoTickets + ":" + orderID,
			Severity:    "critical",
			Title:       "order paid but no tickets issued",
			Details: map[string]any{
				"order":     fmt.Sprintf("%d", systemID),
				"org":       orgName,
				"event":     eventName,
				"paid_at":   paidAt.Format(time.RFC3339),
				"age_check": paidNoTicketsAge.String(),
			},
		})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("paid_no_tickets: iterate: %w", err)
	}

	return r.engine.Sync(ctx, fpPaidNoTickets, current, nil)
}

// ─────────────────────────────────────────────────────────────────────────
// (c) Payment succeeded but checkout not completed / manual_review
// ─────────────────────────────────────────────────────────────────────────

func (r *runner) checkPaymentNotCompleted(ctx context.Context) error {
	cutoff := r.clk.Now().Add(-paymentNotCompletedAge)

	const q = `
		SELECT pi.id::text, org.name, pi.amount, pi.currency, pi.succeeded_at
		  FROM payment_intents pi
		  JOIN organizations org ON org.id = pi.org_id
		  LEFT JOIN checkout_sessions cs ON cs.id = pi.checkout_session_id
		 WHERE pi.state = 'succeeded'
		   AND pi.succeeded_at IS NOT NULL
		   AND pi.succeeded_at < $1
		   AND (cs.id IS NULL OR cs.state <> 'completed')
		   -- A merchandise shop payment has no checkout session (migration
		   -- 0172): it is complete once its shop order left the pending,
		   -- expired and cancelled states.
		   AND NOT EXISTS (SELECT 1 FROM shop_orders so
		                   WHERE so.payment_intent_id = pi.id
		                     AND so.status NOT IN ('pending_payment', 'expired', 'cancelled'))
		   -- A payment that came after its order had ended and was refunded
		   -- in full is finished: no checkout will complete for it.
		   AND NOT EXISTS (SELECT 1 FROM late_payments lp
		                   JOIN refunds rf ON rf.id = lp.refund_id
		                   WHERE lp.payment_intent_id = pi.id
		                     AND rf.state = 'succeeded')
		 ORDER BY pi.succeeded_at ASC
		 LIMIT $2
	`
	rows, err := r.pool.Query(ctx, q, cutoff, checkRowLimit)
	if err != nil {
		return fmt.Errorf("payment_not_completed: query: %w", err)
	}
	defer rows.Close()

	var current []AlertInput
	for rows.Next() {
		var piID, orgName, currency string
		var amount int64
		var succeededAt time.Time
		if err := rows.Scan(&piID, &orgName, &amount, &currency, &succeededAt); err != nil {
			return fmt.Errorf("payment_not_completed: scan: %w", err)
		}
		current = append(current, AlertInput{
			Fingerprint: fpPaymentNotDone + ":" + piID,
			Severity:    "critical",
			Title:       "payment succeeded but checkout not completed",
			Details: map[string]any{
				"org":          orgName,
				"amount":       opsalert.FormatMinorUnits(amount, currency),
				"succeeded_at": succeededAt.Format(time.RFC3339),
			},
		})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("payment_not_completed: iterate: %w", err)
	}

	return r.engine.Sync(ctx, fpPaymentNotDone, current, nil)
}

// checkManualReview reads newest first over all four kinds together: rows left
// in manual_review long ago must not push a new one out of the row limit.
func (r *runner) checkManualReview(ctx context.Context) error {
	const q = `
		SELECT x.kind, x.id, x.org_name, x.amount, x.currency, x.reason
		  FROM (
		SELECT 'checkout_session' AS kind, cs.id::text AS id, org.name AS org_name, cs.total AS amount,
		       COALESCE(cs.currency, '') AS currency, '' AS reason, cs.updated_at AS changed_at
		  FROM checkout_sessions cs JOIN organizations org ON org.id = cs.org_id
		 WHERE cs.state = 'manual_review'
		UNION ALL
		SELECT 'order' AS kind, o.id::text, org.name, o.total, o.currency, '', o.updated_at
		  FROM orders o JOIN organizations org ON org.id = o.org_id
		 WHERE o.status = 'manual_review'
		UNION ALL
		SELECT 'shop_order' AS kind, so.id::text, org.name, so.total, so.currency, '', so.updated_at
		  FROM shop_orders so JOIN organizations org ON org.id = so.org_id
		 WHERE so.status = 'manual_review'
		UNION ALL
		SELECT 'payment_intent' AS kind, pi.id::text, org.name, pi.amount, pi.currency,
		       -- double_payment, paid_amount_mismatch: what the operator must do.
		       COALESCE(pi.failure_code, ''), pi.updated_at
		  FROM payment_intents pi JOIN organizations org ON org.id = pi.org_id
		 WHERE pi.state = 'manual_review'
		       ) x
		 ORDER BY x.changed_at DESC, x.id
		 LIMIT $1
	`
	rows, err := r.pool.Query(ctx, q, checkRowLimit)
	if err != nil {
		return fmt.Errorf("manual_review: query: %w", err)
	}
	defer rows.Close()

	var current []AlertInput
	for rows.Next() {
		var kind, id, orgName, currency, reason string
		var amount *int64
		if err := rows.Scan(&kind, &id, &orgName, &amount, &currency, &reason); err != nil {
			return fmt.Errorf("manual_review: scan: %w", err)
		}
		details := map[string]any{"kind": kind, "org": orgName}
		if reason != "" {
			details["reason"] = reason
		}
		if amount != nil {
			details["amount"] = opsalert.FormatMinorUnits(*amount, currency)
		}
		current = append(current, AlertInput{
			Fingerprint: fpManualReview + ":" + kind + ":" + id,
			Severity:    "critical",
			Title:       "requires manual review (late payment / stuck checkout)",
			Details:     details,
		})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("manual_review: iterate: %w", err)
	}

	return r.engine.Sync(ctx, fpManualReview, current, nil)
}

// checkCancelRefundMissing — POST /v1/tickets/{id}/cancel with
// refund_mode=automatic writes the refund AFTER the cancellation committed
// (htickets/cancel.go). When that step fails the ticket stays cancelled with
// no refund and the only other trace is refund_task_failed in one HTTP answer
// (money-checks 2026-12, D1). The buyer is owed money: alert until a refund
// speaks for the ticket (tickets.refund_id or refund_date set, or a live
// refund naming the ticket). Deliberately no automatic retry: the usual
// remedy is an operator's own refund of the payment, and a retry racing it
// could return the same money twice. Ticket and order system numbers only —
// never the buyer.
func (r *runner) checkCancelRefundMissing(ctx context.Context) error {
	cutoff := r.clk.Now().Add(-cancelRefundMissingAge)

	const q = `
		SELECT t.id::text, t.system_ticket_id,
		       (SELECT o.system_id FROM orders o
		         WHERE o.checkout_session_id = t.checkout_session_id
		         ORDER BY o.created_at LIMIT 1),
		       org.name, t.cancelled_at
		  FROM tickets t
		  JOIN sessions s ON s.id = t.session_id
		  JOIN events ev ON ev.id = s.event_id
		  JOIN organizations org ON org.id = ev.org_id
		 WHERE t.cancelled_at IS NOT NULL
		   AND t.cancelled_at < $1
		   AND t.status = 'cancelled'
		   AND t.refund_mode = 'automatic'
		   AND t.refund_id IS NULL
		   AND t.refund_date IS NULL
		   AND NOT EXISTS (
		         SELECT 1 FROM refunds rf
		          WHERE (rf.cancelled_ticket_id = t.id OR rf.ticket_id = t.id)
		            AND rf.state NOT IN ('failed', 'rejected')
		       )
		   -- The documented remedy, a refund of the payment filed by hand
		   -- (POST /v1/refunds) or made in the provider dashboard, names no
		   -- ticket: one that names no other ticket either settles the alert.
		   -- An operator may refund in the dashboard FIRST and cancel the
		   -- ticket afterwards, so a refund from 24 hours before the
		   -- cancellation on counts too.
		   AND NOT EXISTS (
		         SELECT 1 FROM refunds rf
		           JOIN payment_intents pi ON pi.id = rf.payment_intent_id
		          WHERE pi.checkout_session_id = t.checkout_session_id
		            AND rf.cancelled_ticket_id IS NULL AND rf.ticket_id IS NULL
		            AND rf.requested_at >= t.cancelled_at - interval '24 hours'
		            AND rf.state NOT IN ('failed', 'rejected')
		       )
		 ORDER BY t.cancelled_at ASC
		 LIMIT $2
	`
	rows, err := r.pool.Query(ctx, q, cutoff, checkRowLimit)
	if err != nil {
		return fmt.Errorf("cancel_refund_missing: query: %w", err)
	}
	defer rows.Close()

	var current []AlertInput
	for rows.Next() {
		var ticketID, orgName string
		var ticketNo, orderNo *int64
		var cancelledAt time.Time
		if err := rows.Scan(&ticketID, &ticketNo, &orderNo, &orgName, &cancelledAt); err != nil {
			return fmt.Errorf("cancel_refund_missing: scan: %w", err)
		}
		details := map[string]any{
			"org":          orgName,
			"cancelled_at": cancelledAt.Format(time.RFC3339),
			"action":       "refund the ticket's payment by hand (POST /v1/refunds or the provider dashboard)",
		}
		if ticketNo != nil {
			details["ticket"] = fmt.Sprintf("%d", *ticketNo)
		}
		if orderNo != nil {
			details["order"] = fmt.Sprintf("%d", *orderNo)
		}
		current = append(current, AlertInput{
			Fingerprint: fpCancelRefundMiss + ":" + ticketID,
			Severity:    "critical",
			Title:       "ticket cancelled with automatic refund, but no refund was created",
			Details:     details,
		})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("cancel_refund_missing: iterate: %w", err)
	}

	return r.engine.Sync(ctx, fpCancelRefundMiss, current, nil)
}

// checkExternalRefundOverlap — task 19: money booked as returned OUTSIDE
// arena (settlement 'external': the Bil24 gateway's REFUND_TICKET, the
// external-refund route) while arena had already SENT its own refund of the
// same ticket, or of the whole payment, through the provider. The buyer may
// have been refunded twice. The gateway books the site's refund anyway (the
// money is already gone) and stops only arena's refunds that were never sent;
// a sent one needs a person to look at the provider dashboard. "Sent": the
// provider accepted or confirmed it, or a call was made. A refund of another
// ticket of the order is not the same money. The alert lives for
// externalRefundOverlapWindow after the external refund and then clears.
// Ticket and order system numbers only — never the buyer.
func (r *runner) checkExternalRefundOverlap(ctx context.Context) error {
	since := r.clk.Now().Add(-externalRefundOverlapWindow)

	const q = `
		SELECT x.id::text, x.amount, x.currency, x.created_at, COALESCE(x.requested_by, ''),
		       t.system_ticket_id, o.system_id, org.name, rf.id::text, rf.state
		  FROM refunds x
		  JOIN orders o ON o.id = x.order_id
		  JOIN organizations org ON org.id = x.org_id
		  LEFT JOIN tickets t ON t.id = x.ticket_id
		  JOIN LATERAL (
		        SELECT p.id, p.state FROM refunds p
		         WHERE p.settlement = 'provider'
		           AND (p.ticket_id = x.ticket_id OR p.cancelled_ticket_id = x.ticket_id
		                OR (p.ticket_id IS NULL AND p.cancelled_ticket_id IS NULL
		                    AND p.payment_intent_id IN (
		                        SELECT pi.id FROM payment_intents pi
		                         WHERE pi.checkout_session_id = o.checkout_session_id AND pi.org_id = o.org_id)))
		           AND (p.state = 'succeeded'
		                OR (p.state IN ('provider_pending', 'manual_review')
		                    AND (p.provider_attempts > 0 OR p.provider_refund_id IS NOT NULL)))
		           AND NOT (p.state = 'manual_review'
		                    AND COALESCE(p.failure_code, '') IN ('reversed_after_success', 'failed_after_acceptance'))
		         ORDER BY p.created_at, p.id LIMIT 1) rf ON true
		 WHERE x.settlement = 'external'
		   AND x.state NOT IN ('failed', 'rejected')
		   AND x.created_at > $1
		 ORDER BY x.created_at ASC
		 LIMIT $2
	`
	rows, err := r.pool.Query(ctx, q, since, checkRowLimit)
	if err != nil {
		return fmt.Errorf("external_refund_overlap: query: %w", err)
	}
	defer rows.Close()

	var current []AlertInput
	for rows.Next() {
		var extID, currency, by, orgName, arenaID, arenaState string
		var amount int64
		var createdAt time.Time
		var ticketNo, orderNo *int64
		if err := rows.Scan(&extID, &amount, &currency, &createdAt, &by, &ticketNo, &orderNo, &orgName, &arenaID, &arenaState); err != nil {
			return fmt.Errorf("external_refund_overlap: scan: %w", err)
		}
		details := map[string]any{
			"org":               orgName,
			"external_refund":   extID,
			"external_amount":   opsalert.FormatMinorUnits(amount, currency),
			"external_recorded": createdAt.Format(time.RFC3339),
			"arena_refund":      arenaID,
			"arena_state":       arenaState,
			"action":            "check the provider dashboard: if both refunds paid the buyer, recover the excess",
		}
		if by != "" {
			details["recorded_by"] = by
		}
		if ticketNo != nil {
			details["ticket"] = fmt.Sprintf("%d", *ticketNo)
		}
		if orderNo != nil {
			details["order"] = fmt.Sprintf("%d", *orderNo)
		}
		current = append(current, AlertInput{
			Fingerprint: fpExtRefundOverlap + ":" + extID,
			Severity:    "critical",
			Title:       "external refund recorded over a refund arena sent through the provider",
			Details:     details,
		})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("external_refund_overlap: iterate: %w", err)
	}

	return r.engine.Sync(ctx, fpExtRefundOverlap, current, nil)
}

// ─────────────────────────────────────────────────────────────────────────
// (d) Dead letters — worker_dead_letter, outbox_events, delivery_jobs
// ─────────────────────────────────────────────────────────────────────────

func (r *runner) checkDeadLetters(ctx context.Context) error {
	var errs []error
	if err := r.checkWorkerDeadLetters(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := r.checkOutboxDeadLetters(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := r.checkDeliveryFailures(ctx); err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

func (r *runner) checkWorkerDeadLetters(ctx context.Context) error {
	ts, id, err := r.loadCursor(ctx, cursorDeadLetterWorker)
	if err != nil {
		return fmt.Errorf("dead_letter_worker_jobs: load cursor: %w", err)
	}
	const q = `
		SELECT id::text, job_type, attempts, last_error, failed_at
		  FROM worker_dead_letter
		 WHERE failed_at > $1 OR (failed_at = $1 AND id::text > $2)
		 ORDER BY failed_at ASC, id ASC
		 LIMIT $3
	`
	rows, err := r.pool.Query(ctx, q, ts, id, checkRowLimit)
	if err != nil {
		return fmt.Errorf("dead_letter_worker_jobs: query: %w", err)
	}
	defer rows.Close()

	var ids []string
	var batch []feedRow
	count := 0
	for rows.Next() {
		var rowID, jobType string
		var lastError *string
		var attempts int
		var failedAt time.Time
		if err := rows.Scan(&rowID, &jobType, &attempts, &lastError, &failedAt); err != nil {
			return fmt.Errorf("dead_letter_worker_jobs: scan: %w", err)
		}
		count++
		rowTS := failedAt
		errText := ""
		if lastError != nil {
			errText = opsalert.Truncate(opsalert.ScrubEmails(*lastError), 200)
		}
		row := feedRow{ts: rowTS, id: rowID}
		if count <= digestThreshold {
			row.msg = formatDeadLetterMessage("worker_jobs", rowID, jobType, errText)
		}
		batch = append(batch, row)
		ids = append(ids, rowID)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("dead_letter_worker_jobs: iterate: %w", err)
	}
	return r.deliverFeed(ctx, cursorDeadLetterWorker, batch, func() string { return formatDeadLetterDigest("worker_jobs", count, ids) })
}

func (r *runner) checkOutboxDeadLetters(ctx context.Context) error {
	ts, id, err := r.loadCursor(ctx, cursorDeadLetterOutbox)
	if err != nil {
		return fmt.Errorf("dead_letter_outbox_events: load cursor: %w", err)
	}
	const q = `
		SELECT id::text, event_type, last_error, dead_lettered_at
		  FROM outbox_events
		 WHERE dead_lettered_at IS NOT NULL
		   AND (dead_lettered_at > $1 OR (dead_lettered_at = $1 AND id::text > $2))
		 ORDER BY dead_lettered_at ASC, id ASC
		 LIMIT $3
	`
	rows, err := r.pool.Query(ctx, q, ts, id, checkRowLimit)
	if err != nil {
		return fmt.Errorf("dead_letter_outbox_events: query: %w", err)
	}
	defer rows.Close()

	var ids []string
	var batch []feedRow
	count := 0
	for rows.Next() {
		var rowID, eventType string
		var lastError *string
		var deadAt time.Time
		if err := rows.Scan(&rowID, &eventType, &lastError, &deadAt); err != nil {
			return fmt.Errorf("dead_letter_outbox_events: scan: %w", err)
		}
		count++
		rowTS := deadAt
		errText := ""
		if lastError != nil {
			errText = opsalert.Truncate(opsalert.ScrubEmails(*lastError), 200)
		}
		row := feedRow{ts: rowTS, id: rowID}
		if count <= digestThreshold {
			row.msg = formatDeadLetterMessage("outbox_events", rowID, eventType, errText)
		}
		batch = append(batch, row)
		ids = append(ids, rowID)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("dead_letter_outbox_events: iterate: %w", err)
	}
	return r.deliverFeed(ctx, cursorDeadLetterOutbox, batch, func() string { return formatDeadLetterDigest("outbox_events", count, ids) })
}

func (r *runner) checkDeliveryFailures(ctx context.Context) error {
	ts, id, err := r.loadCursor(ctx, cursorDeadLetterDelivery)
	if err != nil {
		return fmt.Errorf("dead_letter_delivery_jobs: load cursor: %w", err)
	}
	// recipient_email is deliberately NOT selected — it is PII and must
	// never reach a Telegram message.
	const q = `
		SELECT id::text, ticket_id::text, last_error, updated_at
		  FROM delivery_jobs
		 WHERE status = 'failed'
		   AND (updated_at > $1 OR (updated_at = $1 AND id::text > $2))
		 ORDER BY updated_at ASC, id ASC
		 LIMIT $3
	`
	rows, err := r.pool.Query(ctx, q, ts, id, checkRowLimit)
	if err != nil {
		return fmt.Errorf("dead_letter_delivery_jobs: query: %w", err)
	}
	defer rows.Close()

	var ids []string
	var batch []feedRow
	count := 0
	for rows.Next() {
		var rowID, ticketID string
		var lastError *string
		var updatedAt time.Time
		if err := rows.Scan(&rowID, &ticketID, &lastError, &updatedAt); err != nil {
			return fmt.Errorf("dead_letter_delivery_jobs: scan: %w", err)
		}
		count++
		rowTS := updatedAt
		errText := ""
		if lastError != nil {
			errText = opsalert.Truncate(opsalert.ScrubEmails(*lastError), 200)
		}
		row := feedRow{ts: rowTS, id: rowID}
		if count <= digestThreshold {
			row.msg = formatDeadLetterMessage("delivery_jobs (ticket email)", rowID, "ticket:"+ticketID, errText)
		}
		batch = append(batch, row)
		ids = append(ids, rowID)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("dead_letter_delivery_jobs: iterate: %w", err)
	}
	return r.deliverFeed(ctx, cursorDeadLetterDelivery, batch, func() string { return formatDeadLetterDigest("delivery_jobs", count, ids) })
}

// ─────────────────────────────────────────────────────────────────────────
// (e) Lag — pending worker_jobs age, undelivered outbox_events backlog
// ─────────────────────────────────────────────────────────────────────────

func (r *runner) checkLag(ctx context.Context) error {
	now := r.clk.Now()
	var current []AlertInput

	var oldestPending *time.Time
	if err := r.pool.QueryRow(ctx,
		`SELECT min(scheduled_at) FROM worker_jobs WHERE status = 'pending'`,
	).Scan(&oldestPending); err != nil {
		return fmt.Errorf("lag: worker_jobs query: %w", err)
	}
	if oldestPending != nil && now.Sub(*oldestPending) > pendingJobLagThreshold {
		current = append(current, AlertInput{
			Fingerprint: fpLag + ":worker_jobs",
			Severity:    "warn",
			Title:       "oldest pending worker_jobs row is stuck",
			Details: map[string]any{
				"oldest_pending_at": oldestPending.Format(time.RFC3339),
				"age":               now.Sub(*oldestPending).String(),
			},
		})
	}

	var outboxBacklog int64
	if err := r.pool.QueryRow(ctx,
		`SELECT count(*) FROM outbox_events WHERE processed_at IS NULL AND dead_lettered_at IS NULL`,
	).Scan(&outboxBacklog); err != nil {
		return fmt.Errorf("lag: outbox_events query: %w", err)
	}
	if outboxBacklog >= outboxBacklogThreshold {
		current = append(current, AlertInput{
			Fingerprint: fpLag + ":outbox_backlog",
			Severity:    "warn",
			Title:       "outbox_events backlog above threshold",
			Details: map[string]any{
				"backlog":   outboxBacklog,
				"threshold": outboxBacklogThreshold,
			},
		})
	}

	return r.engine.Sync(ctx, fpLag, current, nil)
}

// ─────────────────────────────────────────────────────────────────────────
// (f) Refunds
// ─────────────────────────────────────────────────────────────────────────

func (r *runner) checkRefundsFeed(ctx context.Context) error {
	ts, id, err := r.loadCursor(ctx, cursorRefundsFeed)
	if err != nil {
		return fmt.Errorf("refunds_feed: load cursor: %w", err)
	}

	const q = `
		SELECT r.id::text, org.name, r.amount, r.currency, r.settlement, r.state, r.requested_at
		  FROM refunds r
		  JOIN organizations org ON org.id = r.org_id
		 WHERE r.requested_at > $1 OR (r.requested_at = $1 AND r.id::text > $2)
		 ORDER BY r.requested_at ASC, r.id ASC
		 LIMIT $3
	`
	rows, err := r.pool.Query(ctx, q, ts, id, checkRowLimit)
	if err != nil {
		return fmt.Errorf("refunds_feed: query: %w", err)
	}
	defer rows.Close()

	count := 0
	var batch []feedRow
	for rows.Next() {
		var rowID, orgName, currency, settlement, state string
		var amount int64
		var requestedAt time.Time
		if err := rows.Scan(&rowID, &orgName, &amount, &currency, &settlement, &state, &requestedAt); err != nil {
			return fmt.Errorf("refunds_feed: scan: %w", err)
		}
		count++
		rowTS := requestedAt
		row := feedRow{ts: rowTS, id: rowID}
		if count <= digestThreshold {
			row.msg = formatRefundMessage(orgName, amount, currency, settlement, state)
		}
		batch = append(batch, row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("refunds_feed: iterate: %w", err)
	}
	return r.deliverFeed(ctx, cursorRefundsFeed, batch, func() string { return formatRefundDigest(count) })
}

// ─────────────────────────────────────────────────────────────────────────
// (g) Heartbeat — once-daily "still alive" digest
// ─────────────────────────────────────────────────────────────────────────

func (r *runner) checkHeartbeat(ctx context.Context) error {
	now := r.clk.Now().UTC()
	if now.Hour() < r.heartbeatHourUTC {
		return nil
	}

	c, err := r.cursors.Get(ctx, cursorHeartbeat)
	if err != nil {
		return fmt.Errorf("heartbeat: load cursor: %w", err)
	}
	// allow:timeformat: date-only comparison, not a wire/API timestamp.
	today := now.Format("2006-01-02")
	// allow:timeformat: date-only comparison, not a wire/API timestamp.
	if c != nil && c.TS != nil && c.TS.UTC().Format("2006-01-02") == today {
		return nil // already sent today's heartbeat
	}

	rows, err := r.pool.Query(ctx,
		`SELECT currency, count(*), sum(total) FROM orders
		  WHERE status = 'paid' AND paid_at IS NOT NULL AND paid_at > $1
		  GROUP BY currency`,
		now.Add(-24*time.Hour),
	)
	if err != nil {
		return fmt.Errorf("heartbeat: sales query: %w", err)
	}
	totals := map[string]saleTotal{}
	for rows.Next() {
		var cur string
		var cnt int
		var sum int64
		if err := rows.Scan(&cur, &cnt, &sum); err != nil {
			rows.Close()
			return fmt.Errorf("heartbeat: scan sales: %w", err)
		}
		totals[cur] = saleTotal{Count: cnt, Sum: sum}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("heartbeat: iterate sales: %w", err)
	}
	rows.Close()

	var openAlerts int64
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM ops_alerts WHERE resolved_at IS NULL`).Scan(&openAlerts); err != nil {
		return fmt.Errorf("heartbeat: open alerts query: %w", err)
	}

	if err := r.engine.SendConfirmed(ctx, formatHeartbeat(totals, int(openAlerts))); err != nil {
		r.logger.Warn("ops.watchdog: heartbeat notify failed", "error", err.Error())
		if !errors.Is(err, opsalert.ErrPermanent) {
			return nil // try again on the next pass
		}
	}

	return r.saveCursor(ctx, cursorHeartbeat, now, "")
}

// feedRow is one row of a cursor-based feed (sales, dead letters, refunds) waiting
// to be reported: its position and, for the first digestThreshold rows, the
// message that reports it.
type feedRow struct {
	ts  time.Time
	id  string
	msg string
}

// deliverFeed reports rows in order (the first digestThreshold one by one,
// then one digest when there are more) and moves the cursor only up to what
// Telegram accepted. After the first failed send it stops: the rest stays
// behind the cursor and goes out on the next pass. Nothing confirmed, no
// cursor move. Only a single row whose text Telegram rejects is skipped; a
// refused digest skips nothing. digest is not used for up to digestThreshold
// rows.
func (r *runner) deliverFeed(ctx context.Context, cursorKey string, rows []feedRow, digest func() string) error {
	if len(rows) == 0 {
		return nil
	}
	var last *feedRow
	for i := range rows {
		if i >= digestThreshold {
			break
		}
		if err := r.engine.SendConfirmed(ctx, rows[i].msg); err != nil {
			if errors.Is(err, opsalert.ErrPermanent) {
				// Telegram refuses this row for good: skip it, never block the feed.
				r.logger.Warn("ops.watchdog: feed row refused by Telegram for good, skipped", "cursor", cursorKey, "row_id", rows[i].id, "error", err.Error())
				last = &rows[i]
				continue
			}
			r.logger.Warn("ops.watchdog: feed notify failed, will retry next pass", "cursor", cursorKey, "error", err.Error())
			return r.advanceTo(ctx, cursorKey, last)
		}
		last = &rows[i]
	}
	if len(rows) > digestThreshold {
		if err := r.engine.SendConfirmed(ctx, digest()); err != nil {
			// Also for a refused digest text: the rows it stands for go out
			// one by one on the next passes.
			r.logger.Warn("ops.watchdog: feed digest notify failed, will retry next pass", "cursor", cursorKey, "error", err.Error())
			return r.advanceTo(ctx, cursorKey, last)
		}
		last = &rows[len(rows)-1]
	}
	return r.advanceTo(ctx, cursorKey, last)
}

func (r *runner) advanceTo(ctx context.Context, cursorKey string, last *feedRow) error {
	if last == nil {
		return nil
	}
	return r.saveCursor(ctx, cursorKey, last.ts, last.id)
}
