// early.go — a provider refund that arrives before arena knows which payment
// it belongs to (money-checks audit 2026-12, defect D2, migration 0227).
//
// A hosted Checkout Session payment is filed under its cs_… id and learns the
// pi_… a refund names only from checkout.session.completed. A refund event
// delivered first matched nothing and was acknowledged and forgotten, and the
// later success shipped tickets for money that was already back. The refund
// side now remembers such an event (RememberEarlyRefund) and the payment
// webhook asks for it (TakeEarlyRefundTx) before it pays an order. Both run
// under the same advisory lock, keyed by organization, provider and charge
// reference, so neither can slip between the other's check and write.
package refunds

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentmode"
)

// LockEarlyRefundCharge takes the transaction-scoped advisory lock both sides
// of an early refund serialize on. It must be taken before the reads that
// decide.
func LockEarlyRefundCharge(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, provider, chargeRef string) error {
	_, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('arena.refund.early:' || $1::text || ':' || $2::text || ':' || $3::text, 0))`,
		orgID, strings.ToLower(strings.TrimSpace(provider)), strings.TrimSpace(chargeRef))
	return err
}

// EarlyRefund is a remembered refund event that a payment success matched.
type EarlyRefund struct {
	ProviderRefundID string
	Amount           *int64
	Currency         *string
}

// TakeEarlyRefundTx reports the refunds remembered for chargeRef in this
// organization and marks them as matched to paymentIntentID. It runs on the
// caller's (payment webhook) transaction and takes the shared lock first.
// An empty result means the payment may be paid as usual.
func TakeEarlyRefundTx(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, provider, chargeRef string, paymentIntentID uuid.UUID) ([]EarlyRefund, error) {
	chargeRef = strings.TrimSpace(chargeRef)
	if chargeRef == "" || provider == "" {
		return nil, nil
	}
	if err := LockEarlyRefundCharge(ctx, tx, orgID, provider, chargeRef); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `UPDATE early_provider_refunds
		   SET matched_payment_intent_id = $4, matched_at = COALESCE(matched_at, now())
		 WHERE org_id = $1 AND provider = $2 AND provider_charge_ref = $3
		   AND (provider_mode IS NULL OR EXISTS (SELECT 1 FROM payment_intents pi
		         WHERE pi.id = $4 AND `+paymentmode.AcceptsModeSQL("pi", "early_provider_refunds.provider_mode")+`))
		RETURNING provider_refund_id, amount, currency`,
		orgID, provider, chargeRef, paymentIntentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EarlyRefund
	for rows.Next() {
		var r EarlyRefund
		if err := rows.Scan(&r.ProviderRefundID, &r.Amount, &r.Currency); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// openPaymentStatesSQL: a payment still waiting for its success, i.e. one a
// refund delivered ahead of the success may belong to.
const openPaymentStatesSQL = `('created', 'requires_action', 'processing', 'authorized')`

// RememberEarlyRefund stores a verified refund event whose charge reference
// matches no payment of the organization, as long as the organization has a
// payment still waiting for its success (the refund may be for it). known is
// true when, under the lock, the charge reference turned out to name a
// payment after all (a success committed meanwhile): the caller then records
// the refund the usual way. Nothing is logged for a foreign refund.
func (e *Engine) RememberEarlyRefund(ctx context.Context, orgID uuid.UUID, provider, chargeRef, refundID string, amount int64, currency string) (known bool, err error) {
	chargeRef, refundID = strings.TrimSpace(chargeRef), strings.TrimSpace(refundID)
	if provider == "" || chargeRef == "" || refundID == "" {
		return false, nil
	}
	var amt *int64
	if amount > 0 {
		amt = &amount
	}
	var cur *string
	if c := strings.ToUpper(strings.TrimSpace(currency)); c != "" {
		cur = &c
	}
	err = e.inTx(ctx, func(tx pgx.Tx) error {
		if err := LockEarlyRefundCharge(ctx, tx, orgID, provider, chargeRef); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_intents pi
			WHERE org_id = $1 AND provider = $2 AND (provider_charge_ref = $3 OR provider_payment_id = $3)`+spokenForSQL("$4")+`)`,
			orgID, provider, chargeRef, configArg(ctx)).Scan(&known); err != nil {
			return err
		}
		if known {
			return nil
		}
		var open bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_intents pi
			WHERE org_id = $1 AND provider = $2 AND state IN `+openPaymentStatesSQL+spokenForSQL("$3")+`)`,
			orgID, provider, configArg(ctx)).Scan(&open); err != nil {
			return err
		}
		if !open {
			return nil // no payment could still turn out to be this one
		}
		_, err := tx.Exec(ctx, `INSERT INTO early_provider_refunds
			(org_id, provider, provider_charge_ref, provider_refund_id, amount, currency, provider_mode)
			VALUES ($1, $2, $3, $4, $5, $6, (SELECT mode FROM payment_provider_configs WHERE id = $7::uuid))
			ON CONFLICT (org_id, provider, provider_refund_id) DO UPDATE
			   SET provider_charge_ref = EXCLUDED.provider_charge_ref, amount = EXCLUDED.amount,
			       currency = EXCLUDED.currency, provider_mode = EXCLUDED.provider_mode
			 -- The live event wins over a test one of the same id.
			 WHERE early_provider_refunds.provider_mode = 'test' AND EXCLUDED.provider_mode = 'live'
			   AND early_provider_refunds.matched_payment_intent_id IS NULL`,
			orgID, provider, chargeRef, refundID, amt, cur, configArg(ctx))
		return err
	})
	return known, err
}

// EarlyRefundKeep is how long an unmatched early refund is kept. A payment's
// success that has not arrived within two weeks will not arrive (a Checkout
// Session expires within a day); a matched row stays as the record of the
// park.
const EarlyRefundKeep = 14 * 24 * time.Hour

// purgeEarlyRefunds deletes unmatched early refunds older than
// EarlyRefundKeep. Run by refund.sweep (park section).
func (e *Engine) purgeEarlyRefunds(ctx context.Context, now time.Time) error {
	return e.inTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM early_provider_refunds
			WHERE matched_payment_intent_id IS NULL AND received_at < $1
			  AND (cardinality($2::uuid[]) = 0 OR org_id = ANY($2::uuid[]))`,
			now.Add(-EarlyRefundKeep), e.scopeOrgs())
		return err
	})
}
