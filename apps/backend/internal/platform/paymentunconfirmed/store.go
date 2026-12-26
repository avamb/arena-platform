package paymentunconfirmed

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentmode"
)

// PGStore is the Store on PostgreSQL.
type PGStore struct{ pool *pgxpool.Pool }

// NewPGStore builds the production store.
func NewPGStore(pool *pgxpool.Pool) *PGStore { return &PGStore{pool: pool} }

// dueSQL: any state arena can hold while the provider has the money, "failed"
// included (a payment failed by an earlier event, or closed by arena itself).
// A payment whose paid notification did arrive is left out: an operator may
// have closed it as failed after a refund.
//
// The providers take turns (turn is the payment's place among its provider's).
var dueSQL = `
	SELECT id, org_id, provider, provider_payment_id, attempts, config_id, provider_config_id, mode FROM (
	SELECT pi.id, pi.org_id, pi.provider, pi.provider_payment_id, COALESCE(c.attempts, 0) AS attempts, c.config_id, pi.provider_config_id,
	       COALESCE(` + paymentmode.SQL("pi") + `, '') AS mode,
	       row_number() OVER (PARTITION BY pi.provider
	                          ORDER BY COALESCE(c.next_check_at, pi.created_at + $5::interval), pi.id) AS turn
	  FROM payment_intents pi
	  LEFT JOIN payment_provider_checks c ON c.payment_intent_id = pi.id
	 WHERE pi.state NOT IN ('succeeded', 'manual_review')
	   AND pi.provider_payment_id IS NOT NULL
	   AND pi.provider = ANY($1)
	   AND pi.created_at BETWEEN $2 AND $3
	   AND (c.payment_intent_id IS NULL OR c.next_check_at <= $4)
	   AND NOT EXISTS (SELECT 1 FROM payment_intent_events e
	                    WHERE e.payment_intent_id = pi.id
	                      AND e.resulting_state IN ('succeeded', 'manual_review'))
	) due
	 ORDER BY turn, provider
	 LIMIT $6`

// Due implements Store.
func (s *PGStore) Due(ctx context.Context, providers []string, now time.Time, limit int) ([]Candidate, error) {
	rows, err := s.pool.Query(ctx, dueSQL, providers, now.Add(-maxAge), now.Add(-minAge), now, minAge, limit)
	if err != nil {
		return nil, fmt.Errorf("paymentunconfirmed: list payments: %w", err)
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.PaymentIntentID, &c.OrgID, &c.Provider, &c.Reference, &c.Attempts, &c.ConfigID, &c.StartedWith, &c.Mode); err != nil {
			return nil, fmt.Errorf("paymentunconfirmed: scan payment: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Configs implements Store: live first, then the ones in use before the
// retired ones, the newest first.
func (s *PGStore) Configs(ctx context.Context, orgID uuid.UUID, provider string) ([]Config, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, mode, is_active AND deleted_at IS NULL, secrets
		  FROM payment_provider_configs
		 WHERE org_id = $1 AND lower(provider) = lower($2)
		 ORDER BY (mode = 'live') DESC, (deleted_at IS NULL) DESC, is_active DESC, created_at DESC, id
		 LIMIT 6`, orgID, provider)
	if err != nil {
		return nil, fmt.Errorf("paymentunconfirmed: list payment configurations: %w", err)
	}
	defer rows.Close()
	var out []Config
	for rows.Next() {
		var c Config
		var secrets json.RawMessage
		if err := rows.Scan(&c.ID, &c.Mode, &c.InUse, &secrets); err != nil {
			return nil, fmt.Errorf("paymentunconfirmed: scan payment configuration: %w", err)
		}
		c.Secrets = payments.SecretsFromJSON(secrets)
		out = append(out, c)
	}
	return out, rows.Err()
}

// Save implements Store in one statement of its own.
func (s *PGStore) Save(ctx context.Context, id uuid.UUID, r Result) error {
	var errText, charge *string
	if r.ChargeRef != "" {
		charge = &r.ChargeRef
	}
	if r.Outcome == OutcomeError {
		errText = &r.Error
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO payment_provider_checks AS c
		       (payment_intent_id, last_outcome, last_checked_at, next_check_at, last_error, config_id,
		        charge_ref, paid_seen_at, unreadable_since)
		VALUES ($1, $2, $3, $4, $5, $6, $7,
		        CASE WHEN $2 = 'paid' THEN $3::timestamptz END,
		        CASE WHEN $2 = 'error' THEN $3::timestamptz END)
		ON CONFLICT (payment_intent_id) DO UPDATE SET
		       attempts         = c.attempts + 1,
		       last_outcome     = EXCLUDED.last_outcome,
		       last_checked_at  = EXCLUDED.last_checked_at,
		       next_check_at    = EXCLUDED.next_check_at,
		       last_error       = EXCLUDED.last_error,
		       config_id        = COALESCE(EXCLUDED.config_id, c.config_id),
		       charge_ref       = COALESCE(EXCLUDED.charge_ref, c.charge_ref),
		       paid_seen_at     = COALESCE(c.paid_seen_at, EXCLUDED.paid_seen_at),
		       unreadable_since = CASE WHEN EXCLUDED.unreadable_since IS NOT NULL
		                               THEN COALESCE(c.unreadable_since, EXCLUDED.unreadable_since) END`,
		id, r.Outcome, r.At, r.Next, errText, r.ConfigID, charge)
	if err != nil {
		return fmt.Errorf("paymentunconfirmed: save the answer: %w", err)
	}
	return nil
}
