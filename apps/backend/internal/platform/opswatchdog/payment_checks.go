package opswatchdog

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
)

const (
	// paymentUnconfirmedAge is how long after the provider was first seen to
	// report a payment paid arena may still hold it as not paid.
	paymentUnconfirmedAge = 2 * time.Minute
	// paymentUnconfirmedMaxAge ends an alert nobody acted on.
	paymentUnconfirmedMaxAge = 14 * 24 * time.Hour
	// paymentUnreadableAge is how long a payment may stay unread at its
	// provider.
	paymentUnreadableAge = 30 * time.Minute
	// paymentCheckWindow mirrors paymentunconfirmed: an older payment is not
	// asked about any more, so nothing can end its "cannot be read" alert.
	paymentCheckWindow = 7 * 24 * time.Hour

	fpUnreadablePrefix = fpPayUnconfirmed + ":unreadable:"
)

// paymentEndSQL names why a payment the provider reports paid needs no alert
// any more; empty while it does. $1 is the oldest paid_seen_at still alerted.
// It is the one rule for raising the alert and for ending it.
const paymentEndSQL = `CASE
		WHEN pi.state = 'succeeded' THEN 'settled'
		WHEN pi.state = 'manual_review' THEN 'review'
		-- The notification did arrive and the payment was closed after it.
		WHEN EXISTS (SELECT 1 FROM payment_intent_events e
		              WHERE e.payment_intent_id = pi.id AND e.resulting_state IN ('succeeded', 'manual_review')) THEN 'notified'
		-- The money went back in full: a refund of arena's, or refund events
		-- that arrived before the payment was known (they name the charge).
		WHEN pi.amount > 0 AND pi.amount <=
		       (SELECT COALESCE(sum(rf.amount), 0) FROM refunds rf
		         WHERE rf.payment_intent_id = pi.id AND rf.state = 'succeeded' AND upper(rf.currency) = upper(pi.currency))
		     + (SELECT COALESCE(sum(er.amount), 0) FROM early_provider_refunds er
		         WHERE er.org_id = pi.org_id AND er.provider = pi.provider
		           AND er.provider_charge_ref IN (c.charge_ref, pi.provider_charge_ref)
		           AND er.matched_payment_intent_id IS NULL
		           AND COALESCE(er.provider_mode = pi.provider_mode, true)
		           AND upper(COALESCE(er.currency, pi.currency)) = upper(pi.currency)) THEN 'refunded'
		-- POST /v1/payment-intents/{id}/transition to failed leaves the state,
		-- failed_at and an operator event (none before 2026-12-26). An event that failed the payment has a row, and a
		-- page arena closed itself has its own code: neither is a decision.
		WHEN pi.state = 'failed' AND pi.failed_at > c.paid_seen_at
		     AND COALESCE(pi.failure_code, '') <> 'session_expired'
		     AND NOT EXISTS (SELECT 1 FROM payment_intent_events e
		                      WHERE e.payment_intent_id = pi.id AND e.resulting_state = 'failed'
		                        AND e.event_type NOT LIKE 'operator.%') THEN 'operator'
		WHEN c.paid_seen_at < $1 THEN 'aged'
		ELSE '' END`

