-- Payment attempt outcomes (migration 0260). Hand-maintained wrapper:
-- gen/payment_attempt_outcomes.sql.go.

-- name: RecordPaymentAttemptOutcome :exec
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
   SET seen_count = payment_attempt_outcomes.seen_count + 1, last_seen_at = now();

-- name: RecordPolledDeclineOutcome :exec
INSERT INTO payment_attempt_outcomes
       (payment_intent_id, org_id, provider, outcome, source, decline_code, decline_reason,
        method, card_brand, installments, foreign_card, card_last4, dedup_key)
SELECT $1::uuid, $2::uuid, $3::text, 'declined', 'status', $4::text, $5::text,
       $6::text, $7::text, $8::int, $9::boolean, $10::text, $11::text
 WHERE NOT EXISTS (SELECT 1 FROM payment_attempt_outcomes p
                    WHERE p.payment_intent_id = $1::uuid AND p.outcome = 'declined'
                      AND p.decline_code IS NOT DISTINCT FROM $4::text
                      AND p.method IS NOT DISTINCT FROM $6::text)
ON CONFLICT (payment_intent_id, dedup_key) DO NOTHING;

-- name: ListPaymentAttemptOutcomes :many
SELECT id, payment_intent_id, org_id, provider, outcome, source, decline_code, decline_reason,
       method, card_brand, installments, foreign_card, card_last4, dedup_key, seen_count,
       first_seen_at, last_seen_at
  FROM payment_attempt_outcomes
 WHERE payment_intent_id = $1
 ORDER BY first_seen_at, id;
