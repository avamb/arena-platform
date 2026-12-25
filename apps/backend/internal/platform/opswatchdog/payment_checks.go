package opswatchdog

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
)

const (
	// paymentUnconfirmedAge is how long after the provider was first seen to
	// report a payment paid arena may still hold it as not paid.
	paymentUnconfirmedAge = 2 * time.Minute
	// paymentUnreadableAge is how long a payment may stay unread at its
	// provider.
	paymentUnreadableAge = 30 * time.Minute
	// paymentCheckWindow mirrors paymentunconfirmed: an older payment is not
	// asked about any more, so nothing can end its "cannot be read" alert.
	paymentCheckWindow = 7 * 24 * time.Hour

	fpUnreadableInfix = "unreadable"
)

// checkPaymentUnconfirmed turns the answers of the job
// payment.unconfirmed_check (payment_provider_checks) into alerts:
//
//   - CRITICAL per payment the provider reports paid while arena never got
//     the notification. It ends when the payment is settled or parked for
//     review by the notification, delivered again.
//   - WARN per organization and provider whose payments could not be read.
//
// Order numbers only, never the buyer.
func (r *runner) checkPaymentUnconfirmed(ctx context.Context) error {
	current, err := r.unconfirmedPayments(ctx)
	if err != nil {
		return err
	}
	unreadable, err := r.unreadablePayments(ctx)
	if err != nil {
		return err
	}
	return r.engine.Sync(ctx, fpPayUnconfirmed, append(current, unreadable...), func(fp string) string {
		if strings.HasPrefix(fp, fpPayUnconfirmed+":"+fpUnreadableInfix+":") {
			return "no unread payments at the provider any more (" + strings.TrimPrefix(fp, fpPayUnconfirmed+":"+fpUnreadableInfix+":") + ")"
		}
		return "the payment paid at the provider is settled in arena (" + strings.TrimPrefix(fp, fpPayUnconfirmed+":") + ")"
	})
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
		 WHERE c.paid_seen_at <= $1
		   AND pi.state NOT IN ('succeeded', 'manual_review')
		   -- The notification did arrive and an operator closed the payment.
		   AND NOT EXISTS (SELECT 1 FROM payment_intent_events e
		                    WHERE e.payment_intent_id = pi.id
		                      AND e.resulting_state IN ('succeeded', 'manual_review'))
		 ORDER BY c.paid_seen_at DESC, pi.id
		 LIMIT $2
	`
	rows, err := r.pool.Query(ctx, q, r.clk.Now().Add(-paymentUnconfirmedAge), checkRowLimit)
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

func (r *runner) unreadablePayments(ctx context.Context) ([]AlertInput, error) {
	const q = `
		SELECT pi.org_id::text, org.name, pi.provider, count(*), min(c.unreadable_since),
		       COALESCE((array_agg(c.last_error ORDER BY c.last_checked_at DESC))[1], '')
		  FROM payment_provider_checks c
		  JOIN payment_intents pi ON pi.id = c.payment_intent_id
		  JOIN organizations org ON org.id = pi.org_id
		 WHERE c.unreadable_since <= $1
		   AND c.paid_seen_at IS NULL
		   AND pi.created_at > $2
		   AND pi.state NOT IN ('succeeded', 'manual_review')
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
			Fingerprint: fpPayUnconfirmed + ":" + fpUnreadableInfix + ":" + orgID + ":" + provider,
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
