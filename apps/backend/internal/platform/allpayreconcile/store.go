package allpayreconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// PGStore is the production Store. It writes provider_transactions and
// provider_transaction_cursors only.
type PGStore struct{ pool *pgxpool.Pool }

// NewPGStore returns the store.
func NewPGStore(pool *pgxpool.Pool) *PGStore { return &PGStore{pool: pool} }

// Configs implements Store.
func (s *PGStore) Configs(ctx context.Context) ([]Config, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.id, c.org_id, c.mode, c.secrets, k.synced_through, k.window_from, k.window_to,
		       COALESCE(k.next_page, 1), COALESCE(k.window_rows, 0),
		       COALESCE(k.completed_at, k.first_run_at), COALESCE(k.last_error, '')
		FROM payment_provider_configs c
		LEFT JOIN provider_transaction_cursors k ON k.config_id = c.id
		WHERE c.provider = $1 AND c.is_active AND c.status = 'configured' AND c.deleted_at IS NULL
		ORDER BY k.last_run_at NULLS FIRST, c.id`, allpay.Name)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Config, error) {
		var (
			c                          Config
			secrets                    json.RawMessage
			synced, from, to, complete *time.Time
		)
		err := row.Scan(&c.ID, &c.OrgID, &c.Mode, &secrets, &synced, &from, &to, &c.Cursor.NextPage, &c.Cursor.WindowRows,
			&complete, &c.LastError)
		c.Secrets = payments.SecretsFromJSON(secrets)
		c.Cursor.SyncedThrough, c.Cursor.WindowFrom, c.Cursor.WindowTo = orZero(synced), orZero(from), orZero(to)
		c.CompleteAt = orZero(complete)
		return c, err
	})
}

// storedRow is a transaction as the INSERT reads it.
type storedRow struct {
	TxID         string    `json:"tx_id"`
	Type         string    `json:"type"`
	ParentID     *string   `json:"parent_id"`
	OrderRef     string    `json:"order_ref"`
	AmountMinor  int64     `json:"amount_minor"`
	Currency     string    `json:"currency"`
	OccurredAt   time.Time `json:"occurred_at"`
	Method       *string   `json:"method"`
	CardBrand    *string   `json:"card_brand"`
	Installments *int      `json:"installments"`
	ForeignCard  *bool     `json:"foreign_card"`
	TestMode     *bool     `json:"test_mode"`
}

// SaveRows implements Store. The organization is checked in the statement
// itself: a row is written only through a payment of the configuration's own
// organization and provider.
func (s *PGStore) SaveRows(ctx context.Context, cfg Config, txs []allpay.Transaction, at time.Time) (int, error) {
	in := make([]storedRow, 0, len(txs))
	for _, t := range txs {
		// An order id of another site can be anything; PostgreSQL refuses a
		// NUL, and arena's own ids have none.
		if t.OrderID == "" || strings.ContainsRune(t.OrderID, 0) {
			continue
		}
		in = append(in, storedRow{
			TxID: t.ID, Type: t.Type, ParentID: nonEmpty(t.ParentID), OrderRef: t.OrderID, AmountMinor: t.AmountMinor,
			Currency: t.Currency, OccurredAt: t.OccurredAt, Method: nonEmpty(t.Method), CardBrand: nonEmpty(t.CardBrand),
			Installments: nonZero(t.Installments), ForeignCard: t.ForeignCard, TestMode: t.TestMode,
		})
	}
	if len(in) == 0 {
		return 0, nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return 0, fmt.Errorf("allpayreconcile: encode transactions: %w", err)
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO provider_transactions (provider, config_id, org_id, provider_transaction_id, type,
			parent_transaction_id, order_ref, payment_intent_id, amount_minor, currency, occurred_at, method,
			card_brand, installments, foreign_card, test_mode, first_seen_at, last_seen_at)
		SELECT $1::text, $2::uuid, pi.org_id, t.tx_id, t.type, t.parent_id, t.order_ref, pi.id, t.amount_minor,
			t.currency, t.occurred_at, t.method, t.card_brand, t.installments, t.foreign_card, t.test_mode,
			$5::timestamptz, $5::timestamptz
		FROM jsonb_to_recordset($4::jsonb) AS t(tx_id text, type text, parent_id text, order_ref text,
			amount_minor bigint, currency text, occurred_at timestamptz, method text, card_brand text,
			installments integer, foreign_card boolean, test_mode boolean)
		JOIN payment_intents pi ON pi.provider_payment_id = t.order_ref AND pi.org_id = $3 AND pi.provider = $1::text
		ON CONFLICT (config_id, provider_transaction_id) DO UPDATE SET last_seen_at = EXCLUDED.last_seen_at`,
		allpay.Name, cfg.ID, cfg.OrgID, string(raw), at)
	if err != nil {
		return 0, fmt.Errorf("allpayreconcile: store transactions: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// OwnOrders implements Store.
func (s *PGStore) OwnOrders(ctx context.Context, cfg Config, refs []string) (map[string]bool, error) {
	asked := make([]string, 0, len(refs))
	for _, ref := range refs {
		if ref != "" && !strings.ContainsRune(ref, 0) {
			asked = append(asked, ref)
		}
	}
	own := map[string]bool{}
	if len(asked) == 0 {
		return own, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT provider_payment_id FROM payment_intents
		WHERE provider_payment_id = ANY($1) AND org_id = $2 AND provider = $3`, asked, cfg.OrgID, allpay.Name)
	if err != nil {
		return nil, fmt.Errorf("allpayreconcile: look up orders: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("allpayreconcile: look up orders: %w", err)
	}
	for _, ref := range found {
		own[ref] = true
	}
	return own, nil
}

// SaveCursor implements Store.
func (s *PGStore) SaveCursor(ctx context.Context, configID uuid.UUID, c Cursor, at time.Time, complete bool, lastErr string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO provider_transaction_cursors AS k (config_id, synced_through, window_from, window_to, next_page,
			window_rows, first_run_at, last_run_at, last_error, completed_at)
		VALUES ($1, $2::date, $3::date, $4::date, $5, $6, $7::timestamptz, $7::timestamptz, NULLIF($8, ''),
			CASE WHEN $9::boolean THEN $7::timestamptz END)
		ON CONFLICT (config_id) DO UPDATE SET synced_through = EXCLUDED.synced_through,
			window_from = EXCLUDED.window_from, window_to = EXCLUDED.window_to, next_page = EXCLUDED.next_page,
			window_rows = EXCLUDED.window_rows, last_run_at = EXCLUDED.last_run_at, last_error = EXCLUDED.last_error,
			completed_at = COALESCE(EXCLUDED.completed_at, k.completed_at)`,
		configID, orNil(c.SyncedThrough), orNil(c.WindowFrom), orNil(c.WindowTo), max(c.NextPage, 1), c.WindowRows, at, lastErr, complete)
	if err != nil {
		return fmt.Errorf("allpayreconcile: store cursor: %w", err)
	}
	return nil
}

// finalSQL: the row t of configuration c is not judged again (Row.Alerted). A
// configuration never changes its mode.
const finalSQL = `(t.alerted_at IS NOT NULL OR (c.mode <> 'live' AND t.finding IN ('unexplained', 'chargeback')))`

// OpenPayments implements Store.
func (s *PGStore) OpenPayments(ctx context.Context, configID, after uuid.UUID, limit int) ([]uuid.UUID, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT t.payment_intent_id
		FROM provider_transactions t JOIN payment_provider_configs c ON c.id = t.config_id
		WHERE t.config_id = $1 AND t.finding <> 'ok' AND t.alerted_at IS NULL AND NOT `+finalSQL+` AND t.payment_intent_id > $2
		ORDER BY t.payment_intent_id LIMIT $3`, configID, after, limit)
	if err != nil {
		return nil, fmt.Errorf("allpayreconcile: list open payments: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("allpayreconcile: list open payments: %w", err)
	}
	return ids, nil
}

// Payments implements Store. Plain reads without the payment lock: a refund
// that settles meanwhile is judged by the next pass.
func (s *PGStore) Payments(ctx context.Context, configID uuid.UUID, ids []uuid.UUID) ([]Payment, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT pi.id, pi.org_id, COALESCE(pi.provider_payment_id, ''), pi.state, pi.amount, pi.currency,
		       COALESCE(o.system_id, 0), COALESCE(so.number, 0), d.id, COALESCE(d.state, ''), COALESCE(d.provider_status, '')
		FROM payment_intents pi
		LEFT JOIN orders o ON o.checkout_session_id = pi.checkout_session_id AND o.org_id = pi.org_id
		LEFT JOIN shop_orders so ON so.payment_intent_id = pi.id AND so.org_id = pi.org_id
		LEFT JOIN LATERAL (
			SELECT x.id, x.state, x.provider_status FROM payment_disputes x
			WHERE x.org_id = pi.org_id AND x.provider = pi.provider
			  AND (x.payment_intent_id = pi.id OR x.provider_dispute_id = pi.provider_payment_id)
			ORDER BY x.opened_at DESC, x.id LIMIT 1) d ON true
		WHERE pi.id = ANY($1) ORDER BY pi.id`, ids)
	if err != nil {
		return nil, fmt.Errorf("allpayreconcile: load payments: %w", err)
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Payment, error) {
		var (
			p                     Payment
			disputeID             *uuid.UUID
			state, providerStatus string
		)
		err := row.Scan(&p.ID, &p.OrgID, &p.OrderRef, &p.State, &p.Amount, &p.Currency, &p.OrderNumber,
			&p.ShopOrderNumber, &disputeID, &state, &providerStatus)
		if disputeID != nil {
			p.Dispute = &Dispute{ID: *disputeID, State: state, ProviderStatus: providerStatus}
		}
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("allpayreconcile: load payments: %w", err)
	}
	index := make(map[uuid.UUID]*Payment, len(list))
	for i := range list {
		index[list[i].ID] = &list[i]
	}
	if err := s.loadRows(ctx, configID, ids, index); err != nil {
		return nil, err
	}
	known, err := refunds.ListPaymentRefunds(ctx, s.pool, ids, allpay.NotSentRefundCodes())
	if err != nil {
		return nil, err
	}
	for _, k := range known {
		if p := index[k.PaymentID]; p != nil {
			p.Refunds = append(p.Refunds, k)
		}
	}
	return list, nil
}

func (s *PGStore) loadRows(ctx context.Context, configID uuid.UUID, ids []uuid.UUID, index map[uuid.UUID]*Payment) error {
	rows, err := s.pool.Query(ctx, `
		SELECT t.payment_intent_id, t.id, t.provider_transaction_id, t.type, t.amount_minor, t.currency, t.occurred_at,
		       t.test_mode, t.finding, COALESCE(t.finding_reason, ''), `+finalSQL+`
		FROM provider_transactions t JOIN payment_provider_configs c ON c.id = t.config_id
		WHERE t.config_id = $1 AND t.payment_intent_id = ANY($2)
		ORDER BY t.occurred_at, t.provider_transaction_id`, configID, ids)
	if err != nil {
		return fmt.Errorf("allpayreconcile: load transactions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			paymentID uuid.UUID
			r         Row
		)
		if err := rows.Scan(&paymentID, &r.ID, &r.TxID, &r.Type, &r.AmountMinor, &r.Currency, &r.OccurredAt,
			&r.TestMode, &r.Finding, &r.Reason, &r.Alerted); err != nil {
			return fmt.Errorf("allpayreconcile: load transactions: %w", err)
		}
		if p := index[paymentID]; p != nil {
			p.Rows = append(p.Rows, r)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("allpayreconcile: load transactions: %w", err)
	}
	return nil
}

// SaveFindings implements Store.
func (s *PGStore) SaveFindings(ctx context.Context, findings []Finding) error {
	ids := make([]uuid.UUID, 0, len(findings))
	verdicts, reasons := make([]string, 0, len(findings)), make([]string, 0, len(findings))
	for _, f := range findings {
		ids, verdicts, reasons = append(ids, f.Row.ID), append(verdicts, f.Finding), append(reasons, f.Reason)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE provider_transactions t
		SET finding = f.finding, finding_reason = NULLIF(f.reason, '')
		FROM unnest($1::uuid[], $2::text[], $3::text[]) AS f(id, finding, reason) WHERE t.id = f.id`,
		ids, verdicts, reasons); err != nil {
		return fmt.Errorf("allpayreconcile: store findings: %w", err)
	}
	return nil
}

// MarkAlerted implements Store.
func (s *PGStore) MarkAlerted(ctx context.Context, rowID uuid.UUID, at time.Time) error {
	if _, err := s.pool.Exec(ctx, `UPDATE provider_transactions SET alerted_at = $2
		WHERE id = $1 AND alerted_at IS NULL`, rowID, at); err != nil {
		return fmt.Errorf("allpayreconcile: mark alerted: %w", err)
	}
	return nil
}

// PGScheduler queues passes in worker_jobs.
type PGScheduler struct{ pool *pgxpool.Pool }

// NewPGScheduler returns the scheduler.
func NewPGScheduler(pool *pgxpool.Pool) *PGScheduler { return &PGScheduler{pool: pool} }

// ScheduleNext inserts the next pass unless one is already pending, so a
// re-run pass never grows a second chain.
func (s *PGScheduler) ScheduleNext(ctx context.Context, at time.Time) error {
	return enqueue(ctx, s.pool, at, []string{"pending"})
}

// ScheduleInitialJob seeds the first pass at start-up unless one is pending or
// running.
func ScheduleInitialJob(ctx context.Context, pool *pgxpool.Pool) error {
	return enqueue(ctx, pool, time.Now(), []string{"pending", "claimed"})
}

// enqueue inserts one pass unless a job in one of the statuses exists. The
// advisory lock makes check and insert one step for two workers starting at
// the same time.
func enqueue(ctx context.Context, pool *pgxpool.Pool, at time.Time, unless []string) error {
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, JobType); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
			SELECT $1::text, '{}', 3, 'pending', $2::timestamptz
			WHERE NOT EXISTS (SELECT 1 FROM worker_jobs WHERE job_type = $1::text AND status = ANY($3::text[]))`,
			JobType, at, unless)
		return err
	})
	if err != nil {
		return fmt.Errorf("allpayreconcile: enqueue a pass: %w", err)
	}
	return nil
}

func orZero(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

func orNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nonZero(n int) *int {
	if n == 0 {
		return nil
	}
	return &n
}