// checkPaymentUnconfirmed turns the answers of the job
// payment.unconfirmed_check (payment_provider_checks) into alerts:
//
//   - CRITICAL per payment the provider reports paid while arena never got
//     the notification, until paymentEndSQL names an end.
//   - WARN per organization and provider whose payments could not be read.
//
// Order numbers only, never the buyer. It does not use AlertEngine.Sync: the
// number of alerts raised in a pass is limited, and an alert left out by the
// limit has not ended.
func (r *runner) checkPaymentUnconfirmed(ctx context.Context) error {
	open, err := r.engine.Store.ListOpenFingerprints(ctx, fpPayUnconfirmed)
	if err != nil {
		return fmt.Errorf("payment_unconfirmed: list open alerts: %w", err)
	}
	current, err := r.unconfirmedPayments(ctx)
	if err != nil {
		return err
	}
	unreadable, err := r.unreadablePayments(ctx)
	if err != nil {
		return err
	}
	current = append(current, unreadable...)
	raised := make(map[string]bool, len(current))
	for _, in := range current {
		raised[in.Fingerprint] = true
		if err := r.engine.Raise(ctx, in); err != nil {
			return err
		}
	}
	var rest []string
	for _, fp := range open {
		if !raised[fp] {
			rest = append(rest, fp)
		}
	}
	ended, err := r.endedPaymentAlerts(ctx, rest)
	if err != nil {
		return err
	}
	for _, fp := range rest {
		if title, ok := ended[fp]; ok {
			if err := r.engine.Resolve(ctx, fp, title); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *runner) unconfirmedPayments(ctx context.Context) ([]AlertInput, error) {
	const q = `
		SELECT pi.id::text, org.name, pi.provider, pi.amount, pi.currency, c.paid_seen_at,
		       COALESCE(cfg.mode, ''),
		       (SELECT o.system_id FROM orders o
		         WHERE o.checkout_session_id = pi.checkout_session_id
		         ORDER BY o.created_at DESC LIMIT 1),
		       (SELECT so.number FROM shop_orders so WHERE so.payment_intent_id = pi.id LIMIT 1)
		  FROM payment_provider_checks c
		  JOIN payment_intents pi ON pi.id = c.payment_intent_id
		  JOIN organizations org ON org.id = pi.org_id
		  LEFT JOIN payment_provider_configs cfg ON cfg.id = c.config_id
		 WHERE c.paid_seen_at BETWEEN $1 AND $2
		   AND pi.state NOT IN ('succeeded', 'manual_review')
		   AND ` + paymentEndSQL + ` = ''
		 ORDER BY c.paid_seen_at DESC, pi.id
		 LIMIT $3
	`
	now := r.clk.Now()
	rows, err := r.pool.Query(ctx, q, now.Add(-paymentUnconfirmedMaxAge), now.Add(-paymentUnconfirmedAge), checkRowLimit)
	if err != nil {
		return nil, fmt.Errorf("payment_unconfirmed: query: %w", err)
	}
	defer rows.Close()

	var out []AlertInput
	for rows.Next() {
		var id, orgName, provider, currency, mode string
		var amount int64
		var seen time.Time
		var orderNo, shopNo *int64
		if err := rows.Scan(&id, &orgName, &provider, &amount, &currency, &seen, &mode, &orderNo, &shopNo); err != nil {
			return nil, fmt.Errorf("payment_unconfirmed: scan: %w", err)
		}
		details := map[string]any{
			"org":             orgName,
			"provider":        provider,
			"amount":          opsalert.FormatMinorUnits(amount, currency),
			"paid_seen_since": seen.UTC().Format(time.RFC3339),
			"action":          "check the webhook address and secret in the provider dashboard, redeliver the event",
		}
		if mode != "" {
			details["mode"] = mode
		}
		if orderNo != nil {
			details["order"] = fmt.Sprintf("%d", *orderNo)
		}
		if shopNo != nil {
			details["shop_order"] = fmt.Sprintf("%d", *shopNo)
		}
		out = append(out, AlertInput{
			Fingerprint: fpPayUnconfirmed + ":" + id,
			Severity:    "critical",
			Title:       "paid at the provider, but arena got no notification",
			Details:     details,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("payment_unconfirmed: iterate: %w", err)
	}
	return out, nil
}

// unreadableSQL selects the payments that could not be read for too long.
const unreadableSQL = `
	  FROM payment_provider_checks c
	  JOIN payment_intents pi ON pi.id = c.payment_intent_id
	  JOIN organizations org ON org.id = pi.org_id
	 WHERE c.unreadable_since <= $1
	   AND c.paid_seen_at IS NULL
	   AND pi.created_at > $2
	   AND pi.state NOT IN ('succeeded', 'manual_review')`

func (r *runner) unreadablePayments(ctx context.Context) ([]AlertInput, error) {
	const q = `
		SELECT pi.org_id::text, org.name, pi.provider, count(*), min(c.unreadable_since),
		       COALESCE((array_agg(c.last_error ORDER BY c.last_checked_at DESC))[1], '')` + unreadableSQL + `
		 GROUP BY pi.org_id, org.name, pi.provider
		 ORDER BY min(c.unreadable_since) DESC
		 LIMIT $3
	`
	now := r.clk.Now()
	rows, err := r.pool.Query(ctx, q, now.Add(-paymentUnreadableAge), now.Add(-paymentCheckWindow), checkRowLimit)
	if err != nil {
		return nil, fmt.Errorf("payment_unconfirmed: unreadable query: %w", err)
	}
	defer rows.Close()

	var out []AlertInput
	for rows.Next() {
		var orgID, orgName, provider, lastError string
		var count int64
		var since time.Time
		if err := rows.Scan(&orgID, &orgName, &provider, &count, &since, &lastError); err != nil {
			return nil, fmt.Errorf("payment_unconfirmed: unreadable scan: %w", err)
		}
		out = append(out, AlertInput{
			Fingerprint: fpUnreadablePrefix + orgID + ":" + provider,
			Severity:    "warn",
			Title:       "payments cannot be read at the provider",
			Details: map[string]any{
				"org":        orgName,
				"provider":   provider,
				"payments":   count,
				"since":      since.UTC().Format(time.RFC3339),
				"last_error": opsalert.Truncate(opsalert.ScrubEmails(lastError), 200),
				"action":     "check the API keys in the organization's payment settings",
			},
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("payment_unconfirmed: unreadable iterate: %w", err)
	}
	return out, nil
}

// paymentEndTitles is what the "resolved" message says for each end.
var paymentEndTitles = map[string]string{
	"settled":  "the payment paid at the provider is settled in arena",
	"review":   "the payment paid at the provider is known in arena now and waits for manual review",
	"notified": "the provider's notification arrived and the payment was closed after it",
	"refunded": "the payment arena got no notification of was refunded in full",
	"operator": "an operator closed the payment as failed; arena never got its notification",
	"aged":     "no longer reported after 14 days, the payment is still not settled in arena",
}

// endedPaymentAlerts answers which of the open alerts have ended and why. An
// alert that is not in the answer still holds.
func (r *runner) endedPaymentAlerts(ctx context.Context, fingerprints []string) (map[string]string, error) {
	out := map[string]string{}
	now := r.clk.Now()
	var ids []uuid.UUID
	for _, fp := range fingerprints {
		if key, ok := strings.CutPrefix(fp, fpUnreadablePrefix); ok {
			title, err := r.unreadableEnd(ctx, key, now)
			if err != nil {
				return nil, err
			}
			if title != "" {
				out[fp] = title
			}
			continue
		}
		id, err := uuid.Parse(strings.TrimPrefix(fp, fpPayUnconfirmed+":"))
		if err != nil {
			continue
		}
		ids = append(ids, id)
		// Overwritten below for a payment that still exists.
		out[fp] = "the payment no longer exists in arena (" + id.String() + ")"
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT pi.id, `+paymentEndSQL+`
		  FROM payment_provider_checks c
		  JOIN payment_intents pi ON pi.id = c.payment_intent_id
		 WHERE pi.id = ANY($2)`, now.Add(-paymentUnconfirmedMaxAge), ids)
	if err != nil {
		return nil, fmt.Errorf("payment_unconfirmed: ended query: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var end string
		if err := rows.Scan(&id, &end); err != nil {
			return nil, fmt.Errorf("payment_unconfirmed: ended scan: %w", err)
		}
		fp := fpPayUnconfirmed + ":" + id.String()
		if end == "" {
			delete(out, fp)
			continue
		}
		out[fp] = paymentEndTitles[end] + " (" + id.String() + ")"
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("payment_unconfirmed: ended iterate: %w", err)
	}
	return out, nil
}

// unreadableEnd names the end of a "cannot be read" alert, key being
// "<organization>:<provider>"; empty while some payment still is unread.
func (r *runner) unreadableEnd(ctx context.Context, key string, now time.Time) (string, error) {
	org, provider, _ := strings.Cut(key, ":")
	orgID, err := uuid.Parse(org)
	if err != nil {
		return "", nil
	}
	var still, tooOld bool
	err = r.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 `+unreadableSQL+` AND pi.org_id = $3 AND pi.provider = $4),
		       EXISTS (SELECT 1 FROM payment_provider_checks c JOIN payment_intents pi ON pi.id = c.payment_intent_id
		                WHERE pi.org_id = $3 AND pi.provider = $4 AND c.unreadable_since IS NOT NULL
		                  AND pi.created_at <= $2 AND pi.state NOT IN ('succeeded', 'manual_review'))`,
		now.Add(-paymentUnreadableAge), now.Add(-paymentCheckWindow), orgID, provider).Scan(&still, &tooOld)
	switch {
	case err != nil:
		return "", fmt.Errorf("payment_unconfirmed: unreadable end: %w", err)
	case still:
		return "", nil
	case tooOld:
		return "the unread payments are older than 7 days and are not asked about any more; they were not read (" + key + ")", nil
	}
	return "none of the organization's payments is unread at the provider any more (" + key + ")", nil
}
