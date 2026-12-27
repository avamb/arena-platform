// store.go — the engine's own SQL. It reads and writes the refunds columns
// migration 0138 added, which the shared gen.RefundRow scanner does not
// carry (widening that scanner would touch every query feeding it).
package refunds

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Refund is one refunds row as the engine sees it.
type Refund struct {
	ID               uuid.UUID
	OrgID            uuid.UUID
	PaymentIntentID  uuid.UUID
	OrderID          *uuid.UUID
	ShopOrderID      *uuid.UUID
	TicketID         *uuid.UUID
	BatchID          *uuid.UUID
	Amount           int64
	Currency         string
	Reason           *string
	RequestedBy      *string
	State            string
	Settlement       string
	Provider         *string
	ProviderRefundID *string
	ProviderStatus   *string
	FailureCode      *string
	FailureReason    *string
	CancelTicket     bool
	// Origin is refunds.origin: arena, provider_dashboard or
	// referral_cashback (spec 52, a cashback is never a ticket refund).
	Origin string
	// CancelledTicketID: the ticket POST /v1/tickets/{id}/cancel cancelled
	// before writing this ticket-less refund (migration 0138, fifth review
	// M-4). Only that route sets it; requested_by is client text.
	CancelledTicketID   *uuid.UUID
	ProviderAttempts    int32
	ProviderAttemptedAt *time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// Accepted reports whether the provider took the refund (the money is
// returned or on its way): the condition for cancelling the ticket.
func (r Refund) Accepted() bool {
	return r.State == StateSucceeded || (r.State == StateProviderPending && r.ProviderRefundID != nil)
}

// cashbackOnly reports a "refer a friend" cashback that cancels no ticket
// (spec 52): money only, so a provider's later failure has nothing for an
// operator to undo, and a pending one may wait for the organizer's balance.
// That holds because a pending cashback never counts as money returned
// (TicketMoneyReturnedTx); one that succeeded may complete the return of the
// whole payment, and its later reversal goes to manual review like any other.
func (r Refund) cashbackOnly() bool {
	return r.Origin == OriginReferralCashback && !r.CancelTicket
}

// fromTicketCancel reports a ticket-less refund written by POST
// /v1/tickets/{id}/cancel with refund_mode=automatic: it speaks for the one
// ticket the operator already cancelled (linked through tickets.refund_id),
// never for the rest of the order, however large its amount (PAY-03 fourth
// review, H-1: a whole-payment refund of an adult ticket must not cancel
// the free child ticket bought with it). It is decided by the marker that
// route writes (cancelled_ticket_id), never by requested_by, which a client
// of POST /v1/refunds controls (fifth review, M-4).
func (r Refund) fromTicketCancel() bool {
	return r.TicketID == nil && r.CancelledTicketID != nil
}

const refundColumns = `id, org_id, payment_intent_id, order_id, ticket_id, batch_id, amount, currency, reason, requested_by,
       state, settlement, provider, provider_refund_id, provider_status, failure_code, failure_reason,
       cancel_ticket, provider_attempts, provider_attempted_at, created_at, updated_at, cancelled_ticket_id, origin, shop_order_id`

func scanRefund(row pgx.Row) (Refund, error) {
	return scanRefundWith(row)
}

// scanRefundWith scans a row whose refundColumns are PRECEDED by extra
// selected columns, into extra.
func scanRefundWith(row pgx.Row, extra ...any) (Refund, error) {
	var r Refund
	var pi *uuid.UUID
	dest := append(extra, &r.ID, &r.OrgID, &pi, &r.OrderID, &r.TicketID, &r.BatchID, &r.Amount, &r.Currency, &r.Reason, &r.RequestedBy,
		&r.State, &r.Settlement, &r.Provider, &r.ProviderRefundID, &r.ProviderStatus, &r.FailureCode, &r.FailureReason,
		&r.CancelTicket, &r.ProviderAttempts, &r.ProviderAttemptedAt, &r.CreatedAt, &r.UpdatedAt, &r.CancelledTicketID, &r.Origin, &r.ShopOrderID)
	err := row.Scan(dest...)
	if pi != nil {
		r.PaymentIntentID = *pi
	}
	return r, err
}

func scanRefunds(rows pgx.Rows) ([]Refund, error) {
	defer rows.Close()
	var out []Refund
	for rows.Next() {
		r, err := scanRefund(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Payment is the payment_intents row a refund goes back through.
type Payment struct {
	ID                uuid.UUID
	OrgID             uuid.UUID
	CheckoutSessionID *uuid.UUID
	Provider          string
	ProviderPaymentID *string
	ProviderChargeRef *string
	Amount            int64
	ShopAmount        int64
	Currency          string
	State             string
	// PaidByAnother: another payment pays for the tickets of this payment's
	// checkout, so a refund of this one touches no ticket, hold or order
	// (paid_checkout.go).
	PaidByAnother bool
	// OtherRefunded and OtherUncertain are filled by claim only, under the
	// payment's lock: what OTHER refunds of this payment are known to have
	// returned through the provider, and what they may have returned (an
	// earlier call ended without an answer). They travel to the module in
	// payments.RefundRequest; a provider without an idempotency key (AllPay)
	// compares them with its own refunded total before it sends anything.
	OtherRefunded  int64
	OtherUncertain int64
	// RefundFirstAttemptAt is the claimed refund's first provider attempt
	// (claim only), for payments.RefundRequest.FirstAttemptAt.
	RefundFirstAttemptAt time.Time
}

// TicketAmount is the part of the payment allocated to tickets.
func (p Payment) TicketAmount() int64 { return p.Amount - p.ShopAmount }

// paymentColumns selects FROM payment_intents without an alias.
var paymentColumns = `id, org_id, checkout_session_id, provider, provider_payment_id, provider_charge_ref, amount, shop_amount, currency, state, ` +
	paidByAnotherSQL("payment_intents")

func scanPayment(row pgx.Row) (Payment, error) {
	var p Payment
	err := row.Scan(&p.ID, &p.OrgID, &p.CheckoutSessionID, &p.Provider, &p.ProviderPaymentID, &p.ProviderChargeRef,
		&p.Amount, &p.ShopAmount, &p.Currency, &p.State, &p.PaidByAnother)
	return p, err
}

func getRefund(ctx context.Context, q pgx.Tx, id uuid.UUID, forUpdate bool) (Refund, error) {
	sql := `SELECT ` + refundColumns + ` FROM refunds WHERE id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	return scanRefund(q.QueryRow(ctx, sql, id))
}

func getPayment(ctx context.Context, q gen.DBTX, id uuid.UUID) (Payment, error) {
	return scanPayment(q.QueryRow(ctx, `SELECT `+paymentColumns+` FROM payment_intents WHERE id = $1`, id))
}

// GetRefund reads one refund row with the engine's columns.
func (e *Engine) GetRefund(ctx context.Context, id uuid.UUID) (Refund, error) {
	var out Refund
	err := e.inTx(ctx, func(tx pgx.Tx) error {
		r, err := getRefund(ctx, tx, id, false)
		out = r
		return err
	})
	return out, err
}

// inTx runs fn in a transaction and commits it when fn returns nil.
func (e *Engine) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	if e.db == nil {
		return errors.New("refunds: no database")
	}
	tx, err := e.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// truncate keeps an operator-facing text bounded.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
