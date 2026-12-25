package disputes

// unresolved.go — a verified dispute event whose payment could not be looked
// up because the provider refused every key of the organization. The delivery
// is acknowledged (a repeat would end the same way), so it leaves a record in
// the audit trail (v1.dispute.provider_event_unresolved) and the
// watch tells the operator once.

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
)

const (
	actionEventUnresolved = "v1.dispute.provider_event_unresolved"
	actionEventAlerted    = "v1.dispute.provider_event_alerted"
)

// recordUnresolved writes the record once per organization and dispute.
func (s *Service) recordUnresolved(ctx context.Context, in RecordInput, d payments.Dispute) error {
	return pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			"dispute_event:"+in.OrgID.String()+":"+d.ID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO audit_events (occurred_at, actor_type, action, resource_type, resource_id, metadata)
			SELECT now(), 'system', $1::text, 'provider_dispute', $2::text,
			       jsonb_build_object('org_id', $3::text, 'provider', $4::text, 'charge_ref', $5::text)
			WHERE NOT EXISTS (SELECT 1 FROM audit_events WHERE resource_type = 'provider_dispute' AND resource_id = $2::text
			                    AND action = $1::text AND metadata->>'org_id' = $3::text)`,
			actionEventUnresolved, d.ID, in.OrgID.String(), in.Provider, firstNonEmpty(d.PaymentIntentID, d.ChargeID))
		if err == nil && tag.RowsAffected() > 0 {
			s.logger.Error("disputes: THE PAYMENT OF A DISPUTE COULD NOT BE LOOKED UP; an operator is alerted",
				slog.String("provider", in.Provider), slog.String("provider_dispute_id", d.ID), slog.String("org_id", in.OrgID.String()))
		}
		return err
	})
}

// alertUnresolved sends one ops message per record. A record is marked only
// after a delivery the notifier confirmed; the first failure ends the pass.
func (s *Service) alertUnresolved(ctx context.Context, ops opsalert.Notifier) error {
	if ops == nil {
		return nil
	}
	rows, err := s.db.Query(ctx, `SELECT u.id, u.resource_id, u.metadata->>'org_id', u.metadata->>'provider', COALESCE(u.metadata->>'charge_ref', '')
		FROM audit_events u
		WHERE u.resource_type = 'provider_dispute' AND u.action = $1 AND u.occurred_at > now() - interval '30 days'
		  AND NOT EXISTS (SELECT 1 FROM audit_events a WHERE a.resource_type = 'provider_dispute' AND a.resource_id = u.resource_id
		                    AND a.action = $2 AND a.metadata->>'unresolved_id' = u.id::text)
		  AND NOT EXISTS (SELECT 1 FROM payment_disputes d WHERE d.provider_dispute_id = u.resource_id
		                    AND d.org_id::text = u.metadata->>'org_id')
		ORDER BY u.occurred_at LIMIT 20`, actionEventUnresolved, actionEventAlerted)
	if err != nil {
		return err
	}
	type record struct {
		id                             uuid.UUID
		dispute, org, provider, charge string
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (record, error) {
		var r record
		err := row.Scan(&r.id, &r.dispute, &r.org, &r.provider, &r.charge)
		return r, err
	})
	if err != nil {
		return err
	}
	send := ops.Send
	if c, ok := ops.(interface {
		SendConfirmed(ctx context.Context, text string) error
	}); ok {
		send = c.SendConfirmed
	}
	for _, r := range list {
		text := fmt.Sprintf("Dispute %s at %s (organization %s, payment %s) could not be matched: the provider did not let arena read the payments."+
			" Nothing was recorded in arena, and the dispute has a deadline. Do not refund this payment while the dispute is open. Check it in the provider dashboard, fix the organization's API key,"+
			" then resend the event, or enter the dispute by hand.",
			esc(r.dispute), esc(r.provider), esc(r.org), esc(firstNonEmpty(r.charge, "unknown")))
		if err := send(ctx, text); err != nil {
			return err
		}
		if _, err := s.db.Exec(ctx, `INSERT INTO audit_events (occurred_at, actor_type, action, resource_type, resource_id, metadata)
			VALUES (now(), 'system', $1, 'provider_dispute', $2, jsonb_build_object('unresolved_id', $3::text, 'org_id', $4::text))`,
			actionEventAlerted, r.dispute, r.id.String(), r.org); err != nil {
			return err
		}
	}
	return nil
}
