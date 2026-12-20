// Hand-maintained typed query wrapper; follows sqlc output conventions.
// source: payment_attempt_outcomes.sql

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Values of payment_attempt_outcomes.source (the CHECK of migration 0259).
const (
	PaymentAttemptSourceWebhook = "webhook"
	PaymentAttemptSourceStatus  = "status"
)

// PaymentAttemptOutcomeRow is one row of payment_attempt_outcomes.
type PaymentAttemptOutcomeRow struct {
	ID              uuid.UUID
	PaymentIntentID uuid.UUID
	OrgID           uuid.UUID
	Provider        string
	Outcome         string
	Source          string
	DeclineCode     *string
	DeclineReason   *string
	Method          *string
	CardBrand       *string
	Installments    *int32
	ForeignCard     *bool
	CardLast4       *string
	DedupKey        string
	SeenCount       int32
	FirstSeenAt     time.Time
	LastSeenAt      time.Time
}

// PaymentAttemptOutcomeParams is one attempt to record. A nil field is an
// unknown value.
type PaymentAttemptOutcomeParams struct {
	PaymentIntentID uuid.UUID
	OrgID           uuid.UUID
	Provider        string
	Outcome         string
	Source          string
	DeclineCode     *string
	DeclineReason   *string
	Method          *string
	CardBrand       *string
	Installments    *int32
	ForeignCard     *bool
	CardLast4       *string
	DedupKey        string
}

// ─────────────────────────────────────────────────────────────────────────────
// RecordPaymentAttemptOutcome
// ─────────────────────────────────────────────────────────────────────────────

const recordPaymentAttemptOutcome = `-- name: RecordPaymentAttemptOutcome :exec
WITH adopted AS (
    UPDATE payment_attempt_outcomes p
       SET source = 'webhook', dedup_key = $12::text, last_seen_at = now()
     WHERE $4::text = 'declined'
       AND p.id = (SELECT s.id FROM payment_attempt_outcomes s
                    WHERE s.payment_intent_id = $1::uuid
                      AND s.source = 'status' AND s.outcome = 'declined'
                      AND s.decline_code IS NOT DISTINCT FROM $5::text
                      AND s.method IS NOT DISTINCT FROM $7::text
                    LIMIT 1)
       AND NOT EXISTS (SELECT 1 FROM payment_attempt_outcomes k
                        WHERE k.payment_intent_id = $1::uuid AND k.dedup_key = $12::text)
    RETURNING p.id
)
INSERT INTO payment_attempt_outcomes
       (payment_intent_id, org_id, provider, outcome, source, decline_code, decline_reason,
        method, card_brand, installments, foreign_card, card_last4, dedup_key)
SELECT $1::uuid, $2::uuid, $3::text, $4::text, $13::text, $5::text, $6::text,
       $7::text, $8::text, $9::int, $10::boolean, $11::text, $12::text
 WHERE NOT EXISTS (SELECT 1 FROM adopted)
ON CONFLICT (payment_intent_id, dedup_key) DO UPDATE
   SET seen_count = payment_attempt_outcomes.seen_count + 1, last_seen_at = now()`

// RecordPaymentAttemptOutcome records one attempt of a verified event. The
// same DedupKey again (a redelivery) only raises seen_count. A decline the
// reconciliation had already read back (same code and method) is the same
// attempt: its row becomes the notification's row instead of a second one.
func (q *Queries) RecordPaymentAttemptOutcome(ctx context.Context, p PaymentAttemptOutcomeParams) error {
	_, err := q.db.Exec(ctx, recordPaymentAttemptOutcome,
		p.PaymentIntentID, p.OrgID, p.Provider, p.Outcome, p.DeclineCode, p.DeclineReason,
		p.Method, p.CardBrand, p.Installments, p.ForeignCard, p.CardLast4, p.DedupKey, p.Source)
	return err
}

// ─────────────────────────────────────────────────────────────────────────────
// RecordPolledDeclineOutcome
// ─────────────────────────────────────────────────────────────────────────────

const recordPolledDeclineOutcome = `-- name: RecordPolledDeclineOutcome :exec
INSERT INTO payment_attempt_outcomes
       (payment_intent_id, org_id, provider, outcome, source, decline_code, decline_reason,
        method, card_brand, installments, foreign_card, card_last4, dedup_key)
SELECT $1::uuid, $2::uuid, $3::text, 'declined', 'status', $4::text, $5::text,
       $6::text, $7::text, $8::int, $9::boolean, $10::text, $11::text
 WHERE NOT EXISTS (SELECT 1 FROM payment_attempt_outcomes p
                    WHERE p.payment_intent_id = $1::uuid AND p.outcome = 'declined'
                      AND p.decline_code IS NOT DISTINCT FROM $4::text
                      AND p.method IS NOT DISTINCT FROM $6::text)
ON CONFLICT (payment_intent_id, dedup_key) DO NOTHING`

// RecordPolledDeclineOutcome records the last decline the provider answered
// to a status question (Outcome and Source of p are ignored). When a decline
// with the same code and method is already on record for the payment, whoever
// reported it, nothing is written: asking every few minutes adds neither rows
// nor counts.
func (q *Queries) RecordPolledDeclineOutcome(ctx context.Context, p PaymentAttemptOutcomeParams) error {
	_, err := q.db.Exec(ctx, recordPolledDeclineOutcome,
		p.PaymentIntentID, p.OrgID, p.Provider, p.DeclineCode, p.DeclineReason,
		p.Method, p.CardBrand, p.Installments, p.ForeignCard, p.CardLast4, p.DedupKey)
	return err
}

// ─────────────────────────────────────────────────────────────────────────────
// ListPaymentAttemptOutcomes
// ─────────────────────────────────────────────────────────────────────────────

const listPaymentAttemptOutcomes = `-- name: ListPaymentAttemptOutcomes :many
SELECT id, payment_intent_id, org_id, provider, outcome, source, decline_code, decline_reason,
       method, card_brand, installments, foreign_card, card_last4, dedup_key, seen_count,
       first_seen_at, last_seen_at
  FROM payment_attempt_outcomes
 WHERE payment_intent_id = $1
 ORDER BY first_seen_at, id`

// ListPaymentAttemptOutcomes returns the recorded attempts of one payment
// intent, oldest first. It does not check the organization: the caller must
// have established that the intent is the reader's.
func (q *Queries) ListPaymentAttemptOutcomes(ctx context.Context, paymentIntentID uuid.UUID) ([]PaymentAttemptOutcomeRow, error) {
	rows, err := q.db.Query(ctx, listPaymentAttemptOutcomes, paymentIntentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []PaymentAttemptOutcomeRow
	for rows.Next() {
		var i PaymentAttemptOutcomeRow
		if err := rows.Scan(&i.ID, &i.PaymentIntentID, &i.OrgID, &i.Provider, &i.Outcome, &i.Source,
			&i.DeclineCode, &i.DeclineReason, &i.Method, &i.CardBrand, &i.Installments, &i.ForeignCard,
			&i.CardLast4, &i.DedupKey, &i.SeenCount, &i.FirstSeenAt, &i.LastSeenAt); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	return items, rows.Err()
}
